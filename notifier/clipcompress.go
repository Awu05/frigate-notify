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

// clipAudioSampleRate is the audio sample rate used when converting to AAC.
// Camera audio is often 8 kHz G.711, which some players won't play as AAC
const clipAudioSampleRate = 44100

// clipCompressTimeout bounds how long a single ffmpeg run may take
const clipCompressTimeout = 90 * time.Second

// clipMaxFPS caps the frame rate of re-encoded clips
const clipMaxFPS = 30

// clipDefaultFPS is used when the source frame rate can't be read
const clipDefaultFPS = 20

// clipAction describes what prepareClip did to a clip
type clipAction int

const (
	clipUnchanged      clipAction = iota // sent as-is
	clipAudioConverted                   // video copied, audio converted to AAC
	clipReencoded                        // video & audio re-encoded
)

var (
	ffmpegDurationRe   = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+(?:\.\d+)?)`)
	ffmpegVideoCodecRe = regexp.MustCompile(`Stream #\d+:\d+[^\n]*?: Video: (\w+)`)
	ffmpegAudioCodecRe = regexp.MustCompile(`Stream #\d+:\d+[^\n]*?: Audio: (\w+)`)
	ffmpegFPSRe        = regexp.MustCompile(`Stream #\d+:\d+[^\n]*?: Video: [^\n]*?(\d+(?:\.\d+)?) fps`)
)

// clipInfo describes a clip as reported by ffmpeg
type clipInfo struct {
	duration   float64 // seconds
	videoCodec string
	audioCodec string  // empty if the clip has no audio
	fps        float64 // 0 if unknown
}

// outputFPS is the constant frame rate used when re-encoding: the source rate
// rounded to a whole number, capped at clipMaxFPS
func (c clipInfo) outputFPS() int {
	if c.fps <= 0 {
		return clipDefaultFPS
	}
	return min(max(int(c.fps+0.5), 1), clipMaxFPS)
}

// playable reports whether the clip plays inline in Discord / browsers
// (H.264 video with AAC or no audio)
func (c clipInfo) playable() bool {
	return c.videoCodec == "h264" && c.audioPlayable()
}

// audioPlayable reports whether the clip's audio plays inline (AAC or no audio)
func (c clipInfo) audioPlayable() bool {
	return c.audioCodec == "" || c.audioCodec == "aac"
}

// prepareClip returns a version of an MP4 clip that fits under limit bytes and
// plays inline in Discord:
//   - Clips that already fit and use H.264/AAC are returned unchanged.
//   - Clips that fit with H.264 video but other audio (ex. G.711 A-law from
//     cameras) keep their video as-is and only have the audio converted to AAC.
//   - Anything else is fully re-encoded: the bitrate is calculated from the
//     clip duration, and resolution is lowered as the bitrate drops.
//
// If force is set, the clip is always fully re-encoded, even when it already
// fits and plays. Some players (notably the iPhone hardware decoder) freeze on
// camera H.264 streams that desktop players handle fine.
//
// action reports which of these happened.
func prepareClip(data []byte, limit int, force bool) (out []byte, action clipAction, err error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		if len(data) <= limit && !force {
			// Can't check the codec, but the clip fits, so send it as-is
			return data, clipUnchanged, nil
		}
		return nil, clipUnchanged, errFFmpegMissing
	}

	dir, err := os.MkdirTemp("", "frigate-notify-clip-")
	if err != nil {
		return nil, clipUnchanged, fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(dir)

	input := filepath.Join(dir, "in.mp4")
	output := filepath.Join(dir, "out.mp4")
	if err := os.WriteFile(input, data, 0o600); err != nil {
		return nil, clipUnchanged, fmt.Errorf("writing clip: %w", err)
	}

	info, err := probeClip(ffmpeg, input)
	if err != nil {
		return nil, clipUnchanged, err
	}
	if len(data) <= limit && info.playable() && !force {
		return data, clipUnchanged, nil
	}

	// H.264 video that already fits: keep the video untouched and only
	// convert the audio. Much faster than a full re-encode, with no quality
	// loss. Fall back to a full re-encode if this fails or ends up too big
	if len(data) <= limit && info.videoCodec == "h264" && !info.audioPlayable() && !force {
		if err := convertClipAudio(ffmpeg, input, output); err == nil {
			if converted, err := os.ReadFile(output); err == nil && len(converted) <= limit {
				return converted, clipAudioConverted, nil
			}
		}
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
			return nil, clipUnchanged, fmt.Errorf("clip is too long (%.0fs) to fit in %d bytes", info.duration, limit)
		}
		videoKbps := min(budgetKbps, maxVideoKbps)

		if err := encodeClip(ffmpeg, input, output, videoKbps, info.outputFPS()); err != nil {
			return nil, clipUnchanged, err
		}
		encoded, err := os.ReadFile(output)
		if err != nil {
			return nil, clipUnchanged, fmt.Errorf("reading re-encoded clip: %w", err)
		}
		if len(encoded) <= limit {
			return encoded, clipReencoded, nil
		}
	}
	return nil, clipUnchanged, fmt.Errorf("re-encoded clip is still larger than %d bytes", limit)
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
	if f := ffmpegFPSRe.FindStringSubmatch(out); f != nil {
		info.fps, _ = strconv.ParseFloat(f[1], 64)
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

// encodeClip runs ffmpeg to re-encode input to H.264/AAC at the given video
// bitrate. Output is standard H.264 that phones play reliably: High profile,
// level 4.1, yuv420p, a constant frame rate and a keyframe every 2 seconds
func encodeClip(ffmpeg string, input string, output string, videoKbps int, fps int) error {
	ctx, cancel := context.WithTimeout(context.Background(), clipCompressTimeout)
	defer cancel()

	height := clipMaxHeight(videoKbps)
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", input,
		"-map", "0:v:0", "-map", "0:a:0?",
		"-c:v", "libx264", "-preset", "veryfast",
		"-profile:v", "high", "-level:v", "4.1",
		"-fps_mode", "cfr", "-r", strconv.Itoa(fps),
		"-g", strconv.Itoa(fps * 2),
		"-b:v", fmt.Sprintf("%dk", videoKbps),
		"-maxrate", fmt.Sprintf("%dk", videoKbps),
		"-bufsize", fmt.Sprintf("%dk", videoKbps*2),
		// Never upscale; keep the height even for H.264 (width via -2)
		"-vf", fmt.Sprintf("scale=-2:'trunc(min(%d,ih)/2)*2'", height),
		"-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", clipAudioKbps), "-ac", "1",
		"-ar", strconv.Itoa(clipAudioSampleRate),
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

// convertClipAudio copies the video stream as-is and converts the audio to AAC
func convertClipAudio(ffmpeg string, input string, output string) error {
	ctx, cancel := context.WithTimeout(context.Background(), clipCompressTimeout)
	defer cancel()

	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-i", input,
		"-map", "0:v:0", "-map", "0:a:0?",
		"-c:v", "copy",
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", clipAudioKbps), "-ac", "1",
		"-ar", strconv.Itoa(clipAudioSampleRate),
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
