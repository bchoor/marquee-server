package scrub

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fetcher does range reads with a connection cap per remote host.
// Real-Debrid resets connections past about 8 at once (measured), so its cap is a setting.
type Fetcher struct {
	log       *slog.Logger
	client    *http.Client
	conns     int            // default cap per host
	limits    map[string]int // host suffix -> cap
	allow     []string       // host suffixes allowed; empty = any public host
	allowPriv []string       // private hosts allowed anyway (the configured Jellyfin/Emby)
	lan       []string       // SCRUB_LAN_HOSTS: LAN hosts allowed by exact name only, no subdomains

	mu   sync.Mutex
	sems map[string]chan struct{}
}

func NewFetcher(log *slog.Logger, conns int, limits map[string]int, allow, allowPrivate, lan []string) *Fetcher {
	if conns < 1 {
		conns = 4
	}
	f := &Fetcher{log: log, conns: conns, limits: limits, allow: allow, allowPriv: allowPrivate, lan: lan, sems: map[string]chan struct{}{}}
	tr := &http.Transport{
		Proxy:           http.ProxyFromEnvironment,
		DialContext:     (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		// One request per connection, as in the prototype: Real-Debrid resets above about 8
		// open connections per file, and pooled idle ones count against that.
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: 15 * time.Second,
	}
	// A hung request is retried after 45 s instead of holding a fetch slot for minutes.
	f.client = &http.Client{Transport: uaTransport{tr}, Timeout: 45 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return errors.New("too many redirects")
			}
			return f.checkHost(req.URL)
		}}
	return f
}

// userAgent names the server on every upstream request. Torrentio's resolve links answer Go's
// default "Go-http-client" with 403 (measured 2026-11-28), and redirects keep the header.
const userAgent = "marquee-server"

type uaTransport struct{ rt http.RoundTripper }

func (t uaTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("User-Agent") == "" {
		r = r.Clone(r.Context())
		r.Header.Set("User-Agent", userAgent)
	}
	return t.rt.RoundTrip(r)
}

// limit is the cap for host: the longest matching suffix in limits, else conns.
func (f *Fetcher) limit(host string) int {
	best, n := "", f.conns
	for suf, v := range f.limits {
		if (host == suf || strings.HasSuffix(host, "."+suf)) && len(suf) > len(best) {
			best, n = suf, v
		}
	}
	if n < 1 {
		n = 1
	}
	return n
}

// sem is the slot pool for host. Hosts under one SCRUB_HOST_LIMITS suffix share a pool,
// so all of Real-Debrid's download hosts together stay under its cap.
func (f *Fetcher) sem(host string) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	pool, best := host, ""
	for suf := range f.limits { // the longest matching suffix, as in limit
		if (host == suf || strings.HasSuffix(host, "."+suf)) && len(suf) > len(best) {
			pool, best = suf, suf
		}
	}
	s, ok := f.sems[pool]
	if !ok {
		s = make(chan struct{}, f.limit(host))
		f.sems[pool] = s
	}
	return s
}

func hostMatches(host string, list []string) bool {
	for _, s := range list {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && (host == s || strings.HasSuffix(host, "."+s)) {
			return true
		}
	}
	return false
}

// checkHost refuses URLs that would make the server fetch from inside the LAN on a client's behalf,
// unless the host is one the server itself is configured to use.
func (f *Fetcher) checkHost(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme %q not allowed", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if hostMatches(host, f.allowPriv) {
		return nil
	}
	for _, h := range f.lan {
		if host == h {
			return nil
		}
	}
	if len(f.allow) > 0 && !hostMatches(host, f.allow) {
		return fmt.Errorf("host %s not in SCRUB_ALLOW_HOSTS", host)
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", host, err)
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return fmt.Errorf("host %s is a private address", host)
		}
	}
	return nil
}

