package scrub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bchoor/marquee-server/internal/config"
	"github.com/bchoor/marquee-server/internal/httpapi"
	"github.com/bchoor/marquee-server/internal/mediaserver"
)

const (
	coarseS    = 60  // first pass: one picture a minute
	batchSpots = 120 // fine pass works in batches of this many spots (restart points)
	maxTries   = 3
	failHold   = 10 * time.Minute
	// idleStop pauses a job no TV has asked about for this long. A playing TV
	// asks at least once a minute; a TV that crashed, was force-stopped or lost
	// Wi-Fi never sends its DELETE, and its job must not run on for nobody.
	idleStop = 2 * time.Minute
)

// Service is the scrub engine. It implements httpapi.Scrubber.
type Service struct {
	log      *slog.Logger
	st       store
	fetch    *Fetcher
	dec      *Decoder
	interval int
	width    int
	hwaccel  string
	queueCap int
	streams  bool                 // pictures for streams too
	fine     bool                 // the fine set after the coarse one
	lib      *mediaserver.Library // nil when no Jellyfin/Emby is set

	titleMu sync.Mutex // titles/*.json
	mu      sync.Mutex
	jobs    map[string]*job // queued or running
	waiting []*job          // newest last; workers take from the end
	wake    chan struct{}
}

type job struct {
	key, url string
	cancel   context.CancelFunc // set while running
	paused   bool               // asked to stop by DELETE; the pictures so far are kept
	state    string
	done     int
	total    int
	err      error
	lastAsk  time.Time // the last GET for this key
	kept     bool      // asked for on the admin page: runs to the end with nobody watching
	cpuOnly  bool      // the GPU could not decode this file; only its worker touches this
	live     *live     // the admin page's numbers; set at creation, never replaced
}

// New starts the engine: SCRUB_JOBS workers, and every unfinished job from before a restart queued again.
// lib may be nil; when set, jf-/em- keys use the media server's own pictures first.
func New(ctx context.Context, cfg config.Config, probe config.Probe, lib *mediaserver.Library, log *slog.Logger) (*Service, error) {
	root := filepath.Join(cfg.Data, "scrub")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	var private []string
	for _, srv := range []config.Server{cfg.Jellyfin, cfg.Emby} {
		for _, raw := range []string{srv.URL, srv.PublicURL} {
			if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
				private = append(private, u.Hostname())
			}
		}
	}
	s := &Service{
		log:      log,
		st:       store{root},
		fetch:    NewFetcher(log, cfg.ScrubHostConns, cfg.ScrubHostLimit, cfg.ScrubAllow, private, cfg.ScrubLAN),
		dec:      &Decoder{FFmpeg: probe.FFmpeg, Device: cfg.ScrubDevice, VAAPI: probe.HWAccel == "vaapi", Width: cfg.ScrubWidth},
		interval: cfg.ScrubIntervalS,
		width:    cfg.ScrubWidth,
		hwaccel:  probe.HWAccel,
		queueCap: cfg.ScrubQueue,
		streams:  cfg.ScrubStreams,
		fine:     cfg.ScrubFine,
		lib:      lib,
		jobs:     map[string]*job{},
		wake:     make(chan struct{}, 1),
	}
	n := cfg.ScrubJobs
	if n < 1 {
		n = 1
	}
	// files indexed before unfinished ones were listed under their title: list them now,
	// before any job resumes, so a resumed release can follow another one
	metas, _ := filepath.Glob(filepath.Join(root, "*", "*", "meta.json"))
	for _, p := range metas {
		if m, err := s.st.readMeta(filepath.Base(filepath.Dir(p))); err == nil && m.DurationMs > 0 && m.ReusedFrom == "" &&
			m.State != stFailed && m.State != stConflict {
			s.addTitle(m)
		}
	}
	for i := 0; i < n; i++ {
		go s.worker(ctx)
	}
	go s.reap(ctx)
	for _, key := range s.st.unfinished() {
		if u := s.st.loadURL(key); u != "" {
			s.enqueue(key, u, false)
			log.Info("scrub resume", "key", key)
		}
	}
	return s, nil
}

