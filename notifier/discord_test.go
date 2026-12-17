package notifier

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0x2142/frigate-notify/config"
	"github.com/0x2142/frigate-notify/models"
)

// serveClip starts a fake Frigate server that returns a clip of the given size
func serveClip(t *testing.T, size int) {
	t.Helper()
	serveClipData(t, bytes.Repeat([]byte{0x42}, size))
}

// serveClipData starts a fake Frigate server that returns body as the clip for evt-1
func serveClipData(t *testing.T, body []byte) {
	t.Helper()
	fastClipTiming(t)
	resetDiscordClipCache()
	t.Cleanup(resetDiscordClipCache)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events/evt-1":
			// Event already ended
			fmt.Fprintf(w, `{"id":"evt-1","end_time":%d}`, time.Now().Add(-time.Minute).Unix())
		case "/api/events/evt-1/clip.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	previous := config.ConfigData
	t.Cleanup(func() { config.ConfigData = previous })
	config.ConfigData = config.Config{
		Frigate: models.Frigate{Server: server.URL},
		Alerts:  models.Alerts{General: models.General{MaxSnapRetry: 1}},
	}
}

// fastClipTiming shortens clip waits & polling so tests run quickly
func fastClipTiming(t *testing.T) {
	t.Helper()
	wait, poll, segment := clipWaitTimeout, clipPollInterval, clipSegmentDelay
	clipWaitTimeout, clipPollInterval, clipSegmentDelay = 300*time.Millisecond, 10*time.Millisecond, 0
	t.Cleanup(func() {
		clipWaitTimeout, clipPollInterval, clipSegmentDelay = wait, poll, segment
	})
}

func TestGetDiscordClip(t *testing.T) {
	event := models.Event{ID: "evt-1", HasClip: true}
	// Discord limits are decimal MB
	const mb = 1000 * 1000

	tests := []struct {
		name     string
		clipSize int
		maxMB    int
		wantClip bool
	}{
		{name: "under limit", clipSize: mb / 2, maxMB: 1, wantClip: true},
		{name: "exactly at limit", clipSize: mb, maxMB: 1, wantClip: true},
		{name: "over limit", clipSize: 2 * mb, maxMB: 1, wantClip: false},
		{name: "zero uses 20 MB default", clipSize: 19 * mb, maxMB: 0, wantClip: true},
		{name: "over default", clipSize: 21 * mb, maxMB: 0, wantClip: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serveClip(t, tt.clipSize)

			clip := getDiscordClip(event, clipOptions{maxMB: tt.maxMB, compress: false})
			if !tt.wantClip {
				if clip != nil {
					t.Fatalf("expected no clip, got one")
				}
				return
			}
			if clip == nil {
				t.Fatalf("expected clip, got nil")
			}
			data, err := io.ReadAll(clip)
			if err != nil {
				t.Fatalf("reading clip: %v", err)
			}
			if len(data) != tt.clipSize {
				t.Errorf("clip size = %d, want %d", len(data), tt.clipSize)
			}
		})
	}
}

func TestGetDiscordClipUnavailable(t *testing.T) {
	serveClip(t, 1024)
	// Unknown event ID returns 404 from the fake server
	if clip := getDiscordClip(models.Event{ID: "missing", HasClip: true}, clipOptions{maxMB: 10}); clip != nil {
		t.Fatalf("expected nil clip when Frigate has no clip")
	}
}

// makeTestClip renders a synthetic MP4 with ffmpeg, skipping the test if
// ffmpeg isn't installed
func makeTestClip(t *testing.T, seconds int, bitrate string) []byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	out := filepath.Join(t.TempDir(), "clip.mp4")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=15",
		"-f", "lavfi", "-i", "sine=f=440",
		"-t", strconv.Itoa(seconds), "-shortest",
		"-c:v", "libx264", "-preset", "ultrafast", "-b:v", bitrate,
		"-c:a", "aac", out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("creating test clip: %v: %s", err, msg)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("reading test clip: %v", err)
	}
	return data
}

