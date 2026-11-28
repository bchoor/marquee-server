package meta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bchoor/marquee-server/internal/usage"
)

const (
	tmdbBase    = "https://api.themoviedb.org/3/"
	tmdbMaxBody = 16 << 20
)

var errTooLarge = errors.New("tmdb answer too large")

// TMDB forwards GET /tmdb/3/<path> to TMDB with the server-held credential.
type TMDB struct {
	token string
	cache *cache
	hc    *http.Client
	log   *slog.Logger
	up    atomic.Bool

	mu     sync.Mutex
	flight map[string]*call
	until  time.Time // TMDB said 429: no calls before this
}

type call struct {
	done chan struct{}
	e    cached
	err  error
}

// NewTMDB returns nil when no token is set.
func NewTMDB(token, dataDir string, log *slog.Logger) *TMDB {
	if token == "" {
		return nil
	}
	return &TMDB{
		token: token, cache: newCache(dataDir, log), log: log,
		hc:     &http.Client{Timeout: 12 * time.Second},
		flight: map[string]*call{},
	}
}

// Up reports whether TMDB answered the last request.
func (t *TMDB) Up() bool { return t != nil && t.up.Load() }

// Probe makes one request at start-up (uncached).
func (t *TMDB) Probe(ctx context.Context) {
	e, err := t.fetch(ctx, "configuration", nil)
	if err != nil || e.Status != http.StatusOK {
		t.log.Warn("tmdb probe failed", "err", errString(err), "status", e.Status)
		return
	}
	t.log.Info("tmdb probe ok")
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) { // net/http errors carry the URL, which can hold a key
		return ue.Err.Error()
	}
	return err.Error()
}

var pathRE = regexp.MustCompile(`^[A-Za-z0-9_/.-]{1,200}$`)

const (
	day = 24 * time.Hour
)

// ttl is the spec's table (3.7): ids 30 days, details and genres 7 days,
// lists 6 hours. Per-title sub-resources are details (7 days), except
// recommendations and similar, which are lists.
func ttl(path string) time.Duration {
	seg := strings.Split(path, "/")
	switch {
	case seg[0] == "find", seg[len(seg)-1] == "external_ids":
		return 30 * day
	case seg[0] == "genre":
		return 7 * day
	case (seg[0] == "movie" || seg[0] == "tv") && len(seg) >= 2 && isNum(seg[1]):
		if len(seg) >= 3 && (seg[2] == "recommendations" || seg[2] == "similar") {
			return 6 * time.Hour
		}
		return 7 * day
	}
	return 6 * time.Hour
}

func isNum(s string) bool { _, err := strconv.Atoi(s); return err == nil && s != "" }

// Serve handles GET /tmdb/3/{path...}.
func (t *TMDB) Serve(w http.ResponseWriter, r *http.Request, path string) {
	if strings.Contains(path, "..") || strings.Contains(path, "//") || !pathRE.MatchString(path) {
		jsonErr(w, http.StatusBadRequest, "bad TMDB path")
		return
	}
	q := r.URL.Query()
	for k := range q {
		if strings.EqualFold(k, "api_key") {
			delete(q, k)
		}
	}
	key := path + "?" + q.Encode() // Encode sorts by key

	e, fresh, have := t.cache.get(key)
	if fresh {
		usage.Default().Add(r.Context(), "TMDB", usage.Cached)
		t.write(w, e, "hit")
		return
	}
	e2, err := t.fetch(r.Context(), path, q)
	if err == nil && e2.Status < 500 && !(e2.Status == http.StatusTooManyRequests && have) {
		if e2.Status == http.StatusOK {
			e2.Expires = time.Now().Add(ttl(path))
			t.cache.set(key, e2)
		}
		t.write(w, e2, "miss")
		return
	}
	if have { // origin failed or refused: an old answer beats none
		usage.Default().Add(r.Context(), "TMDB", usage.Cached)
		t.write(w, e, "stale")
		return
	}
	if err == nil {
		t.write(w, e2, "miss")
		return
	}
	msg := "tmdb unreachable"
	if errors.Is(err, errTooLarge) {
		msg = "tmdb answer too large"
	}
	w.Header().Set("X-Server-Error", msg)
	w.Header().Set("X-Server-Cache", "miss")
	jsonErr(w, http.StatusBadGateway, msg)
}

