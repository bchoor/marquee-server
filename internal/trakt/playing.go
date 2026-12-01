package trakt

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// What the TVs are playing, the way Emby does it ("server-led, like Emby", 2026-11-29): each TV
// reports here every 10 s while it plays and at once on a pause or a stop; the server keeps the latest spot
// of each film or episode and tells Trakt on a pause or a stop. A TV that goes quiet while playing (the app
// crashed, the TV was switched off) is treated as paused after quietAfter, so its spot still reaches Trakt.
// A spot Trakt could not take for now (network, 5xx, 429) is tried again on the next check; one Trakt
// refused outright (any other 4xx: an episode Trakt does not have, a progress it will not keep) is dropped
// with one log line, since sending it again can only be refused again.

const (
	quietAfter   = 60 * time.Second
	playingCheck = 15 * time.Second
)

type playing struct {
	m        Mark
	progress float64 // percent
	state    string  // playing, paused, stopped
	at       time.Time
	due      bool    // to be sent to Trakt
	sent     float64 // the last progress Trakt took, -1 for none
}

type playingState struct {
	mu      sync.Mutex
	now     map[string]*playing
	sending bool
	cuts    map[string]CutSpot // "id" or "id#CUT" (Trakt keeps one percent per title, no cut)
	loaded  bool
}

// CutSpot is where a film or episode was left in one cut (Extended, Director's Cut…; "" = plain or
// Theatrical), as the TVs reported it, so every TV resumes each cut at its own spot (2026-11-29).
type CutSpot struct {
	ID         string    `json:"id"`
	Cut        string    `json:"cut"`
	Ms         int64     `json:"ms"`
	DurationMs int64     `json:"durationMs"`
	At         time.Time `json:"at"`
}

const maxCuts = 2000

// cutsFile is spots.json for the main account and spots-<profile>.json for a profile's.
func (t *Trakt) cutsFile() string {
	name := "spots.json"
	if p, ok := strings.CutPrefix(filepath.Base(t.file), "profile-"); ok {
		name = "spots-" + p
	}
	return filepath.Join(filepath.Dir(t.file), name)
}

// loadCuts reads the kept spots once (caller holds p.mu).
func (t *Trakt) loadCuts() {
	p := &t.play
	if p.loaded {
		return
	}
	p.loaded, p.cuts = true, map[string]CutSpot{}
	if b, err := os.ReadFile(t.cutsFile()); err == nil {
		_ = json.Unmarshal(b, &p.cuts)
	}
}

// saveCuts writes the kept spots, the oldest dropped past maxCuts (caller holds p.mu).
func (t *Trakt) saveCuts() {
	p := &t.play
	if len(p.cuts) > maxCuts {
		all := make([]string, 0, len(p.cuts))
		for k := range p.cuts {
			all = append(all, k)
		}
		sort.Slice(all, func(i, j int) bool { return p.cuts[all[i]].At.Before(p.cuts[all[j]].At) })
		for _, k := range all[:len(all)-maxCuts] {
			delete(p.cuts, k)
		}
	}
	b, _ := json.Marshal(p.cuts)
	_ = os.MkdirAll(filepath.Dir(t.cutsFile()), 0o700)
	if err := os.WriteFile(t.cutsFile(), b, 0o600); err != nil {
		t.log.Warn("trakt: spots not saved", "err", err)
	}
}

