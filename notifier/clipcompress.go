package notifier

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// errFFmpegMissing is returned when ffmpeg can't be found in PATH
var errFFmpegMissing = errors.New("ffmpeg not found in PATH")

// clipAudioKbps is the audio bitrate used when re-encoding clips
const clipAudioKbps = 48

// clipMinVideoKbps is the lowest video bitrate worth sending. Below this the
// clip is too long to fit the size limit at a watchable quality
const clipMinVideoKbps = 100

// clipCompressTimeout bounds how long a single ffmpeg run may take
const clipCompressTimeout = 90 * time.Second

var ffmpegDurationRe = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+(?:\.\d+)?)`)

// compressClip re-encodes an MP4 clip with ffmpeg so that it fits under limit
// bytes. Bitrate is calculated from the clip duration, and resolution is
// lowered as the bitrate drops. Returns the smaller clip, or an error if
// ffmpeg is missing, fails, or the clip can't be made small enough.
func compressClip(data []byte, limit int) ([]byte, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, errFFmpegMissing
	}

	dir, err := os.MkdirTemp("", "frigate-notify-clip-")
	if err != nil {
		return nil, fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	input := filepath.Join(dir, "in.mp4")
	output := filepath.Join(dir, "out.mp4")
	if err := os.WriteFile(input, data, 0o600); err != nil {
		return nil, fmt.Errorf("writing clip: %w", err)
	}

	duration, err := clipDuration(ffmpeg, input)
	if err != nil {
		return nil, err
	}

	// Aim slightly under the limit to leave room for container overhead and
	// bitrate overshoot. Retry once with a lower target if the first try is
	// still too big
	for _, headroom := range []float64{0.90, 0.75} {
		totalKbps := float64(limit) * 8 / 1000 * headroom / duration
		videoKbps := int(totalKbps) - clipAudioKbps
		if videoKbps < clipMinVideoKbps {
			return nil, fmt.Errorf("clip is too long (%.0fs) to fit in %d bytes", duration, limit)
		}

		if err := encodeClip(ffmpeg, input, output, videoKbps); err != nil {
			return nil, err
		}
		out, err := os.ReadFile(output)
		if err != nil {
			return nil, fmt.Errorf("reading compressed clip: %w", err)
		}
		if len(out) <= limit {
			return out, nil
		}
	}
	return nil, fmt.Errorf("compressed clip is still larger than %d bytes", limit)
}

// clipDuration reads the clip duration in seconds from ffmpeg's input info
func clipDuration(ffmpeg string, input string) (float64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// ffmpeg exits non-zero when given no output, but still prints input info
	out, _ := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-i", input).CombinedOutput()
	m := ffmpegDurationRe.FindSubmatch(out)
	if m == nil {
		return 0, errors.New("could not read clip duration")
	}
	h, _ := strconv.ParseFloat(string(m[1]), 64)
	min, _ := strconv.ParseFloat(string(m[2]), 64)
	sec, _ := strconv.ParseFloat(string(m[3]), 64)
	duration := h*3600 + min*60 + sec
	if duration <= 0 {
		return 0, errors.New("clip has no duration")
	}
	return duration, nil
}

// clipMaxHeight picks an output height suited to the video bitrate
func clipMaxHeight(videoKbps int) int {
	switch {
	case videoKbps >= 2500:
		return 1080
	case videoKbps >= 1000:
		return 720
	case videoKbps >= 450:
		return 480
	default:
		return 360
	}
}

// encodeClip runs ffmpeg to re-encode input to H.264/AAC at the given video bitrate
func encodeClip(ffmpeg string, input string, output string, videoKbps int) error {
	ctx, cancel := context.WithTimeout(context.Background(), clipCompressTimeout)
	defer cancel()

	height := clipMaxHeight(videoKbps)
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", input,
		"-map", "0:v:0", "-map", "0:a:0?",
		"-c:v", "libx264", "-preset", "veryfast",
		"-b:v", fmt.Sprintf("%dk", videoKbps),
		"-maxrate", fmt.Sprintf("%dk", videoKbps),
		"-bufsize", fmt.Sprintf("%dk", videoKbps*2),
		// Never upscale; keep width even for H.264
		"-vf", fmt.Sprintf("scale=-2:'trunc(min(%d,ih)/2)*2'", height),
		"-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", clipAudioKbps), "-ac", "1",
		"-movflags", "+faststart",
		output,
	}
	out, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("ffmpeg timed out after %s", clipCompressTimeout)
		}
		return fmt.Errorf("ffmpeg failed: %v: %s", err, lastLine(out))
	}
	return nil
}

// lastLine returns the last non-empty line of output, for error messages
func lastLine(out []byte) string {
	lines := regexp.MustCompile(`\r?\n`).Split(string(out), -1)
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i] != "" {
			return lines[i]
		}
	}
	return ""
}
