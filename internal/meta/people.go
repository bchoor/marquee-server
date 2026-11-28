package meta

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Person search (spec: marquee/search/person-search-spec.md in the project
// files). One answer for every client: the TV app and the admin page draw it.
//
// GET /search/people?q=<text> answers:
//
//	{"strong": bool, "people": [{"id", "name", "department", "rows": [
//	  {"kind": "starring|supporting|directed|appearances", "title",
//	   "items": [{"tmdb", "imdb", "type": "movie|series", "name", "year", "date",
//	              "poster", "backdrop", "overview", "rating", "coming",
//	              "season", "episode", "subtitle", "inLibrary"}]}]}]}
//
// strong: the text reads as this person's name, so a client shows the person
// rows before title matches. poster and backdrop are full TMDB image URLs
// (w342 and w1280). season/episode are set on an Appearances card for a TV
// episode. inLibrary is true when Jellyfin or Emby holds the title.

const (
	imgPoster   = "https://image.tmdb.org/t/p/w342"
	imgBackdrop = "https://image.tmdb.org/t/p/w1280"
)

// LibraryCheck is the media library's "do we have this title" test.
type LibraryCheck func(ctx context.Context, imdb string) bool

// Item is one poster in a person row.
type Item struct {
	TMDB      int    `json:"tmdb"`
	IMDb      string `json:"imdb"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	Year      string `json:"year"`
	Date      string `json:"date"`
	Poster    string `json:"poster"`
	Backdrop  string `json:"backdrop,omitempty"`
	Overview  string `json:"overview,omitempty"`
	Rating    string `json:"rating,omitempty"`
	Coming    bool   `json:"coming,omitempty"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
	Subtitle  string `json:"subtitle,omitempty"`
	InLibrary bool   `json:"inLibrary"`
}

// Row is one group of a person's work.
type Row struct {
	Kind  string `json:"kind"`
	Title string `json:"title"`
	Items []Item `json:"items"`
}

// Person is one matching person with their rows.
type Person struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Department string `json:"department"`
	Rows       []Row  `json:"rows"`
}

// People is the answer to /search/people.
type People struct {
	Strong bool     `json:"strong"`
	People []Person `json:"people"`
}

type credit struct {
	ID           int     `json:"id"`
	MediaType    string  `json:"media_type"`
	Title        string  `json:"title"`
	Name         string  `json:"name"`
	Character    string  `json:"character"`
	Job          string  `json:"job"`
	Order        *int    `json:"order"`
	EpisodeCount int     `json:"episode_count"`
	GenreIDs     []int   `json:"genre_ids"`
	ReleaseDate  string  `json:"release_date"`
	FirstAir     string  `json:"first_air_date"`
	PosterPath   string  `json:"poster_path"`
	BackdropPath string  `json:"backdrop_path"`
	Overview     string  `json:"overview"`
	VoteAverage  float64 `json:"vote_average"`
	OrigLanguage string  `json:"original_language"`
	CreditID     string  `json:"credit_id"`
}

func (c credit) movie() bool { return c.MediaType == "movie" }
func (c credit) date() string {
	if c.movie() {
		return c.ReleaseDate
	}
	return c.FirstAir
}
func (c credit) title() string {
	if c.movie() {
		return c.Title
	}
	return c.Name
}

type personHit struct {
	ID         int     `json:"id"`
	Name       string  `json:"name"`
	Department string  `json:"known_for_department"`
	Popularity float64 `json:"popularity"`
}

// a role that isn't a part in the story: goes to Appearances
var cameoRE = regexp.MustCompile(`(?i)\b(cameo|special appearance|uncredited|himself|herself|themselves|self|guest|host|archive)\b`)

const (
	genreAnimation   = 16
	genreDocumentary = 99
)

var talkGenres = []int{10767, 10763, 10764} // talk, news, reality

