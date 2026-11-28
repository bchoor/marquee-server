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
	"time"
)

const omdbTTL = 7 * 24 * time.Hour

// OMDB serves /omdb/{imdbId}.json: parsed scores, cached 7 days, with a daily
// lookup stop shared by every TV.
type OMDB struct {
	key   string
	stop  int
	cache *cache
	hc    *http.Client
	log   *slog.Logger
	file  string // budget counter

	mu  sync.Mutex
	day int64
	n   int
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
		hc: &http.Client{Timeout: 12 * time.Second}}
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

// spend counts one lookup against today's (UTC) allowance; false once used up.
func (o *OMDB) spend() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	today := time.Now().UTC().Unix() / 86400
	if o.day != today {
		o.day, o.n = today, 0
	}
	if o.n >= o.stop {
		return false
	}
	o.n++
	if o.file != "" {
		b, _ := json.Marshal(struct {
			Day int64
			N   int
		}{o.day, o.n})
		_ = os.WriteFile(o.file, b, 0o644)
	}
	return true
}

func (o *OMDB) exhaust() {
	o.mu.Lock()
	o.day, o.n = time.Now().UTC().Unix()/86400, o.stop
	o.mu.Unlock()
}

type scores struct {
	IMDb string `json:"imdb"`
	RT   string `json:"rt"`
	MC   string `json:"mc"`
}

// Serve handles GET /omdb/{imdbId}.json.
func (o *OMDB) Serve(w http.ResponseWriter, r *http.Request, id string) {
	if !imdbRE.MatchString(id) {
		jsonErr(w, http.StatusBadRequest, "bad IMDb id")
		return
	}
	if e, fresh, _ := o.cache.get(id); fresh {
		o.write(w, e.Body, "hit")
		return
	}
	if !o.spend() {
		w.Header().Set("Retry-After", strconv.Itoa(secsToMidnight()))
		w.Header().Set("X-Glue-Error", "omdb daily stop reached")
		jsonErr(w, http.StatusTooManyRequests, "omdb daily stop reached")
		return
	}
	s, status, err := o.lookup(r.Context(), id)
	switch {
	case err != nil:
		w.Header().Set("X-Glue-Error", "omdb unreachable")
		jsonErr(w, http.StatusBadGateway, "omdb unreachable")
	case status != http.StatusOK:
		if status == http.StatusTooManyRequests {
			o.exhaust()
			w.Header().Set("Retry-After", strconv.Itoa(secsToMidnight()))
		}
		jsonErr(w, status, "omdb: no scores")
	default:
		b, _ := json.Marshal(s)
		o.cache.set(id, cached{Status: 200, Type: "application/json", Body: b, Expires: time.Now().Add(omdbTTL)})
		o.write(w, b, "miss")
	}
}

func (o *OMDB) write(w http.ResponseWriter, body []byte, state string) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "public, max-age=86400")
	h.Set("X-Glue-Cache", state)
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
