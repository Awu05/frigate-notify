package notifier

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0x2142/frigate-notify/config"
	"github.com/0x2142/frigate-notify/models"
)

func TestMain(m *testing.M) {
	TemplateFiles = os.DirFS("..")
	os.Exit(m.Run())
}

func TestRenderMessage(t *testing.T) {
	emptyEvent := models.Event{}
	fullEvent := models.Event{
		Camera:      "front_door",
		HasSnapshot: true,
		HasClip:     true,
		Zones:       []string{"driveway", "entryway"},
		Extra: models.ExtraFields{
			FormattedTime:       "2026-06-20 15:04:05 +0000",
			CameraName:          "Front Door",
			LabelList:           "person, dog",
			SubLabelList:        "visitor",
			LicensePlateList:    "ABC123",
			Audio:               "speech",
			ZoneList:            "driveway, entryway",
			PublicURL:           "https://frigate.example",
			FrigateMajorVersion: 17,
			ReviewLink:          "https://frigate.example/review/evt-1",
			EventLink:           "https://frigate.example/api/events/evt-1/clip.mp4",
		},
	}

	tests := []struct {
		name     string
		template string
		event    models.Event
		expected string
	}{
		{
			name:     "html empty event",
			template: "html",
			event:    emptyEvent,
			expected: "Detection at <br />\n" +
				"Camera: <br />\n" +
				"Links: <a href=\"/cameras/\">Camera</a>\n" +
				"<br /><br />No snapshot available.",
		},
		{
			name:     "html full event",
			template: "html",
			event:    fullEvent,
			expected: "Detection at 2026-06-20 15:04:05 +0000<br />\n" +
				"Camera: Front Door<br />\n" +
				"Label(s): person, dog<br />\n" +
				"Sublabel(s): visitor<br />\n" +
				"License Plate(s): ABC123<br />\n" +
				"Audio: speech<br />\n" +
				"Zone(s): driveway, entryway<br />\n" +
				"Links: <a href=\"https://frigate.example/#front_door\">Camera</a> | <a href=\"https://frigate.example/review/evt-1\">Review Event</a>",
		},
		{
			name:     "markdown empty event",
			template: "markdown",
			event:    emptyEvent,
			expected: "Detection at   \n" +
				"Camera: \n" +
				"Links: [Camera](/cameras/)\n" +
				"\nNo snapshot available.",
		},
		{
			name:     "markdown full event",
			template: "markdown",
			event:    fullEvent,
			expected: "Detection at 2026-06-20 15:04:05 +0000  \n" +
				"Camera: Front Door\n" +
				"Label(s): person, dog\n" +
				"Sublabel(s): visitor\n" +
				"License Plate(s): ABC123\n" +
				"Audio: speech\n" +
				"Zone(s): driveway, entryway\n" +
				"Links: [Camera](https://frigate.example/#front_door) | [Review Event](https://frigate.example/review/evt-1)",
		},
		{
			name:     "plaintext empty event",
			template: "plaintext",
			event:    emptyEvent,
			expected: "Detection at \n" +
				"Camera: \n" +
				"Links: - Camera: /cameras/\n" +
				"\nNo snapshot available.",
		},
		{
			name:     "plaintext full event",
			template: "plaintext",
			event:    fullEvent,
			expected: "Detection at 2026-06-20 15:04:05 +0000\n" +
				"Camera: Front Door\n" +
				"Label(s): person, dog\n" +
				"Sublabel(s): visitor\n" +
				"License Plate(s): ABC123\n" +
				"Audio: speech\n" +
				"Zone(s): driveway, entryway\n" +
				"Links:\n" +
				" - Camera: https://frigate.example/#front_door\n" +
				" - Review Event: https://frigate.example/review/evt-1",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := renderMessage(test.template, test.event, "message", "test")
			if result != test.expected {
				t.Errorf("Expected: %q, Got: %q", test.expected, result)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSendAlertFiltersAfterSnapshot(t *testing.T) {
	originalConfig := config.ConfigData
	originalLast := config.Internal.Status.LastNotification
	originalWebhookStatus := config.Internal.Status.Notifications.Webhook
	originalTransport := http.DefaultTransport
	t.Cleanup(func() {
		config.ConfigData = originalConfig
		config.Internal.Status.LastNotification = originalLast
		config.Internal.Status.Notifications.Webhook = originalWebhookStatus
		http.DefaultTransport = originalTransport
		notificationCooldown = cooldownTracker{}
	})
	config.ConfigData = config.Config{
		Frigate: models.Frigate{Server: "http://frigate.test"},
		Alerts: models.Alerts{
			General: models.General{Cooldown: 60, MaxSnapRetry: 1},
			Webhook: []models.Webhook{{
				AlertCommon: models.AlertCommon{Enabled: true},
				Server:      "http://webhook.test", Method: "POST",
			}},
		},
	}
	config.Internal.Status.Notifications.Webhook = make([]models.NotifierStatus, 1)
	config.Internal.Status.LastNotification = time.Time{}
	notificationCooldown = cooldownTracker{}
	snapshotFetched := false
	sent := make(chan struct{}, 1)
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/snapshot.jpg") {
			snapshotFetched = true
			// Activate provider quiet hours during the fetch, without waiting for a clock boundary.
			now := time.Now()
			config.ConfigData.Alerts.Webhook[0].Filters.Quiet = models.Quiet{
				Start: now.Add(-time.Minute).Format("15:04"),
				End:   now.Add(time.Minute).Format("15:04"),
			}
		} else {
			sent <- struct{}{}
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("snapshot")), Header: make(http.Header)}, nil
	})
	SendAlert([]models.Event{{Camera: "doorbell", ID: "quiet-test", HasSnapshot: true}})
	if !snapshotFetched {
		t.Fatal("snapshot was not fetched")
	}
	if !config.Internal.Status.LastNotification.IsZero() {
		// Wait for the unexpected sender to capture its configuration before cleanup.
		select {
		case <-sent:
		case <-time.After(5 * time.Second):
		}
		t.Fatal("notification dispatched despite quiet hours starting during snapshot retrieval")
	}
	if !notificationCooldown.lastGlobal.IsZero() {
		t.Fatal("provider-filtered alert must not consume a cooldown")
	}
}