func (s *Service) Settings() httpapi.ScrubSettings {
	return httpapi.ScrubSettings{IntervalS: s.interval, Width: s.width, HWAccel: s.hwaccel}
}

// enqueue adds a job unless one for key exists. It reports false when the queue is full.
func (s *Service) enqueue(key, rawURL string, checkCap bool) (*job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j, ok := s.jobs[key]; ok {
		if rawURL != "" {
			j.url = rawURL // a fresh link wins; the next try uses it
		}
		if j.state == stQueued { // newest request first: move it to the end
			s.dropWaiting(j)
			s.waiting = append(s.waiting, j)
		}
		return j, true
	}
	if checkCap && s.queueCap > 0 && len(s.waiting) >= s.queueCap {
		return nil, false
	}
	j := &job{key: key, url: rawURL, state: stQueued, lastAsk: time.Now(), live: newLive()}
	s.jobs[key] = j
	s.waiting = append(s.waiting, j)
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return j, true
}

// full says whether a new job for key would be refused, before anything is written for it.
func (s *Service) full(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.jobs[key]
	return !ok && s.queueCap > 0 && len(s.waiting) >= s.queueCap
}

func (s *Service) urlOf(j *job) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return j.url
}

func (s *Service) dropWaiting(j *job) {
	for i, w := range s.waiting {
		if w == j {
			s.waiting = append(s.waiting[:i], s.waiting[i+1:]...)
			return
		}
	}
}

func (s *Service) worker(ctx context.Context) {
	for {
		s.mu.Lock()
		var j *job
		var jctx context.Context
		var cancel context.CancelFunc
		if n := len(s.waiting); n > 0 {
			j = s.waiting[n-1]
			s.waiting = s.waiting[:n-1]
			j.state = stRunning
			jctx, cancel = context.WithCancel(ctx) // set with the dequeue, so DELETE sees one or the other
			j.cancel = cancel
		}
		s.mu.Unlock()
		if j == nil {
			select {
			case <-s.wake:
				continue
			case <-time.After(5 * time.Second):
				continue
			case <-ctx.Done():
				return
			}
		}
		s.runSafe(jctx, j)
		cancel()
		s.mu.Lock()
		delete(s.jobs, j.key)
		if j.paused { // also on shutdown: a paused job must not resume by itself
			s.markPaused(j.key)
		}
		s.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
	}
}

// markPaused records a stopped job as paused: a restart leaves it alone, the next GET resumes it.
// Callers hold s.mu, so a GET cannot queue the key again in between.
func (s *Service) markPaused(key string) {
	if m, err := s.st.readMeta(key); err == nil && m.State != stDone && m.State != stFailed && m.State != stConflict {
		m.State = stPaused
		s.st.writeMeta(m)
		s.log.Info("scrub paused", "key", key)
	}
}

// pauseLocked stops a job and keeps its pictures. Callers hold s.mu.
func (s *Service) pauseLocked(j *job) {
	j.paused = true
	if j.state == stRunning {
		j.cancel() // the worker marks it paused when it stops
	} else {
		s.dropWaiting(j) // queued: never started, and no worker can take it now
		delete(s.jobs, j.key)
		s.markPaused(j.key)
	}
}

// touch notes that a TV asked about key now.
func (s *Service) touch(key string) {
	s.mu.Lock()
	if j := s.jobs[key]; j != nil {
		j.lastAsk = time.Now()
	}
	s.mu.Unlock()
}

// reap pauses jobs nobody has asked about for idleStop; the next GET resumes them.
func (s *Service) reap(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		for _, j := range s.jobs {
			if !j.kept && !j.paused && time.Since(j.lastAsk) > idleStop {
				s.log.Info("scrub nobody watching", "key", j.key)
				s.pauseLocked(j)
			}
		}
		s.mu.Unlock()
	}
}

// ServeCancel answers DELETE /scrub/{fileKey}: it pauses the job and keeps its pictures.
func (s *Service) ServeCancel(w http.ResponseWriter, r *http.Request, key string) {
	if fm, err := s.st.readMeta(key); err == nil && fm.State == stFollow && fm.ReusedFrom != "" {
		key = fm.ReusedFrom // the job this file follows is the one to pause
	}
	s.mu.Lock()
	j := s.jobs[key]
	if j != nil {
		s.pauseLocked(j)
	}
	s.mu.Unlock()
	m, err := s.st.readMeta(key)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown file"}, 0)
		return
	}
	state := m.State
	if j != nil {
		state = stPaused
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": state}, 0)
}