func (t *TMDB) write(w http.ResponseWriter, e cached, state string) {
	h := w.Header()
	h.Set("Content-Type", e.Type)
	h.Set("X-Server-Cache", state)
	if e.Status == http.StatusOK && state != "stale" {
		secs := int(time.Until(e.Expires).Seconds())
		if state == "miss" || secs < 0 {
			secs = int(ttlOf(e).Seconds())
		}
		h.Set("Cache-Control", "public, max-age="+strconv.Itoa(secs))
	} else {
		h.Set("Cache-Control", "no-store")
	}
	w.WriteHeader(e.Status)
	_, _ = w.Write(e.Body)
}

func ttlOf(e cached) time.Duration {
	if d := time.Until(e.Expires); d > 0 {
		return d
	}
	return 0
}

// fetch makes one origin request, sharing it between concurrent callers of
// the same key.
func (t *TMDB) fetch(ctx context.Context, path string, q url.Values) (cached, error) {
	key := path + "?" + q.Encode()
	t.mu.Lock()
	if c, ok := t.flight[key]; ok {
		t.mu.Unlock()
		select {
		case <-c.done:
			return c.e, c.err
		case <-ctx.Done():
			return cached{}, ctx.Err()
		}
	}
	c := &call{done: make(chan struct{})}
	t.flight[key] = c
	t.mu.Unlock()

	c.e, c.err = t.origin(context.WithoutCancel(ctx), path, q)
	t.mu.Lock()
	delete(t.flight, key)
	t.mu.Unlock()
	close(c.done)
	return c.e, c.err
}

// origin sends the request. A long token (over 40 characters) is a v4 read
// token and goes in the Authorization header; a short one is a v3 API key and
// goes in the query: the same rule as Marquee's Tmdb.request().
func (t *TMDB) origin(ctx context.Context, path string, q url.Values) (cached, error) {
	t.mu.Lock()
	wait := time.Until(t.until)
	t.mu.Unlock()
	if wait > 0 { // still inside TMDB's Retry-After: do not call
		usage.Default().Add(ctx, "TMDB", usage.Refused)
		return refusal(wait), nil
	}
	q2 := url.Values{}
	for k, v := range q {
		q2[k] = v
	}
	if len(t.token) <= 40 {
		q2.Set("api_key", t.token)
	}
	u := tmdbBase + path
	if len(q2) > 0 {
		u += "?" + q2.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return cached{}, errors.New("bad request")
	}
	req.Header.Set("Accept", "application/json")
	if len(t.token) > 40 {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	resp, err := t.hc.Do(req)
	if err != nil {
		usage.Default().Add(ctx, "TMDB", usage.Failed)
		t.up.Store(false)
		t.log.Warn("tmdb request failed", "cause", errString(err))
		return cached{}, errors.New("unreachable")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, tmdbMaxBody+1))
	if err != nil {
		t.up.Store(false)
		return cached{}, errors.New("unreachable")
	}
	if len(b) > tmdbMaxBody { // truncated JSON must not be cached or served
		t.log.Warn("tmdb body over limit", "path", path)
		return cached{}, errTooLarge
	}
	t.up.Store(resp.StatusCode < 500 && resp.StatusCode != http.StatusUnauthorized)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		d := retryAfter(resp, 10*time.Second)
		t.mu.Lock()
		t.until = time.Now().Add(d)
		t.mu.Unlock()
		usage.Default().Add(ctx, "TMDB", usage.Refused)
		usage.Default().Backoff("TMDB", time.Now().Add(d))
		t.log.Warn("tmdb refused (429), backing off", "seconds", int(d.Seconds()))
		return refusal(d), nil
	case resp.StatusCode >= 500:
		usage.Default().Add(ctx, "TMDB", usage.Failed)
	default:
		usage.Default().Add(ctx, "TMDB", usage.Upstream)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json;charset=utf-8"
	}
	return cached{Status: resp.StatusCode, Type: ct, Body: b}, nil
}

// Get is Serve for the server's own use: the cached answer's body when fresh,
// else one origin call (kept when it is a 200).
func (t *TMDB) Get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	if t == nil {
		return nil, errors.New("tmdb not configured")
	}
	key := path + "?" + q.Encode()
	if e, fresh, _ := t.cache.get(key); fresh {
		usage.Default().Add(ctx, "TMDB", usage.Cached)
		return e.Body, nil
	}
	e, err := t.fetch(ctx, path, q)
	if err != nil {
		return nil, err
	}
	if e.Status != http.StatusOK {
		return nil, fmt.Errorf("tmdb answered %d", e.Status)
	}
	e.Expires = time.Now().Add(ttl(path))
	t.cache.set(key, e)
	return e.Body, nil
}
