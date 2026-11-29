package scrub

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bchoor/marquee-server/internal/httpapi"
)

// What the admin page shows: every file the server has pictures for, or is
// making them for, and the cache's size.

// Jobs lists every file, unfinished ones first, then the newest.
func (s *Service) Jobs() httpapi.ScrubReport {
	rep := httpapi.ScrubReport{Jobs: []httpapi.ScrubJob{}, GPU: s.hwaccel}
	metas, _ := filepath.Glob(filepath.Join(s.st.root, "*", "*", "meta.json"))
	for _, p := range metas {
		key := filepath.Base(filepath.Dir(p))
		m, err := s.st.readMeta(key)
		if err != nil {
			continue
		}
		size := dirSize(filepath.Dir(p))
		j := httpapi.ScrubJob{
			Key:        key,
			Title:      m.Title,
			Library:    strings.HasPrefix(key, "jf-") || strings.HasPrefix(key, "em-"),
			State:      m.State,
			IntervalS:  int(m.IntervalMs / 1000),
			Count:      m.Count,
			Bytes:      size,
			SourceHost: m.SourceHost,
			Error:      m.Error,
			ReusedFrom: m.ReusedFrom,
			Updated:    m.Updated,
			Name:       m.Name,
			FileBytes:  m.Bytes,
			DurationS:  int(m.DurationMs / 1000),
			Tries:      m.Tries,
			Engine:     m.Engine,
			Created:    m.Created,
		}
		if !m.Finished.IsZero() {
			f := m.Finished
			j.Finished = &f
		}
		if j.IntervalS == 0 {
			j.IntervalS = s.interval
		}
		if !m.Finished.IsZero() && m.State == stDone {
			j.TookS = int(m.Finished.Sub(m.Created).Seconds())
		}
		if m.State == stDone {
			j.Percent = 100
		} else if m.Count > 0 { // stopped or waiting: the pictures made so far are on disk
			jpgs, _ := filepath.Glob(filepath.Join(s.st.work(key), "c*.jpg"))
			j.Percent = min(len(jpgs)*100/m.Count, 99)
		}
		passes, cur, eta := m.Passes, -1, -1
		if r := s.running(key); r != nil {
			st := s.statusOf(r)
			j.State, j.Queue = st.State, st.Queue
			if st.Total > 0 {
				j.Percent = st.Done * 100 / st.Total
			}
			if p := r.live.snapshot(); len(p) > 0 {
				passes = p
				var pos float64
				cur, eta, pos = r.live.eta()
				j.ReadBps, j.PicsPerS, j.PosS = r.live.read.rate(), r.live.pics.rate(), int(pos)
			}
		}
		done, total := 0, 0
		for i, p := range passes {
			sp := httpapi.ScrubPass{Name: p.Name, Done: p.Done, Total: p.Total, TookS: int(p.TookMs / 1000), Running: i == cur}
			if i == cur && eta >= 0 {
				sp.EtaS = max(eta, 1)
			}
			j.Passes = append(j.Passes, sp)
			done, total = done+p.Done, total+p.Total
		}
		// the row's bar and the panel's passes come from the same counts
		if total > 0 && m.State != stDone {
			j.Percent = min(done*100/total, 99)
		}
		j.CanAgain = j.Library || s.st.loadURL(key) != ""
		switch j.State {
		case stRunning:
			rep.Running++
		case stQueued:
			rep.Queued++
		}
		if m.State == stDone {
			rep.Done++
		}
		rep.Bytes += size
		rep.Jobs = append(rep.Jobs, j)
	}
	// a file that reused another's pictures (same film, same length) is that
	// one's row, not a second one
	have := map[string]bool{}
	for _, j := range rep.Jobs {
		have[j.Key] = true
	}
	kept := rep.Jobs[:0]
	for _, j := range rep.Jobs {
		if j.ReusedFrom == "" || !have[j.ReusedFrom] {
			kept = append(kept, j)
		}
	}
	rep.Jobs = kept
	rank := func(st string) int {
		switch st {
		case stRunning:
			return 0
		case stQueued, stPartial:
			return 1
		}
		return 2
	}
	sort.SliceStable(rep.Jobs, func(a, b int) bool {
		x, y := rep.Jobs[a], rep.Jobs[b]
		if rank(x.State) != rank(y.State) {
			return rank(x.State) < rank(y.State)
		}
		return x.Updated.After(y.Updated)
	})
	return rep
}

// Again throws away a file's pictures and makes them again. It needs a way
// to the file: the library's own stream, or the link a TV sent last.
func (s *Service) Again(ctx context.Context, key string) error {
	if s.running(key) != nil {
		return errors.New("already running")
	}
	raw := s.st.loadURL(key)
	if raw == "" && s.lib != nil && (strings.HasPrefix(key, "jf-") || strings.HasPrefix(key, "em-")) {
		if src, _, err := s.lib.Source(ctx, key); err == nil {
			raw = src
		}
	}
	if raw == "" {
		return errors.New("no link to this file; play it on a TV to make its pictures again")
	}
	m, err := s.st.readMeta(key)
	if err != nil {
		return errors.New("unknown file")
	}
	os.Remove(s.st.path(key, "index.bif"))
	os.Remove(s.st.path(key, "partial.bif"))
	os.RemoveAll(s.st.work(key))
	m.State, m.Tries, m.Error, m.Count, m.Bytes, m.ReusedFrom, m.Passes = stQueued, 0, "", 0, 0, "", nil
	m.URLHash, m.Created, m.Finished = urlHash(raw), time.Now().UTC(), time.Time{}
	if err := s.st.writeMeta(m); err != nil {
		return err
	}
	if err := s.st.saveURL(key, raw); err != nil {
		return err
	}
	j, ok := s.enqueue(key, raw, true)
	if !ok {
		return errors.New("the queue is full")
	}
	s.mu.Lock()
	j.kept = true
	s.mu.Unlock()
	s.log.Info("scrub again", "key", key)
	return nil
}

// Clear removes every file that is not being worked on now. It reports how
// many it removed.
func (s *Service) Clear() int {
	n := 0
	metas, _ := filepath.Glob(filepath.Join(s.st.root, "*", "*", "meta.json"))
	for _, p := range metas {
		key := filepath.Base(filepath.Dir(p))
		if s.running(key) != nil {
			continue
		}
		if os.RemoveAll(filepath.Dir(p)) == nil {
			n++
		}
	}
	os.RemoveAll(filepath.Join(s.st.root, "titles"))
	s.log.Info("scrub cache cleared", "files", n)
	return n
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if i, err := d.Info(); err == nil {
				n += i.Size()
			}
		}
		return nil
	})
	return n
}
