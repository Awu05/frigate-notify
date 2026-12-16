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
	"strings"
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

var (
	ffmpegDurationRe   = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+(?:\.\d+)?)`)
	ffmpegVideoCodecRe = regexp.MustCompile(`Stream #\d+:\d+[^\n]*?: Video: (\w+)`)
	ffmpegAudioCodecRe = regexp.MustCompile(`Stream #\d+:\d+[^\n]*?: Audio: (\w+)`)
)

// clipInfo describes a clip as reported by ffmpeg
type clipInfo struct {
	duration   float64 // seconds
	videoCodec string
	audioCodec string // empty if the clip has no audio
}

// playable reports whether the clip plays inline in Discord / browsers
// (H.264 video with AAC or no audio)
func (c clipInfo) playable() bool {
	return c.videoCodec == "h264" && (c.audioCodec == "" || c.audioCodec == "aac")
}

// prepareClip returns a version of an MP4 clip that fits under limit bytes and
// plays inline in Discord. Clips that already fit and use H.264/AAC are
// returned unchanged. Otherwise the clip is re-encoded with ffmpeg: the bitrate
// is calculated from the clip duration, and resolution is lowered as the
// bitrate drops. reencoded reports whether ffmpeg produced the result.
func prepareClip(data []byte, limit int) (out []byte, reencoded bool, err error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		if len(data) <= limit {
			// Can't check the codec, but the clip fits, so send it as-is
			return data, false, nil
		}
		return nil, false, errFFmpegMissing
	}

	dir, err := os.MkdirTemp("", "frigate-notify-clip-")
	if err != nil {
		return nil, false, fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	input := filepath.Join(dir, "in.mp4")
	output := filepath.Join(dir, "out.mp4")
	if err := os.WriteFile(input, data, 0o600); err != nil {
		return nil, false, fmt.Errorf("writing clip: %w", err)
	}

	info, err := probeClip(ffmpeg, input)
	if err != nil {
		return nil, false, err
	}
	if len(data) <= limit && info.playable() {
		return data, false, nil
	}

	// Don't raise the bitrate far above the source's when only converting the
	// codec. H.264 needs somewhat more bitrate than H.265 for the same quality
	sourceKbps := float64(len(data)) * 8 / 1000 / info.duration
	maxVideoKbps := max(int(sourceKbps*1.5)-clipAudioKbps, clipMinVideoKbps)

	// Aim slightly under the limit to leave room for container overhead and
	// bitrate overshoot. Retry once with a lower target if the first try is
	// still too big
	for _, headroom := range []float64{0.90, 0.75} {
		totalKbps := float64(limit) * 8 / 1000 * headroom / info.duration
		budgetKbps := int(totalKbps) - clipAudioKbps
		if budgetKbps < clipMinVideoKbps {
			return nil, false, fmt.Errorf("clip is too long (%.0fs) to fit in %d bytes", info.duration, limit)
		}
		videoKbps := min(budgetKbps, maxVideoKbps)

		if err := encodeClip(ffmpeg, input, output, videoKbps); err != nil {
			return nil, false, err
		}
		encoded, err := os.ReadFile(output)
		if err != nil {
			return nil, false, fmt.Errorf("reading re-encoded clip: %w", err)
		}
		if len(encoded) <= limit {
			return encoded, true, nil
		}
	}
	return nil, false, fmt.Errorf("re-encoded clip is still larger than %d bytes", limit)
}

// probeClip reads the clip duration and codecs from ffmpeg's input info
func probeClip(ffmpeg string, input string) (clipInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// ffmpeg exits non-zero when given no output, but still prints input info
	out, _ := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-i", input).CombinedOutput()
	return parseClipInfo(string(out))
}

// parseClipInfo extracts duration and codecs from `ffmpeg -i` output
func parseClipInfo(out string) (clipInfo, error) {
	var info clipInfo
	m := ffmpegDurationRe.FindStringSubmatch(out)
	if m == nil {
		return info, errors.New("could not read clip duration")
	}
	h, _ := strconv.ParseFloat(m[1], 64)
	mins, _ := strconv.ParseFloat(m[2], 64)
	sec, _ := strconv.ParseFloat(m[3], 64)
	info.duration = h*3600 + mins*60 + sec
	if info.duration <= 0 {
		return info, errors.New("clip has no duration")
	}
	v := ffmpegVideoCodecRe.FindStringSubmatch(out)
	if v == nil {
		return info, errors.New("clip has no video stream")
	}
	info.videoCodec = v[1]
	if a := ffmpegAudioCodecRe.FindStringSubmatch(out); a != nil {
		info.audioCodec = a[1]
	}
	return info, nil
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
		// Never upscale; keep the height even for H.264 (width via -2)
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
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
