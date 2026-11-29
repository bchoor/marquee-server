package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bchoor/marquee-server/internal/config"
	"github.com/bchoor/marquee-server/internal/settings"
	"github.com/bchoor/marquee-server/internal/usage"
)

// The /admin routes serve the admin page's Overview, Scrub pictures, TVs and
// Settings. They are not for the TVs.

// ScrubJob is one file in the admin page's Scrub pictures list.
type ScrubJob struct {
	Key        string    `json:"key"`
	Title      string    `json:"title,omitempty"`
	Library    bool      `json:"library"`
	State      string    `json:"state"`
	Percent    int       `json:"percent"`
	Queue      int       `json:"queue,omitempty"`
	IntervalS  int       `json:"intervalS"`
	Count      int       `json:"count"`
	Bytes      int64     `json:"bytes"`
	SourceHost string    `json:"sourceHost,omitempty"`
	TookS      int       `json:"tookS,omitempty"`
	Error      string    `json:"error,omitempty"`
	ReusedFrom string    `json:"reusedFrom,omitempty"`
	CanAgain   bool      `json:"canAgain"`
	Updated    time.Time `json:"updated"`

	// the job panel
	Name      string      `json:"name,omitempty"` // file name, never the URL
	FileBytes int64       `json:"fileBytes,omitempty"`
	DurationS int         `json:"durationS,omitempty"`
	Tries     int         `json:"tries,omitempty"`
	Engine    int         `json:"engine,omitempty"`
	Created   time.Time   `json:"created"`
	Finished  *time.Time  `json:"finished,omitempty"`
	Passes    []ScrubPass `json:"passes,omitempty"`
	// only while it runs
	ReadBps  float64 `json:"readBps,omitempty"`  // bytes a second read from the source, last 10 s
	PicsPerS float64 `json:"picsPerS,omitempty"` // pictures decoded a second, last 10 s
	PosS     int     `json:"posS,omitempty"`     // film time of the last keyframe read
}

// ScrubPass is one pass of a job: the one-a-minute set, or the fine set.
type ScrubPass struct {
	Name    string `json:"name"` // coarse | fine | all
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	TookS   int    `json:"tookS"`
	Running bool   `json:"running,omitempty"`
	EtaS    int    `json:"etaS,omitempty"` // seconds left in the running pass, at this run's pace; 0 when unknown
}

// ScrubReport is GET /admin/scrub.
type ScrubReport struct {
	Running int        `json:"running"`
	Queued  int        `json:"queued"`
	Done    int        `json:"done"`
	Bytes   int64      `json:"bytes"`
	GPU     string     `json:"gpu"` // vaapi | none
	Jobs    []ScrubJob `json:"jobs"`
}

func (s *server) adminScrub(w http.ResponseWriter, r *http.Request) {
	if s.Scrub == nil {
		writeJSON(w, http.StatusOK, "no-store", ScrubReport{Jobs: []ScrubJob{}, GPU: s.Probe.HWAccel})
		return
	}
	rep := s.Scrub.Jobs()
	ctx, cancel := context.WithTimeout(usage.WithClient(r.Context(), "Admin page"), 8*time.Second)
	defer cancel()
	for i := range rep.Jobs {
		rep.Jobs[i].Title = s.titleName(ctx, rep.Jobs[i].Title)
	}
	writeJSON(w, http.StatusOK, "no-store", rep)
}

var (
	namesMu sync.Mutex
	names   = map[string]string{}
	imdbRE  = regexp.MustCompile(`^(tt\d{5,10})(?::(\d+):(\d+))?$`)
)

// titleName turns the IMDb id a TV gives as a file's title ("tt0944947:1:2")
// into a name ("Game of Thrones S1E2"), through TMDB's cached find.
func (s *server) titleName(ctx context.Context, id string) string {
	m := imdbRE.FindStringSubmatch(id)
	if m == nil || s.TMDB == nil || ctx.Err() != nil {
		return id
	}
	namesMu.Lock()
	n, ok := names[id]
	namesMu.Unlock()
	if ok {
		return n
	}
	b, err := s.TMDB.Get(ctx, "find/"+m[1], url.Values{"external_source": {"imdb_id"}})
	if err != nil {
		return id
	}
	var f struct {
		Movies []struct {
			Title       string
			ReleaseDate string `json:"release_date"`
		} `json:"movie_results"`
		Shows []struct{ Name string } `json:"tv_results"`
	}
	if json.Unmarshal(b, &f) != nil {
		return id
	}
	switch {
	case len(f.Movies) > 0:
		n = f.Movies[0].Title
		if y := f.Movies[0].ReleaseDate; len(y) >= 4 {
			n += " (" + y[:4] + ")"
		}
	case len(f.Shows) > 0:
		n = f.Shows[0].Name
		if m[2] != "" {
			n += " S" + m[2] + "E" + m[3]
		}
	default:
		return id
	}
	namesMu.Lock()
	names[id] = n
	namesMu.Unlock()
	return n
}

