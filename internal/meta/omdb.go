package meta

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bchoor/marquee-server/internal/usage"
)

const (
	omdbTTL     = 7 * 24 * time.Hour
	omdbMissTTL = 24 * time.Hour // not-found answers
)

// OMDB serves /omdb/{imdbId}.json: parsed scores, cached 7 days, with a daily
// lookup stop shared by every TV.
type OMDB struct {
	key   string
	stop  int
	cache *cache
	hc    *http.Client
	log   *slog.Logger
	file  string // budget counter

	up atomic.Bool

	mu     sync.Mutex
	day    int64
	n      int
	flight map[string]*omdbCall
}

// NewOMDB returns nil when no key is set. A stop of 0 or less uses 900.
func NewOMDB(key string, stop int, dataDir string, log *slog.Logger) *OMDB {
	if key == "" {
		return nil
	}
	if stop < 1 {
		stop = 900
	}
	o := &OMDB{key: key, stop: stop, cache: newCache(dataDir, log), log: log,
		hc: &http.Client{Timeout: 12 * time.Second}, flight: map[string]*omdbCall{}}
	// Optimistic: a set key reports omdb:true in /server.json until OMDb rejects
	// it, so clients actually make the first call.
	o.up.Store(true)
	if o.cache.dir != "" {
		o.file = filepath.Join(o.cache.dir, "omdb-budget.json")
		if b, err := os.ReadFile(o.file); err == nil {
			var s struct {
				Day int64
				N   int
			}
			if json.Unmarshal(b, &s) == nil {
				o.day, o.n = s.Day, s.N
			}
		}
	}
	return o
}

var imdbRE = regexp.MustCompile(`^tt[0-9]{1,12}$`)

// persist writes the counter; the caller holds o.mu.
func (o *OMDB) persist() {
	if o.file == "" {
		return
	}
	b, _ := json.Marshal(struct {
		Day int64
		N   int
	}{o.day, o.n})
	_ = os.WriteFile(o.file, b, 0o644)
}

// spend counts one lookup against today's (UTC) allowance; false once used up.
// It also returns the day it was counted on, for refund.
func (o *OMDB) spend() (bool, int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	today := time.Now().UTC().Unix() / 86400
	if o.day != today {
		o.day, o.n = today, 0
	}
	if o.n >= o.stop {
		return false, today
	}
	o.n++
	o.persist()
	return true, today
}

// refund gives one lookup back when the request never reached OMDb.
func (o *OMDB) refund(day int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.day == day && o.n > 0 {
		o.n--
		o.persist()
	}
}

// exhaust marks today's allowance as used (OMDb said 429) and saves it, so a
// restart does not forget.
func (o *OMDB) exhaust() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.day, o.n = time.Now().UTC().Unix()/86400, o.stop
	o.persist()
}

// Up reports whether OMDb has answered a request with the key accepted.
func (o *OMDB) Up() bool { return o != nil && o.up.Load() }

type scores struct {
	IMDb string `json:"imdb"`
	RT   string `json:"rt"`
	MC   string `json:"mc"`
}

// result is one resolved lookup, shared by every caller waiting on the id.
type result struct {
	status int // 200, 404, 429 (OMDb limit), 502
	body   []byte
	budget bool // true: our own daily stop, not OMDb's
}

type omdbCall struct {
	done chan struct{}
	res  result
}

// Serve handles GET /omdb/{imdbId}.json.
func (o *OMDB) Serve(w http.ResponseWriter, r *http.Request, id string) {
	if !imdbRE.MatchString(id) {
		jsonErr(w, http.StatusBadRequest, "bad IMDb id")
		return
	}
	if e, fresh, _ := o.cache.get(id); fresh {
		usage.Default().Add(r.Context(), "OMDb", usage.Cached)
		if e.Status == http.StatusOK {
			o.write(w, e.Body, "hit")
		} else {
			w.Header().Set("X-Server-Cache", "hit")
			jsonErr(w, http.StatusNotFound, "omdb: no scores")
		}
		return
	}
	res, ok := o.resolve(r.Context(), id)
	if !ok {
		w.Header().Set("X-Server-Error", "request canceled")
		jsonErr(w, http.StatusBadGateway, "canceled")
		return
	}
	switch {
	case res.status == http.StatusOK:
		o.write(w, res.body, "miss")
	case res.budget:
		w.Header().Set("Retry-After", strconv.Itoa(secsToMidnight()))
		w.Header().Set("X-Server-Error", "omdb daily stop reached")
		jsonErr(w, http.StatusTooManyRequests, "omdb daily stop reached")
	case res.status == http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(secsToMidnight()))
		jsonErr(w, res.status, "omdb: no scores")
	case res.status == http.StatusNotFound:
		w.Header().Set("X-Server-Cache", "miss")
		jsonErr(w, res.status, "omdb: no scores")
	default:
		w.Header().Set("X-Server-Error", "omdb unreachable")
		jsonErr(w, http.StatusBadGateway, "omdb unreachable")
	}
}

