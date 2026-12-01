package scrub

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// Decoder turns a thin MKV (or an MP4's thin Annex-B stream) into one JPEG per cluster, in order, in one ffmpeg run.
type Decoder struct {
	FFmpeg string // path to jellyfin-ffmpeg
	Device string // VAAPI render node
	VAAPI  bool   // from the start-up probe
	Width  int
}

func (d *Decoder) height(ix *Index) int {
	if ix.Width <= 0 || ix.Height <= 0 {
		return d.Width * 9 / 16 &^ 1
	}
	h := (d.Width*ix.Height + ix.Width/2) / ix.Width
	h = (h + 1) &^ 1
	if h < 2 {
		h = 2
	}
	return h
}

// Decode writes outDir/00001.jpg ... one per cluster of thin. When the GPU
// cannot decode the file (a codec or profile VA-API lacks), it decodes the
// same frames on the CPU instead; it reports which one did the work.
func (d *Decoder) Decode(ctx context.Context, ix *Index, thin, outDir string, tryGPU bool) (gpu bool, err error) {
	if d.VAAPI && tryGPU {
		gerr := d.run(ctx, ix, thin, outDir, true)
		if gerr == nil || ctx.Err() != nil {
			return true, gerr
		}
		if cerr := d.run(ctx, ix, thin, outDir, false); cerr != nil {
			return false, fmt.Errorf("GPU: %v; CPU: %w", gerr, cerr)
		}
		return false, &gpuFallback{codec: ix.Codec, err: gerr}
	}
	return false, d.run(ctx, ix, thin, outDir, false)
}

// gpuFallback is not a failure: the CPU made the pictures after the GPU could
// not. It carries why, for the log.
type gpuFallback struct {
	codec string
	err   error
}

func (g *gpuFallback) Error() string { return "GPU could not decode " + g.codec + ": " + g.err.Error() }

func (d *Decoder) run(ctx context.Context, ix *Index, thin, outDir string, vaapi bool) error {
	h := strconv.Itoa(d.height(ix))
	w := strconv.Itoa(d.Width)
	var in []string // an MP4's thin file is a raw elementary stream: name its format
	if ix.Kind == "mp4" {
		in = []string{"-f", ix.Codec}
	}
	var args []string
	if vaapi {
		vf := "scale_vaapi=w=" + w + ":h=" + h + ":format=nv12"
		if ix.HDR {
			vf = "scale_vaapi=w=" + w + ":h=" + h + ":format=p010,tonemap_vaapi=format=nv12:t=bt709:m=bt709:p=bt709"
		}
		args = []string{"-v", "error", "-init_hw_device", "vaapi=va:" + d.Device, "-filter_hw_device", "va",
			"-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi"}
		args = append(append(args, in...), "-i", thin, "-map", "0:v:0", "-an", "-sn",
			"-fps_mode", "passthrough", "-vf", vf, "-c:v", "mjpeg_vaapi", "-global_quality", "85")
	} else {
		vf := "scale=" + w + ":" + h + ":flags=bilinear,format=yuvj420p"
		if ix.HDR {
			// jellyfin-ffmpeg's CPU tone map; colours follow the VAAPI path closely enough for scrubbing
			vf = "scale=" + w + ":" + h + ":flags=bilinear,format=yuv420p10le,tonemapx=tonemap=bt2390:t=bt709:m=bt709:p=bt709:format=yuv420p,format=yuvj420p"
		}
		args = append(append([]string{"-v", "error", "-threads", "2"}, in...), "-i", thin, "-map", "0:v:0", "-an", "-sn",
			"-fps_mode", "passthrough", "-vf", vf, "-q:v", "4")
	}
	args = append(args, "-y", filepath.Join(outDir, "%05d.jpg"))
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.FFmpeg, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.Bytes()
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		return fmt.Errorf("ffmpeg: %v: %s", err, msg)
	}
	return nil
}
