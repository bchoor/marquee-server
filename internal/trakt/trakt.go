// Package trakt holds the server's one Trakt account: device-code sign-in,
// the curated Home rows every TV pulls, and the watchlist and watched calls.
//
// The sign-in lives in <data>/trakt/default.json. "default" is the only slot
// today; profiles, if ever built, become more slots beside it.
package trakt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bchoor/marquee-server/internal/usage"
)

const (
	api        = "https://api.trakt.tv"
	maxBody    = 8 << 20
	checkEvery = time.Minute   // Trakt has no events: one /sync/last_activities call a minute
	rebuildMax = 6 * time.Hour // recommendations and trending drift without any activity
	listMax    = 40
	ownLists   = 10 // at most this many of the account's own lists become rows
)

// Item is one title in a row, in the shape Marquee's Home cards use.
type Item struct {
	ID          string `json:"id"` // IMDb id
	Type        string `json:"type"`
	Name        string `json:"name"`
	Year        string `json:"year,omitempty"`
	Description string `json:"description,omitempty"`
	Poster      string `json:"poster"`
	Background  string `json:"background"`
}

// Row is one curated Home row.
type Row struct {
	Title string `json:"title"`
	Kind  string `json:"kind"` // trakt (mixed), movie or series
	Items []Item `json:"items"`
}

type token struct {
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Expires time.Time `json:"expires"`
	User    string    `json:"user,omitempty"`
	// Avatar is the account's picture on Trakt (a public image URL), shown in the app's profile picker
	Avatar string `json:"avatar,omitempty"`
}

// SignIn is a pending device-code sign-in shown on the TV.
type SignIn struct {
	UserCode string    `json:"userCode"`
	URL      string    `json:"verificationUrl"`
	Expires  time.Time `json:"expires"`
	device   string
	interval time.Duration
}

// Trakt is the account. A nil *Trakt means TRAKT_CLIENT_ID is unset.
type Trakt struct {
	id, secret, file, version string
	hc                        *http.Client
	log                       *slog.Logger
	until                     atomic.Int64 // unix seconds: Trakt said 429, no calls before then

	mu      sync.Mutex
	tok     *token
	pending *SignIn
	lastErr string

	rowsMu    sync.Mutex
	rows      []Row
	rowsAt    time.Time
	rowsRun   bool
	rowsSum   string // fingerprint of rows, to tell listeners only about real changes
	seen      string // the last /sync/last_activities answer we acted on
	seenWatch string // its films and episodes part, for the watch state

	subMu sync.Mutex
	subs  map[chan struct{}]bool

	prog progressState
	play playingState
	rate ratingsState
}

// Subscribe returns a channel that gets a value whenever the rows change, and
// a function that stops it. A slow reader misses nothing it needs: one pending
// value means "reload".
func (t *Trakt) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	t.subMu.Lock()
	if t.subs == nil {
		t.subs = map[chan struct{}]bool{}
	}
	t.subs[ch] = true
	t.subMu.Unlock()
	return ch, func() {
		t.subMu.Lock()
		delete(t.subs, ch)
		t.subMu.Unlock()
	}
}

func (t *Trakt) notify() {
	t.subMu.Lock()
	defer t.subMu.Unlock()
	for ch := range t.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Watch checks Trakt's last-activity times once a minute and rebuilds the rows
// only when the watchlist, lists or history changed (or every rebuildMax).
func (t *Trakt) Watch(ctx context.Context) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		t.rowsMu.Lock()
		old := time.Since(t.rowsAt) > rebuildMax
		t.rowsMu.Unlock()
		if old {
			t.Refresh()
			continue
		}
		if !t.SignedIn() {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		a, err := t.user(cctx, http.MethodGet, "/sync/last_activities", nil)
		cancel()
		if err != nil || a.code != http.StatusOK {
			continue
		}
		var act struct {
			Movies, Shows, Episodes, Lists, Watchlist json.RawMessage
		}
		if json.Unmarshal(a.body, &act) != nil {
			continue
		}
		b, _ := json.Marshal(act)
		sum := string(b)
		// films and episodes carry watched_at and paused_at: the watch state
		w, _ := json.Marshal([]json.RawMessage{act.Movies, act.Episodes})
		t.rowsMu.Lock()
		changed := t.seen != "" && t.seen != sum
		watch := t.seenWatch != string(w)
		t.seen, t.seenWatch = sum, string(w)
		t.rowsMu.Unlock()
		if changed {
			t.log.Info("trakt: activity changed; rebuilding rows")
			t.Refresh()
		}
		if watch {
			t.RefreshProgress()
		}
	}
}

