// Package mediaserver is the one adapter for Jellyfin and Emby: it finds
// library files by IMDb id, describes them as sources and fetches the
// servers' own scrub pictures. The two servers differ only in auth and a few
// URL spellings (jellyfin.go, emby.go).
package mediaserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bchoor/marquee-server/internal/config"
)

// Kind names a server flavour.
type Kind string

const (
	Jellyfin Kind = "jellyfin"
	Emby     Kind = "emby"
)

// Error is a media-server failure whose text is safe to show a client
// (it carries no URL and no key).
type Error struct {
	Server Kind
	Reason string
}

func (e *Error) Error() string { return string(e.Server) + " " + e.Reason }

// ErrNoPictures means the server has no scrub pictures for that file; the
// caller falls back to the scrub engine.
var ErrNoPictures = errors.New("no server-made scrub pictures")

// ErrUnknownKey means a jf-/em- file key names no configured server or item.
var ErrUnknownKey = errors.New("unknown file key")

// Stream is one library file ready to be served as a source.
type Stream struct {
	Server   Kind
	Name     string // "Jellyfin" or "Emby"
	Title    string
	URL      string // direct static URL; carries the server key
	Filename string
	Size     int64
	FileKey  string // jf-<itemId>-<mediaSourceId> or em-...

	Resolution string // "2160p", "1080p", ... or empty
	HDR        string // "Dolby Vision", "HDR10+", "HDR" or empty
	Audio      string // default audio track description
}

const (
	indexTTL     = 10 * time.Minute
	indexMissTTL = time.Minute // a title not found re-reads the index when it is older than this
)

type entry struct{ id, typ string }

// Client talks to one server.
type Client struct {
	kind   Kind
	base   string // API base
	pub    string // base put in stream URLs
	key    string
	userID string
	hc     *http.Client
	log    *slog.Logger
	up     atomic.Bool

	mu        sync.Mutex // guards idx and idxAt only; never held across I/O
	idx       map[string][]entry
	idxAt     time.Time
	rebuildMu sync.Mutex // one index rebuild at a time
}

func newClient(kind Kind, s config.Server, log *slog.Logger) *Client {
	return &Client{
		kind: kind, base: s.URL, pub: s.PublicURL, key: s.APIKey, userID: s.UserID,
		hc:  &http.Client{Timeout: 25 * time.Second},
		log: log,
	}
}

// Library is the set of configured servers.
type Library struct {
	clients []*Client
	log     *slog.Logger
}

// New returns nil when neither Jellyfin nor Emby is configured.
func New(c config.Config, log *slog.Logger) *Library {
	if log == nil {
		log = slog.Default()
	}
	l := &Library{log: log}
	if c.Jellyfin.Configured() {
		l.clients = append(l.clients, newClient(Jellyfin, c.Jellyfin, log))
	}
	if c.Emby.Configured() {
		l.clients = append(l.clients, newClient(Emby, c.Emby, log))
	}
	if len(l.clients) == 0 {
		return nil
	}
	return l
}

func (l *Library) client(k Kind) *Client {
	if l == nil {
		return nil
	}
	for _, c := range l.clients {
		if c.kind == k {
			return c
		}
	}
	return nil
}

// Up reports whether the server answered its last request.
func (l *Library) Up(k Kind) bool {
	c := l.client(k)
	return c != nil && c.up.Load()
}

// Probe asks every server for its system info once and records the result.
func (l *Library) Probe(ctx context.Context) {
	for _, c := range l.clients {
		ctx2, cancel := context.WithTimeout(ctx, 8*time.Second)
		_, err := c.get(ctx2, "/System/Info", nil, 1<<20)
		cancel()
		if err != nil {
			c.log.Warn("media server probe failed", "server", c.kind, "host", hostOf(c.base), "err", err)
			continue
		}
		c.log.Info("media server probe ok", "server", c.kind, "host", hostOf(c.base))
	}
}