func TestSendTestAlertCooldown(t *testing.T) {
	for _, active := range []bool{false, true} {
		name := "fresh cooldown"
		if active {
			name = "active cooldown"
		}
		t.Run(name, func(t *testing.T) {
			originalConfig := config.ConfigData
			originalLast := config.Internal.Status.LastNotification
			originalWebhookStatus := config.Internal.Status.Notifications.Webhook
			t.Cleanup(func() {
				config.ConfigData = originalConfig
				config.Internal.Status.LastNotification = originalLast
				config.Internal.Status.Notifications.Webhook = originalWebhookStatus
				notificationCooldown = cooldownTracker{}
			})

			requests := make(chan WebhookPayload, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload WebhookPayload
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Errorf("invalid webhook payload: %v", err)
				}
				w.WriteHeader(http.StatusOK)
				requests <- payload
			}))
			defer server.Close()

			settings := models.General{Cooldown: 60, CameraCooldown: map[string]int{"doorbell": 120}}
			config.ConfigData = config.Config{Alerts: models.Alerts{
				General: settings,
				Webhook: []models.Webhook{{
					AlertCommon: models.AlertCommon{
						Enabled: true,
						Filters: models.AlertFilter{Cameras: []string{"doorbell"}},
					},
					Server: server.URL,
					Method: "POST",
				}},
			}}
			config.Internal.Status.Notifications.Webhook = make([]models.NotifierStatus, 1)
			notificationCooldown = cooldownTracker{}
			if active {
				notificationCooldown.allow("doorbell", settings)
			}
			lastGlobal := notificationCooldown.lastGlobal
			lastCamera := notificationCooldown.lastCamera["doorbell"]

			// Manual tests still obey provider filters and safely handle an empty response.
			sentinel := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			config.Internal.Status.LastNotification = sentinel
			SendTestAlert(nil)
			SendTestAlert([]models.Event{{Camera: "driveway", ID: "filtered"}})
			if config.Internal.Status.LastNotification != sentinel {
				t.Fatal("empty or provider-filtered tests must not dispatch")
			}

			SendTestAlert([]models.Event{{Camera: "doorbell", ID: "manual-test"}})
			select {
			case payload := <-requests:
				if payload.ID != "manual-test" {
					t.Fatalf("unexpected dispatched event: %s", payload.ID)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("manual test was not delivered")
			}
			if notificationCooldown.lastGlobal != lastGlobal || notificationCooldown.lastCamera["doorbell"] != lastCamera {
				t.Fatal("manual tests must not start or extend either cooldown")
			}
			if got := notificationCooldown.allow("doorbell", settings); got == active {
				t.Fatalf("next real alert allowed=%v, want %v", got, !active)
			}
		})
	}
}

// Invalid custom templates must not crash the application
func TestRenderMessageInvalidTemplateFallsBack(t *testing.T) {
	raw := "<@123> {{ .Label "
	if got := renderMessage(raw, models.Event{}, "content", "Discord"); got != raw {
		t.Errorf("expected raw template on parse error, got %q", got)
	}
}

func TestRenderMessageExecErrorFallsBack(t *testing.T) {
	raw := "{{ .DoesNotExist }}"
	if got := renderMessage(raw, models.Event{}, "title", "Discord"); got != raw {
		t.Errorf("expected raw template on execution error, got %q", got)
	}
}

func TestRenderHTTPKVInvalidTemplateFallsBack(t *testing.T) {
	list := []map[string]string{{"X-Test": "{{ .Label "}}
	got := renderHTTPKV(list, models.Event{}, "headers", "Webhook")
	if len(got) != 1 || got[0]["X-Test"] != "{{ .Label " {
		t.Errorf("expected raw header value on parse error, got %v", got)
	}
}

func TestJoinContent(t *testing.T) {
	if got := joinContent("", "message"); got != "message" {
		t.Errorf("expected message only, got %q", got)
	}
	if got := joinContent("<@123>", "message"); got != "<@123>\nmessage" {
		t.Errorf("expected content prepended, got %q", got)
	}
}

// setExtras must not modify the caller's zone slice
func TestSetExtrasDoesNotMutateEventZones(t *testing.T) {
	zones := make([]string, 1, 4)
	zones[0] = "zone_b"
	events := []models.Event{
		{ID: "a", Zones: zones, CurrentZones: []string{"zone_b"}},
		{ID: "b", CurrentZones: []string{"zone_a"}},
	}

	key := setExtras(events)

	if key.Extra.ZoneList != "zone_a, zone_b" {
		t.Errorf("unexpected zone list: %q", key.Extra.ZoneList)
	}
	if len(events[0].Zones) != 1 || events[0].Zones[0] != "zone_b" {
		t.Errorf("events[0].Zones was modified: %v", events[0].Zones)
	}
	if backing := events[0].Zones[:cap(events[0].Zones)]; backing[1] != "" {
		t.Errorf("events[0].Zones backing array was modified: %v", backing)
	}
}