// New returns nil when no client id is set. The secret is optional: Trakt's
// newer app type signs in with the client id alone.
func New(clientID, secret, dataDir, version string, log *slog.Logger) *Trakt {
	if clientID == "" {
		return nil
	}
	t := &Trakt{
		id: clientID, secret: secret, version: version, log: log,
		file: filepath.Join(dataDir, "trakt", "default.json"),
		hc:   &http.Client{Timeout: 15 * time.Second},
	}
	t.loadToken()
	return t
}

func (t *Trakt) loadToken() {
	if b, err := os.ReadFile(t.file); err == nil {
		var tk token
		if json.Unmarshal(b, &tk) == nil && tk.Access != "" {
			t.tok = &tk
		}
	}
}

// SignedIn reports whether the account has a sign-in.
func (t *Trakt) SignedIn() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tok != nil
}

// Status is GET /trakt/status.
func (t *Trakt) Status() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]any{"signedIn": t.tok != nil}
	if t.tok != nil {
		out["user"] = t.tok.User
		if t.tok.Avatar != "" {
			out["avatar"] = t.tok.Avatar
		}
	}
	if p := t.pending; p != nil && time.Now().Before(p.Expires) {
		out["pending"] = p
	}
	if t.lastErr != "" {
		out["error"] = t.lastErr
	}
	return out
}

// ---- HTTP to Trakt ----

type answer struct {
	code int
	body []byte
}

func (t *Trakt) send(ctx context.Context, method, path string, body any, bearer string) (answer, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return answer{}, err
		}
		rd = bytes.NewReader(b)
	}
	if wait := t.until.Load() - time.Now().Unix(); wait > 0 {
		usage.Default().Add(ctx, "Trakt", usage.Refused)
		return answer{}, errors.New("trakt rate limited")
	}
	req, err := http.NewRequestWithContext(ctx, method, api+path, rd)
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("trakt-api-version", "2")
	req.Header.Set("trakt-api-key", t.id)
	req.Header.Set("User-Agent", "marquee-server/"+t.version)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := t.hc.Do(req)
	if err != nil {
		usage.Default().Add(ctx, "Trakt", usage.Failed)
		return answer{}, errors.New("trakt unreachable")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		if secs <= 0 || secs > 3600 {
			secs = 30
		}
		t.until.Store(time.Now().Unix() + int64(secs))
		usage.Default().Add(ctx, "Trakt", usage.Refused)
		usage.Default().Backoff("Trakt", time.Now().Add(time.Duration(secs)*time.Second))
		t.log.Warn("trakt refused (429), backing off", "seconds", secs)
	case resp.StatusCode >= 500:
		usage.Default().Add(ctx, "Trakt", usage.Failed)
	default:
		usage.Default().Add(ctx, "Trakt", usage.Upstream)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return answer{}, errors.New("trakt read failed")
	}
	return answer{resp.StatusCode, b}, nil
}

// app adds the client credentials to an OAuth body.
func (t *Trakt) app(m map[string]any) map[string]any {
	m["client_id"] = t.id
	if t.secret != "" {
		m["client_secret"] = t.secret
	}
	return m
}

func (t *Trakt) save(tk *token) {
	t.tok = tk
	if tk == nil {
		_ = os.Remove(t.file)
		return
	}
	if err := os.MkdirAll(filepath.Dir(t.file), 0o700); err != nil {
		t.log.Warn("trakt: cannot save sign-in", "err", err)
		return
	}
	b, _ := json.Marshal(tk)
	if err := os.WriteFile(t.file, b, 0o600); err != nil {
		t.log.Warn("trakt: cannot save sign-in", "err", err)
	}
}