// Streams lists the library files for an IMDb id ("tt0111161" or
// "tt0944947:1:2") across all servers. errs holds one client-safe message per
// server that could not answer ("jellyfin unreachable").
func (l *Library) Streams(ctx context.Context, typ, id string) (out []Stream, errs []string) {
	type res struct {
		s   []Stream
		err error
	}
	rs := make([]res, len(l.clients))
	var wg sync.WaitGroup
	for i, c := range l.clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rs[i].s, rs[i].err = c.streams(ctx, typ, id)
		}()
	}
	wg.Wait()
	for _, r := range rs {
		out = append(out, r.s...)
		if r.err != nil {
			errs = append(errs, r.err.Error())
		}
	}
	return out, errs
}

// maxKey is the longest file key the scrub routes accept: a 2-letter prefix,
// a dash, and 96 more characters.
const maxKey = 99

// hashedPrefix marks a media-source part that was too long for the key and was
// replaced by a hash of itself.
const hashedPrefix = "h_"

// fileKey builds "jf-<item>-<source>" (or "em-"). Dashes are stripped from the
// item id so the first dash after the prefix always ends it, whatever form of
// id (dashed GUID or plain) the server sent. When the whole key would pass
// maxKey the media-source part, which is the tail, is replaced by "h_" plus a
// deterministic SHA-256 prefix of the cleaned id; the same file always gets
// the same key, and Source() finds it again by rebuilding keys, never by
// matching a cut-off suffix. A hashed source id cannot be sent back to the
// server, so BIF and Source treat it as "pick by key".
func (c *Client) fileKey(itemID, msID string) string {
	prefix := "jf"
	if c.kind == Emby {
		prefix = "em"
	}
	item := reKey.ReplaceAllString(strings.ReplaceAll(itemID, "-", ""), "")
	ms := reKey.ReplaceAllString(msID, "")
	if key := prefix + "-" + item + "-" + ms; len(key) <= maxKey {
		return key
	}
	sum := sha256.Sum256([]byte(ms))
	h := hashedPrefix + hex.EncodeToString(sum[:12])
	if len(item) > maxKey-len(prefix)-2-len(h) { // absurd item id: shorten it the same way
		is := sha256.Sum256([]byte(item))
		item = hex.EncodeToString(is[:16])
	}
	return prefix + "-" + item + "-" + h
}

func isHashedSource(ms string) bool {
	return len(ms) == len(hashedPrefix)+24 && strings.HasPrefix(ms, hashedPrefix)
}

var fileKeyRE = regexp.MustCompile(`^(jf|em)-([A-Za-z0-9_]+)-([A-Za-z0-9_-]*)$`)

// splitKey returns the client and item and media-source ids of a jf-/em- key.
func (l *Library) splitKey(key string) (*Client, string, string, error) {
	m := fileKeyRE.FindStringSubmatch(key)
	if m == nil {
		return nil, "", "", ErrUnknownKey
	}
	kind := Jellyfin
	if m[1] == "em" {
		kind = Emby
	}
	c := l.client(kind)
	if c == nil {
		return nil, "", "", ErrUnknownKey
	}
	return c, m[2], m[3], nil
}

// BIF returns server-made scrub pictures for a jf-/em- file key as BIF bytes:
// Jellyfin trickplay tiles cut into pictures, or Emby's index.bif unchanged.
// The scrub package calls this first for those keys; ErrNoPictures means fall
// back to the engine.
func (l *Library) BIF(ctx context.Context, fileKey string, width int) ([]byte, error) {
	c, item, ms, err := l.splitKey(fileKey)
	if err != nil {
		return nil, err
	}
	if isHashedSource(ms) {
		ms = "" // hashed: not a real source id; the server picks its default
	}
	if c.kind == Jellyfin {
		return c.trickplayBIF(ctx, item, ms, width)
	}
	return c.embyBIF(ctx, item, ms, width)
}

// Source returns the direct stream URL and byte size of a jf-/em- file, for
// the scrub engine's fallback path. The URL carries the server key: never log it.
func (l *Library) Source(ctx context.Context, fileKey string) (string, int64, error) {
	c, item, _, err := l.splitKey(fileKey)
	if err != nil {
		return "", 0, err
	}
	items, err := c.items(ctx, []string{item})
	if err != nil {
		return "", 0, err
	}
	for _, it := range items {
		for _, s := range c.sources(it) {
			if s.FileKey == fileKey {
				return s.URL, s.Size, nil
			}
		}
	}
	return "", 0, ErrUnknownKey
}

