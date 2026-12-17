package notifier

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/0x2142/frigate-notify/config"
	"github.com/0x2142/frigate-notify/models"
	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/webhook"
)

// SendDiscordMessage pushes alert message to Discord via webhook
func SendDiscordMessage(event models.Event, snapshot io.Reader, provider notifMeta) {
	profile := config.ConfigData.Alerts.Discord[provider.index]
	status := &config.Internal.Status.Notifications.Discord[provider.index]

	var message string
	// Build notification
	if profile.Template != "" {
		message = renderMessage(profile.Template, event, "message", "Discord")
	} else {
		message = renderMessage("markdown", event, "message", "Discord")
	}

	// Connect to Discord
	client, err := webhook.NewWithURL(profile.Webhook)
	if err != nil {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Int("provider_id", provider.index).
			Err(err).
			Msg("Unable to send alert")
		status.NotifFailure(err.Error())
		return
	}
	defer client.Close(context.TODO())

	var title string
	if profile.Title != "" {
		title = renderMessage(profile.Title, event, "title", "discord")
	} else {
		title = renderMessage(config.ConfigData.Alerts.General.Title, event, "title", "discord")
	}

	title = fmt.Sprintf("**%v**\n\n", title)
	message = title + message

	// Optional message content (ex. user / role mentions). Discord only
	// triggers mention notifications from message content, not from embeds
	var content string
	if profile.Content != "" {
		content = renderMessage(profile.Content, event, "content", "Discord")
	}

	// Send alert & attach snapshot if one was saved. The clip, if enabled, is
	// added afterwards by editing this message, so it never delays the alert
	builder := discord.NewWebhookMessageCreateBuilder()
	if profile.DisableEmbed {
		builder.SetContent(joinContent(content, message))
	} else {
		embed := discord.NewEmbedBuilder().SetDescription(message).SetTitle(title).SetColor(5793266)
		if event.HasSnapshot {
			embed.SetImage("attachment://snapshot.jpg")
		}
		builder.SetContent(content).SetEmbeds(embed.Build())
	}
	if event.HasSnapshot {
		builder.SetFiles(discord.NewFile("snapshot.jpg", "", snapshot))
	}
	msg, err := client.CreateMessage(builder.Build())
	log.Trace().
		Str("event_id", event.ID).
		Int("provider_id", provider.index).
		Interface("payload", msg).
		Msg("Send Discord Alert")
	if err != nil {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Int("provider_id", provider.index).
			Err(err).
			Msg("Unable to send alert")
		status.NotifFailure(err.Error())
		return
	}
	log.Info().
		Str("event_id", event.ID).
		Str("provider", "Discord").
		Int("provider_id", provider.index).
		Msg("Alert sent")
	status.NotifSuccess()

	if profile.SendClip && event.HasClip {
		attachDiscordClip(client, msg, event, profile, provider)
	}
}

// attachDiscordClip edits a sent alert to add the event clip, keeping the
// existing attachments (snapshot). Failures are logged only, since the alert
// itself has already been delivered.
func attachDiscordClip(client webhook.Client, msg *discord.Message, event models.Event, profile models.Discord, provider notifMeta) {
	clip := getDiscordClip(event, clipOptions{
		maxMB:    profile.MaxClipSize,
		compress: profile.CompressClip,
		reencode: profile.ReencodeClip,
	})
	if clip == nil {
		return
	}
	update := discord.NewWebhookMessageUpdateBuilder().
		RetainAttachments(msg.Attachments...).
		// No description: Discord shows any attachment description as alt text,
		// which mobile apps display as an "ALT" badge over the video
		AddFiles(discord.NewFile("clip.mp4", "", clip))
	if _, err := client.UpdateMessage(msg.ID, update.Build()); err != nil {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Int("provider_id", provider.index).
			Err(err).
			Msg("Unable to attach clip to alert")
		return
	}
	log.Info().
		Str("event_id", event.ID).
		Str("provider", "Discord").
		Int("provider_id", provider.index).
		Msg("Clip attached to alert")
}

// joinContent prepends optional message content to a plain-text Discord message
func joinContent(content string, message string) string {
	if content == "" {
		return message
	}
	return content + "\n" + message
}

// defaultDiscordMaxClipMB is Discord's default per-file upload limit (20 MB)
// for users, bots and webhooks
const defaultDiscordMaxClipMB = 20

// discordClipCacheTTL is how long a prepared clip is kept so that other
// Discord profiles alerting on the same event can reuse it
const discordClipCacheTTL = 2 * time.Minute

