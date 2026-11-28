package mediaserver

import (
	"context"
	"errors"
	"net/url"
	"strconv"
)

// embyBIF returns Emby's own scrub pictures (index.bif) unchanged.
// ErrNoPictures when Emby has not made them for this file.
func (c *Client) embyBIF(ctx context.Context, itemID, msID string, width int) ([]byte, error) {
	q := url.Values{"Width": {strconv.Itoa(width)}}
	if msID != "" {
		q.Set("MediaSourceId", msID)
	}
	b, err := c.get(ctx, "/Videos/"+url.PathEscape(itemID)+"/index.bif", q, 128<<20)
	if err != nil {
		var nf *notFound
		if errors.As(err, &nf) {
			return nil, ErrNoPictures
		}
		return nil, err
	}
	if !isBIF(b) {
		return nil, ErrNoPictures
	}
	return b, nil
}
