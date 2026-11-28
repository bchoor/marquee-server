// Package radarr talks to Radarr for downloads: a film's releases from every
// indexer, ranked the way the Marquee app ranks sources, a grab of one exact
// release, and the download queue. Radarr owns the download clients; this
// package never talks to NZBGet, rdt-client or an indexer itself. The API key
// goes in a header and is never logged.
package radarr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Client is one Radarr server.
type Client struct {
	base, key string
	http      *http.Client
	slow      *http.Client
	log       *slog.Logger
}

// New returns nil when url or key is empty, so callers can treat nil as off.
func New(base, key string, log *slog.Logger) *Client {
	if base == "" || key == "" {
		return nil
	}
	return &Client{
		base: strings.TrimRight(base, "/"),
		key:  key,
		http: &http.Client{Timeout: 20 * time.Second},
		// a release search asks every indexer live and can take a minute or more
		slow: &http.Client{Timeout: 150 * time.Second},
		log:  log,
	}
}

// Error carries Radarr's own reason when it gives one.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func (c *Client) call(ctx context.Context, method, path string, body, out any, slow bool) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+"/api/v3"+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	h := c.http
	if slow {
		h = c.slow
	}
	resp, err := h.Do(req)
	if err != nil {
		return &Error{502, "Radarr did not answer"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return &Error{502, "Radarr rejected the API key"}
	}
	if resp.StatusCode >= 300 {
		return &Error{502, "Radarr: " + reason(data, resp.StatusCode)}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
}

// reason pulls Radarr's message out of an error body: [{errorMessage}] or {message}.
func reason(data []byte, status int) string {
	var list []struct {
		ErrorMessage string `json:"errorMessage"`
	}
	if json.Unmarshal(data, &list) == nil && len(list) > 0 && list[0].ErrorMessage != "" {
		return list[0].ErrorMessage
	}
	var one struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &one) == nil && one.Message != "" {
		return one.Message
	}
	return fmt.Sprintf("answered %d", status)
}

// Up reports whether the client is configured.
func (c *Client) Up() bool { return c != nil }

// Movie is the part of Radarr's movie we use.
type Movie struct {
	ID        int    `json:"id"`
	TMDB      int    `json:"tmdbId"`
	Title     string `json:"title"`
	Year      int    `json:"year"`
	HasFile   bool   `json:"hasFile"`
	Monitored bool   `json:"monitored"`
}

// Ensure returns the film's Radarr id, adding it unmonitored and without a
// search when Radarr does not have it yet, so nothing downloads until a
// release is picked. Profile and root folder are Radarr's first ones.
func (c *Client) Ensure(ctx context.Context, tmdb int) (Movie, error) {
	var have []Movie
	if err := c.call(ctx, "GET", fmt.Sprintf("/movie?tmdbId=%d", tmdb), nil, &have, false); err != nil {
		return Movie{}, err
	}
	if len(have) > 0 && have[0].ID > 0 {
		return have[0], nil
	}
	var look map[string]any
	if err := c.call(ctx, "GET", fmt.Sprintf("/movie/lookup/tmdb?tmdbId=%d", tmdb), nil, &look, false); err != nil {
		return Movie{}, err
	}
	var profiles []struct {
		ID int `json:"id"`
	}
	if err := c.call(ctx, "GET", "/qualityprofile", nil, &profiles, false); err != nil {
		return Movie{}, err
	}
	var roots []struct {
		Path string `json:"path"`
	}
	if err := c.call(ctx, "GET", "/rootfolder", nil, &roots, false); err != nil {
		return Movie{}, err
	}
	if len(profiles) == 0 || len(roots) == 0 {
		return Movie{}, &Error{502, "Radarr has no quality profile or root folder"}
	}
	delete(look, "id")
	look["qualityProfileId"] = profiles[0].ID
	look["rootFolderPath"] = roots[0].Path
	look["monitored"] = false
	look["minimumAvailability"] = "released"
	look["addOptions"] = map[string]any{"searchForMovie": false, "monitor": "none"}
	if tag := c.marqueeTag(ctx); tag > 0 {
		look["tags"] = []int{tag}
	}
	var added Movie
	if err := c.call(ctx, "POST", "/movie", look, &added, false); err != nil {
		return Movie{}, err
	}
	if added.ID <= 0 {
		return Movie{}, &Error{502, "Radarr did not add the film"}
	}
	return added, nil
}

