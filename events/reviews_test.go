package events

import (
	"errors"
	"testing"

	"github.com/0x2142/frigate-notify/config"
	"github.com/0x2142/frigate-notify/models"
)

// setupReviewTest configures zone filters similar to a typical front-door camera:
// only front_area / drive_way should notify, objects outside a zone are dropped.
func setupReviewTest(t *testing.T) {
	t.Helper()
	originalConfig := config.ConfigData
	originalEnabled := config.Internal.Status.Notifications.Enabled
	t.Cleanup(func() {
		config.ConfigData = originalConfig
		config.Internal.Status.Notifications.Enabled = originalEnabled
	})

	config.ConfigData = config.Config{
		Frigate: models.Frigate{PublicURL: "https://frigate.example"},
		Alerts: models.Alerts{
			General: models.General{NotifyOnce: true, NoSnap: "allow"},
			Zones: models.Zones{
				Unzoned: "drop",
				Allow:   []string{"front_area", "drive_way"},
			},
		},
	}
	config.Internal.Status.Notifications.Enabled = true

	InitZoneCache()
	t.Cleanup(CloseZoneCache)
}

func fakeFetch(events map[string]models.Event) func(string) (models.Event, error) {
	return func(id string) (models.Event, error) {
		event, ok := events[id]
		if !ok {
			return models.Event{}, errors.New("not found")
		}
		return event, nil
	}
}

// A review containing a person in an allowed zone and a car in a non-allowed zone
// must still notify on the person, instead of dropping the whole review.
func TestSelectReviewDetectionsSkipsFilteredDetections(t *testing.T) {
	setupReviewTest(t)

	review := models.Review{ID: "review-1", Camera: "front"}
	review.Data.Detections = []string{"person-1", "car-1"}

	fetch := fakeFetch(map[string]models.Event{
		"person-1": {ID: "person-1", Camera: "front", Label: "person", HasSnapshot: true, Zones: []string{"front_area"}},
		"car-1":    {ID: "car-1", Camera: "front", Label: "car", HasSnapshot: true, Zones: []string{"street"}},
	})

	detections := selectReviewDetections(review, fetch)

	if len(detections) != 1 {
		t.Fatalf("expected 1 eligible detection, got %d", len(detections))
	}
	if detections[0].ID != "person-1" {
		t.Errorf("expected person-1 to be eligible, got %s", detections[0].ID)
	}
	if detections[0].Extra.ReviewLink != "https://frigate.example/review?id=review-1" {
		t.Errorf("unexpected review link: %s", detections[0].Extra.ReviewLink)
	}
}

// Order of detections within the review must not matter.
func TestSelectReviewDetectionsFilteredFirst(t *testing.T) {
	setupReviewTest(t)

	review := models.Review{ID: "review-2", Camera: "front"}
	review.Data.Detections = []string{"car-1", "person-1"}

	fetch := fakeFetch(map[string]models.Event{
		"person-1": {ID: "person-1", Camera: "front", Label: "person", HasSnapshot: true, Zones: []string{"front_area"}},
		"car-1":    {ID: "car-1", Camera: "front", Label: "car", HasSnapshot: true, Zones: []string{"street"}},
	})

	detections := selectReviewDetections(review, fetch)

	if len(detections) != 1 || detections[0].ID != "person-1" {
		t.Fatalf("expected only person-1 to be eligible, got %+v", detections)
	}
}

// Selecting detections must not mark anything as alerted. Previously a detection
// could be cached as "already notified" even though the review was then dropped,
// which permanently suppressed the alert on later polls.
func TestSelectReviewDetectionsDoesNotCache(t *testing.T) {
	setupReviewTest(t)

	review := models.Review{ID: "review-3", Camera: "front"}
	review.Data.Detections = []string{"person-1", "car-1"}

	fetch := fakeFetch(map[string]models.Event{
		"person-1": {ID: "person-1", Camera: "front", Label: "person", HasSnapshot: true, Zones: []string{"front_area"}},
		"car-1":    {ID: "car-1", Camera: "front", Label: "car", HasSnapshot: true, Zones: []string{"street"}},
	})

	selectReviewDetections(review, fetch)

	if getCachebyID("person-1") != nil {
		t.Error("person-1 should not be cached before an alert is sent")
	}
	if getCachebyID("car-1") != nil {
		t.Error("filtered car-1 should never be cached")
	}

	// A second poll of the same review must still find the person eligible
	detections := selectReviewDetections(review, fetch)
	if len(detections) != 1 || detections[0].ID != "person-1" {
		t.Fatalf("expected person-1 to still be eligible on re-check, got %+v", detections)
	}
}

