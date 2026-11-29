package scrub

import (
	"context"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// What the admin page's job panel shows while a job runs: each pass's count and
// time, the read and decode speeds over the last few seconds, and where in the
// film the last keyframe came from. Pass counts and times are also kept in
// meta.json, so a stopped job keeps them.

const speedWindow = 10 * time.Second

// PassStat is one pass of a job: the one-a-minute set or the fine set.
type PassStat struct {
	Name   string `json:"name"` // coarse | fine | all (a set made in one pass)
	Done   int    `json:"done"`
	Total  int    `json:"total"`
	TookMs int64  `json:"tookMs"` // time spent in this pass, over every run
}

type sample struct {
	t time.Time
	n int64
}

// meter sums what was added in the last speedWindow.
type meter struct {
	mu    sync.Mutex
	since time.Time
	ev    []sample
}

func (m *meter) add(n int64) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.since.IsZero() {
		m.since = now
	}
	m.ev = append(m.ev, sample{now, n})
	i := 0
	for i < len(m.ev) && now.Sub(m.ev[i].t) > speedWindow {
		i++
	}
	m.ev = m.ev[i:]
}

// rate is per second over the window (or since the first sample, when sooner).
func (m *meter) rate() float64 {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum int64
	for _, e := range m.ev {
		if now.Sub(e.t) <= speedWindow {
			sum += e.n
		}
	}
	span := speedWindow
	if d := now.Sub(m.since); d < span {
		span = d
	}
	if span < time.Second {
		span = time.Second
	}
	return float64(sum) / span.Seconds()
}

// live is a running job's numbers. Its own lock, so the admin page never waits on the queue.
type live struct {
	read, pics meter

	mu       sync.Mutex
	passes   []PassStat
	cur      int       // index in passes of the pass running now, -1 when none
	runAt    time.Time // when this run entered the current pass
	runDone0 int       // its done count then
	fetched  int       // keyframes read since then: they lead the decoded count, so the pace shows sooner
	callAt   time.Time // when the pass call now running started, zero when none
	posS     float64   // film time of the last keyframe read
}

func newLive() *live { return &live{cur: -1} }

func (l *live) set(p []PassStat) {
	l.mu.Lock()
	l.passes, l.cur = p, -1
	l.mu.Unlock()
}

// enter marks pass i as the one running; entering the same pass again keeps its run start.
func (l *live) enter(i int) {
	l.mu.Lock()
	if l.cur != i && i < len(l.passes) {
		l.cur, l.runAt, l.runDone0, l.fetched = i, time.Now(), l.passes[i].Done, 0
	}
	l.mu.Unlock()
}

func (l *live) made(n int) {
	l.pics.add(int64(n))
	l.mu.Lock()
	if l.cur >= 0 {
		l.passes[l.cur].Done += n
	}
	l.mu.Unlock()
}

// call marks the start of a pass call; took ends it and adds its time to the pass.
func (l *live) call() time.Time {
	now := time.Now()
	l.mu.Lock()
	l.callAt = now
	l.mu.Unlock()
	return now
}

func (l *live) took(d time.Duration) {
	l.mu.Lock()
	if l.cur >= 0 {
		l.passes[l.cur].TookMs += d.Milliseconds()
	}
	l.callAt = time.Time{}
	l.mu.Unlock()
}

// at notes a keyframe read, and where in the film it is.
func (l *live) at(sec float64) {
	l.mu.Lock()
	l.posS = sec
	l.fetched++
	l.mu.Unlock()
}

// snapshot is a copy of the passes, for meta.json and the admin page.
func (l *live) snapshot() []PassStat {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]PassStat(nil), l.passes...)
}

// view is snapshot with the running pass's time so far included, for the admin page.
func (l *live) view() []PassStat {
	l.mu.Lock()
	defer l.mu.Unlock()
	p := append([]PassStat(nil), l.passes...)
	if l.cur >= 0 && !l.callAt.IsZero() {
		p[l.cur].TookMs += time.Since(l.callAt).Milliseconds()
	}
	return p
}

// eta is the seconds left in the current pass at this run's pace, or -1 when unknown.
func (l *live) eta() (cur int, etaS int, posS float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cur < 0 {
		return -1, -1, l.posS
	}
	p := l.passes[l.cur]
	read, el := max(l.fetched, p.Done-l.runDone0), time.Since(l.runAt).Seconds()
	if read <= 0 || el <= 0 {
		return l.cur, -1, l.posS
	}
	left := max(p.Total-l.runDone0-read, 0)
	return l.cur, int(float64(left) / (float64(read) / el)), l.posS
}

// ctx carries the job's byte meter to the fetcher, which counts every range it reads.
type readKey struct{}

func withReads(ctx context.Context, m *meter) context.Context {
	return context.WithValue(ctx, readKey{}, m)
}

func countRead(ctx context.Context, n int) {
	if m, ok := ctx.Value(readKey{}).(*meter); ok {
		m.add(int64(n))
	}
}

var videoExt = map[string]bool{".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".ts": true, ".webm": true, ".mov": true}

// fileName is what the admin page calls a stream: the upstream's Content-Disposition
// name, else the last path segment when it is a video file name. Never the URL: a
// path segment that is not a file name may be a token.
func fileName(resp *http.Response) string {
	if _, p, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil {
		if n := path.Base(strings.ReplaceAll(p["filename"], `\`, "/")); n != "" && n != "." && n != "/" {
			return n
		}
	}
	seg := path.Base(resp.Request.URL.EscapedPath())
	if n, err := url.PathUnescape(seg); err == nil && videoExt[strings.ToLower(path.Ext(n))] {
		return n
	}
	return ""
}
