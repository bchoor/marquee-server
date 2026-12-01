package trakt

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Progress is the account's watch state, shared by every TV: where each film
// or episode was paused (Trakt playback) and everything watched (Trakt
// history). Ids are IMDb ids, episodes as "tt…:season:episode", the same ids
// Marquee uses.
type Progress struct {
	Playback []Spot   `json:"playback"`
	Watched  []string `json:"watched"`
	// Spots is where each cut was left, as the TVs reported it (Trakt keeps no cut)
	Spots []CutSpot `json:"spots"`
}

// Spot is one paused film or episode.
type Spot struct {
	ID       string    `json:"id"`
	Progress float64   `json:"progress"` // percent, 0-100
	PausedAt time.Time `json:"pausedAt"`
	pid      int64     // Trakt's playback id, to delete it
}

type progressState struct {
	mu   sync.Mutex
	cur  *Progress
	sum  string
	run  bool
	subs map[chan struct{}]bool
}

// SubscribeProgress is Subscribe for the watch state.
func (t *Trakt) SubscribeProgress() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	p := &t.prog
	p.mu.Lock()
	if p.subs == nil {
		p.subs = map[chan struct{}]bool{}
	}
	p.subs[ch] = true
	p.mu.Unlock()
	return ch, func() {
		p.mu.Lock()
		delete(p.subs, ch)
		p.mu.Unlock()
	}
}

// Progress returns the watch state from memory, loading it the first time.
func (t *Trakt) Progress(ctx context.Context) Progress {
	t.prog.mu.Lock()
	cur := t.prog.cur
	t.prog.mu.Unlock()
	if cur == nil && t.SignedIn() {
		cur = t.loadProgress(ctx)
	}
	if cur == nil {
		return Progress{Playback: []Spot{}, Watched: []string{}}
	}
	return *cur
}

// RefreshProgress reloads the watch state in the background (one at a time).
func (t *Trakt) RefreshProgress() {
	p := &t.prog
	p.mu.Lock()
	if p.run {
		p.mu.Unlock()
		return
	}
	p.run = true
	p.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		t.loadProgress(ctx)
		p.mu.Lock()
		p.run = false
		p.mu.Unlock()
	}()
}

type media struct {
	IDs struct {
		IMDb string `json:"imdb"`
	} `json:"ids"`
}

