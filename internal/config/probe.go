package config

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Probe is what the start-up probes found.
type Probe struct {
	FFmpeg  string // path to ffmpeg, empty if none found
	HWAccel string // "vaapi" or "none": what scrub will actually use
	GPU     string // the VA-API driver's name, when vainfo can tell
}

var ffmpegCandidates = []string{"/usr/lib/jellyfin-ffmpeg/ffmpeg", "ffmpeg"}

// RunProbes finds ffmpeg and decides whether VAAPI works. It logs the result.
func RunProbes(ctx context.Context, c Config, log *slog.Logger) Probe {
	p := Probe{HWAccel: "none"}

	cands := ffmpegCandidates
	if c.FFmpegPath != "" {
		cands = []string{c.FFmpegPath}
	}
	for _, cand := range cands {
		if path, err := exec.LookPath(cand); err == nil {
			p.FFmpeg = path
			break
		}
	}
	if p.FFmpeg == "" {
		log.Warn("ffmpeg not found; scrub pictures unavailable", "hwaccel", p.HWAccel)
		return p
	}

	if c.ScrubHWAccel != "none" {
		if err := probeVAAPI(ctx, p.FFmpeg, c.ScrubDevice); err != nil {
			level := slog.LevelInfo
			if c.ScrubHWAccel == "vaapi" {
				level = slog.LevelWarn // asked for explicitly
			}
			log.Log(ctx, level, "vaapi probe failed", "device", c.ScrubDevice, "err", err)
		} else {
			p.HWAccel = "vaapi"
		}
	}

	log.Info("probe", "ffmpeg", p.FFmpeg, "hwaccel", p.HWAccel)
	if vainfo := vainfoNear(p.FFmpeg); vainfo != "" && p.HWAccel == "vaapi" {
		p.GPU = logVainfo(ctx, log, vainfo, c.ScrubDevice)
	}
	return p
}

// probeVAAPI opens the render device through ffmpeg and filters one
// generated frame on the GPU: the same path scrub will use.
func probeVAAPI(ctx context.Context, ffmpeg, device string) error {
	if _, err := os.Stat(device); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error",
		"-init_hw_device", "vaapi=va:"+device, "-filter_hw_device", "va",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:d=0.1",
		"-vf", "format=nv12,hwupload", "-frames:v", "1", "-f", "null", "-").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return &probeError{err, msg}
	}
	return nil
}

type probeError struct {
	err error
	out string
}

func (e *probeError) Error() string { return e.err.Error() + ": " + e.out }

func vainfoNear(ffmpeg string) string {
	dir := ffmpeg[:strings.LastIndex(ffmpeg, "/")+1]
	if p, err := exec.LookPath(dir + "vainfo"); err == nil {
		return p
	}
	return ""
}

func logVainfo(ctx context.Context, log *slog.Logger, vainfo, device string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, vainfo, "--display", "drm", "--device", device).CombinedOutput()
	if err != nil {
		log.Info("vainfo failed", "err", err)
		return ""
	}
	gpu := ""
	for _, l := range strings.Split(string(out), "\n") {
		if _, v, ok := strings.Cut(l, "Driver version:"); ok {
			log.Info("vainfo", "driver", strings.TrimSpace(l))
			gpu, _, _ = strings.Cut(strings.TrimSpace(v), " - ")
		}
	}
	return gpu
}