// getJSON reads one TMDB path through the same cache as the pass-through.
func (t *TMDB) getJSON(ctx context.Context, path string, q url.Values, v any) error {
	if q == nil {
		q = url.Values{}
	}
	key := path + "?" + q.Encode()
	if e, fresh, _ := t.cache.get(key); fresh && e.Status == http.StatusOK {
		return json.Unmarshal(e.Body, v)
	}
	e, err := t.fetch(ctx, path, q)
	if err != nil {
		return err
	}
	if e.Status != http.StatusOK {
		return errors.New("tmdb status " + strconv.Itoa(e.Status))
	}
	e.Expires = time.Now().Add(ttl(path))
	t.cache.set(key, e)
	return json.Unmarshal(e.Body, v)
}

// ServePeople handles GET /search/people?q=.
func (t *TMDB) ServePeople(w http.ResponseWriter, r *http.Request, has LibraryCheck) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len([]rune(q)) > 100 {
		jsonErr(w, http.StatusBadRequest, "query too long")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	ans := t.People(ctx, q, has)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, max-age=300")
	_ = json.NewEncoder(w).Encode(ans)
}

// People finds the people the text names and groups their work.
func (t *TMDB) People(ctx context.Context, text string, has LibraryCheck) People {
	out := People{People: []Person{}}
	typed := strings.ToLower(strings.TrimSpace(text))
	if len([]rune(typed)) < 3 {
		return out
	}
	find := func(q string) []personHit {
		var res struct {
			Results []personHit `json:"results"`
		}
		_ = t.getJSON(ctx, "search/person", url.Values{"query": {q}, "include_adult": {"false"}, "language": {"en-US"}}, &res)
		var keep []personHit
		for _, p := range res.Results {
			if (p.Department == "Acting" || p.Department == "Directing") && p.Popularity >= 0.3 {
				keep = append(keep, p)
			}
		}
		return keep
	}
	found := find(typed)
	if len(found) == 0 {
		// a misspelt name finds nobody as a whole: try each word, keep the closest names
		var words []string
		for _, w := range strings.Fields(typed) {
			if len([]rune(w)) >= 3 {
				words = append(words, w)
			}
		}
		if len(words) > 1 {
			seen := map[int]bool{}
			for _, w := range words {
				for _, p := range find(w) {
					if !seen[p.ID] && closeness(typed, strings.ToLower(p.Name)) >= 0.5 {
						seen[p.ID] = true
						found = append(found, p)
					}
				}
			}
			sort.SliceStable(found, func(i, j int) bool {
				ci, cj := closeness(typed, strings.ToLower(found[i].Name)), closeness(typed, strings.ToLower(found[j].Name))
				if ci != cj {
					return ci > cj
				}
				return found[i].Popularity > found[j].Popularity
			})
		}
	}
	if len(found) == 0 {
		return out
	}
	out.Strong = isName(typed, found[0])
	shown := found[:1]
	if len(found) > 1 && (!out.Strong || isName(typed, found[1])) {
		shown = found[:2]
	}
	people := make([]Person, len(shown))
	var wg sync.WaitGroup
	for i, p := range shown {
		wg.Add(1)
		go func() {
			defer wg.Done()
			people[i] = Person{ID: p.ID, Name: p.Name, Department: p.Department, Rows: t.personRows(ctx, p, has)}
		}()
	}
	wg.Wait()
	for _, p := range people {
		if len(p.Rows) > 0 {
			out.People = append(out.People, p)
		}
	}
	return out
}

// isName: the text is nearly the whole name, or one of the names of someone well known ("nolan")
func isName(typed string, p personHit) bool {
	name := strings.ToLower(p.Name)
	if closeness(typed, name) >= 0.85 {
		return true
	}
	words := strings.FieldsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || r == '.' || r == '-' })
	for _, w := range strings.Fields(typed) {
		if !slices.Contains(words, w) {
			return false
		}
	}
	return p.Popularity >= 5
}

