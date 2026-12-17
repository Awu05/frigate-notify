package notifier

import (
	"encoding/json"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/0x2142/frigate-notify/config"
	"github.com/0x2142/frigate-notify/models"
	"github.com/0x2142/frigate-notify/util"
)

// Timing for fetching alert clips. Variables so tests can shorten them
var (
	// clipWaitTimeout is how long to wait for an event / review to end before
	// fetching whatever clip is available
	clipWaitTimeout = 3 * time.Minute
	// clipPollInterval is how often to check whether the event / review has ended
	clipPollInterval = 5 * time.Second
	// clipSegmentDelay is extra time after the end for Frigate to finish writing
	// the last recording segment (segments are 10 seconds long)
	clipSegmentDelay = 12 * time.Second
	// clipDownloadTimeout bounds a single clip download. Frigate builds clips on
	// demand, which can take longer than a normal API request
	clipDownloadTimeout = 2 * time.Minute
)

// clipPaddingSeconds is added before and after the clip, so it doesn't start
// or stop exactly on the detection
const clipPaddingSeconds = 2

// clipSource is where to fetch a clip from, and how to tell when it's complete
type clipSource struct {
	key     string // identifies the clip for caching
	infoURL string // Frigate API object with an end_time once finished
	clipURL string
	kind    string // "review" or "event", for logging
	id      string
}

// clipSourceFor returns the clip to send for an alert. In reviews mode this is
// the whole review, so the clip covers every object in the alert. Otherwise
// it's the event's own clip
func clipSourceFor(event models.Event) clipSource {
	server := config.ConfigData.Frigate.Server
	if event.Extra.ReviewID != "" {
		id := event.Extra.ReviewID
		return clipSource{
			key:     "review:" + id,
			infoURL: server + "/api/review/" + id,
			clipURL: server + "/api/review/" + id + "/clip.mp4",
			kind:    "review",
			id:      id,
		}
	}
	return clipSource{
		key:     "event:" + event.ID,
		infoURL: server + "/api/events/" + event.ID,
		clipURL: server + "/api/events/" + event.ID + "/clip.mp4",
		kind:    "event",
		id:      event.ID,
	}
}

// waitForClipEnd waits until the event / review has ended and Frigate has had
// time to write the last recording segment. Frigate builds clips of ongoing
// events up to "now", so fetching too early returns a truncated clip.
// Returns false if it didn't end before clipWaitTimeout
func waitForClipEnd(src clipSource) bool {
	deadline := time.Now().Add(clipWaitTimeout)
	for {
		if end, ok := fetchEndTime(src.infoURL); ok {
			// Wait for the padding after the end, plus the last segment to be written
			ready := time.Unix(0, int64(end*float64(time.Second))).
				Add(clipPaddingSeconds*time.Second + clipSegmentDelay)
			if wait := time.Until(ready); wait > 0 {
				time.Sleep(min(wait, clipPaddingSeconds*time.Second+clipSegmentDelay))
			}
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(clipPollInterval)
	}
}

// fetchEndTime returns the end_time of a Frigate event / review, and false if
// it hasn't ended yet or couldn't be read
func fetchEndTime(url string) (float64, bool) {
	body, err := util.HTTPGet(url, config.ConfigData.Frigate.Insecure, "", config.ConfigData.Frigate.Headers...)
	if err != nil {
		return 0, false
	}
	var info struct {
		EndTime *float64 `json:"end_time"`
	}
	if err := json.Unmarshal(body, &info); err != nil || info.EndTime == nil || *info.EndTime <= 0 {
		return 0, false
	}
	return *info.EndTime, true
}

// fetchClip waits for the event / review to finish, then downloads its clip.
// Returns nil if the clip isn't available
func fetchClip(src clipSource) []byte {
	if !waitForClipEnd(src) {
		log.Info().
			Str(src.kind+"_id", src.id).
			Dur("waited", clipWaitTimeout).
			Msg("Still in progress, sending the clip recorded so far")
	}

	params := util.BuildHTTPParams(map[string]string{"padding": strconv.Itoa(clipPaddingSeconds)})
	attempts := max(config.ConfigData.Alerts.General.MaxSnapRetry, 1)
	for attempt := 1; attempt <= attempts; attempt++ {
		data, err := util.HTTPGetWithTimeout(src.clipURL, config.ConfigData.Frigate.Insecure,
			clipDownloadTimeout, params, config.ConfigData.Frigate.Headers...)
		if err == nil && len(data) > 0 {
			return data
		}
		// Frigate returns 404 / empty while the clip isn't ready yet. Anything
		// else (ex. auth or server errors) won't fix itself by retrying
		if err != nil && err.Error() != "404" {
			log.Warn().
				Str(src.kind+"_id", src.id).
				Err(err).
				Msg("Could not access clip")
			return nil
		}
		if attempt < attempts {
			log.Info().
				Str(src.kind+"_id", src.id).
				Int("attempt", attempt).
				Int("max_attempts", attempts).
				Msg("Waiting for clip to be available")
			time.Sleep(clipPollInterval)
		}
	}
	return nil
}