type rawRelease struct {
	GUID            string   `json:"guid"`
	IndexerID       int      `json:"indexerId"`
	Indexer         string   `json:"indexer"`
	Protocol        string   `json:"protocol"`
	Title           string   `json:"title"`
	Size            int64    `json:"size"`
	Seeders         *int     `json:"seeders"`
	Age             int      `json:"age"`
	Rejected        bool     `json:"rejected"`
	Rejections      []string `json:"rejections"`
	DownloadAllowed *bool    `json:"downloadAllowed"`
}

// Releases lists the film's releases, ranked best first. Ones Radarr cannot
// send, matched to another film, or disc images are left out.
func (c *Client) Releases(ctx context.Context, movieID int) ([]Release, error) {
	var raw []rawRelease
	if err := c.call(ctx, "GET", fmt.Sprintf("/release?movieId=%d", movieID), nil, &raw, true); err != nil {
		return nil, err
	}
	out := make([]Release, 0, len(raw))
	for _, r := range raw {
		if r.DownloadAllowed != nil && !*r.DownloadAllowed {
			continue
		}
		other := false
		for _, why := range r.Rejections {
			w := strings.ToLower(why)
			if strings.Contains(w, "wrong movie") || strings.Contains(w, "unknown movie") {
				other = true
			}
		}
		if other {
			continue
		}
		rel := parse(r.Title, r.Size)
		if rel.Disc {
			continue
		}
		rel.GUID, rel.IndexerID, rel.Indexer, rel.Protocol = r.GUID, r.IndexerID, r.Indexer, r.Protocol
		rel.AgeDays = r.Age
		if r.Seeders != nil {
			rel.Seeders = *r.Seeders
		} else {
			rel.Seeders = -1
		}
		out = append(out, rel)
	}
	rank(out)
	return out, nil
}

// Grab sends that exact release to Radarr's download client and marks the
// film wanted, so Radarr keeps and imports it.
func (c *Client) Grab(ctx context.Context, movieID int, guid string, indexerID int) error {
	if guid == "" || indexerID <= 0 {
		return &Error{400, "guid and indexerId are required"}
	}
	err := c.call(ctx, "POST", "/release", map[string]any{"guid": guid, "indexerId": indexerID, "movieId": movieID}, nil, true)
	if err != nil {
		var re *Error
		if errors.As(err, &re) && strings.Contains(re.Msg, "404") {
			return &Error{410, "That search expired. Open the film again to search anew."}
		}
		return err
	}
	c.monitor(ctx, movieID)
	return nil
}

// QueueItem is one download in Radarr's queue.
type QueueItem struct {
	ID       int     `json:"id"`
	MovieID  int     `json:"movieId"`
	TMDB     int     `json:"tmdb"`
	Title    string  `json:"title"`
	Year     int     `json:"year"`
	Release  string  `json:"release"`
	Size     float64 `json:"size"`
	Left     float64 `json:"left"`
	Pct      int     `json:"pct"`
	TimeLeft string  `json:"timeLeft"`
	State    string  `json:"state"` // downloading | queued | importing | warning | done
	Client   string  `json:"client"`
	Protocol string  `json:"protocol"`
	Label    string  `json:"label"`             // "2160p DV Remux", read from the release name
	AskedBy  string  `json:"askedBy,omitempty"` // filled in by the server from its grab log
}

// Queue lists what Radarr is downloading now.
func (c *Client) Queue(ctx context.Context) ([]QueueItem, error) {
	var q struct {
		Records []struct {
			ID                    int     `json:"id"`
			MovieID               int     `json:"movieId"`
			Title                 string  `json:"title"`
			Size                  float64 `json:"size"`
			SizeLeft              float64 `json:"sizeleft"`
			TimeLeft              string  `json:"timeleft"`
			Status                string  `json:"status"`
			TrackedDownloadState  string  `json:"trackedDownloadState"`
			TrackedDownloadStatus string  `json:"trackedDownloadStatus"`
			DownloadClient        string  `json:"downloadClient"`
			Protocol              string  `json:"protocol"`
			Movie                 *Movie  `json:"movie"`
		} `json:"records"`
	}
	if err := c.call(ctx, "GET", "/queue?pageSize=100&includeMovie=true", nil, &q, false); err != nil {
		return nil, err
	}
	out := make([]QueueItem, 0, len(q.Records))
	for _, r := range q.Records {
		it := QueueItem{ID: r.ID, MovieID: r.MovieID, Release: r.Title, Size: r.Size, Left: r.SizeLeft,
			TimeLeft: r.TimeLeft, Client: r.DownloadClient, Protocol: r.Protocol}
		{
			p := parse(r.Title, int64(r.Size))
			it.Label = strings.TrimSpace(strings.Join(nonEmpty(resName(p.Res), pictureName(p.Picture), p.Kind), " "))
		}
		if r.Movie != nil {
			it.Title, it.Year, it.TMDB = r.Movie.Title, r.Movie.Year, r.Movie.TMDB
		}
		if it.Title == "" {
			it.Title = r.Title
		}
		if r.Size > 0 {
			it.Pct = int((r.Size - r.SizeLeft) / r.Size * 100)
		}
		st := strings.ToLower(r.TrackedDownloadState)
		switch {
		case st == "importpending" || st == "importing":
			it.State = "importing"
		case strings.EqualFold(r.Status, "warning") || st == "failedpending" || strings.EqualFold(r.TrackedDownloadStatus, "warning"):
			it.State = "warning"
		case strings.EqualFold(r.Status, "completed"):
			it.State = "importing"
		case strings.EqualFold(r.Status, "queued") || (r.Size > 0 && r.SizeLeft >= r.Size):
			it.State = "queued"
		default:
			it.State = "downloading"
		}
		out = append(out, it)
	}
	return out, nil
}