func fromOAuth(b []byte) (*token, error) {
	var o struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int64  `json:"expires_in"`
		CreatedAt int64  `json:"created_at"`
	}
	if err := json.Unmarshal(b, &o); err != nil || o.Access == "" {
		return nil, errors.New("bad token answer")
	}
	start := time.Now()
	if o.CreatedAt > 0 {
		start = time.Unix(o.CreatedAt, 0)
	}
	return &token{Access: o.Access, Refresh: o.Refresh, Expires: start.Add(time.Duration(o.ExpiresIn) * time.Second)}, nil
}

// bearer returns a valid access token, renewing it when it is near expiry.
func (t *Trakt) bearer(ctx context.Context, force bool) (string, error) {
	t.mu.Lock()
	tk := t.tok
	t.mu.Unlock()
	if tk == nil {
		return "", errors.New("not signed in")
	}
	if !force && time.Until(tk.Expires) > 24*time.Hour {
		return tk.Access, nil
	}
	a, err := t.send(ctx, http.MethodPost, "/oauth/token", t.app(map[string]any{
		"refresh_token": tk.Refresh, "grant_type": "refresh_token",
		"redirect_uri": "urn:ietf:wg:oauth:2.0:oob",
	}), "")
	if err != nil {
		return tk.Access, err
	}
	if a.code != http.StatusOK {
		t.log.Warn("trakt: token renewal refused", "status", a.code)
		if a.code == http.StatusUnauthorized || a.code == http.StatusBadRequest {
			t.mu.Lock()
			t.save(nil)
			t.lastErr = "sign-in expired; sign in again"
			t.mu.Unlock()
		}
		return "", fmt.Errorf("renewal %d", a.code)
	}
	nt, err := fromOAuth(a.body)
	if err != nil {
		return "", err
	}
	nt.User = tk.User
	t.mu.Lock()
	t.save(nt)
	t.mu.Unlock()
	t.log.Info("trakt: token renewed")
	return nt.Access, nil
}

// user makes a signed-in call, renewing once on 401.
func (t *Trakt) user(ctx context.Context, method, path string, body any) (answer, error) {
	b, err := t.bearer(ctx, false)
	if err != nil {
		return answer{}, err
	}
	a, err := t.send(ctx, method, path, body, b)
	if err == nil && a.code == http.StatusUnauthorized {
		if b, err = t.bearer(ctx, true); err != nil {
			return answer{}, err
		}
		a, err = t.send(ctx, method, path, body, b)
	}
	return a, err
}

// ---- Sign-in ----

// StartSignIn asks Trakt for a device code and polls for it in the background.
func (t *Trakt) StartSignIn(ctx context.Context) (*SignIn, error) {
	a, err := t.send(ctx, http.MethodPost, "/oauth/device/code", map[string]any{"client_id": t.id}, "")
	if err != nil {
		return nil, err
	}
	if a.code != http.StatusOK {
		return nil, fmt.Errorf("trakt answered %d", a.code)
	}
	var d struct {
		Device    string `json:"device_code"`
		User      string `json:"user_code"`
		URL       string `json:"verification_url"`
		ExpiresIn int    `json:"expires_in"`
		Interval  int    `json:"interval"`
	}
	if json.Unmarshal(a.body, &d) != nil || d.Device == "" {
		return nil, errors.New("bad device-code answer")
	}
	if d.Interval < 1 {
		d.Interval = 5
	}
	p := &SignIn{
		UserCode: d.User, URL: d.URL, device: d.Device,
		Expires:  time.Now().Add(time.Duration(d.ExpiresIn) * time.Second),
		interval: time.Duration(d.Interval) * time.Second,
	}
	t.mu.Lock()
	t.pending, t.lastErr = p, ""
	t.mu.Unlock()
	go t.poll(p)
	return p, nil
}