// Resolve follows redirects with a small range read (never 0-0: Real-Debrid's server hangs on it)
// and returns the final URL and the file size.
// Resolve also returns the file's name for the admin page (fileName), or "".
func (f *Fetcher) Resolve(ctx context.Context, raw string) (*url.URL, int64, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, 0, "", noURL(err)
	}
	if err := f.checkHost(u); err != nil {
		return nil, 0, "", err
	}
	// Network errors (Real-Debrid resets) are retried like Get; a wrong status is not.
	var resp *http.Response
	s := f.sem(u.Hostname())
	for try := 0; ; try++ {
		req, _ := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
		req.Header.Set("Range", "bytes=0-1023")
		select {
		case s <- struct{}{}:
		case <-ctx.Done():
			return nil, 0, "", ctx.Err()
		}
		resp, err = f.client.Do(req)
		<-s
		if err == nil {
			break
		}
		if try == 5 || ctx.Err() != nil {
			return nil, 0, "", noURL(err)
		}
		f.log.Info("scrub resolve retry", "host", u.Hostname(), "try", try+1, "err", noURL(err))
		select {
		case <-time.After(time.Duration(1<<try) * time.Second):
		case <-ctx.Done():
			return nil, 0, "", ctx.Err()
		}
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusPartialContent {
		return nil, 0, "", fmt.Errorf("upstream status %d (no range support?)", resp.StatusCode)
	}
	cr := resp.Header.Get("Content-Range")
	i := strings.LastIndexByte(cr, '/')
	size, err := strconv.ParseInt(cr[i+1:], 10, 64)
	if i < 0 || err != nil || size <= 0 {
		return nil, 0, "", fmt.Errorf("bad Content-Range %q", cr)
	}
	return resp.Request.URL, size, fileName(resp), nil
}

// Get reads bytes a..b inclusive, waiting for a slot on the host, retrying with backoff
// (1, 2, 4 ... 30 s). Resets are normal on Real-Debrid; the retries cover them.
func (f *Fetcher) Get(ctx context.Context, u *url.URL, a, b int64) ([]byte, error) {
	s := f.sem(u.Hostname())
	var last error
	for try := 0; try < 8; try++ {
		select {
		case s <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		data, err := f.get(ctx, u, a, b)
		<-s
		if err == nil {
			return data, nil
		}
		last = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		wait := time.Duration(1<<try) * time.Second
		if wait > 30*time.Second {
			wait = 30 * time.Second
		}
		f.log.Info("scrub range retry", "host", u.Hostname(), "try", try+1, "err", err)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("range %d-%d from %s: %w", a, b, u.Hostname(), last)
}

func (f *Fetcher) get(ctx context.Context, u *url.URL, a, b int64) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", a, b))
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, noURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	want := b - a + 1
	data, err := io.ReadAll(io.LimitReader(resp.Body, want))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != want {
		return nil, fmt.Errorf("short read %d of %d", len(data), want)
	}
	countRead(ctx, len(data))
	return data, nil
}

// element reads one whole element starting at off.
func (f *Fetcher) element(ctx context.Context, u *url.URL, off int64) ([]byte, error) {
	h, err := f.Get(ctx, u, off, off+15)
	if err != nil {
		return nil, err
	}
	_, q, err := readID(h, 0)
	if err != nil {
		return nil, err
	}
	s, q, err := readSize(h, q)
	if err != nil || s < 0 {
		return nil, fmt.Errorf("element at %d has no size", off)
	}
	if s > 64<<20 {
		return nil, fmt.Errorf("element at %d is %d bytes", off, s)
	}
	return f.Get(ctx, u, off, off+int64(q)+s-1)
}

// ReadIndex reads the keyframe index of a remote file: the header, Info, Tracks and Cues of
// an MKV, or the moov box of an MP4.
func (f *Fetcher) ReadIndex(ctx context.Context, u *url.URL, size int64) (*Index, error) {
	n := int64(1 << 20)
	if n > size {
		n = size
	}
	head, err := f.Get(ctx, u, 0, n-1)
	if err != nil {
		return nil, err
	}
	if isMP4(head) {
		return f.readMP4Index(ctx, u, size, head)
	}
	if len(head) < 4 || binary.BigEndian.Uint32(head) != idEBML {
		return nil, fmt.Errorf("%w: not an MKV or MP4 file", ErrUnsupported)
	}
	ebmlEnd, segData, seek, err := headLayout(head)
	if err != nil {
		return nil, err
	}
	ix := &Index{Kind: "mkv", Size: size, Head: append([]byte(nil), head[:ebmlEnd]...), SegData: int64(segData)}
	if ix.Info, err = f.element(ctx, u, seek[idInfo]); err != nil {
		return nil, err
	}
	if ix.Tracks, err = f.element(ctx, u, seek[idTracks]); err != nil {
		return nil, err
	}
	cues, err := f.element(ctx, u, seek[idCues])
	if err != nil {
		return nil, err
	}
	scale, dur, err := parseInfo(ix.Info)
	if err != nil {
		return nil, err
	}
	ix.DurationS = dur
	if err := parseTracks(ix.Tracks, ix); err != nil {
		return nil, err
	}
	if ix.Cues, err = parseCues(cues, scale, ix.Video); err != nil {
		return nil, err
	}
	return ix, nil
}

// noURL drops the URL from a client error: stream URLs carry tokens and are never logged.
func noURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}
