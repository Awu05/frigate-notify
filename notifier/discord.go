package notifier

import (
	"bytes"
	"context"
	"fmt"
	"io"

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

	// Collect attachments: snapshot if one was saved, plus the event clip if configured
	var files []*discord.File
	if event.HasSnapshot && snapshot != nil {
		files = append(files, discord.NewFile("snapshot.jpg", "", snapshot))
	}
	if profile.SendClip && event.HasClip {
		if clip := getDiscordClip(event, profile.MaxClipSize, profile.CompressClip); clip != nil {
			files = append(files, discord.NewFile("clip.mp4", "", clip))
		}
	}

	// Send alert
	builder := discord.NewWebhookMessageCreateBuilder()
	if profile.DisableEmbed {
		builder.SetContent(joinContent(content, message))
	} else {
		embed := discord.NewEmbedBuilder().SetDescription(message).SetTitle(title).SetColor(5793266)
		if event.HasSnapshot && snapshot != nil {
			embed.SetImage("attachment://snapshot.jpg")
		}
		builder.SetContent(content).SetEmbeds(embed.Build())
	}
	if len(files) > 0 {
		builder.SetFiles(files...)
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
}

// joinContent prepends optional message content to a plain-text Discord message
func joinContent(content string, message string) string {
	if content == "" {
		return message
	}
	return content + "\n" + message
}

// defaultDiscordMaxClipMB is Discord's upload limit for servers without boosts
const defaultDiscordMaxClipMB = 10

// getDiscordClip downloads the event clip and returns it if it fits under the
// configured size limit (in MB). If it's too large and compress is set, the
// clip is re-encoded with ffmpeg to fit. Returns nil if the clip is
// unavailable or can't be made small enough, in which case the alert is sent
// without it.
func getDiscordClip(event models.Event, maxMB int, compress bool) io.Reader {
	if maxMB <= 0 {
		maxMB = defaultDiscordMaxClipMB
	}
	clip := GetClip(event)
	if clip == nil {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Msg("Clip unavailable, sending alert without it")
		return nil
	}
	data, err := io.ReadAll(clip)
	if err != nil || len(data) == 0 {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Err(err).
			Msg("Unable to read clip, sending alert without it")
		return nil
	}
	limit := maxMB * 1024 * 1024
	if len(data) <= limit {
		return bytes.NewReader(data)
	}
	if !compress {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Int("clip_bytes", len(data)).
			Int("max_bytes", limit).
			Msg("Clip larger than max_clip_size, sending alert without it")
		return nil
	}

	compressed, err := compressClip(data, limit)
	if err != nil {
		log.Warn().
			Str("event_id", event.ID).
			Str("provider", "Discord").
			Int("clip_bytes", len(data)).
			Int("max_bytes", limit).
			Err(err).
			Msg("Unable to compress clip, sending alert without it")
		return nil
	}
	log.Info().
		Str("event_id", event.ID).
		Str("provider", "Discord").
		Int("original_bytes", len(data)).
		Int("compressed_bytes", len(compressed)).
		Msg("Clip compressed to fit max_clip_size")
	return bytes.NewReader(compressed)
}