// errFollow ends a job whose file turned out to match another file's unfinished job.
var errFollow = errors.New("follows another file")

// follow decides whether key uses another file's unfinished job and returns that file's key.
// A follower whose leader failed or cannot resume goes back to making its own pictures.
func (s *Service) follow(key string, m *Meta, title string, durMs int64, raw string) string {
	if m != nil && m.State == stFollow && m.ReusedFrom != "" {
		if lm, err := s.st.readMeta(m.ReusedFrom); err == nil && lm.State != stFailed && lm.State != stConflict &&
			(lm.State == stDone || s.running(lm.Key) != nil || s.st.loadURL(lm.Key) != "") {
			return lm.Key
		}
		m.State, m.ReusedFrom = stQueued, ""
		s.st.writeMeta(m)
		return ""
	}
	if title == "" && m != nil {
		title = m.Title
	}
	if durMs <= 0 && m != nil {
		durMs = m.DurationMs
	}
	var created time.Time
	if m != nil {
		created = m.Created
	}
	l := s.leaderFor(title, durMs, key, created)
	if l == nil {
		return ""
	}
	if m == nil {
		m = &Meta{Key: key, Created: time.Now().UTC(), Engine: Engine}
	}
	m.Title, m.DurationMs, m.State, m.ReusedFrom = title, durMs, stFollow, l.Key
	if raw == "" {
		raw = s.st.loadURL(key)
	}
	if s.st.writeMeta(m) != nil {
		return ""
	}
	os.RemoveAll(s.st.work(key))
	os.Remove(s.st.path(key, "partial.bif"))
	if raw != "" {
		s.st.saveURL(key, raw) // so it can make its own pictures if the leader fails
	}
	s.log.Info("scrub follows", "key", key, "leader", l.Key)
	return l.Key
}

// runSafe runs a job so that a panic on a malformed file fails that job, not the server.
func (s *Service) runSafe(ctx context.Context, j *job) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("scrub job panic", "key", j.key, "panic", fmt.Sprint(r))
			if m, err := s.st.readMeta(j.key); err == nil {
				m.State, m.Error, m.Finished = stFailed, "internal error", time.Now().UTC()
				s.st.writeMeta(m)
			}
			os.Remove(filepath.Join(s.st.work(j.key), "job.json"))
		}
	}()
	s.runJob(ctx, j)
}