func (s *server) adminScrubAgain(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if s.Scrub == nil || !fileKeyRE.MatchString(key) {
		s.notConfigured(w, "scrub")
		return
	}
	if err := s.Scrub.Again(r.Context(), key); err != nil {
		writeJSON(w, http.StatusConflict, "no-store", map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]bool{"ok": true})
}

func (s *server) adminScrubClear(w http.ResponseWriter, _ *http.Request) {
	if s.Scrub == nil {
		s.notConfigured(w, "scrub")
		return
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]int{"removed": s.Scrub.Clear()})
}

func (s *server) adminTVs(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"tvs": s.TVs.List()})
}

func (s *server) adminTVForget(w http.ResponseWriter, r *http.Request) {
	if !s.TVs.Forget(r.PathValue("name")) {
		writeJSON(w, http.StatusNotFound, "no-store", map[string]string{"error": "unknown TV"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminOverview gathers the Overview tiles: Trakt, library, pictures, notes.
func (s *server) adminOverview(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	out := map[string]any{"version": config.Version}
	if s.Trakt.SignedIn() {
		t := map[string]any{"user": s.Trakt.Status()["user"]}
		for _, row := range s.Trakt.Rows(ctx) {
			if row.Title == "Trakt Watchlist" {
				t["watchlist"] = len(row.Items)
			}
		}
		out["trakt"] = t
	}
	out["library"] = s.Library.Counts(ctx)
	var notes []map[string]string
	note := func(title, text string) { notes = append(notes, map[string]string{"title": title, "note": text}) }
	c := s.Config
	if c.MDBListKey == "" {
		note("MDBList has no key.", "Rotten Tomatoes and Metacritic scores stay hidden on the TVs.")
	}
	if c.TMDBToken == "" {
		note("TMDB has no key.", "Search, Discover and artwork need it.")
	}
	if c.TraktClientID == "" {
		note("Trakt has no app keys.", "Trakt rows stay off Home.")
	} else if !s.Trakt.SignedIn() {
		note("Trakt is not signed in.", "Sign in under Settings, Integrations.")
	}
	if c.RadarrURL == "" || c.RadarrKey == "" {
		note("Radarr is not set up.", "Downloads stay off.")
	}
	if !c.Jellyfin.Configured() && !c.Emby.Configured() {
		note("No library server.", "Add Jellyfin under Settings, Integrations.")
	}
	if s.Scrub == nil {
		note("Scrub pictures are off.", "ffmpeg was not found, or SCRUB_ENABLED is false.")
	}
	out["notes"] = notes
	writeJSON(w, http.StatusOK, "no-store", out)
}

// ---- Settings ----

// integration is one row of Settings, Integrations: the variables it is set
// with and a test that shows whether they work.
type integration struct {
	id   string
	keys []string
	test func(ctx context.Context, v func(string) string) (bool, string)
}

var integrations = []integration{
	{"trakt", []string{"TRAKT_CLIENT_ID", "TRAKT_CLIENT_SECRET"}, testTrakt},
	{"jellyfin", []string{"JELLYFIN_URL", "JELLYFIN_API_KEY"}, testJellyfin},
	{"tmdb", []string{"TMDB_TOKEN"}, testTMDB},
	{"mdblist", []string{"MDBLIST_API_KEY"}, testMDBList},
	{"radarr", []string{"RADARR_URL", "RADARR_API_KEY"}, testRadarr},
	{"pictures", []string{"SCRUB_STREAMS", "SCRUB_FINE"}, nil},
}

func integrationOf(id string) *integration {
	for i := range integrations {
		if integrations[i].id == id {
			return &integrations[i]
		}
	}
	return nil
}

type fieldState struct {
	Set    bool   `json:"set"`
	Source string `json:"source,omitempty"` // page | env
	Value  string `json:"value,omitempty"`  // only for values that are not secret
	Ends   string `json:"ends,omitempty"`   // a secret's last 4
}

type testResult struct {
	OK     bool      `json:"ok"`
	Detail string    `json:"detail"`
	At     time.Time `json:"at"`
}

var (
	testMu    sync.Mutex
	lastTests = map[string]testResult{} // id -> the last test of the running values
)

func (s *server) adminSettings(w http.ResponseWriter, _ *http.Request) {
	out := map[string]any{}
	for _, in := range integrations {
		fields := map[string]fieldState{}
		for _, k := range in.keys {
			v := s.Settings.Getenv(k)
			f := fieldState{Set: strings.TrimSpace(v) != "", Source: s.Settings.Source(k)}
			if f.Set {
				if settings.Keys[k] {
					if len(v) > 8 {
						f.Ends = v[len(v)-4:]
					}
				} else {
					f.Value = v
				}
			}
			fields[k] = f
		}
		entry := map[string]any{"fields": fields}
		testMu.Lock()
		if t, ok := lastTests[in.id]; ok {
			entry["test"] = t
		}
		testMu.Unlock()
		out[in.id] = entry
	}
	writeJSON(w, http.StatusOK, "no-store", map[string]any{
		"integrations": out,
		"scrub": map[string]any{
			"streams": s.Config.ScrubStreams, "fine": s.Config.ScrubFine,
			"intervalS": s.Config.ScrubIntervalS, "gpu": s.Probe.HWAccel, "on": s.Scrub != nil,
		},
		"trakt": s.traktState(),
	})
}

func (s *server) traktState() map[string]any {
	if s.Trakt == nil {
		return map[string]any{"signedIn": false}
	}
	return s.Trakt.Status()
}

// adminTest runs an integration's test with the values the server runs with.
func (s *server) adminTest(w http.ResponseWriter, r *http.Request) {
	in := integrationOf(r.PathValue("id"))
	if in == nil || in.test == nil {
		writeJSON(w, http.StatusNotFound, "no-store", map[string]string{"error": "unknown integration"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	ok, detail := in.test(ctx, s.Settings.Getenv)
	t := testResult{ok, detail, time.Now().UTC()}
	testMu.Lock()
	lastTests[in.id] = t
	testMu.Unlock()
	writeJSON(w, http.StatusOK, "no-store", t)
}

// adminSave: PUT /admin/settings/{id} {"NAME": "value", ...}. It tests the new
// values first and saves only values that work; then the server restarts in
// place with them. An empty value goes back to the container's own (if any).
func (s *server) adminSave(w http.ResponseWriter, r *http.Request) {
	in := integrationOf(r.PathValue("id"))
	if in == nil {
		writeJSON(w, http.StatusNotFound, "no-store", map[string]string{"error": "unknown integration"})
		return
	}
	var body map[string]string
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad body"})
		return
	}
	vals := map[string]string{}
	for _, k := range in.keys {
		if v, ok := body[k]; ok {
			vals[k] = strings.TrimSpace(v)
		}
	}
	if len(vals) == 0 {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "nothing to save"})
		return
	}
	res := testResult{OK: true, Detail: "Saved", At: time.Now().UTC()}
	if in.test != nil && !allEmpty(vals) {
		next := func(k string) string {
			if v, ok := vals[k]; ok && v != "" {
				return v
			}
			return s.Settings.Getenv(k)
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		res.OK, res.Detail = in.test(ctx, next)
		if !res.OK {
			writeJSON(w, http.StatusBadRequest, "no-store", map[string]any{"error": res.Detail, "test": res})
			return
		}
	}
	if err := s.Settings.Set(vals); err != nil {
		writeJSON(w, http.StatusInternalServerError, "no-store", map[string]string{"error": "cannot write the data folder"})
		return
	}
	testMu.Lock()
	lastTests[in.id] = res
	testMu.Unlock()
	s.Log.Info("settings saved; restarting", "integration", in.id)
	writeJSON(w, http.StatusOK, "no-store", map[string]any{"test": res, "restarting": true})
	settings.Restart()
}

func allEmpty(m map[string]string) bool {
	for _, v := range m {
		if v != "" {
			return false
		}
	}
	return true
}

// ---- Tests: one cheap call each ----

var testHTTP = &http.Client{Timeout: 10 * time.Second}

func call(ctx context.Context, service, method, raw string, hdr map[string]string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, raw, nil)
	if err != nil {
		return 0, fmt.Errorf("bad address")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := testHTTP.Do(req)
	if err != nil {
		if service != "" {
			usage.Default().Add(ctx, service, usage.Failed)
		}
		return 0, fmt.Errorf("no answer from %s", req.URL.Host)
	}
	defer resp.Body.Close()
	if service != "" {
		k := usage.Upstream
		if resp.StatusCode == 429 {
			k = usage.Refused
		}
		usage.Default().Add(ctx, service, k)
	}
	if out != nil && resp.StatusCode < 300 {
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
	}
	return resp.StatusCode, nil
}

func refused(code int) string {
	switch code {
	case 401, 403:
		return "The key was refused"
	case 404:
		return "Nothing answers at that address"
	case 429:
		return "Too many requests; try again in a minute"
	}
	return fmt.Sprintf("Answered HTTP %d", code)
}

func base(raw string) (string, bool) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	return raw, err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func testTMDB(ctx context.Context, v func(string) string) (bool, string) {
	tok := v("TMDB_TOKEN")
	if tok == "" {
		return false, "No key"
	}
	u, hdr := "https://api.themoviedb.org/3/configuration", map[string]string{"Authorization": "Bearer " + tok}
	if hex32.MatchString(tok) { // a v3 API key rather than a read token
		u, hdr = u+"?api_key="+url.QueryEscape(tok), nil
	}
	code, err := call(ctx, "TMDB", http.MethodGet, u, hdr, nil)
	if err != nil {
		return false, err.Error()
	}
	if code >= 300 {
		return false, refused(code)
	}
	return true, "The key works"
}

var hex32 = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// testMDBList asks for the key's own account (GET /user), not a title.
func testMDBList(ctx context.Context, v func(string) string) (bool, string) {
	key := v("MDBLIST_API_KEY")
	if key == "" {
		return false, "No key"
	}
	code, err := call(ctx, "MDBList", http.MethodGet, "https://api.mdblist.com/user?apikey="+url.QueryEscape(key), nil, nil)
	if err != nil {
		return false, err.Error()
	}
	if code >= 300 {
		return false, refused(code)
	}
	return true, "The key works"
}

func testJellyfin(ctx context.Context, v func(string) string) (bool, string) {
	b, ok := base(v("JELLYFIN_URL"))
	if !ok {
		return false, "The address must start with http:// or https://"
	}
	key := v("JELLYFIN_API_KEY")
	if key == "" {
		return false, "No API key"
	}
	var n struct{ MovieCount, SeriesCount int }
	code, err := call(ctx, "", http.MethodGet, b+"/Items/Counts", map[string]string{"Authorization": `MediaBrowser Token="` + key + `"`}, &n)
	if err != nil {
		return false, err.Error()
	}
	if code >= 300 {
		return false, refused(code)
	}
	return true, fmt.Sprintf("%d films, %d shows", n.MovieCount, n.SeriesCount)
}

func testRadarr(ctx context.Context, v func(string) string) (bool, string) {
	b, ok := base(v("RADARR_URL"))
	if !ok {
		return false, "The address must start with http:// or https://"
	}
	key := v("RADARR_API_KEY")
	if key == "" {
		return false, "No API key"
	}
	var st struct{ Version string }
	code, err := call(ctx, "", http.MethodGet, b+"/api/v3/system/status", map[string]string{"X-Api-Key": key}, &st)
	if err != nil {
		return false, err.Error()
	}
	if code >= 300 {
		return false, refused(code)
	}
	return true, "Radarr " + st.Version
}

func testTrakt(ctx context.Context, v func(string) string) (bool, string) {
	id := v("TRAKT_CLIENT_ID")
	if id == "" {
		return false, "No app keys"
	}
	code, err := call(ctx, "Trakt", http.MethodGet, "https://api.trakt.tv/movies/trending?limit=1",
		map[string]string{"trakt-api-key": id, "trakt-api-version": "2", "Content-Type": "application/json"}, nil)
	if err != nil {
		return false, err.Error()
	}
	if code >= 300 {
		return false, refused(code)
	}
	return true, "The app keys work"
}
