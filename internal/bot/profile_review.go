package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/OvyFlash/telegram-bot-api"
	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
)

const meaningTrigger = 0.10

type profileReviewer interface {
	MeaningScore(context.Context, string) (float64, error)
	AssessProfile(context.Context, string, string, structs.Profile) (structs.ProfileAssessment, error)
}

// The live profile decision must not be cached with the primary score.
type profileReport struct {
	meaning  *float64
	decision string
	reason   string
	sources  string
	status   string
	replyID  int
}

func (r profileReport) shouldBan(autoBan bool) bool {
	return autoBan && r.decision == structs.ProfileSpam
}

func (r profileReport) outcome() string {
	if r.decision != "" {
		return r.decision
	}
	if r.status != "" {
		return r.status
	}
	return "not checked"
}

func (r profileReport) summary(autoBan bool) string {
	meaning := "not measured"
	if r.meaning != nil {
		meaning = strconv.FormatFloat(*r.meaning, 'f', -1, 64)
	}
	label := "Profile decision"
	if !autoBan {
		label += " (shadow only)"
	}
	return fmt.Sprintf("Meaning score: %s\n%s: %s\n", meaning, label, r.outcome())
}

// Keep diagnostic evidence out of the Telegram report and the moderation cache.
func (r profileReport) log(ctx context.Context, logger *slog.Logger, m *structs.Message, primary structs.SpamCheckResult) {
	attrs := []slog.Attr{
		slog.Int64("userID", m.UserID), slog.Int64("channelID", m.ChannelID), slog.Int64("messageID", m.MessageID),
		slog.Float64("primarySpamScore", primary.SpamScore), slog.Float64("meaningThreshold", meaningTrigger),
		slog.Float64("valueThreshold", valueThreshold),
	}
	if primary.ValueScore != nil {
		attrs = append(attrs, slog.Float64("valueScore", *primary.ValueScore))
	}
	if r.meaning != nil {
		attrs = append(attrs, slog.Float64("meaningScore", *r.meaning))
	}
	if r.sources != "" {
		attrs = append(attrs, slog.String("profileFields", r.sources))
	}
	if r.decision != "" {
		reason := clipped(strings.Join(strings.Fields(r.reason), " "), 400)
		if reason == "" {
			reason = "model returned no explanation"
		}
		attrs = append(attrs, slog.String("decision", r.decision), slog.String("modelReason", reason))
	} else {
		attrs = append(attrs, slog.String("status", r.outcome()))
	}
	logger.LogAttrs(ctx, slog.LevelInfo, "Profile check result", attrs...)
}

func profileFields(p structs.Profile) string {
	var fields []string
	if p.Bio != "" {
		fields = append(fields, "bio")
	}
	if p.Avatar != nil {
		fields = append(fields, "avatar")
	}
	if p.Title != "" {
		fields = append(fields, "channel_title")
	}
	if p.Post != "" {
		fields = append(fields, "latest_channel_post")
	}
	if len(fields) == 0 {
		return "none"
	}
	return strings.Join(fields, ",")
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

func (b *Bot) inspectOpening(ctx context.Context, m *structs.Message, first bool) profileReport {
	var r profileReport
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
	profile, status := b.lookupProfile(ctx, m.UserID)
	r.sources = profileFields(profile)
	if status != "" {
		r.status = status
		return r
	}
	result, err := b.profileReviewer.AssessProfile(ctx, text, m.UserName, profile)
	if err != nil {
		r.status = profileDecisionUnavailable
		return r
	}
	r.decision, r.reason = result.Decision, result.Reason
	return r
}

func (b *Bot) lookupProfile(ctx context.Context, userID int64) (structs.Profile, string) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	var profile structs.Profile
	var posts []tgbotapi.Message
	postErr := b.readProfile(ctx, tgbotapi.NewUserPersonalChatMessages(userID, 1), &posts)
	if profileRateLimited(postErr) {
		return profile, profileRateLimitStatus
	}
	if postErr == nil && len(posts) > 0 {
		post := posts[0]
		profile.Title = clipped(strings.TrimSpace(post.Chat.Title), 128)
		profile.Post = clipped(strings.TrimSpace(strings.Join([]string{post.Text, post.Caption, visibleView.richMessageText(post.RichMessage)}, "\n")), 600)
	}
	var info tgbotapi.ChatFullInfo
	infoErr := b.readProfile(ctx, tgbotapi.ChatInfoConfig{ChatConfig: tgbotapi.ChatConfig{ChatID: userID}}, &info)
	if infoErr == nil {
		profile.Bio = clipped(strings.TrimSpace(info.Bio), 512)
		if profile.Title == "" && info.PersonalChat != nil {
			profile.Title = clipped(strings.TrimSpace(info.PersonalChat.Title), 128)
		}
		if info.Photo != nil {
			profile.Avatar, infoErr = b.profileAvatar(ctx, info.Photo)
		}
	}
	switch {
	case profile != (structs.Profile{}):
		return profile, ""
	case profileRateLimited(infoErr):
		return profile, profileRateLimitStatus
	case infoErr != nil || (postErr != nil && !profileChannelMissing(postErr)):
		return profile, profileDataUnavailable
	default:
		return profile, noVisibleProfileData
	}
}

const (
	profileRateLimitStatus     = "profile lookup rate-limited by Telegram"
	noVisibleProfileData       = "no visible profile data"
	profileDecisionUnavailable = "profile decision unavailable"
	profileDataUnavailable     = "profile data unavailable"
)

func (b *Bot) profileAvatar(ctx context.Context, photo *tgbotapi.ChatPhoto) (*structs.Image, error) {
	const limit = 1 << 20 // Telegram's large chat photo is 640x640.
	id := photo.BigFileID
	if id == "" {
		id = photo.SmallFileID
	}
	if id == "" {
		return nil, nil
	}
	var file tgbotapi.File
	if err := b.readProfile(ctx, tgbotapi.FileConfig{FileID: id}, &file); err != nil {
		return nil, err
	}
	if file.FilePath == "" || file.FileSize > limit {
		return nil, errors.New("unavailable avatar file")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.api.FileURL(file), nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.api.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("avatar download failed")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return nil, errors.New("invalid avatar data")
	}
	switch http.DetectContentType(data) {
	case "image/jpeg", "image/png", "image/webp":
		image := structs.Image(data)
		return &image, nil
	default:
		return nil, errors.New("unsupported avatar format")
	}
}

func profileChannelMissing(err error) bool {
	var apiErr *tgbotapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusBadRequest &&
		strings.TrimPrefix(apiErr.Message, "Bad Request: ") == "USER_PERSONAL_CHANNEL_MISSING"
}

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