// runJob makes the pictures for one file, retrying up to maxTries.
func (s *Service) runJob(ctx context.Context, j *job) {
	m, err := s.st.readMeta(j.key)
	if err != nil {
		m = &Meta{Key: j.key, Created: time.Now().UTC()}
	}
	if m.State == stPaused {
		m.Tries = 0 // a pause is not a failed try
	}
	t0 := time.Now()
	for {
		m.State, m.Tries, m.Error = stRunning, m.Tries+1, ""
		m.Engine, m.Width, m.IntervalMs = Engine, s.width, int64(s.interval)*1000
		m.URLHash = urlHash(s.urlOf(j))
		s.st.writeMeta(m)
		err = s.make(ctx, j, m)
		if err == nil {
			m.State, m.Finished = stDone, time.Now().UTC()
			s.st.writeMeta(m)
			os.RemoveAll(s.st.work(j.key))
			os.Remove(s.st.path(j.key, "partial.bif"))
			s.addTitle(m)
			s.log.Info("scrub done", "key", j.key, "host", m.SourceHost, "pictures", m.Count, "seconds", int(time.Since(t0).Seconds()))
			return
		}
		if errors.Is(err, errFollow) {
			m.State, m.Tries = stFollow, 0
			s.st.writeMeta(m)
			os.RemoveAll(s.st.work(j.key))
			os.Remove(s.st.path(j.key, "partial.bif"))
			s.st.saveURL(j.key, s.urlOf(j)) // kept, so it can make its own pictures if the leader fails
			s.log.Info("scrub follows", "key", j.key, "leader", m.ReusedFrom)
			return
		}
		if ctx.Err() != nil {
			return // shutting down: state stays running, the next start resumes it
		}
		m.Error = err.Error()
		s.log.Warn("scrub try failed", "key", j.key, "host", m.SourceHost, "try", m.Tries, "err", err)
		var conflict *sizeConflict
		if errors.As(err, &conflict) || errors.Is(err, ErrNotMKV) || errors.Is(err, ErrUnsupported) || m.Tries >= maxTries {
			m.State, m.Finished = stFailed, time.Now().UTC()
			if conflict != nil {
				m.State = stConflict
			}
			s.st.writeMeta(m)
			os.Remove(filepath.Join(s.st.work(j.key), "job.json")) // may hold a media-server key
			return
		}
		select {
		case <-time.After(time.Duration(m.Tries) * 15 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

type sizeConflict struct{ old, now int64 }

func (e *sizeConflict) Error() string {
	return fmt.Sprintf("size differs from the cached file (%d, now %d)", e.old, e.now)
}

// make runs the coarse pass, then the fine pass in batches. A cue whose JPEG is already in
// work/ is skipped, so a restart carries on where it stopped.
func (s *Service) make(ctx context.Context, j *job, m *Meta) error {
	ctx = withReads(ctx, &j.live.read)
	u, size, name, err := s.fetch.Resolve(ctx, s.urlOf(j))
	if err != nil {
		return err
	}
	m.SourceHost = u.Hostname()
	if name != "" {
		m.Name = name
	}
	if m.Bytes != 0 && m.Bytes != size {
		return &sizeConflict{m.Bytes, size}
	}
	m.Bytes = size
	ix, err := s.fetch.ReadIndex(ctx, u, size)
	if err != nil {
		return err
	}
	m.DurationMs = durationMs(ix)
	if s.reuse(m) { // same title, same length: another file's pictures fit this one
		return nil
	}
	if l := s.leaderFor(m.Title, m.DurationMs, m.Key, m.Created); l != nil {
		m.ReusedFrom = l.Key
		return errFollow
	}
	s.addTitle(m) // listed while unfinished, so another release of this title can follow it
	spots := ix.Spots(float64(s.interval))
	m.Count = len(spots)
	s.st.writeMeta(m)

	work := s.st.work(j.key)
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}
	jpg := func(cue int) string { return filepath.Join(work, fmt.Sprintf("c%06d.jpg", cue)) }

	all := uniqCues(spots, 1)
	s.mu.Lock()
	j.total, j.done = len(all), 0
	for _, c := range all {
		if exists(jpg(c)) {
			j.done++
		}
	}
	s.mu.Unlock()

	step := coarseS / s.interval
	var coarse []int
	if step > 1 {
		coarse = uniqCues(spots, step)
	}
	j.live.set(passStats(m.Passes, all, coarse, s.fine, jpg))
	// run is one pass call; its counts and time go to meta.json after it, also when it fails
	run := func(i int, cues []int) error {
		j.live.enter(i)
		err := s.pass(ctx, j, u, ix, cues, jpg)
		m.Passes = j.live.snapshot()
		s.st.writeMeta(m)
		return err
	}

	fineAt := 0
	if step > 1 {
		fineAt = 1
		if err := run(0, coarse); err != nil {
			return err
		}
		var pics [][]byte
		for i := 0; i < len(spots); i += step {
			b, _ := os.ReadFile(jpg(spots[i]))
			pics = append(pics, b)
		}
		if err := writeBIF(s.st.path(j.key, "partial.bif"), pics, uint32(coarseS*1000)); err != nil {
			return err
		}
		if !s.fine { // only the one-a-minute set: it is the final one
			m.IntervalMs, m.Count = coarseS*1000, len(pics)
			os.Remove(s.st.path(j.key, "partial.bif"))
			return writeBIF(s.st.path(j.key, "index.bif"), pics, uint32(coarseS*1000))
		}
		m.State = stPartial
		s.st.writeMeta(m)
		s.log.Info("scrub coarse ready", "key", j.key, "pictures", len(pics))
	}
	for a := 0; a < len(spots); a += batchSpots {
		b := a + batchSpots
		if b > len(spots) {
			b = len(spots)
		}
		if err := run(fineAt, uniqCues(spots[a:b], 1)); err != nil {
			return err
		}
	}
	pics := make([][]byte, len(spots))
	have := 0
	for i, c := range spots {
		if b, err := os.ReadFile(jpg(c)); err == nil {
			pics[i] = b
			have++
		}
	}
	if have < len(spots)*9/10 {
		return fmt.Errorf("decoded %d of %d pictures", have, len(spots))
	}
	return writeBIF(s.st.path(j.key, "index.bif"), pics, uint32(s.interval*1000))
}

// pass fetches the keyframes of cues that have no JPEG yet, decodes them in one ffmpeg run,
// and saves one JPEG per cue.
func (s *Service) pass(ctx context.Context, j *job, u *url.URL, ix *Index, cues []int, jpg func(int) string) error {
	var todo []int
	for _, c := range cues {
		if !exists(jpg(c)) {
			todo = append(todo, c)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	t0 := j.live.call()
	defer func() { j.live.took(time.Since(t0)) }()
	clusters := make([][]byte, len(todo))
	errs := make([]error, len(todo))
	var wg sync.WaitGroup
	for i, c := range todo {
		wg.Add(1)
		go func(i, c int) { // the fetcher's per-host cap limits how many run at once
			defer wg.Done()
			clusters[i], errs[i] = s.fetch.fetchKeyframe(ctx, u, ix, ix.Cues[c])
			if errs[i] == nil {
				j.live.at(ix.Cues[c].Sec)
			}
		}(i, c)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	got, err := s.decodeSet(ctx, j, ix, todo, clusters, jpg)
	s.mu.Lock()
	j.done += got
	s.mu.Unlock()
	j.live.made(got)
	if err == nil && got < len(todo) {
		s.log.Info("scrub keyframes skipped", "key", j.key, "skipped", len(todo)-got)
	}
	return err
}

// decodeSet decodes the clusters of cues in one ffmpeg run and saves one JPEG per cue.
// Pictures come out in input order, so they map to cues only when none was dropped; when
// some were, it splits the set in halves and decodes each again (the clusters are already
// in memory), until the keyframes that do not decode are found and skipped.
func (s *Service) decodeSet(ctx context.Context, j *job, ix *Index, cues []int, clusters [][]byte, jpg func(int) string) (int, error) {
	dec, err := os.MkdirTemp(s.st.work(j.key), "dec-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dec)
	thin := filepath.Join(dec, "thin.mkv")
	if ix.Kind == "mp4" {
		thin = filepath.Join(dec, "thin."+ix.Codec)
	}
	if err := writeThin(thin, ix, clusters); err != nil {
		return 0, err
	}
	_, derr := s.dec.Decode(ctx, ix, thin, dec, !j.cpuOnly)
	var fb *gpuFallback
	if errors.As(derr, &fb) {
		// the CPU made them; the rest of this file skips the GPU
		s.log.Info("scrub on CPU", "key", j.key, "codec", fb.codec, "why", fb.err.Error())
		j.cpuOnly, derr = true, nil
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	outs, _ := filepath.Glob(filepath.Join(dec, "*.jpg"))
	if derr == nil && len(outs) == len(cues) {
		for i, c := range cues {
			if err := os.Rename(filepath.Join(dec, fmt.Sprintf("%05d.jpg", i+1)), jpg(c)); err != nil {
				return i, err
			}
		}
		return len(cues), nil
	}
	if len(cues) <= 1 {
		if derr != nil {
			return 0, derr
		}
		return 0, nil // this keyframe does not decode; the BIF repeats the picture before it
	}
	if derr != nil && len(outs) == 0 {
		return 0, derr // the decoder itself is failing, not one keyframe
	}
	h := len(cues) / 2
	a, err := s.decodeSet(ctx, j, ix, cues[:h], clusters[:h], jpg)
	if err != nil {
		return a, err
	}
	b, err := s.decodeSet(ctx, j, ix, cues[h:], clusters[h:], jpg)
	return a + b, err
}

// uniqCues returns the distinct cues of every step-th spot, in file order.
func uniqCues(spots []int, step int) []int {
	seen := map[int]bool{}
	var out []int
	for i := 0; i < len(spots); i += step {
		if c := spots[i]; !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	sort.Ints(out)
	return out
}

// ---- HTTP ----

func writeJSON(w http.ResponseWriter, code int, v any, retryAfter int) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

type status struct {
	State string `json:"state"`
	Done  int    `json:"done"`
	Total int    `json:"total"`
	Queue int    `json:"queue"`
}

func (s *Service) statusOf(j *job) status {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := 0
	for i := len(s.waiting) - 1; i >= 0; i-- {
		if s.waiting[i] == j {
			break
		}
		q++
	}
	if j.state != stQueued {
		q = 0
	}
	return status{State: j.state, Done: j.done, Total: j.total, Queue: q}
}

func (s *Service) running(key string) *job {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs[key]
}

// ServeBIF answers GET /scrub/{fileKey}.bif (spec 3.6).
func (s *Service) ServeBIF(w http.ResponseWriter, r *http.Request, key string) {
	defer s.touch(key)
	q := r.URL.Query()
	m, _ := s.st.readMeta(key)
	final := s.st.path(key, "index.bif")
	raw := strings.TrimSpace(q.Get("url"))
	library := s.lib != nil && (strings.HasPrefix(key, "jf-") || strings.HasPrefix(key, "em-"))
	title := q.Get("title")
	if !titleRE.MatchString(title) {
		title = ""
	}
	durMs, _ := strconv.ParseInt(q.Get("durationMs"), 10, 64)

	if !library && !s.streams && !exists(final) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "pictures for streams are off"}, 0)
		return
	}

	// A library video: the media server's own pictures first (Jellyfin trickplay, Emby BIF).
	if library && !exists(final) {
		b, err := s.lib.BIF(r.Context(), key, s.width)
		if err == nil {
			w.Header().Set("Cache-Control", "public, max-age=86400")
			w.Header().Set("X-Scrub-Final", "1")
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.Write(b)
			return
		}
		if !errors.Is(err, mediaserver.ErrNoPictures) {
			s.log.Info("scrub library pictures unavailable", "key", key, "err", noURL(err))
		}
	}

	if durMs <= 0 && m != nil {
		durMs = m.DurationMs // known from an earlier index read
	}
	if title == "" && m != nil {
		title = m.Title
	}
	// Same title, same length as a file that is done: no job, its pictures are used.
	if !exists(final) && title != "" && s.running(key) == nil && s.reuseNow(key, title, durMs) {
		m, _ = s.st.readMeta(key)
	}

	if !exists(final) && s.running(key) == nil {
		if leader := s.follow(key, m, title, durMs, raw); leader != "" {
			r2 := r.Clone(r.Context())
			q2 := r2.URL.Query()
			q2.Del("url")
			q2.Del("title")
			q2.Del("durationMs")
			r2.URL.RawQuery = q2.Encode()
			s.ServeBIF(w, r2, leader)
			return
		}
	}

	if exists(final) && m != nil {
		if m.Engine < Engine && raw != "" { // older recipe: serve it, rebuild in the background
			os.Rename(final, s.st.path(key, "partial.bif"))
			s.enqueue(key, raw, true)
		} else {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			w.Header().Set("ETag", fmt.Sprintf(`"%s-e%d"`, key, m.Engine))
			w.Header().Set("X-Scrub-Final", "1")
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeFile(w, r, final)
			return
		}
	}

	if j := s.running(key); j != nil {
		if raw != "" && s.urlOf(j) != raw { // a fresh link for a job in flight; the worker owns meta.json
			s.enqueue(key, raw, false)
			s.st.saveURL(key, raw)
		}
		s.answerRunning(w, r, key, j)
		return
	}
	// make=0: a client that makes the pictures itself only asks whether they exist; nothing is started
	if q.Get("make") == "0" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no pictures yet"}, 0)
		return
	}
	if m != nil {
		switch m.State {
		case stConflict:
			if raw == "" || q.Get("retry") != "1" {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "size differs from the cached file"}, 0)
				return
			}
			m.Bytes = 0 // asked to start over with this file
		case stFailed:
			newLink := raw != "" && urlHash(raw) != m.URLHash
			if left := failHold - time.Since(m.Finished); left > 0 && q.Get("retry") != "1" && !newLink {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": m.Error, "retryAfterS": int(left.Seconds())}, int(left.Seconds()))
				return
			}
		}
		if m.State == stFailed || m.State == stConflict {
			m.Tries, m.State = 0, stQueued
			s.st.writeMeta(m)
		}
	}
	if raw == "" {
		raw = s.st.loadURL(key)
	}
	if raw == "" && library { // no pictures on the server: make them from its direct stream
		if src, _, err := s.lib.Source(r.Context(), key); err == nil {
			raw = src
		} else {
			s.log.Info("scrub library source unavailable", "key", key, "err", noURL(err))
		}
	}
	if raw == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown file; send url"}, 0)
		return
	}
	pu, err := url.Parse(raw)
	if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url must be http or https"}, 0)
		return
	}
	created := m == nil
	if s.full(key) { // refuse before writing anything, so a 429 leaves no folder behind
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "busy"}, 60)
		return
	}
	if m == nil || m.URLHash != urlHash(raw) || (title != "" && m.Title != title) {
		if m == nil {
			m = &Meta{Key: key, State: stQueued, Created: time.Now().UTC(), Engine: Engine}
		}
		m.SourceHost, m.URLHash = pu.Hostname(), urlHash(raw)
		if title != "" {
			m.Title = title
		}
		if err := s.st.writeMeta(m); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write data folder"}, 0)
			return
		}
	}
	if err := s.st.saveURL(key, raw); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "cannot write data folder"}, 0)
		return
	}
	j, ok := s.enqueue(key, raw, true)
	if !ok {
		if created { // filled up since the check: leave nothing behind
			os.RemoveAll(s.st.dir(key))
		}
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "busy"}, 60)
		return
	}
	s.log.Info("scrub queued", "key", key, "host", pu.Hostname())
	s.answerRunning(w, r, key, j)
}

