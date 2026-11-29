package trakt

import (
	"context"
	"math"
	"sync"
	"time"
)

// What the TVs are playing, the way Emby does it (Bikram, 2026-11-29: "server-led, like Emby"): each TV
// reports here every 10 s while it plays and at once on a pause or a stop; the server keeps the latest spot
// of each film or episode and tells Trakt on a pause or a stop. A TV that goes quiet while playing (the app
// crashed, the TV was switched off) is treated as paused after quietAfter, so its spot still reaches Trakt.
// A spot Trakt did not take is tried again on the next check.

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
}

// Report takes one report from a TV: m.Progress is the percent, state playing, paused or stopped.
func (t *Trakt) Report(m Mark, state string) error {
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
	p.mu.Unlock()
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
		code, err := t.Pause(ctx, m)
		cancel()
		ok := err == nil && code < 300
		if !ok {
			t.log.Warn("trakt: spot not taken, trying again", "status", code, "err", err)
		}
		p.mu.Lock()
		if s := p.now[j.k]; s != nil && s.at.Equal(j.at) && ok {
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

// Forget drops what a TV reported for a title (it was finished or marked watched).
func (t *Trakt) Forget(m Mark) {
	p := &t.play
	p.mu.Lock()
	delete(p.now, m.key())
	p.mu.Unlock()
}
