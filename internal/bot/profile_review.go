package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/OvyFlash/telegram-bot-api"
	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
)

const meaningTrigger = 0.05

type profileReviewer interface {
	MeaningScore(context.Context, string) (float64, error)
	AssessChannel(context.Context, string, string, structs.ProfileChannel) (float64, error)
}

// Only the moderator report carries these fields, never the cached moderation verdict.
type shadowReport struct {
	meaning *float64
	status  string
	replyID int
}

func (r shadowReport) summary() string {
	meaning := "not measured"
	if r.meaning != nil {
		meaning = strconv.FormatFloat(*r.meaning, 'f', -1, 64)
	}
	status := r.status
	if status == "" {
		status = "not checked"
	}
	return fmt.Sprintf("Meaning score: %s\nProfile channel (shadow only): %s\n", meaning, status)
}

func standaloneText(m *tgbotapi.Message) string {
	if m == nil || m.From == nil || m.From.IsBot || m.SenderChat != nil || m.ForwardOrigin != nil ||
		m.IsAutomaticForward || m.ReplyToMessage != nil || m.ExternalReply != nil || m.Quote != nil ||
		m.ReplyToStory != nil || m.ReplyToChecklistTaskID != 0 || m.ReplyToPollOptionID != "" {
		return ""
	}
	if text := strings.TrimSpace(m.Text); text != "" {
		return text
	}
	if len(m.Photo) > 0 {
		return strings.TrimSpace(m.Caption)
	}
	return visibleView.richMessageText(m.RichMessage)
}

func (b *Bot) inspectOpening(ctx context.Context, m *structs.Message, first bool) shadowReport {
	var r shadowReport
	if !first {
		return r
	}
	text := standaloneText(m.RawOriginal)
	if text == "" {
		return r
	}
	select {
	case b.reviewSlots <- struct{}{}:
		defer func() { <-b.reviewSlots }()
	default:
		r.status = "not checked (review busy)"
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	score, err := b.profileReviewer.MeaningScore(ctx, text)
	if err != nil {
		r.status = "not checked (meaning score unavailable)"
		return r
	}
	r.meaning = &score
	if score > meaningTrigger {
		r.status = fmt.Sprintf("not triggered (meaning > %.2f)", meaningTrigger)
		return r
	}
	channel, status := b.profileChannel(ctx, m.UserID)
	if status != "" {
		r.status = status
		return r
	}
	assessment, err := b.profileReviewer.AssessChannel(ctx, text, m.UserName, channel)
	if err != nil {
		r.status = "channel assessment unavailable"
		return r
	}
	r.status = fmt.Sprintf("%.2f (%s)", assessment, channelInputs(channel))
	if channel.Title != "" {
		r.status += " | " + clipped(channel.Title, 100)
	}
	return r
}

func channelInputs(c structs.ProfileChannel) string {
	switch {
	case c.Title == "":
		return "post only"
	case c.Post == "":
		return "title only"
	default:
		return "title and post"
	}
}

func (b *Bot) profileChannel(ctx context.Context, userID int64) (structs.ProfileChannel, string) {
	var channel structs.ProfileChannel
	var posts []tgbotapi.Message
	postErr := b.readProfile(ctx, tgbotapi.NewUserPersonalChatMessages(userID, 1), &posts)
	if profileRateLimited(postErr) {
		return channel, profileRateLimitStatus
	}
	if postErr == nil && len(posts) > 0 {
		post := posts[0]
		channel.Title = clipped(strings.TrimSpace(post.Chat.Title), 128)
		channel.Post = clipped(strings.TrimSpace(strings.Join([]string{post.Text, post.Caption, visibleView.richMessageText(post.RichMessage)}, "\n")), 600)
	}
	if channel.Title == "" {
		// The channel can be visible in the profile even when its latest post is unavailable.
		var info tgbotapi.ChatFullInfo
		err := b.readProfile(ctx, tgbotapi.ChatInfoConfig{ChatConfig: tgbotapi.ChatConfig{ChatID: userID}}, &info)
		if profileRateLimited(err) && channel.Post == "" {
			return channel, profileRateLimitStatus
		}
		if err == nil && info.PersonalChat != nil {
			channel.Title = clipped(strings.TrimSpace(info.PersonalChat.Title), 128)
		}
		if channel == (structs.ProfileChannel{}) {
			if err != nil || postErr != nil {
				return channel, "profile data unavailable"
			}
			return channel, "no visible channel content"
		}
	}
	return channel, ""
}

const profileRateLimitStatus = "profile lookup rate-limited by Telegram"

func profileRateLimited(err error) bool {
	var apiErr *tgbotapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusTooManyRequests
}

func (b *Bot) readProfile(ctx context.Context, config tgbotapi.Chattable, dst any) error {
	response, err := b.api.RequestWithContext(ctx, config)
	if err != nil {
		return err
	}
	return json.Unmarshal(response.Result, dst)
}

func clipped(text string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	return string(runes[:maxRunes-3]) + "..."
}
