// Package httpapi is the HTTP surface: router, auth, CORS and the plain
// routes (/healthz, /server.json).
package httpapi

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/bchoor/marquee-server/internal/config"
	"github.com/bchoor/marquee-server/internal/library"
	"github.com/bchoor/marquee-server/internal/mediaserver"
	"github.com/bchoor/marquee-server/internal/meta"
	"github.com/bchoor/marquee-server/internal/plugins"
	"github.com/bchoor/marquee-server/internal/radarr"
	"github.com/bchoor/marquee-server/internal/settings"
	"github.com/bchoor/marquee-server/internal/shared"
	"github.com/bchoor/marquee-server/internal/trakt"
	"github.com/bchoor/marquee-server/internal/tvs"
	"github.com/bchoor/marquee-server/internal/usage"
)

// Scrubber is the seam between this package and internal/scrub.
//
// Step 1 only registers the /scrub routes. The scrub engine (step 3) provides
// a type implementing this interface and main.go passes it in Options.Scrub.
// While Options.Scrub is nil the /scrub routes answer 404 and /server.json
// reports scrub as false. httpapi validates fileKey (see fileKeyRE) before
// calling; the implementation owns status codes, headers and bodies for
// section 3.6 of the spec, and must never log the ?url= query value.
type Scrubber interface {
	// ServeBIF handles GET /scrub/{fileKey}.bif: it starts or joins the job and
	// answers 200 (BIF), 202, 404, 409, 429 or 502.
	ServeBIF(w http.ResponseWriter, r *http.Request, fileKey string)
	// ServeStatus handles GET /scrub/{fileKey}.json: job status, never starts a job.
	ServeStatus(w http.ResponseWriter, r *http.Request, fileKey string)
	// ServePut handles PUT /scrub/{fileKey}.bif: a client hands in the pictures it made itself.
	ServePut(w http.ResponseWriter, r *http.Request, key string)
	// ServeCancel handles DELETE /scrub/{fileKey}: pauses the job and keeps its
	// pictures; the next GET .bif resumes it.
	ServeCancel(w http.ResponseWriter, r *http.Request, fileKey string)
	// Settings reports what /server.json shows under "scrub".
	Settings() ScrubSettings
	// Jobs, Again and Clear serve the admin page's Scrub pictures.
	Jobs() ScrubReport
	Again(ctx context.Context, fileKey string) error
	Clear() int
}

// ScrubSettings is the "scrub" object of /server.json.
type ScrubSettings struct {
	IntervalS int    `json:"intervalS"`
	Width     int    `json:"width"`
	HWAccel   string `json:"hwaccel"`
}

// Options wires the server.
type Options struct {
	Config config.Config
	Probe  config.Probe
	Log    *slog.Logger
	Scrub  Scrubber // nil until step 3

	// Each of these is nil when its integration is not configured; its routes
	// then answer 404 and /server.json reports the feature as false.
	Library *mediaserver.Library // Jellyfin and/or Emby
	TMDB    *meta.TMDB
	Ratings *meta.Ratings
	Trakt   *trakt.Trakt
	// TraktProfiles holds the other profiles' Trakt accounts (nil without Trakt keys)
	TraktProfiles *trakt.Profiles
	Radarr        *radarr.Client

	Settings *settings.Store // values set on the admin page
	TVs      *tvs.Book
	Grabs    *Grabs // who asked for each download

	Plugins *plugins.Host // always set; with no plugins every route answers 404

	Shared *shared.Store // what the TVs share: Trakt app keys and profiles, DOWN marks, spots
}

var fileKeyRE = regexp.MustCompile(`^(bt|fn|jf|em)-[A-Za-z0-9_-]{1,96}$`)

type server struct {
	Options
}