func TestCompressClip(t *testing.T) {
	data := makeTestClip(t, 10, "4M") // ~5 MB
	const limit = 1024 * 1024

	if len(data) <= limit {
		t.Fatalf("test clip too small to exercise compression: %d bytes", len(data))
	}
	out, action, err := prepareClip(data, limit, false)
	if err != nil {
		t.Fatalf("prepareClip: %v", err)
	}
	if action != clipReencoded {
		t.Errorf("action = %v, want clipReencoded", action)
	}
	if len(out) == 0 || len(out) > limit {
		t.Errorf("compressed size = %d, want 1..%d", len(out), limit)
	}
}

func TestPrepareClipUnchangedWhenPlayable(t *testing.T) {
	data := makeTestClip(t, 2, "500k")
	out, action, err := prepareClip(data, 10*1024*1024, false)
	if err != nil {
		t.Fatalf("prepareClip: %v", err)
	}
	if action != clipUnchanged || !bytes.Equal(out, data) {
		t.Error("expected H.264/AAC clip under the limit to be returned unchanged")
	}
}

func TestPrepareClipConvertsCodec(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	// MPEG-4 Part 2 video with no audio: small, but not playable inline
	src := filepath.Join(t.TempDir(), "mpeg4.mp4")
	if msg, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=15", "-t", "3",
		"-c:v", "mpeg4", "-b:v", "500k", src).CombinedOutput(); err != nil {
		t.Fatalf("creating test clip: %v: %s", err, msg)
	}
	data, _ := os.ReadFile(src)

	out, action, err := prepareClip(data, 10*1024*1024, false)
	if err != nil {
		t.Fatalf("prepareClip: %v", err)
	}
	if action != clipReencoded {
		t.Fatalf("action = %v, want clipReencoded for MPEG-4 video", action)
	}
	dst := filepath.Join(t.TempDir(), "out.mp4")
	os.WriteFile(dst, out, 0o600)
	info, err := probeClip(ffmpeg, dst)
	if err != nil {
		t.Fatalf("probing output: %v", err)
	}
	if !info.playable() {
		t.Errorf("output codecs video=%q audio=%q, want h264 and aac or none", info.videoCodec, info.audioCodec)
	}
}

func TestParseClipInfo(t *testing.T) {
	out := `Input #0, mov,mp4,m4a,3gp,3g2,mj2, from 'in.mp4':
  Duration: 00:01:02.50, start: 0.000000, bitrate: 2048 kb/s
  Stream #0:0[0x1](und): Video: hevc (Main) (hvc1 / 0x31637668), yuv420p(tv), 1920x1080, 1900 kb/s, 15 fps
  Stream #0:1[0x2](und): Audio: pcm_alaw (alaw / 0x77616C61), 8000 Hz, mono, s16, 64 kb/s
At least one output file must be specified`
	info, err := parseClipInfo(out)
	if err != nil {
		t.Fatalf("parseClipInfo: %v", err)
	}
	if info.duration != 62.5 || info.videoCodec != "hevc" || info.audioCodec != "pcm_alaw" {
		t.Errorf("got %+v", info)
	}
	if info.playable() {
		t.Error("hevc/pcm_alaw should not be playable")
	}
	if info.fps != 15 {
		t.Errorf("fps = %v, want 15", info.fps)
	}
	if _, err := parseClipInfo("garbage"); err == nil {
		t.Error("expected error for missing duration")
	}
}

func TestLastLine(t *testing.T) {
	if got := lastLine([]byte("first\nsecond\n\n")); got != "second" {
		t.Errorf("lastLine = %q, want %q", got, "second")
	}
	if got := lastLine(nil); got != "" {
		t.Errorf("lastLine(nil) = %q, want empty", got)
	}
}

func TestCompressClipTooLong(t *testing.T) {
	data := makeTestClip(t, 30, "500k")
	// 30 s can't fit in 100 KB at a usable bitrate
	if _, _, err := prepareClip(data, 100*1024, false); err == nil {
		t.Fatal("expected error for clip too long to fit")
	}
}