// CutSpots is every kept spot, newest first.
func (t *Trakt) CutSpots() []CutSpot {
	p := &t.play
	p.mu.Lock()
	defer p.mu.Unlock()
	t.loadCuts()
	out := make([]CutSpot, 0, len(p.cuts))
	for _, c := range p.cuts {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

func (t *Trakt) tellProgress() {
	p := &t.prog
	p.mu.Lock()
	for ch := range p.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	p.mu.Unlock()
}

// Report takes one report from a TV: m.Progress is the percent, state playing, paused or stopped; cut,
// ms and durationMs keep the spot of that cut for every TV.
func (t *Trakt) Report(m Mark, state, cut string, ms, durationMs int64) error {
	if !m.valid() || m.Progress == nil || *m.Progress <= 0 || *m.Progress >= 100 || (m.Type == "series" && m.Episode < 1) {
		return ErrBad
	}
	if state != "playing" && state != "paused" && state != "stopped" {
		return ErrBad
	}
	p := &t.play
	p.mu.Lock()
	if p.now == nil {
		p.now = map[string]*playing{}
	}
	k := m.key()
	s := p.now[k]
	if s == nil {
		s = &playing{m: m, sent: -1}
		p.now[k] = s
	}
	s.progress, s.state, s.at = *m.Progress, state, time.Now()
	if state != "playing" {
		s.due = true
	}
	due := s.due
	if ms > 0 && durationMs > 0 && len(cut) <= 32 {
		t.loadCuts()
		ck := k
		if cut != "" {
			ck = k + "#" + cut
		}
		p.cuts[ck] = CutSpot{ID: k, Cut: cut, Ms: ms, DurationMs: durationMs, At: s.at}
		if state != "playing" {
			t.saveCuts()
		}
	}
	p.mu.Unlock()
	if state != "playing" {
		t.tellProgress() // the other TV shows the new spot
	}
	if due {
		go t.sendDue()
	}
	return nil
}

// Playing checks every playingCheck for TVs gone quiet and for spots Trakt has yet to take.
func (t *Trakt) Playing(ctx context.Context) {
	tick := time.NewTicker(playingCheck)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p := &t.play
			p.mu.Lock()
			if len(p.now) > 0 && p.loaded {
				t.saveCuts() // a TV gone quiet left its last spot here
			}
			for k, s := range p.now {
				if time.Since(s.at) > 24*time.Hour {
					delete(p.now, k) // never taken (signed out a day): the TV still has it
					continue
				}
				if s.state == "playing" && time.Since(s.at) > quietAfter {
					s.state, s.due = "quiet", true
				}
			}
			p.mu.Unlock()
			t.sendDue()
		}
	}
}

// sendDue sends every spot that is due, one at a time; a spot Trakt refused stays due.
func (t *Trakt) sendDue() {
	if !t.SignedIn() {
		return
	}
	p := &t.play
	p.mu.Lock()
	if p.sending {
		p.mu.Unlock()
		return
	}
	p.sending = true
	type job struct {
		k        string
		m        Mark
		progress float64
		at       time.Time
	}
	var jobs []job
	for k, s := range p.now {
		if !s.due {
			continue
		}
		if math.Abs(s.progress-s.sent) < 0.05 {
			s.due = false
			continue
		}
		jobs = append(jobs, job{k, s.m, s.progress, s.at})
	}
	p.mu.Unlock()
	for _, j := range jobs {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		m := j.m
		pr := math.Min(j.progress, 99)
		m.Progress = &pr
		a, err := t.pause(ctx, m)
		cancel()
		ok := err == nil && a.code < 300
		refused := refusedForGood(a.code, err)
		switch {
		case refused:
			t.log.Warn("trakt: spot refused, dropped", "title", j.k, "progress", pr, "status", a.code, "err", err, "trakt", traktError(a.body))
		case !ok:
			t.log.Warn("trakt: spot not taken, trying again", "title", j.k, "status", a.code, "err", err)
		}
		p.mu.Lock()
		if s := p.now[j.k]; s != nil && refused {
			delete(p.now, j.k) // a newer report of the title is a new spot and is sent afresh
		} else if s != nil && s.at.Equal(j.at) && ok {
			s.sent, s.due = j.progress, false
			// a stopped or quiet title is done with; a paused one may play on
			if s.state == "stopped" || s.state == "quiet" {
				delete(p.now, j.k)
			}
		}
		p.mu.Unlock()
	}
	p.mu.Lock()
	p.sending = false
	p.mu.Unlock()
}

// refusedForGood is a Trakt answer that sending the same spot again cannot change: a body it rejects, or
// a 4xx other than 401 (sign-in), 408 (timeout) and 429 (rate limit).
func refusedForGood(code int, err error) bool {
	if errors.Is(err, ErrBad) {
		return true
	}
	if err != nil {
		return false
	}
	return code >= 400 && code < 500 && code != http.StatusUnauthorized && code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}

// traktError is the start of Trakt's error answer, for the log (Trakt answers with plain error text).
func traktError(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// Forget drops what the TVs reported for a title, every cut (it was finished or marked watched).
func (t *Trakt) Forget(m Mark) {
	p := &t.play
	p.mu.Lock()
	k := m.key()
	delete(p.now, k)
	t.loadCuts()
	n := len(p.cuts)
	for ck := range p.cuts {
		if ck == k || strings.HasPrefix(ck, k+"#") {
			delete(p.cuts, ck)
		}
	}
	if len(p.cuts) != n {
		t.saveCuts()
	}
	p.mu.Unlock()
}