// New returns the complete handler: CORS, then auth, then the routes.
func New(o Options) http.Handler {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := &server{o}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /icon.png", iconPNG)
	mux.HandleFunc("GET /server.json", s.serverDoc)
	mux.HandleFunc("GET /scrub/{name}", s.scrub)
	mux.HandleFunc("DELETE /scrub/{name}", s.scrubCancel)
	mux.HandleFunc("PUT /scrub/{name}", s.scrubPut)
	mux.HandleFunc("GET /library/movie/{imdb}", s.libMovie)
	mux.HandleFunc("GET /library/series/{imdb}/{season}/{episode}", s.libEpisode)
	mux.HandleFunc("GET /tmdb/3/{path...}", s.tmdb)
	mux.HandleFunc("GET /search/people", s.searchPeople)
	mux.HandleFunc("GET /omdb/{name}", s.omdb)
	mux.HandleFunc("GET /events", s.events)
	mux.HandleFunc("GET /jellyfin/{name}", s.pluginFile)
	mux.HandleFunc("GET /radarr/releases", s.radarrReleases)
	mux.HandleFunc("POST /radarr/grab", s.radarrGrab)
	mux.HandleFunc("GET /radarr/queue", s.radarrQueue)
	mux.HandleFunc("POST /radarr/push", s.radarrPush)
	mux.HandleFunc("DELETE /radarr/queue/{movieId}", s.radarrCancel)
	mux.HandleFunc("DELETE /radarr/files/{movieId}", s.radarrDropFiles)
	mux.HandleFunc("GET /radarr/movie", s.radarrMovie)
	mux.HandleFunc("DELETE /radarr/movie/{movieId}", s.radarrRemove)
	mux.HandleFunc("POST /radarr/webhook", s.radarrWebhook)
	mux.HandleFunc("GET /{$}", s.uiFile)
	mux.HandleFunc("GET /ui/{path...}", s.uiFile)
	mux.HandleFunc("GET /assets/{path...}", s.uiFile)
	mux.HandleFunc("GET /trakt/status", s.traktStatus)
	mux.HandleFunc("POST /trakt/signin", s.traktSignIn)
	mux.HandleFunc("DELETE /trakt/signin", s.traktSignOut)
	mux.HandleFunc("GET /trakt/rows", s.traktRows)
	mux.HandleFunc("POST /trakt/watchlist", s.traktWatchlist)
	mux.HandleFunc("POST /trakt/watched", s.traktWatched)
	mux.HandleFunc("GET /trakt/progress", s.traktProgress)
	mux.HandleFunc("POST /trakt/progress", s.traktPause)
	mux.HandleFunc("POST /trakt/playing", s.traktPlaying)
	mux.HandleFunc("GET /trakt/ratings", s.traktRatings)
	mux.HandleFunc("POST /trakt/ratings", s.traktRate)

	mux.HandleFunc("GET /household", s.household)
	mux.HandleFunc("PUT /household", s.householdPut)
	mux.HandleFunc("GET /dead-sources", s.deadSources)
	mux.HandleFunc("POST /dead-sources", s.deadSourcesAdd)
	mux.HandleFunc("GET /spots", s.spots)
	mux.HandleFunc("POST /spots", s.spotsSet)

	mux.HandleFunc("GET /plugins", s.pluginList)
	mux.HandleFunc("/plugins/{id}/{op}", s.pluginCall)
	mux.HandleFunc("/plugins/{id}/{op}/{rest...}", s.pluginCall)

	mux.HandleFunc("GET /usage", s.usage)
	mux.HandleFunc("GET /admin/overview", s.adminOverview)
	mux.HandleFunc("GET /admin/scrub", s.adminScrub)
	mux.HandleFunc("DELETE /admin/scrub", s.adminScrubClear)
	mux.HandleFunc("POST /admin/scrub/{key}/again", s.adminScrubAgain)
	mux.HandleFunc("GET /admin/tvs", s.adminTVs)
	mux.HandleFunc("DELETE /admin/tvs/{name}", s.adminTVForget)
	mux.HandleFunc("GET /admin/settings", s.adminSettings)
	mux.HandleFunc("PUT /admin/settings/{id}", s.adminSave)
	mux.HandleFunc("POST /admin/settings/{id}/test", s.adminTest)
	mux.HandleFunc("GET /admin/plugins", s.adminPlugins)
	mux.HandleFunc("POST /admin/plugins/check", s.adminPluginCheck)
	mux.HandleFunc("POST /admin/plugins/install", s.adminPluginInstall)
	mux.HandleFunc("POST /admin/plugins/{id}/check", s.adminPluginUpdateCheck)
	mux.HandleFunc("POST /admin/plugins/{id}/rollback", s.adminPluginRollback)
	mux.HandleFunc("PUT /admin/plugins/{id}/enabled", s.adminPluginEnabled)
	mux.HandleFunc("DELETE /admin/plugins/{id}", s.adminPluginRemove)
	mux.HandleFunc("GET /admin/plugins/{id}/secrets", s.adminPluginSecrets)
	mux.HandleFunc("PUT /admin/plugins/{id}/secrets/{name}", s.adminPluginSecretSet)

	return cors(s.auth(noSandboxedAdmin(s.named(mux))))
}