func (t *Trakt) poll(p *SignIn) {
	wait := p.interval
	for time.Now().Before(p.Expires) {
		time.Sleep(wait)
		t.mu.Lock()
		current := t.pending == p
		t.mu.Unlock()
		if !current {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		a, err := t.send(ctx, http.MethodPost, "/oauth/device/token", t.app(map[string]any{"code": p.device}), "")
		cancel()
		if err != nil {
			continue
		}
		switch a.code {
		case http.StatusOK:
			tk, err := fromOAuth(a.body)
			if err != nil {
				t.finish(p, "bad token answer")
				return
			}
			t.mu.Lock()
			t.save(tk)
			t.mu.Unlock()
			t.finish(p, "")
			t.loadUser()
			t.Refresh()
			t.log.Info("trakt: signed in")
			return
		case http.StatusBadRequest: // still waiting
		case http.StatusTooManyRequests:
			wait += time.Second
		case http.StatusGone, http.StatusNotFound:
			t.finish(p, "code expired")
			return
		case 418:
			t.finish(p, "denied on trakt.tv")
			return
		default:
			t.log.Warn("trakt: sign-in poll", "status", a.code)
		}
	}
	t.finish(p, "code expired")
}

func (t *Trakt) finish(p *SignIn, why string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == p {
		t.pending, t.lastErr = nil, why
	}
}

func (t *Trakt) loadUser() {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, err := t.user(ctx, http.MethodGet, "/users/settings", nil)
	if err != nil || a.code != http.StatusOK {
		return
	}
	var s struct {
		User struct {
			Username string `json:"username"`
			Name     string `json:"name"`
			Images   struct {
				Avatar struct {
					Full string `json:"full"`
				} `json:"avatar"`
			} `json:"images"`
		} `json:"user"`
	}
	if json.Unmarshal(a.body, &s) != nil {
		return
	}
	name := s.User.Name
	if name == "" {
		name = s.User.Username
	}
	t.mu.Lock()
	if t.tok != nil {
		t.tok.User = name
		t.tok.Avatar = s.User.Images.Avatar.Full
		t.save(t.tok)
	}
	t.mu.Unlock()
}

// SignOut revokes and forgets the sign-in.
func (t *Trakt) SignOut(ctx context.Context) {
	t.mu.Lock()
	tk := t.tok
	t.save(nil)
	t.pending, t.lastErr = nil, ""
	t.mu.Unlock()
	t.rowsMu.Lock()
	t.rows, t.rowsAt, t.seen = nil, time.Time{}, ""
	t.rowsMu.Unlock()
	t.Refresh()
	if tk != nil {
		_, _ = t.send(ctx, http.MethodPost, "/oauth/revoke", t.app(map[string]any{"token": tk.Access}), "")
	}
	t.log.Info("trakt: signed out")
}

// ---- Curated rows ----

// Rows returns the curated Home rows from memory; Watch keeps them current.
func (t *Trakt) Rows(ctx context.Context) []Row {
	t.rowsMu.Lock()
	rows := t.rows
	t.rowsMu.Unlock()
	if rows != nil {
		return rows
	}
	return t.build(ctx)
}

// Refresh rebuilds the rows in the background (one build at a time).
func (t *Trakt) Refresh() {
	t.rowsMu.Lock()
	if t.rowsRun {
		t.rowsMu.Unlock()
		return
	}
	t.rowsRun = true
	t.rowsMu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		t.build(ctx)
		t.rowsMu.Lock()
		t.rowsRun = false
		t.rowsMu.Unlock()
	}()
}

type spec struct {
	title, kind string
	paths       []string // each answers items of one type
	types       []string
}

// build fetches every row in parallel. Order: the watchlist, the account's own
// lists (the curation lever: any list made on trakt.tv shows up on every TV),
// recommendations, then trending.
func (t *Trakt) build(ctx context.Context) []Row {
	var specs []spec
	if t.SignedIn() { // the account's own rows; trending needs only the client id
		specs = append(specs, spec{"Trakt Watchlist", "trakt", []string{"/sync/watchlist/movies?sort=added", "/sync/watchlist/shows?sort=added"}, []string{"movie", "series"}})
		specs = append(specs, t.ownLists(ctx)...)
		specs = append(specs,
			spec{"Recommended Movies", "movie", []string{"/recommendations/movies?limit=30&ignore_collected=true&ignore_watchlisted=true"}, []string{"movie"}},
			spec{"Recommended Shows", "series", []string{"/recommendations/shows?limit=30&ignore_collected=true&ignore_watchlisted=true"}, []string{"series"}})
	}
	specs = append(specs,
		spec{"Trending Movies", "movie", []string{"/movies/trending?limit=30&extended=full"}, []string{"movie"}},
		spec{"Trending Shows", "series", []string{"/shows/trending?limit=30&extended=full"}, []string{"series"}},
	)

	out := make([]Row, len(specs))
	var wg sync.WaitGroup
	for i, s := range specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var items []Item
			for j, p := range s.paths {
				items = append(items, t.list(ctx, p, s.types[j])...)
			}
			out[i] = Row{Title: s.title, Kind: s.kind, Items: dedupe(items)}
		}()
	}
	wg.Wait()

	rows := make([]Row, 0, len(out))
	for _, r := range out {
		if len(r.Items) > 0 {
			rows = append(rows, r)
		}
	}
	b, _ := json.Marshal(rows)
	t.rowsMu.Lock()
	changed := t.rowsSum != "" && t.rowsSum != string(b)
	t.rows, t.rowsAt, t.rowsSum = rows, time.Now(), string(b)
	t.rowsMu.Unlock()
	if changed {
		t.notify()
	}
	return rows
}