// ---- requests ----

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// clean drops the URL that net/http puts in its errors (it can hold a key).
func clean(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timed out"
	}
	return err.Error()
}

// get fetches base+path with auth. It returns *Error for anything that is not
// a 2xx answer, and a nil-safe body of at most max bytes.
func (c *Client) get(ctx context.Context, path string, q url.Values, max int64) ([]byte, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, &Error{c.kind, "has a bad URL"}
	}
	c.auth(req)
	req.Header.Set("Accept", "*/*")
	resp, err := c.hc.Do(req)
	if err != nil {
		c.up.Store(false)
		c.log.Warn("media server request failed", "server", c.kind, "host", hostOf(c.base), "cause", clean(err))
		return nil, &Error{c.kind, "unreachable"}
	}
	defer resp.Body.Close()
	c.up.Store(true)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		c.up.Store(false)
		return nil, &Error{c.kind, "rejected the API key"}
	case resp.StatusCode == http.StatusNotFound:
		return nil, &notFound{}
	case resp.StatusCode >= 500:
		c.up.Store(false)
		return nil, &Error{c.kind, "returned HTTP " + strconv.Itoa(resp.StatusCode)}
	case resp.StatusCode >= 300:
		return nil, &Error{c.kind, "returned HTTP " + strconv.Itoa(resp.StatusCode)}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		c.up.Store(false)
		return nil, &Error{c.kind, "unreachable"}
	}
	if int64(len(b)) > max {
		return nil, &Error{c.kind, "sent too large an answer"}
	}
	return b, nil
}

type notFound struct{}

func (*notFound) Error() string { return "not found" }

func (c *Client) getJSON(ctx context.Context, path string, q url.Values, v any) error {
	b, err := c.get(ctx, path, q, 64<<20)
	if err != nil {
		var nf *notFound
		if errors.As(err, &nf) {
			return &Error{c.kind, "returned HTTP 404"}
		}
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return &Error{c.kind, "sent an unreadable answer"}
	}
	return nil
}

// ---- library index and streams ----

type itemDTO struct {
	ID           string            `json:"Id"`
	Type         string            `json:"Type"`
	Name         string            `json:"Name"`
	Path         string            `json:"Path"`
	IndexNumber  *int              `json:"IndexNumber"`
	ParentIndex  *int              `json:"ParentIndexNumber"`
	ProviderIDs  map[string]string `json:"ProviderIds"`
	MediaSources []mediaSource     `json:"MediaSources"`
}

type mediaSource struct {
	ID           string        `json:"Id"`
	Name         string        `json:"Name"`
	Path         string        `json:"Path"`
	Container    string        `json:"Container"`
	Size         int64         `json:"Size"`
	RunTimeTicks int64         `json:"RunTimeTicks"`
	MediaStreams []mediaStream `json:"MediaStreams"`
}

type mediaStream struct {
	Type           string `json:"Type"`
	Width          int    `json:"Width"`
	Height         int    `json:"Height"`
	Codec          string `json:"Codec"`
	Profile        string `json:"Profile"`
	DisplayTitle   string `json:"DisplayTitle"`
	IsDefault      bool   `json:"IsDefault"`
	VideoRange     string `json:"VideoRange"`
	VideoRangeType string `json:"VideoRangeType"`
	ExtVideoType   string `json:"ExtendedVideoType"`
	ExtVideoSub    string `json:"ExtendedVideoSubTypeDescription"`
}

type itemsDTO struct {
	Items []itemDTO `json:"Items"`
}

func (c *Client) userQ(q url.Values) url.Values {
	if c.userID != "" {
		q.Set("UserId", c.userID)
	}
	return q
}