// discordClipEntry holds a clip being prepared or ready to send. done is
// closed once data is set (nil if the clip couldn't be used)
type discordClipEntry struct {
	done chan struct{}
	data []byte
}

var discordClips = struct {
	sync.Mutex
	m map[string]*discordClipEntry
}{m: make(map[string]*discordClipEntry)}

// clipOptions are the Discord profile settings that affect how a clip is prepared
type clipOptions struct {
	maxMB    int  // size limit in MB, 0 for the default
	compress bool // re-encode clips that are too big or not H.264/AAC
	reencode bool // always re-encode, for compatibility with phones
}

// loadDiscordClipFn prepares a clip. A variable so tests can replace it
var loadDiscordClipFn = loadDiscordClip

// getDiscordClip returns the clip for an alert, prepared to fit under the
// configured size limit (in MB). It waits for the event / review to end so the
// clip is complete. If compress is set, oversized clips and clips Discord
// can't play inline are re-encoded with ffmpeg. Returns nil if the clip is
// unavailable or can't be used, in which case the alert is left without it.
//
// The result is shared between Discord profiles with the same settings, so
// the clip is only downloaded and re-encoded once per alert.
func getDiscordClip(event models.Event, opts clipOptions) io.Reader {
	if opts.maxMB <= 0 {
		opts.maxMB = defaultDiscordMaxClipMB
	}
	src := clipSourceFor(event)
	key := fmt.Sprintf("%s|%d|%t|%t", src.key, opts.maxMB, opts.compress, opts.reencode)

	discordClips.Lock()
	entry, found := discordClips.m[key]
	if !found {
		entry = &discordClipEntry{done: make(chan struct{})}
		discordClips.m[key] = entry
	}
	discordClips.Unlock()

	if found {
		<-entry.done
	} else {
		prepareDiscordClipEntry(entry, event, src, opts)
		time.AfterFunc(discordClipCacheTTL, func() {
			discordClips.Lock()
			if discordClips.m[key] == entry {
				delete(discordClips.m, key)
			}
			discordClips.Unlock()
		})
	}

	if entry.data == nil {
		return nil
	}
	return bytes.NewReader(entry.data)
}

// prepareDiscordClipEntry loads the clip into entry. done is always closed,
// even if preparing the clip panics, so other profiles waiting on the same
// clip are never left blocked
func prepareDiscordClipEntry(entry *discordClipEntry, event models.Event, src clipSource, opts clipOptions) {
	defer close(entry.done)
	defer func() {
		if r := recover(); r != nil {
			entry.data = nil
			log.Error().
				Str("event_id", event.ID).
				Str("provider", "Discord").
				Interface("panic", r).
				Msg("Unable to prepare clip, alert sent without it")
		}
	}()
	entry.data = loadDiscordClipFn(event, src, opts)
}

// loadDiscordClip downloads the alert clip from Frigate and prepares it for
// upload. Returns nil if the clip can't be used.
func loadDiscordClip(event models.Event, src clipSource, opts clipOptions) []byte {
	data := fetchClip(src)
	if len(data) == 0 {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Msg("Clip unavailable, alert sent without it")
		return nil
	}
	// Discord's limits are in decimal megabytes
	limit := opts.maxMB * 1000 * 1000

	if !opts.compress && !opts.reencode {
		if len(data) > limit {
			log.Warn().
				Str("event_id", event.ID).
				Str("provider", "Discord").
				Int("clip_bytes", len(data)).
				Int("max_bytes", limit).
				Msg("Clip larger than max_clip_size, alert sent without it")
			return nil
		}
		return data
	}

	prepared, action, err := prepareClip(data, limit, opts.reencode)
	if err != nil {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Int("clip_bytes", len(data)).
			Int("max_bytes", limit).
			Err(err).
			Msg("Unable to compress clip, alert sent without it")
		return nil
	}
	switch action {
	case clipAudioConverted:
		log.Info().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Int("original_bytes", len(data)).
			Int("converted_bytes", len(prepared)).
			Msg("Clip audio converted to AAC for Discord")
	case clipReencoded:
		log.Info().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Int("original_bytes", len(data)).
			Int("compressed_bytes", len(prepared)).
			Msg("Clip re-encoded for Discord")
	}
	return prepared
}

// resetDiscordClipCache clears cached clips (used by tests)
func resetDiscordClipCache() {
	discordClips.Lock()
	discordClips.m = make(map[string]*discordClipEntry)
	discordClips.Unlock()
}