// closeness of two names, 0 to 1: the longest common subsequence over the longer length
func closeness(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 || len(rb) == 0 {
		return 0
	}
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			if ra[i-1] == rb[j-1] {
				cur[j] = prev[j-1] + 1
			} else {
				cur[j] = max(prev[j], cur[j-1])
			}
		}
		prev, cur = cur, prev
	}
	return float64(prev[len(rb)]) / float64(max(len(ra), len(rb)))
}

func (t *TMDB) personRows(ctx context.Context, p personHit, has LibraryCheck) []Row {
	var cr struct {
		Cast []credit `json:"cast"`
		Crew []credit `json:"crew"`
	}
	if err := t.getJSON(ctx, "person/"+strconv.Itoa(p.ID)+"/combined_credits", url.Values{"language": {"en-US"}}, &cr); err != nil {
		return nil
	}
	directing := p.Department == "Directing"
	var starring, supporting, appearances, directed []credit
	seen := map[string]bool{}
	for _, c := range cr.Cast {
		k := c.MediaType + strconv.Itoa(c.ID)
		if (c.MediaType != "movie" && c.MediaType != "tv") || seen[k] {
			continue
		}
		seen[k] = true
		order := -1
		if c.Order != nil {
			order = *c.Order
		}
		switch {
		case directing: // a director's acting credits are mostly playing themselves
			appearances = append(appearances, c)
		case cameoRE.MatchString(c.Character), slices.Contains(c.GenreIDs, genreDocumentary):
			appearances = append(appearances, c)
		case !c.movie() && (hasAny(c.GenreIDs, talkGenres) || c.EpisodeCount <= 2):
			appearances = append(appearances, c)
		case c.movie() && order >= 8:
			appearances = append(appearances, c)
		case c.movie() && order >= 0 && order <= 2, !c.movie() && c.EpisodeCount >= 4:
			starring = append(starring, c)
		default:
			supporting = append(supporting, c)
		}
	}
	seen = map[string]bool{}
	for _, c := range cr.Crew {
		k := c.MediaType + strconv.Itoa(c.ID)
		if c.Job == "Director" && (c.MediaType == "movie" || c.MediaType == "tv") && !seen[k] {
			seen[k] = true
			directed = append(directed, c)
		}
	}
	type group struct {
		kind, label string
		list        []credit
		max         int
	}
	groups := []group{
		{"starring", "Starring", starring, 40},
		{"supporting", "Supporting", supporting, 30},
		{"directed", "Directed by", directed, 30},
		{"appearances", "Appearances", appearances, 20},
	}
	if directing {
		groups = append([]group{groups[2]}, groups[0], groups[1], groups[3])
	}
	rows := make([]Row, len(groups))
	var wg sync.WaitGroup
	for i, g := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list := newest(g.list)
			if len(list) > g.max {
				list = list[:g.max]
			}
			var items []Item
			if g.kind == "appearances" {
				items = t.appearanceItems(ctx, list, has)
			} else {
				items = t.items(ctx, list, has)
			}
			rows[i] = Row{Kind: g.kind, Title: p.Name + " · " + g.label, Items: items}
		}()
	}
	wg.Wait()
	var out []Row
	for _, r := range rows {
		if len(r.Items) > 0 {
			out = append(out, r)
		}
	}
	return out
}

func hasAny(a, b []int) bool {
	for _, x := range b {
		if slices.Contains(a, x) {
			return true
		}
	}
	return false
}

// newest first, titles not out yet before them; titles with no date at all are left out (mostly rumours)
func newest(list []credit) []credit {
	var out []credit
	for _, c := range list {
		if c.date() != "" {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].date() > out[j].date() })
	return out
}

// epCredit is a credit narrowed to one episode (Appearances on a TV show).
type epCredit struct {
	credit
	season, episode int
	air             string
}