func imdbOf(it itemDTO) string {
	for k, v := range it.ProviderIDs {
		if strings.EqualFold(k, "imdb") {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// lookup returns the library entries for one IMDb id. The index is read again
// after indexTTL, and once more when a title is missing and the index is older
// than indexMissTTL (a film added a moment ago). The index is replaced whole
// (copy-on-swap) and the lock is never held during the /Items fetch.
func (c *Client) lookup(ctx context.Context, imdb string) ([]entry, error) {
	idx, at := c.snapshot()
	age := time.Since(at)
	stale := idx == nil || age > indexTTL
	if !stale && age > indexMissTTL {
		_, found := idx[imdb]
		stale = !found
	}
	if stale {
		if err := c.refresh(ctx, at); err != nil {
			return nil, err
		}
		idx, _ = c.snapshot()
	}
	return idx[imdb], nil
}

func (c *Client) snapshot() (map[string][]entry, time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.idx, c.idxAt
}

// refresh rebuilds the index unless another caller already did while this one
// waited its turn (seen is the index time this caller found stale).
func (c *Client) refresh(ctx context.Context, seen time.Time) error {
	c.rebuildMu.Lock()
	defer c.rebuildMu.Unlock()
	if _, at := c.snapshot(); !at.Equal(seen) {
		return nil
	}
	m, err := c.fetchIndex(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.idx, c.idxAt = m, time.Now()
	c.mu.Unlock()
	return nil
}

func (c *Client) fetchIndex(ctx context.Context) (map[string][]entry, error) {
	var r itemsDTO
	q := c.userQ(url.Values{
		"Recursive":        {"true"},
		"IncludeItemTypes": {"Movie,Series"},
		"Fields":           {"ProviderIds"},
		"EnableImages":     {"false"},
		"EnableUserData":   {"false"},
	})
	if err := c.getJSON(ctx, "/Items", q, &r); err != nil {
		return nil, err
	}
	m := map[string][]entry{}
	for _, it := range r.Items {
		if imdb := imdbOf(it); strings.HasPrefix(imdb, "tt") {
			m[imdb] = append(m[imdb], entry{it.ID, it.Type})
		}
	}
	return m, nil
}

// items reads full records (with media sources) for item ids.
func (c *Client) items(ctx context.Context, ids []string) ([]itemDTO, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var r itemsDTO
	q := c.userQ(url.Values{
		"Ids":            {strings.Join(ids, ",")},
		"Fields":         {"MediaSources,Path"},
		"EnableImages":   {"false"},
		"EnableUserData": {"false"},
	})
	if err := c.getJSON(ctx, "/Items", q, &r); err != nil {
		return nil, err
	}
	return r.Items, nil
}

func (c *Client) streams(ctx context.Context, typ, id string) ([]Stream, error) {
	parts := strings.Split(id, ":")
	entries, err := c.lookup(ctx, parts[0])
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	var ids []string
	if typ == "series" {
		if len(parts) != 3 {
			return nil, nil
		}
		season, e1 := strconv.Atoi(parts[1])
		episode, e2 := strconv.Atoi(parts[2])
		if e1 != nil || e2 != nil {
			return nil, nil
		}
		for _, e := range entries {
			if e.typ != "Series" {
				continue
			}
			var r itemsDTO
			q := c.userQ(url.Values{"EnableImages": {"false"}, "EnableUserData": {"false"}})
			if err := c.getJSON(ctx, "/Shows/"+url.PathEscape(e.id)+"/Episodes", q, &r); err != nil {
				return nil, err
			}
			for _, ep := range r.Items {
				if ep.ParentIndex != nil && ep.IndexNumber != nil && *ep.ParentIndex == season && *ep.IndexNumber == episode {
					ids = append(ids, ep.ID)
				}
			}
		}
	} else {
		for _, e := range entries {
			if e.typ == "Movie" {
				ids = append(ids, e.id)
			}
		}
	}
	items, err := c.items(ctx, ids)
	if err != nil {
		return nil, err
	}
	var out []Stream
	for _, it := range items {
		out = append(out, c.sources(it)...)
	}
	return out, nil
}

var (
	reDV   = regexp.MustCompile(`(?i)dolby ?vision|dovi`)
	reHDRP = regexp.MustCompile(`(?i)hdr10\+|hdr10plus`)
	reHDR  = regexp.MustCompile(`(?i)hdr|hlg`)
	reKey  = regexp.MustCompile(`[^A-Za-z0-9_-]`)
	reCont = regexp.MustCompile(`^[A-Za-z0-9]{1,8}$`)
)

// sources turns one item's files into streams. The title wording matches
// Marquee's Emby.source() so Rank.kt reads it unchanged:
// "[label\n]filename\nresolution picture sound size".
func (c *Client) sources(it itemDTO) []Stream {
	var out []Stream
	for _, ms := range it.MediaSources {
		var video *mediaStream
		var audio *mediaStream
		for i := range ms.MediaStreams {
			s := &ms.MediaStreams[i]
			switch s.Type {
			case "Video":
				if video == nil {
					video = s
				}
			case "Audio":
				if audio == nil || (s.IsDefault && !audio.IsDefault) {
					audio = s
				}
			}
		}
		res, picture := "", ""
		if video != nil {
			w, h := video.Width, video.Height
			switch {
			case w >= 3200 || h >= 2000:
				res = "2160p"
			case w >= 1800 || h >= 1000:
				res = "1080p"
			case w >= 1200 || h >= 700:
				res = "720p"
			case w > 0:
				res = "480p"
			}
			rng := strings.Join([]string{video.VideoRange, video.VideoRangeType, video.ExtVideoType, video.ExtVideoSub, video.DisplayTitle}, " ")
			switch {
			case reDV.MatchString(rng):
				picture = "Dolby Vision"
			case reHDRP.MatchString(rng):
				picture = "HDR10+"
			case reHDR.MatchString(rng):
				picture = "HDR"
			}
		}
		sound := ""
		if audio != nil {
			sound = strings.Join([]string{audio.DisplayTitle, audio.Codec, audio.Profile}, " ")
		}
		size := ""
		if ms.Size > 0 {
			size = fmt.Sprintf("%.2f GB", float64(ms.Size)/1e9)
		}
		path := ms.Path
		if path == "" {
			path = it.Path
		}
		fileName := path[strings.LastIndexAny(path, `/\`)+1:]
		container := strings.TrimSpace(strings.SplitN(ms.Container, ",", 2)[0])
		if !reCont.MatchString(container) {
			container = "mkv"
			if i := strings.LastIndex(fileName, "."); i >= 0 && reCont.MatchString(fileName[i+1:]) {
				container = fileName[i+1:]
			}
		}
		detail := strings.TrimSpace(strings.Join(nonBlank(res, picture, strings.TrimSpace(sound), size), " "))
		lines := nonBlank(label(ms, it), fileName, detail)
		if fileName == "" {
			fileName = fmt.Sprintf("%s/%s/%s", c.kind, it.ID, ms.ID)
		}
		key := c.fileKey(it.ID, ms.ID)
		out = append(out, Stream{
			Server: c.kind, Name: kindName(c.kind),
			Title:    strings.Join(lines, "\n"),
			URL:      c.streamURL(it.ID, ms.ID, container),
			Filename: fileName, Size: ms.Size, FileKey: key,
			Resolution: res, HDR: picture, Audio: strings.TrimSpace(sound),
		})
	}
	return out
}

func label(ms mediaSource, it itemDTO) string {
	if ms.Name != "" && ms.Name != it.Name {
		return ms.Name
	}
	return ""
}

func kindName(k Kind) string {
	if k == Emby {
		return "Emby"
	}
	return "Jellyfin"
}

func nonBlank(s ...string) []string {
	var out []string
	for _, v := range s {
		if strings.TrimSpace(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

// Has reports whether any configured server holds the title (by IMDb id).
// A server that can't be read counts as not having it.
func (l *Library) Has(ctx context.Context, imdb string) bool {
	if l == nil || !strings.HasPrefix(imdb, "tt") {
		return false
	}
	for _, c := range l.clients {
		if e, err := c.lookup(ctx, imdb); err == nil && len(e) > 0 {
			return true
		}
	}
	return false
}

// Counts are a server's film and show totals, for the admin page.
type Counts struct {
	Server string `json:"server"`
	Movies int    `json:"movies"`
	Shows  int    `json:"shows"`
}

// Counts asks each server for its totals; a server that does not answer is left out.
func (l *Library) Counts(ctx context.Context) []Counts {
	out := []Counts{}
	if l == nil {
		return out
	}
	for _, c := range l.clients {
		var v struct {
			MovieCount  int `json:"MovieCount"`
			SeriesCount int `json:"SeriesCount"`
		}
		if err := c.getJSON(ctx, "/Items/Counts", c.userQ(url.Values{}), &v); err != nil {
			continue
		}
		out = append(out, Counts{Server: kindName(c.kind), Movies: v.MovieCount, Shows: v.SeriesCount})
	}
	return out
}
