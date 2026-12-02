package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A Stremio add-on view of every plugin, so the TV app shows a plugin's rows,
// title pages and sources with the screens it already has:
//
//	/plugins/{id}/stremio/manifest.json
//	/plugins/{id}/stremio/catalog/{type}/{row}.json
//	/plugins/{id}/stremio/meta/{type}/{id}.json
//	/plugins/{id}/stremio/stream/{type}/{id}.json
//
// Ids are "<plugin>:<plugin item id>" for titles and
// "<plugin>:<series id>:<season>:<episode>" for episodes, the usual Stremio
// shape. A stream answer adds two fields Stremio does not have: "manifestType"
// ("dash") and "drm" {type, licenseUrl, licenseHeaders}, which the app's
// player reads. The profile header goes through, so each profile gets its
// own rows.

type item struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Year        int    `json:"year"`
	Poster      string `json:"poster"`
	Backdrop    string `json:"backdrop"`
	Still       string `json:"still"`
	SeriesID    string `json:"series_id"`
	SeriesTitle string `json:"series_title"`
	Season      int    `json:"season"`
	Episode     int    `json:"episode"`
	AirDate     string `json:"air_date"`
}

type row struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Items []item `json:"items"`
}

type season struct {
	Number int `json:"number"`
}

// episodes of a series are kept a few minutes, so a title page and the
// stream asked from it cost one round of plugin calls
type epCache struct {
	at    time.Time
	items []item
}

var (
	epMu    sync.Mutex
	epKeep  = map[string]epCache{}
	errMiss = errors.New("not found")
)

// call asks a plugin for JSON, passing the TV's profile and name through.
func (h *Host) call(ctx context.Context, p *plugin, r *http.Request, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.base.String()+path, nil)
	if err != nil {
		return err
	}
	h.sign(req)
	for _, k := range []string{"X-Marquee-Profile", "X-Marquee-Client"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	client := h.clientFor(p, 60*time.Second) // a long season list takes a while
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("plugin unreachable")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return errMiss
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("plugin answered %d", resp.StatusCode)
	}
	return json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 32<<20)).Decode(out)
}

// Stremio serves /plugins/{id}/stremio/{rest}.
func (h *Host) Stremio(w http.ResponseWriter, r *http.Request, id, rest string) {
	p := h.get(id)
	if p == nil || p.isDisabled() {
		jsonError(w, http.StatusNotFound, "no plugin "+safe(id))
		return
	}
	p.mu.Lock()
	m := p.st.Manifest
	p.mu.Unlock()
	if m == nil {
		h.check(r.Context(), p)
		p.mu.Lock()
		m = p.st.Manifest
		p.mu.Unlock()
		if m == nil {
			jsonError(w, http.StatusBadGateway, "plugin "+id+" is down")
			return
		}
	}
	parts := strings.Split(strings.TrimSuffix(rest, ".json"), "/")
	var (
		out any
		err error
	)
	switch {
	case rest == "manifest.json":
		out, err = h.stManifest(r, p, m)
	case len(parts) >= 3 && parts[0] == "catalog":
		out, err = h.stCatalog(r, p, parts[2])
	case len(parts) == 3 && parts[0] == "meta":
		out, err = h.stMeta(r, p, parts[2])
	case len(parts) == 3 && parts[0] == "stream":
		out, err = h.stStream(r, p, parts[2])
	default:
		err = errMiss
	}
	switch {
	case errors.Is(err, errMiss):
		jsonError(w, http.StatusNotFound, "not found")
	case err != nil:
		h.log.Warn("plugin", "id", id, "host", p.base.Host, "err", err)
		jsonError(w, http.StatusBadGateway, err.Error())
	default:
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(out)
	}
}

func (h *Host) stManifest(r *http.Request, p *plugin, m *Manifest) (any, error) {
	var rows struct {
		Rows []row `json:"rows"`
	}
	catalogs := []map[string]any{}
	if err := h.call(r.Context(), p, r, "/catalog/rows", &rows); err == nil {
		for _, rw := range rows.Rows {
			catalogs = append(catalogs, map[string]any{"type": "series", "id": rw.ID, "name": rw.Title})
		}
	}
	return map[string]any{
		"id": "marquee.plugin." + p.id, "name": m.Name, "version": m.Version,
		"description": m.Name + " through marquee-server",
		"resources":   []string{"catalog", "meta", "stream"},
		"types":       []string{"series", "movie"},
		"idPrefixes":  []string{p.id + ":"},
		"catalogs":    catalogs,
	}, nil
}