func (t *Trakt) ownLists(ctx context.Context) []spec {
	a, err := t.user(ctx, http.MethodGet, "/users/me/lists", nil)
	if err != nil || a.code != http.StatusOK {
		return nil
	}
	var lists []struct {
		Name string `json:"name"`
		IDs  struct {
			Trakt int64 `json:"trakt"`
		} `json:"ids"`
	}
	if json.Unmarshal(a.body, &lists) != nil {
		return nil
	}
	var out []spec
	for _, l := range lists {
		if len(out) == ownLists {
			break
		}
		base := fmt.Sprintf("/users/me/lists/%d/items", l.IDs.Trakt)
		out = append(out, spec{l.Name, "trakt", []string{base + "/movies", base + "/shows"}, []string{"movie", "series"}})
	}
	return out
}

func (t *Trakt) list(ctx context.Context, path, typ string) []Item {
	var a answer
	var err error
	if strings.HasPrefix(path, "/movies/") || strings.HasPrefix(path, "/shows/") {
		a, err = t.send(ctx, http.MethodGet, path, nil, "") // public, no sign-in needed
	} else {
		a, err = t.user(ctx, http.MethodGet, path, nil)
	}
	if err != nil || a.code != http.StatusOK {
		return nil
	}
	key := "movie"
	if typ == "series" {
		key = "show"
	}
	var raw []map[string]json.RawMessage
	if json.Unmarshal(a.body, &raw) != nil {
		return nil
	}
	var items []Item
	for _, e := range raw {
		body, ok := e[key]
		if !ok {
			b, _ := json.Marshal(e)
			body = b
		}
		var m struct {
			Title    string `json:"title"`
			Year     int    `json:"year"`
			Overview string `json:"overview"`
			IDs      struct {
				IMDb string `json:"imdb"`
			} `json:"ids"`
		}
		if json.Unmarshal(body, &m) != nil || !strings.HasPrefix(m.IDs.IMDb, "tt") {
			continue
		}
		it := Item{
			ID: m.IDs.IMDb, Type: typ, Name: m.Title, Description: m.Overview,
			Poster:     "https://images.metahub.space/poster/medium/" + m.IDs.IMDb + "/img",
			Background: "https://images.metahub.space/background/medium/" + m.IDs.IMDb + "/img",
		}
		if m.Year > 0 {
			it.Year = fmt.Sprint(m.Year)
		}
		items = append(items, it)
		if len(items) == listMax {
			break
		}
	}
	return items
}

func dedupe(in []Item) []Item {
	seen := map[string]bool{}
	out := in[:0]
	for _, it := range in {
		if !seen[it.ID] {
			seen[it.ID] = true
			out = append(out, it)
		}
	}
	return out
}

// ---- Keeping Trakt in step ----

// Mark is the body of POST /trakt/watchlist, /trakt/watched and /trakt/progress.
type Mark struct {
	ID       string   `json:"id"`   // IMDb id
	Type     string   `json:"type"` // movie or series
	On       *bool    `json:"on,omitempty"`
	Season   int      `json:"season,omitempty"`
	Episode  int      `json:"episode,omitempty"`
	Progress *float64 `json:"progress,omitempty"` // POST /trakt/progress: percent, 0 = forget
	Thumb    string   `json:"thumb,omitempty"`    // POST /trakt/ratings: up, down, or empty to clear
}