func (t *Trakt) loadProgress(ctx context.Context) *Progress {
	out := &Progress{Playback: []Spot{}, Watched: []string{}}
	for _, kind := range []string{"movies", "episodes"} {
		a, err := t.user(ctx, http.MethodGet, "/sync/playback/"+kind+"?limit=200", nil)
		if err != nil || a.code != http.StatusOK {
			t.log.Warn("trakt: playback read failed", "kind", kind, "status", a.code, "err", err)
			return nil
		}
		var rows []struct {
			ID       int64     `json:"id"`
			Progress float64   `json:"progress"`
			PausedAt time.Time `json:"paused_at"`
			Movie    *media    `json:"movie"`
			Show     *media    `json:"show"`
			Episode  *struct {
				Season int `json:"season"`
				Number int `json:"number"`
			} `json:"episode"`
		}
		if json.Unmarshal(a.body, &rows) != nil {
			return nil
		}
		for _, r := range rows {
			id := ""
			switch {
			case r.Movie != nil:
				id = r.Movie.IDs.IMDb
			case r.Show != nil && r.Episode != nil:
				id = fmt.Sprintf("%s:%d:%d", r.Show.IDs.IMDb, r.Episode.Season, r.Episode.Number)
			}
			if strings.HasPrefix(id, "tt") {
				out.Playback = append(out.Playback, Spot{ID: id, Progress: r.Progress, PausedAt: r.PausedAt, pid: r.ID})
			}
		}
	}
	a, err := t.user(ctx, http.MethodGet, "/sync/watched/movies", nil)
	if err != nil || a.code != http.StatusOK {
		return nil
	}
	var movies []struct {
		Movie media `json:"movie"`
	}
	if json.Unmarshal(a.body, &movies) != nil {
		return nil
	}
	for _, m := range movies {
		if strings.HasPrefix(m.Movie.IDs.IMDb, "tt") {
			out.Watched = append(out.Watched, m.Movie.IDs.IMDb)
		}
	}
	// episodes from the history, page by page: /sync/watched/shows answered shows without
	// their seasons (2026-11-28), so it can't say which episodes were seen
	seen := map[string]bool{}
	for page := 1; page <= 40; page++ {
		a, err = t.user(ctx, http.MethodGet, fmt.Sprintf("/sync/history/episodes?limit=500&page=%d", page), nil)
		if err != nil || a.code != http.StatusOK {
			t.log.Warn("trakt: history read failed", "page", page, "status", a.code, "err", err)
			return nil
		}
		var rows []struct {
			Show    media `json:"show"`
			Episode struct {
				Season int `json:"season"`
				Number int `json:"number"`
			} `json:"episode"`
		}
		if err := json.Unmarshal(a.body, &rows); err != nil {
			t.log.Warn("trakt: history unreadable", "err", err)
			return nil
		}
		for _, r := range rows {
			if !strings.HasPrefix(r.Show.IDs.IMDb, "tt") {
				continue
			}
			id := fmt.Sprintf("%s:%d:%d", r.Show.IDs.IMDb, r.Episode.Season, r.Episode.Number)
			if !seen[id] {
				seen[id] = true
				out.Watched = append(out.Watched, id)
			}
		}
		if len(rows) < 500 {
			break
		}
	}
	sort.Slice(out.Playback, func(i, j int) bool { return out.Playback[i].PausedAt.After(out.Playback[j].PausedAt) })
	sort.Strings(out.Watched)
	b, _ := json.Marshal(out)
	p := &t.prog
	p.mu.Lock()
	changed := p.sum != string(b)
	p.cur, p.sum = out, string(b)
	if changed {
		for ch := range p.subs {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	p.mu.Unlock()
	if changed {
		t.log.Info("trakt: watch state loaded", "paused", len(out.Playback), "watched", len(out.Watched))
	}
	return out
}

// Pause saves where a film or episode was stopped (m.Progress, percent).
// Progress 0 forgets it instead (Remove from Continue watching).
func (t *Trakt) Pause(ctx context.Context, m Mark) (int, error) {
	a, err := t.pause(ctx, m)
	return a.code, err
}

// pause is Pause with Trakt's answer body, so a refusal can say why.
func (t *Trakt) pause(ctx context.Context, m Mark) (answer, error) {
	if !m.valid() || m.Progress == nil || *m.Progress < 0 || *m.Progress >= 100 || (m.Type == "series" && m.Episode < 1) {
		return answer{}, ErrBad
	}
	if *m.Progress == 0 {
		code, err := t.dropPlayback(ctx, m.key())
		t.RefreshProgress()
		return answer{code: code}, err
	}
	body := map[string]any{"progress": *m.Progress}
	if m.Type == "movie" {
		body["movie"] = map[string]any{"ids": map[string]string{"imdb": m.ID}}
	} else {
		body["show"] = map[string]any{"ids": map[string]string{"imdb": m.ID}}
		body["episode"] = map[string]int{"season": m.Season, "number": m.Episode}
	}
	a, err := t.user(ctx, http.MethodPost, "/scrobble/pause", body)
	if err == nil && a.code < 300 {
		t.RefreshProgress()
	}
	return a, err
}

// dropPlayback deletes the paused spots of one id; 204 when there were none.
func (t *Trakt) dropPlayback(ctx context.Context, id string) (int, error) {
	code := http.StatusNoContent
	for _, s := range t.Progress(ctx).Playback {
		if s.ID != id || s.pid == 0 {
			continue
		}
		a, err := t.user(ctx, http.MethodDelete, fmt.Sprintf("/sync/playback/%d", s.pid), nil)
		if err != nil {
			return 0, err
		}
		if a.code >= 300 && a.code != http.StatusNotFound {
			code = a.code
		}
	}
	return code, nil
}

func (m Mark) key() string {
	if m.Type == "movie" {
		return m.ID
	}
	return fmt.Sprintf("%s:%d:%d", m.ID, m.Season, m.Episode)
}