func (h *Host) stCatalog(r *http.Request, p *plugin, rowID string) (any, error) {
	var out struct {
		Items []item `json:"items"`
	}
	if err := h.call(r.Context(), p, r, "/catalog/rows/"+url.PathEscape(rowID), &out); err != nil {
		return nil, err
	}
	metas := []map[string]any{}
	for _, it := range out.Items {
		metas = append(metas, h.preview(p, it))
	}
	return map[string]any{"metas": metas}, nil
}

// preview is a card. An episode (an Up next card) stands for its series, with
// the episode's picture and name.
func (h *Host) preview(p *plugin, it item) map[string]any {
	if it.Type == "episode" {
		desc := strings.TrimSpace(fmt.Sprintf("S%d E%d · %s", it.Season, it.Episode, it.Title))
		return map[string]any{
			"id": p.id + ":" + it.SeriesID, "type": "series", "name": it.SeriesTitle,
			"poster": first(it.Poster, it.Still), "background": it.Still, "description": desc,
			"releaseInfo": it.AirDate, "posterShape": "landscape",
			"behaviorHints": map[string]any{"defaultVideoId": fmt.Sprintf("%s:%s:%d:%d", p.id, it.SeriesID, it.Season, it.Episode)},
		}
	}
	typ := "series"
	if it.Type == "movie" {
		typ = "movie"
	}
	m := map[string]any{"id": p.id + ":" + it.ID, "type": typ, "name": it.Title, "poster": it.Poster,
		"background": first(it.Backdrop, it.Still), "description": it.Description}
	if it.Year > 0 {
		m["releaseInfo"] = strconv.Itoa(it.Year)
	}
	return m
}

func (h *Host) stMeta(r *http.Request, p *plugin, full string) (any, error) {
	sid, ok := strings.CutPrefix(full, p.id+":")
	if !ok || sid == "" {
		return nil, errMiss
	}
	var s struct {
		Series  item     `json:"series"`
		Seasons []season `json:"seasons"`
	}
	if err := h.call(r.Context(), p, r, "/catalog/series/"+url.PathEscape(sid), &s); err != nil {
		if !errors.Is(err, errMiss) {
			return nil, err
		}
		var it item // a film
		if err := h.call(r.Context(), p, r, "/catalog/item/"+url.PathEscape(sid), &it); err != nil {
			return nil, err
		}
		return map[string]any{"meta": h.preview(p, it)}, nil
	}
	eps, err := h.episodes(r, p, sid, s.Seasons)
	if err != nil {
		return nil, err
	}
	videos := make([]map[string]any, 0, len(eps))
	for _, e := range eps {
		videos = append(videos, map[string]any{
			"id":    fmt.Sprintf("%s:%s:%d:%d", p.id, sid, e.Season, e.Episode),
			"title": e.Title, "name": e.Title, "season": e.Season, "episode": e.Episode,
			"thumbnail": e.Still, "overview": e.Description, "description": e.Description,
			"released": releasedOf(e.AirDate),
		})
	}
	meta := h.preview(p, s.Series)
	meta["id"], meta["type"], meta["videos"] = full, "series", videos
	return map[string]any{"meta": meta}, nil
}

// episodes are every season's episodes, kept five minutes per profile.
func (h *Host) episodes(r *http.Request, p *plugin, sid string, seasons []season) ([]item, error) {
	key := p.id + "|" + r.Header.Get("X-Marquee-Profile") + "|" + sid
	epMu.Lock()
	c, ok := epKeep[key]
	epMu.Unlock()
	if ok && time.Since(c.at) < 5*time.Minute {
		return c.items, nil
	}
	var all []item
	for _, se := range seasons {
		for off := 0; ; {
			var page struct {
				Items []item `json:"items"`
				Total int    `json:"total"`
			}
			path := fmt.Sprintf("/catalog/series/%s/season/%d?offset=%d&limit=1999", url.PathEscape(sid), se.Number, off)
			if err := h.call(r.Context(), p, r, path, &page); err != nil {
				return nil, err
			}
			all = append(all, page.Items...)
			off += len(page.Items)
			if len(page.Items) == 0 || off >= page.Total {
				break
			}
		}
	}
	epMu.Lock()
	epKeep[key] = epCache{at: time.Now(), items: all}
	epMu.Unlock()
	return all, nil
}