func (t *TMDB) appearanceItems(ctx context.Context, list []credit, has LibraryCheck) []Item {
	parts := make([][]epCredit, len(list))
	var wg sync.WaitGroup
	for i, c := range list {
		parts[i] = []epCredit{{credit: c}}
		if c.movie() || i >= 12 || c.CreditID == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			var cd struct {
				Media struct {
					Episodes []struct {
						Season  int    `json:"season_number"`
						Episode int    `json:"episode_number"`
						AirDate string `json:"air_date"`
					} `json:"episodes"`
				} `json:"media"`
			}
			if t.getJSON(ctx, "credit/"+url.PathEscape(c.CreditID), nil, &cd) != nil {
				return
			}
			eps := cd.Media.Episodes
			sort.SliceStable(eps, func(a, b int) bool { return eps[a].AirDate > eps[b].AirDate })
			var got []epCredit
			for _, e := range eps {
				if e.Season > 0 && e.Episode > 0 && len(got) < 3 {
					got = append(got, epCredit{credit: c, season: e.Season, episode: e.Episode, air: e.AirDate})
				}
			}
			if len(got) > 0 {
				parts[i] = got
			}
		}()
	}
	wg.Wait()
	var flat []epCredit
	for _, p := range parts {
		flat = append(flat, p...)
	}
	return t.toItems(ctx, flat, has)
}

func (t *TMDB) items(ctx context.Context, list []credit, has LibraryCheck) []Item {
	e := make([]epCredit, len(list))
	for i, c := range list {
		e[i] = epCredit{credit: c}
	}
	return t.toItems(ctx, e, has)
}

// toItems turns credits into posters with IMDb ids (looked up once, cached 30 days);
// anime and titles with no poster or no IMDb id are left out, as in the app.
func (t *TMDB) toItems(ctx context.Context, list []epCredit, has LibraryCheck) []Item {
	today := time.Now().Format("2006-01-02")
	out := make([]*Item, len(list))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, c := range list {
		if c.PosterPath == "" || (c.OrigLanguage == "ja" && slices.Contains(c.GenreIDs, genreAnimation)) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			kind, typ := "tv", "series"
			if c.movie() {
				kind, typ = "movie", "movie"
			}
			var ext struct {
				IMDb string `json:"imdb_id"`
			}
			if t.getJSON(ctx, kind+"/"+strconv.Itoa(c.ID)+"/external_ids", nil, &ext) != nil || !strings.HasPrefix(ext.IMDb, "tt") {
				return
			}
			d := c.date()
			it := Item{
				TMDB: c.ID, IMDb: ext.IMDb, Type: typ, Name: c.title(), Date: d, Year: yearOf(d),
				Poster: imgPoster + c.PosterPath, Overview: c.Overview, Coming: d > today,
			}
			if c.BackdropPath != "" {
				it.Backdrop = imgBackdrop + c.BackdropPath
			}
			if c.VoteAverage > 0 {
				it.Rating = strconv.FormatFloat(c.VoteAverage, 'f', 1, 64)
			}
			if c.season > 0 {
				it.Season, it.Episode = c.season, c.episode
				it.Subtitle = "S" + strconv.Itoa(c.season) + " E" + strconv.Itoa(c.episode)
				if c.air != "" {
					it.Date, it.Year = c.air, yearOf(c.air)
				}
			}
			if has != nil {
				it.InLibrary = has(ctx, ext.IMDb)
			}
			out[i] = &it
		}()
	}
	wg.Wait()
	// Two TMDB entries can share one IMDb id (a film listed twice): show it once.
	var items []Item
	seen := map[string]bool{}
	for _, it := range out {
		if it == nil {
			continue
		}
		k := it.IMDb + ":" + strconv.Itoa(it.Season) + ":" + strconv.Itoa(it.Episode)
		if !seen[k] {
			seen[k] = true
			items = append(items, *it)
		}
	}
	return items
}

func yearOf(d string) string {
	if len(d) >= 4 {
		return d[:4]
	}
	return ""
}