func TestClipMaxHeight(t *testing.T) {
	tests := map[int]int{4000: 1080, 2500: 1080, 1500: 720, 600: 480, 200: 360}
	for kbps, want := range tests {
		if got := clipMaxHeight(kbps); got != want {
			t.Errorf("clipMaxHeight(%d) = %d, want %d", kbps, got, want)
		}
	}
}

func TestGetDiscordClipCompresses(t *testing.T) {
	data := makeTestClip(t, 10, "4M")
	event := models.Event{ID: "evt-1", HasClip: true}
	serveClipData(t, data)

	clip := getDiscordClip(event, clipOptions{maxMB: 1, compress: true})
	if clip == nil {
		t.Fatal("expected compressed clip, got nil")
	}
	out, _ := io.ReadAll(clip)
	if len(out) == 0 || len(out) > 1000*1000 {
		t.Errorf("compressed size = %d, want under 1 MB", len(out))
	}

	// Without compress, the same clip is skipped
	serveClipData(t, data)
	if getDiscordClip(event, clipOptions{maxMB: 1, compress: false}) != nil {
		t.Error("expected nil clip when over limit and compress is off")
	}
}

func TestGetDiscordClipShared(t *testing.T) {
	var clipRequests atomic.Int32
	release := make(chan struct{})
	fastClipTiming(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events/evt-shared":
			fmt.Fprintf(w, `{"end_time":%d}`, time.Now().Add(-time.Minute).Unix())
		case "/api/events/evt-shared/clip.mp4":
			clipRequests.Add(1)
			<-release // hold the download so the other callers have to wait on it
			w.Write(bytes.Repeat([]byte{0x42}, 1024))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	resetDiscordClipCache()
	t.Cleanup(resetDiscordClipCache)
	previous := config.ConfigData
	t.Cleanup(func() { config.ConfigData = previous })
	config.ConfigData = config.Config{
		Frigate: models.Frigate{Server: server.URL},
		Alerts:  models.Alerts{General: models.General{MaxSnapRetry: 1}},
	}

	// Several Discord profiles requesting the same clip at the same time
	event := models.Event{ID: "evt-shared", HasClip: true}
	const callers = 5
	results := make(chan io.Reader, callers)
	for i := 0; i < callers; i++ {
		go func() { results <- getDiscordClip(event, clipOptions{maxMB: 20, compress: false}) }()
	}
	time.Sleep(50 * time.Millisecond) // let every caller reach the cache
	close(release)
	for i := 0; i < callers; i++ {
		select {
		case clip := <-results:
			if clip == nil {
				t.Fatalf("caller %d: expected clip", i)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for shared clip")
		}
	}
	if n := clipRequests.Load(); n != 1 {
		t.Errorf("clip downloaded %d times for concurrent callers, want 1", n)
	}

	// Different settings are prepared separately
	getDiscordClip(event, clipOptions{maxMB: 10, compress: false})
	if n := clipRequests.Load(); n != 2 {
		t.Errorf("clip downloaded %d times after new settings, want 2", n)
	}
}

// A panic while preparing a clip must not leave other callers blocked forever
func TestGetDiscordClipPanicDoesNotBlock(t *testing.T) {
	resetDiscordClipCache()
	t.Cleanup(resetDiscordClipCache)
	original := loadDiscordClipFn
	t.Cleanup(func() { loadDiscordClipFn = original })
	loadDiscordClipFn = func(models.Event, clipSource, clipOptions) []byte {
		panic("boom")
	}

	event := models.Event{ID: "evt-panic", HasClip: true}
	if clip := getDiscordClip(event, clipOptions{maxMB: 20, compress: false}); clip != nil {
		t.Fatal("expected nil clip after panic")
	}

	done := make(chan io.Reader, 1)
	go func() { done <- getDiscordClip(event, clipOptions{maxMB: 20, compress: false}) }()
	select {
	case clip := <-done:
		if clip != nil {
			t.Error("expected nil clip from cached failed entry")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second caller blocked after a panic while preparing the clip")
	}
}

// In reviews mode the clip comes from the review, and is only fetched once
// the review has ended
func TestGetDiscordClipWaitsForReviewEnd(t *testing.T) {
	fastClipTiming(t)
	var infoRequests atomic.Int32
	var mu sync.Mutex
	var clipFetchedAfterEnd bool
	var padding string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/review/rev-1":
			// Still in progress for the first two checks
			if infoRequests.Add(1) <= 2 {
				w.Write([]byte(`{"id":"rev-1","end_time":null}`))
				return
			}
			fmt.Fprintf(w, `{"id":"rev-1","end_time":%d}`, time.Now().Add(-time.Minute).Unix())
		case "/api/review/rev-1/clip.mp4":
			mu.Lock()
			clipFetchedAfterEnd = infoRequests.Load() >= 3
			padding = r.URL.Query().Get("padding")
			mu.Unlock()
			w.Write(bytes.Repeat([]byte{0x42}, 2048))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	resetDiscordClipCache()
	t.Cleanup(resetDiscordClipCache)
	previous := config.ConfigData
	t.Cleanup(func() { config.ConfigData = previous })
	config.ConfigData = config.Config{
		Frigate: models.Frigate{Server: server.URL},
		Alerts:  models.Alerts{General: models.General{MaxSnapRetry: 1}},
	}

	event := models.Event{ID: "evt-in-review", HasClip: true}
	event.Extra.ReviewID = "rev-1"
	clip := getDiscordClip(event, clipOptions{maxMB: 20, compress: false})
	if clip == nil {
		t.Fatal("expected review clip")
	}
	data, _ := io.ReadAll(clip)
	if len(data) != 2048 {
		t.Errorf("clip size = %d, want review clip (2048)", len(data))
	}
	mu.Lock()
	defer mu.Unlock()
	if !clipFetchedAfterEnd {
		t.Error("clip was fetched before the review ended")
	}
	if padding != "2" {
		t.Errorf("padding = %q, want 2", padding)
	}
}

// If the event never ends within the wait timeout, the clip recorded so far is sent
func TestGetDiscordClipWaitTimeout(t *testing.T) {
	fastClipTiming(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events/evt-long":
			w.Write([]byte(`{"id":"evt-long","end_time":null}`))
		case "/api/events/evt-long/clip.mp4":
			w.Write(bytes.Repeat([]byte{0x42}, 512))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	resetDiscordClipCache()
	t.Cleanup(resetDiscordClipCache)
	previous := config.ConfigData
	t.Cleanup(func() { config.ConfigData = previous })
	config.ConfigData = config.Config{
		Frigate: models.Frigate{Server: server.URL},
		Alerts:  models.Alerts{General: models.General{MaxSnapRetry: 1}},
	}

	start := time.Now()
	clip := getDiscordClip(models.Event{ID: "evt-long", HasClip: true}, clipOptions{maxMB: 20})
	if clip == nil {
		t.Fatal("expected partial clip after wait timeout")
	}
	if elapsed := time.Since(start); elapsed < clipWaitTimeout {
		t.Errorf("returned after %s, expected to wait at least %s", elapsed, clipWaitTimeout)
	}
}

func TestClipSourceFor(t *testing.T) {
	previous := config.ConfigData
	t.Cleanup(func() { config.ConfigData = previous })
	config.ConfigData = config.Config{Frigate: models.Frigate{Server: "http://frigate"}}

	event := models.Event{ID: "evt-1"}
	src := clipSourceFor(event)
	if src.clipURL != "http://frigate/api/events/evt-1/clip.mp4" || src.infoURL != "http://frigate/api/events/evt-1" {
		t.Errorf("event source = %+v", src)
	}

	event.Extra.ReviewID = "rev-1"
	src = clipSourceFor(event)
	if src.clipURL != "http://frigate/api/review/rev-1/clip.mp4" || src.infoURL != "http://frigate/api/review/rev-1" {
		t.Errorf("review source = %+v", src)
	}
	if src.key != "review:rev-1" {
		t.Errorf("review cache key = %q", src.key)
	}
}

// makeAlawClip renders an H.264 clip with G.711 A-law audio, like many cameras
// record. MP4 can't hold A-law, so it's written as MOV (ffmpeg probes either)
func makeAlawClip(t *testing.T, seconds int, bitrate string) (ffmpeg string, data []byte) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	out := filepath.Join(t.TempDir(), "alaw.mp4")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=15",
		"-f", "lavfi", "-i", "sine=f=440:sample_rate=8000",
		"-t", strconv.Itoa(seconds), "-shortest",
		"-c:v", "libx264", "-preset", "ultrafast", "-b:v", bitrate,
		"-c:a", "pcm_alaw", "-ar", "8000", "-ac", "1",
		"-f", "mov", out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("creating A-law test clip: %v: %s", err, msg)
	}
	data, err = os.ReadFile(out)
	if err != nil {
		t.Fatalf("reading test clip: %v", err)
	}
	return ffmpeg, data
}

// videoMD5 returns ffmpeg's MD5 of the clip's video packets (stream copied, not decoded)
func videoMD5(t *testing.T, ffmpeg string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "clip.mp4")
	os.WriteFile(path, data, 0o600)
	out, err := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error",
		"-i", path, "-map", "0:v:0", "-c", "copy", "-f", "md5", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("hashing video stream: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// H.264 + A-law under the limit: the video must be kept as-is and only the
// audio converted to AAC
func TestPrepareClipConvertsAudioOnly(t *testing.T) {
	ffmpeg, data := makeAlawClip(t, 3, "500k")

	out, action, err := prepareClip(data, 10*1024*1024, false)
	if err != nil {
		t.Fatalf("prepareClip: %v", err)
	}
	if action != clipAudioConverted {
		t.Fatalf("action = %v, want clipAudioConverted", action)
	}

	path := filepath.Join(t.TempDir(), "out.mp4")
	os.WriteFile(path, out, 0o600)
	info, err := probeClip(ffmpeg, path)
	if err != nil {
		t.Fatalf("probing output: %v", err)
	}
	if info.videoCodec != "h264" || info.audioCodec != "aac" {
		t.Errorf("output codecs video=%q audio=%q, want h264 and aac", info.videoCodec, info.audioCodec)
	}
	if videoMD5(t, ffmpeg, data) != videoMD5(t, ffmpeg, out) {
		t.Error("video stream was re-encoded, expected it to be copied unchanged")
	}
}

// H.264 + A-law over the limit still needs a full re-encode
func TestPrepareClipReencodesOversizedAlaw(t *testing.T) {
	_, data := makeAlawClip(t, 10, "4M")
	const limit = 1024 * 1024
	if len(data) <= limit {
		t.Fatalf("test clip too small to exercise compression: %d bytes", len(data))
	}

	out, action, err := prepareClip(data, limit, false)
	if err != nil {
		t.Fatalf("prepareClip: %v", err)
	}
	if action != clipReencoded {
		t.Errorf("action = %v, want clipReencoded", action)
	}
	if len(out) == 0 || len(out) > limit {
		t.Errorf("compressed size = %d, want 1..%d", len(out), limit)
	}
}

func TestClipInfoAudioPlayable(t *testing.T) {
	tests := []struct {
		info     clipInfo
		audio    bool
		playable bool
	}{
		{clipInfo{videoCodec: "h264"}, true, true},
		{clipInfo{videoCodec: "h264", audioCodec: "aac"}, true, true},
		{clipInfo{videoCodec: "h264", audioCodec: "pcm_alaw"}, false, false},
		{clipInfo{videoCodec: "hevc", audioCodec: "aac"}, true, false},
	}
	for _, tt := range tests {
		if got := tt.info.audioPlayable(); got != tt.audio {
			t.Errorf("%+v audioPlayable() = %v, want %v", tt.info, got, tt.audio)
		}
		if got := tt.info.playable(); got != tt.playable {
			t.Errorf("%+v playable() = %v, want %v", tt.info, got, tt.playable)
		}
	}
}

func TestParseClipInfoFractionalFPS(t *testing.T) {
	out := `  Duration: 00:00:07.00, start: 0.000000, bitrate: 2100 kb/s
  Stream #0:0[0x1](und): Video: h264 (Main) (avc1 / 0x31637661), yuv420p(progressive), 2304x1296, 1997 kb/s, 19.92 fps, 19.92 tbr, 90k tbn
  Stream #0:1[0x2](und): Audio: aac (LC) (mp4a / 0x6134706D), 16000 Hz, mono, fltp, 32 kb/s`
	info, err := parseClipInfo(out)
	if err != nil {
		t.Fatalf("parseClipInfo: %v", err)
	}
	if info.fps != 19.92 {
		t.Errorf("fps = %v, want 19.92", info.fps)
	}
	if got := info.outputFPS(); got != 20 {
		t.Errorf("outputFPS = %d, want 20", got)
	}
}

func TestClipInfoOutputFPS(t *testing.T) {
	tests := []struct {
		fps  float64
		want int
	}{
		{0, clipDefaultFPS}, // unknown
		{14.98, 15},         // rounded
		{29.97, 30},         // rounded
		{60, clipMaxFPS},    // capped
		{0.2, 1},            // never zero
	}
	for _, tt := range tests {
		if got := (clipInfo{fps: tt.fps}).outputFPS(); got != tt.want {
			t.Errorf("outputFPS(%v) = %d, want %d", tt.fps, got, tt.want)
		}
	}
}

// probeVideo returns ffprobe's profile, level, pix_fmt and frame rate for a clip
func probeVideo(t *testing.T, data []byte) string {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	path := filepath.Join(t.TempDir(), "probe.mp4")
	os.WriteFile(path, data, 0o600)
	out, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,profile,level,pix_fmt,r_frame_rate,height",
		"-of", "compact=p=0", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// With force, a clip that already fits and plays is still re-encoded to
// phone-friendly H.264: High profile, level 4.1, yuv420p, constant frame rate
func TestPrepareClipForceReencodes(t *testing.T) {
	data := makeTestClip(t, 3, "1M")

	out, action, err := prepareClip(data, 10*1000*1000, true)
	if err != nil {
		t.Fatalf("prepareClip: %v", err)
	}
	if action != clipReencoded {
		t.Fatalf("action = %v, want clipReencoded", action)
	}
	if bytes.Equal(out, data) {
		t.Fatal("expected re-encoded output, got the original clip")
	}

	info := probeVideo(t, out)
	for _, want := range []string{"codec_name=h264", "profile=High", "level=41", "pix_fmt=yuv420p", "r_frame_rate=15/1"} {
		if !strings.Contains(info, want) {
			t.Errorf("re-encoded clip %q missing %q", info, want)
		}
	}
}

// Without force, the same clip is sent unchanged
func TestPrepareClipNoForceKeepsPlayableClip(t *testing.T) {
	data := makeTestClip(t, 3, "1M")
	out, action, err := prepareClip(data, 10*1000*1000, false)
	if err != nil {
		t.Fatalf("prepareClip: %v", err)
	}
	if action != clipUnchanged || !bytes.Equal(out, data) {
		t.Errorf("action = %v, expected the clip unchanged", action)
	}
}

// reencode_clip re-encodes even when compress_clip is off
func TestGetDiscordClipReencode(t *testing.T) {
	data := makeTestClip(t, 3, "1M")
	serveClipData(t, data)

	event := models.Event{ID: "evt-1", HasClip: true}
	clip := getDiscordClip(event, clipOptions{maxMB: 20, reencode: true})
	if clip == nil {
		t.Fatal("expected re-encoded clip")
	}
	out, _ := io.ReadAll(clip)
	if bytes.Equal(out, data) {
		t.Fatal("expected the clip to be re-encoded")
	}
	if info := probeVideo(t, out); !strings.Contains(info, "profile=High") {
		t.Errorf("re-encoded clip %q is not High profile", info)
	}
}