func (s *Service) answerRunning(w http.ResponseWriter, r *http.Request, key string, j *job) {
	partial := s.st.path(key, "partial.bif")
	if r.URL.Query().Get("partial") == "1" && exists(partial) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Scrub-Final", "0")
		w.Header().Set("Retry-After", "30")
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeFile(w, r, partial)
		return
	}
	writeJSON(w, http.StatusAccepted, s.statusOf(j), 5)
}

// ServeStatus answers GET /scrub/{fileKey}.json; it never starts a job.
func (s *Service) ServeStatus(w http.ResponseWriter, r *http.Request, key string) {
	s.touch(key)
	if j := s.running(key); j != nil {
		writeJSON(w, http.StatusOK, s.statusOf(j), 0)
		return
	}
	m, err := s.st.readMeta(key)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown file"}, 0)
		return
	}
	out := map[string]any{"state": m.State, "count": m.Count, "bytes": m.Bytes, "engine": m.Engine, "tries": m.Tries}
	if m.Error != "" {
		out["error"] = m.Error
	}
	writeJSON(w, http.StatusOK, out, 0)
}

// passStats lists a job's passes with the pictures already on disk counted done,
// and the time each took on earlier runs. With no coarse set, the set is made in one pass.
func passStats(old []PassStat, all, coarse []int, fine bool, jpg func(int) string) []PassStat {
	took := map[string]int64{}
	for _, p := range old {
		took[p.Name] = p.TookMs
	}
	in := map[int]bool{}
	for _, c := range coarse {
		in[c] = true
	}
	var ps []PassStat
	if len(coarse) > 0 {
		ps = append(ps, PassStat{Name: "coarse", Total: len(coarse)})
		if fine {
			ps = append(ps, PassStat{Name: "fine", Total: len(all) - len(coarse)})
		}
	} else {
		ps = append(ps, PassStat{Name: "all", Total: len(all)})
	}
	for _, c := range all {
		if !exists(jpg(c)) {
			continue
		}
		switch {
		case len(coarse) == 0:
			ps[0].Done++
		case in[c]:
			ps[0].Done++
		case fine:
			ps[1].Done++
		}
	}
	for i := range ps {
		ps[i].TookMs = took[ps[i].Name]
	}
	return ps
}
