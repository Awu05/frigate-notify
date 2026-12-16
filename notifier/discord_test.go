package notifier

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/events/evt-1/clip.mp4" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Write(body)
	}))
	t.Cleanup(server.Close)

	previous := config.ConfigData
	t.Cleanup(func() { config.ConfigData = previous })
	config.ConfigData = config.Config{
		Frigate: models.Frigate{Server: server.URL},
		Alerts:  models.Alerts{General: models.General{MaxSnapRetry: 1}},
	}
}

func TestGetDiscordClip(t *testing.T) {
	event := models.Event{ID: "evt-1", HasClip: true}
	const mb = 1024 * 1024

	tests := []struct {
		name     string
		clipSize int
		maxMB    int
		wantClip bool
	}{
		{name: "under limit", clipSize: mb / 2, maxMB: 1, wantClip: true},
		{name: "exactly at limit", clipSize: mb, maxMB: 1, wantClip: true},
		{name: "over limit", clipSize: 2 * mb, maxMB: 1, wantClip: false},
		{name: "zero uses 10 MB default", clipSize: 9 * mb, maxMB: 0, wantClip: true},
		{name: "over default", clipSize: 11 * mb, maxMB: 0, wantClip: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serveClip(t, tt.clipSize)

			clip := getDiscordClip(event, tt.maxMB, false)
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
	if clip := getDiscordClip(models.Event{ID: "missing", HasClip: true}, 10, false); clip != nil {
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
	out, err := compressClip(data, limit)
	if err != nil {
		t.Fatalf("compressClip: %v", err)
	}
	if len(out) == 0 || len(out) > limit {
		t.Errorf("compressed size = %d, want 1..%d", len(out), limit)
	}
}

func TestCompressClipTooLong(t *testing.T) {
	data := makeTestClip(t, 30, "500k")
	// 30 s can't fit in 100 KB at a usable bitrate
	if _, err := compressClip(data, 100*1024); err == nil {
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

	clip := getDiscordClip(event, 1, true)
	if clip == nil {
		t.Fatal("expected compressed clip, got nil")
	}
	out, _ := io.ReadAll(clip)
	if len(out) == 0 || len(out) > 1024*1024 {
		t.Errorf("compressed size = %d, want under 1 MB", len(out))
	}

	// Without compress, the same clip is skipped
	serveClipData(t, data)
	if getDiscordClip(event, 1, false) != nil {
		t.Error("expected nil clip when over limit and compress is off")
	}
}
