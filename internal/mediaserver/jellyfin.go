package mediaserver

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Jellyfin 12.x refuses X-Emby-Token; it takes the key as
// Authorization: MediaBrowser Token="...", or ?ApiKey= in a URL.
func (c *Client) auth(req *http.Request) {
	if c.kind == Jellyfin {
		req.Header.Set("Authorization", `MediaBrowser Token="`+c.key+`"`)
	} else {
		req.Header.Set("X-Emby-Token", c.key)
	}
}

func (c *Client) streamURL(itemID, msID, container string) string {
	q := url.Values{}
	if c.kind == Jellyfin {
		q.Set("static", "true")
		q.Set("mediaSourceId", msID)
		q.Set("ApiKey", c.key)
	} else {
		q.Set("Static", "true")
		q.Set("MediaSourceId", msID)
		q.Set("api_key", c.key)
	}
	return c.pub + "/Videos/" + url.PathEscape(itemID) + "/stream." + container + "?" + q.Encode()
}

type tileInfo struct {
	w, h, cols, rows int
	intervalMs       int
	total            float64 // sum of #EXTINF seconds
	files            []string
}

// parseTiles reads Jellyfin's trickplay HLS playlist: one #EXT-X-TILES line
// (RESOLUTION=WxH,LAYOUT=CxR,DURATION=seconds) and the tile file names.
func parseTiles(pl string) (tileInfo, error) {
	var t tileInfo
	for _, ln := range strings.Split(pl, "\n") {
		ln = strings.TrimSpace(ln)
		switch {
		case ln == "":
		case strings.HasPrefix(ln, "#EXT-X-TILES:"):
			for _, kv := range strings.Split(strings.TrimPrefix(ln, "#EXT-X-TILES:"), ",") {
				k, v, _ := strings.Cut(kv, "=")
				switch strings.TrimSpace(k) {
				case "RESOLUTION":
					t.w, t.h = pair(v, "x")
				case "LAYOUT":
					t.cols, t.rows = pair(v, "x")
				case "DURATION":
					if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
						t.intervalMs = int(math.Round(f * 1000))
					}
				}
			}
		case strings.HasPrefix(ln, "#EXTINF:"):
			v, _, _ := strings.Cut(strings.TrimPrefix(ln, "#EXTINF:"), ",")
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				t.total += f
			}
		case strings.HasPrefix(ln, "#"):
		default:
			t.files = append(t.files, ln)
		}
	}
	if t.w < 1 || t.h < 1 || t.cols < 1 || t.rows < 1 || t.intervalMs < 1 || len(t.files) == 0 || len(t.files) > 2000 {
		return t, errors.New("unreadable trickplay playlist")
	}
	return t, nil
}

func pair(s, sep string) (int, int) {
	a, b, _ := strings.Cut(strings.TrimSpace(s), sep)
	x, _ := strconv.Atoi(a)
	y, _ := strconv.Atoi(b)
	return x, y
}

// trickplayBIF reads Jellyfin's trickplay playlist and tile sheets for one
// item and cuts them into single JPEGs written as BIF: no fetch of the film
// and no decode job. ErrNoPictures when Jellyfin has none at this width.
func (c *Client) trickplayBIF(ctx context.Context, itemID, msID string, width int) ([]byte, error) {
	base := "/Videos/" + url.PathEscape(itemID) + "/Trickplay/" + strconv.Itoa(width) + "/"
	q := url.Values{}
	if msID != "" {
		q.Set("MediaSourceId", msID)
	}
	raw, err := c.get(ctx, base+"tiles.m3u8", q, 4<<20)
	if err != nil {
		var nf *notFound
		if errors.As(err, &nf) {
			return nil, ErrNoPictures
		}
		return nil, err
	}
	t, err := parseTiles(string(raw))
	if err != nil {
		return nil, ErrNoPictures
	}
	per := t.cols * t.rows
	count := len(t.files) * per
	if t.total > 0 {
		if n := int(math.Round(t.total * 1000 / float64(t.intervalMs))); n > 0 && n < count {
			count = n
		}
	}

	// One sheet is decoded and cut at a time, so memory holds a single sheet.
	// Cells are clamped to the sheet and the first cell outside it ends the
	// run: no blank frames.
	frames := make([][]byte, 0, count)
cut:
	for _, f := range t.files {
		if len(frames) >= count {
			break
		}
		sheet, err := c.fetchTile(ctx, base, f, q)
		if err != nil {
			return nil, err
		}
		sub, ok := sheet.(interface {
			SubImage(image.Rectangle) image.Image
		})
		if !ok {
			return nil, &Error{c.kind, "sent an unsupported picture"}
		}
		bounds := sheet.Bounds()
		for cell := 0; cell < per && len(frames) < count; cell++ {
			x0, y0 := bounds.Min.X+(cell%t.cols)*t.w, bounds.Min.Y+(cell/t.cols)*t.h
			r := image.Rect(x0, y0, x0+t.w, y0+t.h)
			if !r.In(bounds) {
				break cut // the sheet ends here: later cells would be blank
			}
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, sub.SubImage(r), &jpeg.Options{Quality: 85}); err != nil {
				return nil, &Error{c.kind, "sent an unreadable picture"}
			}
			frames = append(frames, buf.Bytes())
		}
	}
	if len(frames) == 0 {
		return nil, ErrNoPictures
	}
	return WriteBIF(frames, uint32(t.intervalMs)), nil
}

// fetchTile reads one tile sheet. The playlist names it relative to itself;
// only the file name and its query are used, so a playlist cannot send the server
// to another host.
func (c *Client) fetchTile(ctx context.Context, base, ref string, q url.Values) (image.Image, error) {
	name, rawq, _ := strings.Cut(ref, "?")
	name = name[strings.LastIndex(name, "/")+1:]
	tq, err := url.ParseQuery(rawq)
	if err != nil || len(tq) == 0 {
		tq = q
	}
	tq.Del("ApiKey")
	tq.Del("api_key")
	b, err := c.get(ctx, base+url.PathEscape(name), tq, 32<<20)
	if err != nil {
		return nil, err
	}
	img, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, &Error{c.kind, "sent an unreadable picture"}
	}
	return img, nil
}