func (m Mark) valid() bool {
	return strings.HasPrefix(m.ID, "tt") && len(m.ID) <= 16 && (m.Type == "movie" || m.Type == "series")
}

func (m Mark) body(withEpisode bool) map[string]any {
	ids := map[string]any{"ids": map[string]string{"imdb": m.ID}}
	if m.Type == "movie" {
		return map[string]any{"movies": []any{ids}}
	}
	if withEpisode {
		ids["seasons"] = []any{map[string]any{"number": m.Season, "episodes": []any{map[string]int{"number": m.Episode}}}}
	}
	return map[string]any{"shows": []any{ids}}
}

// ErrBad is returned for a body that names no valid title.
var ErrBad = errors.New("bad body")

// SetWatchlist adds to or takes off the watchlist, then refreshes the rows.
func (t *Trakt) SetWatchlist(ctx context.Context, m Mark) (int, error) {
	if !m.valid() || m.On == nil {
		return 0, ErrBad
	}
	path := "/sync/watchlist"
	if !*m.On {
		path += "/remove"
	}
	a, err := t.user(ctx, http.MethodPost, path, m.body(false))
	if err == nil && a.code < 300 {
		t.Refresh()
	}
	return a.code, err
}

// Watched marks a film, or one episode, watched; with "on": false it takes
// the mark off again (Trakt history remove).
func (t *Trakt) Watched(ctx context.Context, m Mark) (int, error) {
	if !m.valid() || (m.Type == "series" && (m.Season < 0 || m.Episode < 1)) {
		return 0, ErrBad
	}
	t.Forget(m)
	if m.On != nil && !*m.On {
		a, err := t.user(ctx, http.MethodPost, "/sync/history/remove", m.body(true))
		if err == nil && a.code < 300 {
			t.RefreshProgress()
		}
		return a.code, err
	}
	body := m.body(true)
	if m.Type == "series" {
		// by the episode's own Trakt id: a show with nested seasons was answered "added 0" (2026-11-28)
		if id, err := t.episodeID(ctx, m); err == nil {
			body = map[string]any{"episodes": []any{map[string]any{"ids": map[string]int64{"trakt": id}}}}
		} else {
			t.log.Warn("trakt: episode lookup failed", "err", err)
		}
	}
	a, err := t.user(ctx, http.MethodPost, "/sync/history", body)
	if err == nil {
		// Trakt answers 201 even when it found nothing to add: log the counts
		var r struct {
			Added    map[string]int `json:"added"`
			NotFound map[string]any `json:"not_found"`
		}
		_ = json.Unmarshal(a.body, &r)
		t.log.Info("trakt: history add", "status", a.code, "added", r.Added, "notFound", r.NotFound)
	}
	if err == nil && a.code < 300 {
		// watched is no longer paused: Trakt keeps a paused spot after a history add
		_, _ = t.dropPlayback(ctx, m.key())
		t.RefreshProgress()
	}
	return a.code, err
}

// episodeID looks up one episode's Trakt id.
func (t *Trakt) episodeID(ctx context.Context, m Mark) (int64, error) {
	a, err := t.send(ctx, http.MethodGet, fmt.Sprintf("/shows/%s/seasons/%d/episodes/%d", m.ID, m.Season, m.Episode), nil, "")
	if err != nil {
		return 0, err
	}
	if a.code != http.StatusOK {
		return 0, fmt.Errorf("lookup %d", a.code)
	}
	var e struct {
		IDs struct {
			Trakt int64 `json:"trakt"`
		} `json:"ids"`
	}
	if json.Unmarshal(a.body, &e) != nil || e.IDs.Trakt == 0 {
		return 0, errors.New("no episode id")
	}
	return e.IDs.Trakt, nil
}

// Probe logs whether the stored sign-in still works and warms the rows.
func (t *Trakt) Probe(ctx context.Context) {
	if t.SignedIn() {
		t.loadUser()
	} else {
		t.log.Info("trakt: configured, not signed in; serving trending only")
	}
	rows := t.build(ctx)
	t.log.Info("trakt: rows built", "rows", len(rows))
}