// resolve runs one lookup per id at a time: concurrent callers for the same id
// wait for the first one's answer instead of spending more budget.
func (o *OMDB) resolve(ctx context.Context, id string) (result, bool) {
	o.mu.Lock()
	if c, ok := o.flight[id]; ok {
		o.mu.Unlock()
		select {
		case <-c.done:
			return c.res, true
		case <-ctx.Done():
			return result{}, false
		}
	}
	c := &omdbCall{done: make(chan struct{})}
	o.flight[id] = c
	o.mu.Unlock()

	c.res = o.fetch(context.WithoutCancel(ctx), id)
	o.mu.Lock()
	delete(o.flight, id)
	o.mu.Unlock()
	close(c.done)
	return c.res, true
}

// fetch spends one lookup, asks OMDb, and caches what is worth keeping:
// scores for 7 days, a not-found answer for 24 hours. A request that failed
// before OMDb answered gets its spend back.
func (o *OMDB) fetch(ctx context.Context, id string) result {
	ok, day := o.spend()
	if !ok {
		usage.Default().Add(ctx, "OMDb", usage.Refused)
		return result{status: http.StatusTooManyRequests, budget: true}
	}
	s, status, err := o.lookup(ctx, id)
	switch {
	case err != nil:
		usage.Default().Add(ctx, "OMDb", usage.Failed)
	case status == http.StatusTooManyRequests:
		usage.Default().Add(ctx, "OMDb", usage.Refused)
		usage.Default().Backoff("OMDb", time.Now().Add(time.Duration(secsToMidnight())*time.Second))
	default:
		usage.Default().Add(ctx, "OMDb", usage.Upstream)
	}
	switch {
	case err != nil:
		o.refund(day)
		return result{status: http.StatusBadGateway}
	case status == http.StatusOK:
		o.up.Store(true)
		b, _ := json.Marshal(s)
		o.cache.set(id, cached{Status: 200, Type: "application/json", Body: b, Expires: time.Now().Add(omdbTTL)})
		return result{status: 200, body: b}
	case status == http.StatusNotFound:
		o.up.Store(true) // the key worked; the id is simply unknown
		o.cache.set(id, cached{Status: 404, Type: "application/json", Expires: time.Now().Add(omdbMissTTL)})
		return result{status: 404}
	case status == http.StatusTooManyRequests:
		o.exhaust()
		return result{status: status}
	default: // key rejected: not OMDb's fault for the budget, not cacheable
		o.up.Store(false)
		o.refund(day)
		return result{status: http.StatusBadGateway}
	}
}

func (o *OMDB) write(w http.ResponseWriter, body []byte, state string) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=86400")
	h.Set("X-Server-Cache", state)
	_, _ = w.Write(append(body, '\n'))
}

func secsToMidnight() int {
	n := time.Now().UTC()
	return int(time.Date(n.Year(), n.Month(), n.Day()+1, 0, 0, 0, 0, time.UTC).Sub(n).Seconds()) + 1
}

// lookup returns the parsed scores, or the HTTP status to answer with.
func (o *OMDB) lookup(ctx context.Context, id string) (scores, int, error) {
	u := "https://www.omdbapi.com/?" + url.Values{"i": {id}, "apikey": {o.key}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return scores{}, 0, err
	}
	resp, err := o.hc.Do(req)
	if err != nil {
		o.log.Warn("omdb request failed", "cause", errString(err))
		return scores{}, 0, errors.New("unreachable")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return scores{}, 0, errors.New("unreachable")
	}
	var j struct {
		Response   string
		Error      string
		IMDbRating string `json:"imdbRating"`
		Metascore  string
		Ratings    []struct{ Source, Value string }
	}
	if json.Unmarshal(b, &j) != nil {
		if resp.StatusCode == http.StatusUnauthorized {
			return scores{}, http.StatusBadGateway, nil
		}
		return scores{}, 0, errors.New("unreadable answer")
	}
	if j.Response != "True" {
		low := strings.ToLower(j.Error)
		switch {
		case strings.Contains(low, "limit"):
			return scores{}, http.StatusTooManyRequests, nil
		case strings.Contains(low, "api key"):
			return scores{}, http.StatusBadGateway, nil
		}
		return scores{}, http.StatusNotFound, nil
	}
	s := scores{IMDb: na(j.IMDbRating), MC: na(j.Metascore)}
	for _, r := range j.Ratings {
		if r.Source == "Rotten Tomatoes" {
			s.RT = na(r.Value)
		}
	}
	return s, http.StatusOK, nil
}

func na(v string) string {
	if v == "N/A" {
		return ""
	}
	return v
}