func resName(r int) string {
	if r == 0 {
		return ""
	}
	return strconv.Itoa(r) + "p"
}

func pictureName(p string) string {
	if p == "SDR" {
		return ""
	}
	return p
}

func nonEmpty(s ...string) []string {
	var out []string
	for _, v := range s {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// monitor marks the film wanted, so Radarr keeps and imports what lands and
// does not turn a pushed release down.
func (c *Client) monitor(ctx context.Context, movieID int) {
	var m map[string]any
	if c.call(ctx, "GET", fmt.Sprintf("/movie/%d", movieID), nil, &m, false) == nil {
		if mon, _ := m["monitored"].(bool); !mon {
			m["monitored"] = true
			_ = c.call(ctx, "PUT", fmt.Sprintf("/movie/%d", movieID), m, nil, false)
		}
	}
}

// Push hands an add-on's torrent (a magnet) straight to Radarr, which sends
// it to its torrent client with no indexer search. It returns that client's name.
func (c *Client) Push(ctx context.Context, movieID int, title, magnet, indexer string) (string, error) {
	if title == "" || !strings.HasPrefix(magnet, "magnet:?") {
		return "", &Error{400, "title and a magnet link are required"}
	}
	hash := magnet
	if i := strings.Index(hash, "btih:"); i >= 0 {
		hash = hash[i+5:]
	}
	if i := strings.IndexByte(hash, '&'); i >= 0 {
		hash = hash[:i]
	}
	if indexer == "" {
		indexer = "Marquee"
	}
	c.monitor(ctx, movieID)
	body := map[string]any{
		"title": title, "downloadUrl": magnet, "magnetUrl": magnet, "infoHash": hash,
		"protocol": "torrent", "movieId": movieID, "indexer": indexer,
		"publishDate": time.Now().UTC().Format(time.RFC3339),
	}
	var raw json.RawMessage
	if err := c.call(ctx, "POST", "/release/push", body, &raw, true); err != nil {
		return "", err
	}
	type pushed struct {
		Rejected   bool  `json:"rejected"`
		Rejections []any `json:"rejections"`
	}
	var got []pushed
	if json.Unmarshal(raw, &got) != nil {
		var one pushed
		if json.Unmarshal(raw, &one) == nil {
			got = []pushed{one}
		}
	}
	if len(got) > 0 && got[0].Rejected {
		why := "Radarr turned it down"
		for _, r := range got[0].Rejections {
			switch v := r.(type) {
			case string:
				if v != "" {
					why = v
				}
			case map[string]any:
				if s, _ := v["reason"].(string); s != "" {
					why = s
				}
			}
			break
		}
		return "", &Error{422, why}
	}
	return c.ClientFor(ctx, "torrent"), nil
}

// ClientFor names Radarr's enabled download client for a protocol ("torrent",
// "usenet"), the one with the best priority, or "" when it cannot tell.
func (c *Client) ClientFor(ctx context.Context, protocol string) string {
	var list []struct {
		Name     string `json:"name"`
		Enable   bool   `json:"enable"`
		Protocol string `json:"protocol"`
		Priority int    `json:"priority"`
	}
	if c.call(ctx, "GET", "/downloadclient", nil, &list, false) != nil {
		return ""
	}
	name, best := "", 1<<30
	for _, d := range list {
		if d.Enable && strings.EqualFold(d.Protocol, protocol) && d.Priority < best {
			name, best = d.Name, d.Priority
		}
	}
	return name
}

// Cancel takes the film's downloads out of Radarr's queue and the download
// client, and blocklists those releases, then settles the film (see settle).
// It reports whether any was queued.
func (c *Client) Cancel(ctx context.Context, movieID int) (bool, error) {
	var q struct {
		Records []struct {
			ID      int `json:"id"`
			MovieID int `json:"movieId"`
		} `json:"records"`
	}
	if err := c.call(ctx, "GET", fmt.Sprintf("/queue?movieIds=%d&pageSize=20", movieID), nil, &q, false); err != nil {
		return false, err
	}
	n := 0
	for _, r := range q.Records {
		if r.MovieID != movieID {
			continue
		}
		if err := c.call(ctx, "DELETE", fmt.Sprintf("/queue/%d?removeFromClient=true&blocklist=true", r.ID), nil, nil, false); err != nil {
			return n > 0, err
		}
		n++
	}
	c.settle(ctx, movieID)
	return n > 0, nil
}

// settle stops Radarr from fetching the film again by itself once its download
// is cancelled: a film with no file that Marquee added goes, any other one is
// left unmonitored. A film with a file is left as it is.
func (c *Client) settle(ctx context.Context, movieID int) {
	var m map[string]any
	if c.call(ctx, "GET", fmt.Sprintf("/movie/%d", movieID), nil, &m, false) != nil {
		return
	}
	if has, _ := m["hasFile"].(bool); has {
		return
	}
	if tag := c.findTag(ctx); tag > 0 {
		if tags, _ := m["tags"].([]any); tags != nil {
			for _, t := range tags {
				if v, _ := t.(float64); int(v) == tag {
					_ = c.Remove(ctx, movieID)
					return
				}
			}
		}
	}
	if mon, _ := m["monitored"].(bool); mon {
		m["monitored"] = false
		_ = c.call(ctx, "PUT", fmt.Sprintf("/movie/%d", movieID), m, nil, false)
	}
}

// tagLabel marks the films Marquee added to Radarr, so a cancel can take them out again.
const tagLabel = "marquee"

// findTag returns the id of Radarr's "marquee" tag, or 0 when there is none.
func (c *Client) findTag(ctx context.Context) int {
	var tags []struct {
		ID    int    `json:"id"`
		Label string `json:"label"`
	}
	if c.call(ctx, "GET", "/tag", nil, &tags, false) != nil {
		return 0
	}
	for _, t := range tags {
		if t.Label == tagLabel {
			return t.ID
		}
	}
	return 0
}

// marqueeTag returns the "marquee" tag's id, creating the tag when Radarr has none (0 on failure).
func (c *Client) marqueeTag(ctx context.Context) int {
	if id := c.findTag(ctx); id > 0 {
		return id
	}
	var t struct {
		ID int `json:"id"`
	}
	if c.call(ctx, "POST", "/tag", map[string]string{"label": tagLabel}, &t, false) != nil {
		return 0
	}
	return t.ID
}

// DeleteFiles deletes the film's files from disk (for a redownload); the film
// stays in Radarr. It reports how many it deleted.
func (c *Client) DeleteFiles(ctx context.Context, movieID int) (int, error) {
	var files []struct {
		ID int `json:"id"`
	}
	if err := c.call(ctx, "GET", fmt.Sprintf("/moviefile?movieId=%d", movieID), nil, &files, false); err != nil {
		return 0, err
	}
	n := 0
	for _, f := range files {
		if err := c.call(ctx, "DELETE", fmt.Sprintf("/moviefile/%d", f.ID), nil, nil, false); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Find returns the film Radarr has for a TMDB id, without adding it or
// searching; ID is 0 when Radarr does not have it.
func (c *Client) Find(ctx context.Context, tmdb int) (Movie, error) {
	var have []Movie
	if err := c.call(ctx, "GET", fmt.Sprintf("/movie?tmdbId=%d", tmdb), nil, &have, false); err != nil {
		return Movie{}, err
	}
	if len(have) == 0 {
		return Movie{}, nil
	}
	return have[0], nil
}

// Remove drops the film from Radarr, keeping any files and without an import
// exclusion. It is for a film that a release search added and nothing was picked.
func (c *Client) Remove(ctx context.Context, movieID int) error {
	return c.call(ctx, "DELETE", fmt.Sprintf("/movie/%d?deleteFiles=false&addImportExclusion=false", movieID), nil, nil, false)
}