func (h *Host) stStream(r *http.Request, p *plugin, full string) (any, error) {
	rest, ok := strings.CutPrefix(full, p.id+":")
	if !ok || rest == "" {
		return nil, errMiss
	}
	itemID := rest
	// an episode: <series>:<season>:<episode>
	if f := strings.Split(rest, ":"); len(f) >= 3 {
		sn, e1 := strconv.Atoi(f[len(f)-2])
		en, e2 := strconv.Atoi(f[len(f)-1])
		if e1 == nil && e2 == nil {
			sid := strings.Join(f[:len(f)-2], ":")
			var s struct {
				Seasons []season `json:"seasons"`
			}
			if err := h.call(r.Context(), p, r, "/catalog/series/"+url.PathEscape(sid), &s); err != nil {
				return nil, err
			}
			eps, err := h.episodes(r, p, sid, s.Seasons)
			if err != nil {
				return nil, err
			}
			itemID = ""
			for _, e := range eps {
				if e.Season == sn && e.Episode == en {
					itemID = e.ID
				}
			}
			if itemID == "" {
				return map[string]any{"streams": []any{}}, nil
			}
		}
	}
	q := ""
	if wv := r.URL.Query().Get("wv"); wv != "" {
		q = "?wv=" + url.QueryEscape(wv)
	}
	var st struct {
		ManifestURL  string            `json:"manifest_url"`
		ManifestType string            `json:"manifest_type"`
		Headers      map[string]string `json:"headers"`
		DRM          *struct {
			Type           string            `json:"type"`
			LicenseURL     string            `json:"license_url"`
			LicenseHeaders map[string]string `json:"license_headers"`
		} `json:"drm"`
		Subtitles []struct {
			URL   string `json:"url"`
			Lang  string `json:"lang"`
			Label string `json:"label"`
		} `json:"subtitles"`
		Scrub *struct {
			Kind  string `json:"kind"`
			URL   string `json:"url"`
			Every int    `json:"every"`
		} `json:"scrub"`
	}
	if err := h.call(r.Context(), p, r, "/stream/"+url.PathEscape(itemID)+q, &st); err != nil {
		return nil, err
	}
	name := p.id
	p.mu.Lock()
	if p.st.Manifest != nil {
		name = p.st.Manifest.Name
	}
	p.mu.Unlock()
	s := map[string]any{"url": st.ManifestURL, "name": name, "title": name, "manifestType": st.ManifestType,
		// filename names this one episode or film: the app keeps a source's DOWN mark and audio choice by it,
		// and with only the plugin's name every title of the plugin shared one mark (one failed start
		// showed all of them DOWN)
		"behaviorHints": map[string]any{"notWebReady": true, "bingeGroup": "plugin-" + p.id, "filename": p.id + "-" + itemID}}
	if len(st.Headers) > 0 {
		s["behaviorHints"].(map[string]any)["proxyHeaders"] = map[string]any{"request": st.Headers}
	}
	if st.DRM != nil {
		s["drm"] = map[string]any{"type": st.DRM.Type, "licenseUrl": st.DRM.LicenseURL, "licenseHeaders": st.DRM.LicenseHeaders}
	}
	// side-loaded subtitles, for streams whose manifest carries none
	var subs []map[string]any
	for i, sub := range st.Subtitles {
		if sub.URL == "" {
			continue
		}
		subs = append(subs, map[string]any{"id": fmt.Sprintf("%s-%d", p.id, i), "url": sub.URL, "lang": sub.Lang, "label": first(sub.Label, sub.Lang)})
	}
	if len(subs) > 0 {
		s["subtitles"] = subs
	}
	// how the app makes scrub pictures for a stream it cannot read itself (docs/plugins.md); passed on
	// as given, the host never fetches or logs the link
	if sc := st.Scrub; sc != nil && sc.Kind != "" {
		hint := map[string]any{"kind": sc.Kind}
		if sc.URL != "" {
			hint["url"] = sc.URL
		}
		if sc.Every > 0 {
			hint["every"] = sc.Every
		}
		s["scrub"] = hint
	}
	return map[string]any{"streams": []any{s}}, nil
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// releasedOf turns YYYY-MM-DD into the ISO time Stremio's "released" holds.
func releasedOf(d string) string {
	if len(d) == 10 {
		return d + "T00:00:00.000Z"
	}
	return d
}
