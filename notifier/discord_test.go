package notifier

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0x2142/frigate-notify/config"
	"github.com/0x2142/frigate-notify/models"
)

// serveClip starts a fake Frigate server that returns a clip of the given size
func serveClip(t *testing.T, size int) {
	t.Helper()
	body := bytes.Repeat([]byte{0x42}, size)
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

			clip := getDiscordClip(event, tt.maxMB)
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
	if clip := getDiscordClip(models.Event{ID: "missing", HasClip: true}, 10); clip != nil {
		t.Fatalf("expected nil clip when Frigate has no clip")
	}
}