// Once a detection has been notified (cached), notify_once must skip it on later polls.
func TestSelectReviewDetectionsNotifyOnce(t *testing.T) {
	setupReviewTest(t)

	person := models.Event{ID: "person-1", Camera: "front", Label: "person", HasSnapshot: true, Zones: []string{"front_area"}}
	review := models.Review{ID: "review-4", Camera: "front"}
	review.Data.Detections = []string{"person-1"}
	fetch := fakeFetch(map[string]models.Event{"person-1": person})

	first := selectReviewDetections(review, fetch)
	if len(first) != 1 {
		t.Fatalf("expected person-1 on first poll, got %d detections", len(first))
	}
	for _, d := range first {
		setZoneAlerted(d)
	}

	second := selectReviewDetections(review, fetch)
	if len(second) != 0 {
		t.Fatalf("expected no detections after notifying once, got %d", len(second))
	}
}

// Detections that fail to load are skipped without affecting the others.
func TestSelectReviewDetectionsFetchError(t *testing.T) {
	setupReviewTest(t)

	review := models.Review{ID: "review-5", Camera: "front"}
	review.Data.Detections = []string{"missing", "person-1"}

	fetch := fakeFetch(map[string]models.Event{
		"person-1": {ID: "person-1", Camera: "front", Label: "person", HasSnapshot: true, Zones: []string{"front_area"}},
	})

	detections := selectReviewDetections(review, fetch)
	if len(detections) != 1 || detections[0].ID != "person-1" {
		t.Fatalf("expected only person-1, got %+v", detections)
	}
}

// With notify_once, a review only notifies once, even when new objects enter
// an allowed zone later in the same review
func TestClaimReviewNotificationNotifyOnce(t *testing.T) {
	setupReviewTest(t) // notify_once enabled

	first := []models.Event{{ID: "person-1", Zones: []string{"front_area"}, CurrentZones: []string{"front_area"}}}
	if !claimReviewNotification("review-6", first) {
		t.Fatal("first eligible detection in a review should notify")
	}

	second := []models.Event{{ID: "person-2", Zones: []string{"front_area"}, CurrentZones: []string{"front_area"}}}
	if claimReviewNotification("review-6", second) {
		t.Error("a later detection in the same review should not notify again with notify_once")
	}
	if getCachebyID("person-2") == nil {
		t.Error("suppressed detection should still be recorded as alerted")
	}

	// A different review still notifies
	third := []models.Event{{ID: "person-3", Zones: []string{"front_area"}, CurrentZones: []string{"front_area"}}}
	if !claimReviewNotification("review-7", third) {
		t.Error("a new review should notify")
	}
}

// Without notify_once, new detections in the same review keep notifying
func TestClaimReviewNotificationWithoutNotifyOnce(t *testing.T) {
	setupReviewTest(t)
	config.ConfigData.Alerts.General.NotifyOnce = false

	if !claimReviewNotification("review-8", []models.Event{{ID: "a", CurrentZones: []string{"front_area"}}}) {
		t.Fatal("first detection should notify")
	}
	if !claimReviewNotification("review-8", []models.Event{{ID: "b", CurrentZones: []string{"front_area"}}}) {
		t.Error("without notify_once, a new detection in the same review should notify")
	}
}

// End-to-end selection + claim: second poll of a review that gained a new
// eligible person sends nothing with notify_once
func TestReviewSecondPersonNotifyOnce(t *testing.T) {
	setupReviewTest(t)

	person1 := models.Event{ID: "person-1", Camera: "front", Label: "person", HasSnapshot: true, Zones: []string{"front_area"}}
	person2 := models.Event{ID: "person-2", Camera: "front", Label: "person", HasSnapshot: true, Zones: []string{"front_area"}}
	fetch := fakeFetch(map[string]models.Event{"person-1": person1, "person-2": person2})

	// First poll: only person-1 so far
	review := models.Review{ID: "review-9", Camera: "front"}
	review.Data.Detections = []string{"person-1"}
	if d := selectReviewDetections(review, fetch); len(d) != 1 || !claimReviewNotification(review.ID, d) {
		t.Fatal("first poll should notify for person-1")
	}

	// Later poll: person-2 joined the same review
	review.Data.Detections = []string{"person-1", "person-2"}
	d := selectReviewDetections(review, fetch)
	if len(d) != 1 || d[0].ID != "person-2" {
		t.Fatalf("expected only person-2 to be newly eligible, got %+v", d)
	}
	if claimReviewNotification(review.ID, d) {
		t.Error("second person in the same review should not send another notification")
	}
}