// named puts the request's client name (X-Marquee-Client, else its address)
// into the context, so third-party calls made for it are counted against it,
// and notes a TV as seen.
func (s *server) named(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := usage.Name(r)
		if tvs.IsTV(r, name) {
			s.TVs.Seen(r, name, usage.Address(r))
		}
		next.ServeHTTP(w, r.WithContext(usage.WithClient(r.Context(), name)))
	})
}

// usage serves today's and yesterday's third-party call counts.
func (s *server) usage(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, "no-store", usage.Default().Report())
}

// icon is the app icon (Marquee's ticket), for the Unraid template's Icon URL.
//
//go:embed icon.png
var icon []byte

func iconPNG(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(icon)
}

func (s *server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok"))
}

func (s *server) notConfigured(w http.ResponseWriter, what string) {
	writeJSON(w, http.StatusNotFound, "no-store", map[string]string{"error": what + " not configured"})
}

// serverDoc serves the capability document. A feature is true only when it is both
// configured and implemented in this build; "configured" shows what the
// environment holds, so a gap between the two is visible while later steps land.
func (s *server) serverDoc(w http.ResponseWriter, _ *http.Request) {
	c := s.Config
	scrubOn := c.ScrubEnabled && s.Scrub != nil

	doc := map[string]any{
		"name":    "marquee-server",
		"version": config.Version,
		"api":     1,
		"features": map[string]bool{
			"scrub":    scrubOn,
			"jellyfin": s.Library.Up(mediaserver.Jellyfin),
			"emby":     s.Library.Up(mediaserver.Emby),
			"tmdb":     s.TMDB.Up(),
			// "omdb": the scores route; the name stays for the TVs that read it
			"omdb":    s.Ratings.Up(),
			"mdblist": s.Ratings.Up(),
			"trakt":   s.Trakt.SignedIn(),
			"events":  true,
			"radarr":  s.Radarr.Up(),
			"ui":      s.uiReady(),
		},
		"configured": map[string]bool{
			"jellyfin": c.Jellyfin.Configured(),
			"emby":     c.Emby.Configured(),
			"tmdb":     c.TMDBToken != "",
			"omdb":     c.MDBListKey != "",
			"mdblist":  c.MDBListKey != "",
			"trakt":    c.TraktClientID != "",
			"radarr":   c.RadarrURL != "" && c.RadarrKey != "",
		},
	}
	if scrubOn {
		doc["scrub"] = s.Scrub.Settings()
	} else {
		doc["scrub"] = ScrubSettings{IntervalS: c.ScrubIntervalS, Width: c.ScrubWidth, HWAccel: s.Probe.HWAccel}
	}
	writeJSON(w, http.StatusOK, "public, max-age=60", doc)
}

func (s *server) libMovie(w http.ResponseWriter, r *http.Request) {
	if s.Library == nil {
		s.notConfigured(w, "media server")
		return
	}
	(&library.Handler{Lib: s.Library}).Movie(w, r)
}

func (s *server) libEpisode(w http.ResponseWriter, r *http.Request) {
	if s.Library == nil {
		s.notConfigured(w, "media server")
		return
	}
	(&library.Handler{Lib: s.Library}).Episode(w, r)
}

func (s *server) tmdb(w http.ResponseWriter, r *http.Request) {
	if s.TMDB == nil {
		s.notConfigured(w, "tmdb")
		return
	}
	s.TMDB.Serve(w, r, r.PathValue("path"))
}

// searchPeople is person search (meta/people.go): rows of a person's work,
// each title marked when the library holds it.
func (s *server) searchPeople(w http.ResponseWriter, r *http.Request) {
	if s.TMDB == nil {
		s.notConfigured(w, "tmdb")
		return
	}
	var has meta.LibraryCheck
	if s.Library != nil {
		has = s.Library.Has
	}
	s.TMDB.ServePeople(w, r, has)
}

// omdb serves the scores (from MDBList since 2026-11-29; the route keeps its
// name for the TVs). It answers 404 with the same body as the other routes when
// MDBLIST_API_KEY is unset; /server.json then reports omdb:false.
func (s *server) omdb(w http.ResponseWriter, r *http.Request) {
	id, ok := strings.CutSuffix(r.PathValue("name"), ".json")
	if s.Ratings == nil || !ok {
		s.notConfigured(w, "omdb")
		return
	}
	s.Ratings.Serve(w, r, id)
}

func (s *server) scrubCancel(w http.ResponseWriter, r *http.Request) {
	if s.Scrub == nil || !s.Config.ScrubEnabled {
		http.NotFound(w, r)
		return
	}
	key := r.PathValue("name")
	if !fileKeyRE.MatchString(key) {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad fileKey"})
		return
	}
	s.Scrub.ServeCancel(w, r, key)
}

func (s *server) scrubPut(w http.ResponseWriter, r *http.Request) {
	if s.Scrub == nil || !s.Config.ScrubEnabled {
		http.NotFound(w, r)
		return
	}
	name := r.PathValue("name")
	key := strings.TrimSuffix(name, ".bif")
	if key == name {
		http.NotFound(w, r)
		return
	}
	if !fileKeyRE.MatchString(key) {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad fileKey"})
		return
	}
	s.Scrub.ServePut(w, r, key)
}

func (s *server) scrub(w http.ResponseWriter, r *http.Request) {
	if s.Scrub == nil || !s.Config.ScrubEnabled {
		http.NotFound(w, r)
		return
	}
	name := r.PathValue("name")
	var key string
	var bif bool
	switch {
	case strings.HasSuffix(name, ".bif"):
		key, bif = strings.TrimSuffix(name, ".bif"), true
	case strings.HasSuffix(name, ".json"):
		key = strings.TrimSuffix(name, ".json")
	default:
		http.NotFound(w, r)
		return
	}
	if !fileKeyRE.MatchString(key) {
		writeJSON(w, http.StatusBadRequest, "no-store", map[string]string{"error": "bad fileKey"})
		return
	}
	if bif {
		s.Scrub.ServeBIF(w, r, key)
	} else {
		s.Scrub.ServeStatus(w, r, key)
	}
}

func writeJSON(w http.ResponseWriter, status int, cache string, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", cache)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// cors adds the permissive CORS header to every
// response and answers preflights before auth runs.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", "*")
		h.Set("Access-Control-Expose-Headers", "Retry-After, X-Scrub-Final, X-Server-Error, X-Server-Cache, ETag")
		if r.Method == http.MethodOptions {
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Marquee-Client, X-Marquee-Version, X-Marquee-Profile")
			h.Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// noSandboxedAdmin refuses /admin/ calls from an opaque origin ("Origin:
// null"): plugin pages are served sandboxed, so a plugin's page cannot drive
// the admin routes even when it can see the token in its own /k/ URL.
func noSandboxedAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if _, rest, ok := strings.Cut(strings.TrimPrefix(p, "/k/"), "/"); ok && strings.HasPrefix(p, "/k/") {
			p = "/" + rest
		}
		if strings.HasPrefix(p, "/admin/") && r.Header.Get("Origin") == "null" {
			writeJSON(w, http.StatusForbidden, "no-store", map[string]string{"error": "admin routes refuse sandboxed pages"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// auth enforces SERVER_TOKEN: "Authorization: Bearer <t>" or a "/k/<t>/" path
// prefix, which is stripped before routing. /healthz, /icon.png and the
// /jellyfin/ plugin catalog are always open.
func (s *server) auth(next http.Handler) http.Handler {
	token := s.Config.Token
	if token == "" {
		return next
	}
	ok := func(got string) bool {
		return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/icon.png" || strings.HasPrefix(r.URL.Path, "/jellyfin/") || uiPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if rest, found := strings.CutPrefix(r.URL.Path, "/k/"); found {
			t, path, _ := strings.Cut(rest, "/")
			if !ok(t) {
				unauthorized(w)
				return
			}
			r2 := r.Clone(r.Context())
			r2.URL.Path = "/" + path
			r2.URL.RawPath = ""
			next.ServeHTTP(w, r2)
			return
		}
		if b, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); found && ok(b) {
			next.ServeHTTP(w, r)
			return
		}
		unauthorized(w)
	})
}

func unauthorized(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, "no-store", map[string]string{"error": "token"})
}
