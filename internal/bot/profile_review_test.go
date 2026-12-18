package bot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tgbotapi "github.com/OvyFlash/telegram-bot-api"
	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
	"github.com/redis/go-redis/v9"
)

const (
	methodGetMe    = "getMe"
	methodGetChat  = "getChat"
	methodGetPosts = "getUserPersonalChatMessages"
)

type profileHTTP func(*http.Request) (*http.Response, error)

func (f profileHTTP) Do(r *http.Request) (*http.Response, error) { return f(r) }

func testProfileAPI(t *testing.T, client profileHTTP) *tgbotapi.BotAPI {
	t.Helper()
	api, err := tgbotapi.NewBotAPIWithOptions("test", tgbotapi.WithAPIEndpoint("https://example.invalid/%s/%s"), tgbotapi.WithHTTPClient(client))
	if err != nil {
		t.Fatal(err)
	}
	return api
}

type stubReviewer struct {
	meaning float64
	verdict string
	reason  string
	calls   int
	profile structs.Profile
	err     error
}

func (s *stubReviewer) MeaningScore(context.Context, string) (float64, error) {
	s.calls++
	return s.meaning, nil
}

func (s *stubReviewer) AssessProfile(_ context.Context, _, _ string, p structs.Profile) (structs.ProfileAssessment, error) {
	s.profile = p
	decision := s.verdict
	if decision == "" {
		decision = structs.ProfileSpam
	}
	return structs.ProfileAssessment{Decision: decision, Reason: s.reason}, s.err
}

func opening() *structs.Message {
	return &structs.Message{UserID: 42, ChannelID: -10, MessageID: 5,
		RawOriginal: &tgbotapi.Message{From: &tgbotapi.User{ID: 42}, Text: "DD"}}
}

type primaryResult struct{ structs.SpamCheckResult }

func (p primaryResult) CheckForSpam(context.Context, *structs.Message, bool) (structs.SpamCheckResult, error) {
	return p.SpamCheckResult, nil
}

type redisRecorder struct{ commands []string }

func (*redisRecorder) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*redisRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (r *redisRecorder) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		r.commands = append(r.commands, fmt.Sprintf("%s %v", cmd.Name(), cmd.Args()[1]))
		return nil
	}
}

const ban = "banChatMember"
const restrict = "restrictChatMember"

func requireForm(t *testing.T, r *http.Request, key, value string) {
	t.Helper()
	if r.FormValue(key) != value {
		t.Fatalf("%s = %q, want %q", key, r.FormValue(key), value)
	}
}

func moderationAPI(t *testing.T, banDenied bool, methods *[]string, report *string) *tgbotapi.BotAPI {
	t.Helper()
	return testProfileAPI(t, func(r *http.Request) (*http.Response, error) {
		method := path.Base(r.URL.Path)
		*methods = append(*methods, method)
		var result string
		switch method {
		case methodGetMe:
			result = `{"id":2,"is_bot":true}`
		case "forwardMessage":
			result = `{"message_id":12}`
		case methodGetChat:
			result = `{"bio":"test bio"}`
		case methodGetPosts:
			requireForm(t, r, "user_id", "42")
			requireForm(t, r, "limit", "1")
			result = `[{"chat":{"title":"Phone shop"},"caption":"sale"}]`
		case "deleteMessage":
			requireForm(t, r, "chat_id", "-10")
			requireForm(t, r, "message_id", "5")
			result = "true"
		case ban, restrict:
			requireForm(t, r, "chat_id", "-10")
			requireForm(t, r, "user_id", "42")
			if banDenied {
				return &http.Response{Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden"}`))}, nil
			}
			result = "true"
		case "sendMessage":
			if r.FormValue("chat_id") != "-20" || !strings.Contains(r.FormValue("reply_parameters"), `"message_id":12`) {
				t.Fatal("wrong report target", r.Form)
			}
			*report = r.FormValue("text")
			result = `{"message_id":13}`
		default:
			t.Fatalf("unexpected action: %s", method)
		}
		return &http.Response{Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":` + result + "}"))}, nil
	})
}

func TestProfileModeration(t *testing.T) {
	for _, tc := range []struct {
		name, decision, sanction, report                               string
		autoBan, cached, primarySpam, reviewError, noRights, banDenied bool
	}{
		{name: "profile spam", autoBan: true, sanction: ban, report: "Profile decision: spam"},
		{name: "cached primary pass", autoBan: true, cached: true, sanction: ban, report: "User banned"},
		{name: "shadow mode", report: "Profile decision (shadow only): spam"},
		{name: "profile pass", autoBan: true, decision: structs.ProfilePass, report: "Profile decision: pass"},
		{name: "failed review", autoBan: true, reviewError: true, report: profileDecisionUnavailable},
		{name: "missing rights", autoBan: true, noRights: true, report: "User not banned: missing permissions"},
		{name: "telegram refused ban", autoBan: true, banDenied: true, sanction: ban, report: "User ban failed"},
		{name: "primary spam unchanged", autoBan: true, primarySpam: true, sanction: restrict, report: "Profile decision: not checked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var methods []string
			var report string
			api := moderationAPI(t, tc.banDenied, &methods, &report)
			rdb := redis.NewClient(&redis.Options{})
			t.Cleanup(func() { _ = rdb.Close() })
			rec := &redisRecorder{}
			rdb.AddHook(rec)
			s := &stubReviewer{meaning: 0.10, verdict: tc.decision}
			if tc.reviewError {
				s.err = errors.New("unavailable")
			}
			primary := primaryResult{structs.SpamCheckResult{SpamScore: 0.05, ValueScore: new(0.85), FromCache: tc.cached}}
			if tc.primarySpam {
				primary.SpamScore = 0.9
			}
			b := Bot{api: api, redis: rdb, spamProcessor: primary, logger: slog.Default(), config: &Config{Threshold: 0.59, ProfileAutoBan: tc.autoBan, LogChannels: map[int64]int64{-10: -20}}, profileReviewer: s, reviewSlots: make(chan struct{}, 1), adminCache: map[int64]AdminRights{-10: {CanDeleteMessages: !tc.noRights, CanRestrictMembers: !tc.noRights}}}
			b.processTelegramMessage(t.Context(), opening(), false, true)
			want := []string{methodGetMe}
			if !tc.primarySpam {
				want = append(want, methodGetPosts, methodGetChat)
				if s.profile != (structs.Profile{Title: "Phone shop", Post: "sale", Bio: "test bio"}) {
					t.Fatal("profile data missing")
				}
			}
			want = append(want, "forwardMessage")
			if tc.sanction != "" {
				want = append(want, "deleteMessage", tc.sanction)
			}
			want = append(want, "sendMessage")
			if !slices.Equal(methods, want) || !strings.Contains(report, tc.report) {
				t.Fatalf("methods=%v, report=%s", methods, report)
			}
			if !tc.primarySpam && !strings.Contains(report, "Spam Score: 0.05 / 0.59") {
				t.Fatal("primary score was overwritten")
			}
			spam := tc.sanction != "" || tc.noRights
			if slices.Contains(rec.commands, "incr 42:-10") == spam || slices.Contains(rec.commands, "incr stats:spam_count:-10") != spam || slices.Contains(rec.commands, "del watch:msg:-10:5") != spam {
				t.Fatalf("unexpected Redis commands: %v", rec.commands)
			}
		})
	}
}

func TestShadowGate(t *testing.T) {
	s := &stubReviewer{meaning: 0.101}
	b := Bot{profileReviewer: s, reviewSlots: make(chan struct{}, 1)}
	m := opening()
	b.inspectOpening(t.Context(), m, false)
	for _, modify := range []func(*tgbotapi.Message){
		func(m *tgbotapi.Message) { m.ReplyToMessage = &tgbotapi.Message{} },
		func(m *tgbotapi.Message) { m.ExternalReply = &tgbotapi.ExternalReplyInfo{} },
		func(m *tgbotapi.Message) { m.ReplyToStory = &tgbotapi.Story{} },
		func(m *tgbotapi.Message) { m.Quote = &tgbotapi.TextQuote{} },
		func(m *tgbotapi.Message) { m.ForwardOrigin = &tgbotapi.MessageOrigin{} },
		func(m *tgbotapi.Message) { m.SenderChat = &tgbotapi.Chat{} },
	} {
		msg := opening()
		modify(msg.RawOriginal)
		b.inspectOpening(t.Context(), msg, true)
	}
	if s.calls != 0 {
		t.Fatal("ineligible message reached the reviewer")
	}
	r := b.inspectOpening(t.Context(), m, true)
	if s.calls != 1 || r.meaning == nil || r.status != "not triggered (meaning > 0.10)" {
		t.Fatalf("unexpected report: %+v", r)
	}
}

func TestProfileDecisionLog(t *testing.T) {
	for _, tc := range []struct {
		decision string
		err      error
	}{
		{decision: structs.ProfilePass}, {decision: structs.ProfileSpam}, {err: errors.New("API unavailable")},
	} {
		var logs bytes.Buffer
		var methods []string
		var report string
		rdb := redis.NewClient(&redis.Options{})
		t.Cleanup(func() { _ = rdb.Close() })
		rdb.AddHook(&redisRecorder{})
		reviewer := &stubReviewer{meaning: 0.05, verdict: tc.decision, reason: "Объяснение\nмодели.", err: tc.err}
		b := Bot{
			api: moderationAPI(t, false, &methods, &report), redis: rdb, logger: slog.New(slog.NewJSONHandler(&logs, nil)),
			spamProcessor:   primaryResult{structs.SpamCheckResult{SpamScore: 0.45, ValueScore: new(0.01), Reasoning: "primary reason"}},
			config:          &Config{Threshold: 0.59, LogChannels: map[int64]int64{-10: -20}},
			profileReviewer: reviewer, reviewSlots: make(chan struct{}, 1),
		}
		b.processTelegramMessage(t.Context(), opening(), false, true)
		event := profileLogEvent(t, logs.String())
		for key, want := range map[string]any{
			"level": "INFO", "channelID": -10.0, "messageID": 5.0, "userID": 42.0, "primarySpamScore": 0.45,
			"valueScore": 0.01, "valueThreshold": 0.50,
			"meaningScore": 0.05, "meaningThreshold": 0.10, "profileFields": "bio,channel_title,latest_channel_post",
		} {
			if event[key] != want {
				t.Errorf("%s = %v, want %v", key, event[key], want)
			}
		}
		if tc.err != nil {
			if event["status"] != profileDecisionUnavailable || event["decision"] != nil || event["modelReason"] != nil {
				t.Fatalf("failed check looks like a decision: %v", event)
			}
		} else if event["decision"] != tc.decision || event["modelReason"] != "Объяснение модели." {
			t.Fatalf("missing model verdict or explanation: %v", event)
		}
		if strings.Contains(report, "Объяснение") || strings.Contains(logs.String(), "test bio") || strings.Contains(logs.String(), "Phone shop") || strings.Contains(logs.String(), "sale") {
			t.Fatal("unexpected disclosure of profile data or model explanation")
		}
	}
}

func profileLogEvent(t *testing.T, logs string) map[string]any {
	t.Helper()
	var result map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event["msg"] == "Profile check result" {
			if result != nil {
				t.Fatal("duplicate profile log event")
			}
			result = event
		}
	}
	if result == nil {
		t.Fatal("missing profile log event")
	}
	return result
}

func TestStandaloneRichText(t *testing.T) {
	m := opening().RawOriginal
	want := standaloneText(m)
	m.Text = ""
	if err := json.Unmarshal([]byte(`{"blocks":[{"type":"paragraph","text":"DD"}]}`), &m.RichMessage); err != nil {
		t.Fatal(err)
	}
	if got := standaloneText(m); got != want || got != "DD" {
		t.Fatalf("rich opening = %q, plain = %q", got, want)
	}
	m.ReplyToMessage = &tgbotapi.Message{}
	if got := standaloneText(m); got != "" {
		t.Fatalf("included rich reply: %q", got)
	}
}

func TestStandalonePhotoCaption(t *testing.T) {
	m := opening().RawOriginal
	m.Text = ""
	m.Photo = []tgbotapi.PhotoSize{{FileID: "telegram-photo-id"}}
	for _, tc := range []struct{ caption, want string }{
		{" DD ", "DD"}, {"", ""}, {"   ", ""},
	} {
		m.Caption = tc.caption
		if got := standaloneText(m); got != tc.want {
			t.Errorf("photo caption %q: got %q, want %q", tc.caption, got, tc.want)
		}
	}
	m.Caption = "DD"
	m.ReplyToMessage = &tgbotapi.Message{}
	if got := standaloneText(m); got != "" {
		t.Errorf("included a photo reply: %q", got)
	}
}

func TestShadowLookupFallback(t *testing.T) {
	const noChannel = `{"ok":false,"error_code":400,"description":"Bad Request: USER_PERSONAL_CHANNEL_MISSING"}`
	const unavailable = `{"ok":false,"error_code":400,"description":"not found"}`
	const rateLimited = `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":30}}`
	const noPosts = `{"ok":true,"result":[]}`
	const noPersonalChat = `{"ok":true,"result":{}}`
	for _, tc := range []struct{ name, posts, chat, status string }{
		{"bio without channel", noChannel, `{"ok":true,"result":{"bio":"contact for wholesale"}}`, structs.ProfileSpam},
		{"explicitly no channel", noChannel, noPersonalChat, noVisibleProfileData},
		{"no posts and no linked channel", noPosts, noPersonalChat, noVisibleProfileData},
		{"post lookup failed and no linked channel visible", unavailable, noPersonalChat, profileDataUnavailable},
		{"lookup errors", unavailable, unavailable, profileDataUnavailable},
		{"title only", unavailable, `{"ok":true,"result":{"personal_chat":{"title":"Shop"}}}`, structs.ProfileSpam},
		{"post only", `{"ok":true,"result":[{"text":"Sale"}]}`, unavailable, structs.ProfileSpam},
		{"post lookup rate-limited", rateLimited, "", profileRateLimitStatus},
		{"title lookup rate-limited", noPosts, rateLimited, profileRateLimitStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := testProfileAPI(t, func(r *http.Request) (*http.Response, error) {
				body, ok := map[string]string{methodGetMe: `{"ok":true,"result":{}}`, methodGetChat: tc.chat, methodGetPosts: tc.posts}[path.Base(r.URL.Path)]
				if !ok {
					return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
				}
				if body == "" {
					t.Fatalf("unexpected fallback call %s", r.URL.Path)
				}
				return &http.Response{Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			s := &stubReviewer{}
			b := Bot{api: api, profileReviewer: s, reviewSlots: make(chan struct{}, 1)}
			r := b.inspectOpening(t.Context(), opening(), true)
			if r.outcome() != tc.status {
				t.Fatalf("unexpected report: %+v", r)
			}
			if s.profile != (structs.Profile{}) {
				s.err = errors.New("review unavailable")
				if failed := b.inspectOpening(t.Context(), opening(), true); failed.status != profileDecisionUnavailable {
					t.Fatalf("unexpected error report: %+v", failed)
				}
			}
		})
	}
}

func TestProfileAvatarWithoutChannel(t *testing.T) {
	for _, tc := range []struct {
		name, photo, bio, status string
		wantAvatar               bool
	}{
		{"avatar alone", "\xff\xd8\xff jpeg", "", structs.ProfileSpam, true},
		{"broken avatar alone", "not an image", "", profileDataUnavailable, false},
		{"broken avatar with bio", "not an image", "bio", structs.ProfileSpam, false},
		{"oversized avatar", "\xff\xd8\xff" + strings.Repeat("x", 1<<20), "", profileDataUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := testProfileAPI(t, func(r *http.Request) (*http.Response, error) {
				body := ""
				switch path.Base(r.URL.Path) {
				case methodGetMe:
					body = `{"ok":true,"result":{}}`
				case methodGetPosts:
					body = `{"ok":false,"error_code":400,"description":"Bad Request: USER_PERSONAL_CHANNEL_MISSING"}`
				case methodGetChat:
					body = fmt.Sprintf(`{"ok":true,"result":{"bio":%q,"photo":{"big_file_id":"avatar"}}}`, tc.bio)
				case "getFile":
					body = `{"ok":true,"result":{"file_path":"photos/profile.jpg"}}`
				case "profile.jpg":
					body = tc.photo
				default:
					t.Fatalf("unexpected Telegram action: %s", r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			s := &stubReviewer{}
			b := Bot{api: api, profileReviewer: s, reviewSlots: make(chan struct{}, 1)}
			r := b.inspectOpening(t.Context(), opening(), true)
			if r.outcome() != tc.status || (s.profile.Avatar != nil) != tc.wantAvatar || s.profile.Bio != tc.bio {
				t.Fatalf("status = %s, avatar = %t, bio = %q", r.status, s.profile.Avatar != nil, s.profile.Bio)
			}
		})
	}
}

func TestRichOpeningUsesOnlyVisibleContent(t *testing.T) {
	for _, tc := range []struct{ name, block, visible, metadata string }{
		{"nested link", `{"type":"paragraph","text":[{"type":"bold","text":{"type":"url","text":"DD","url":"https://example.invalid/"}}]}`, "DD", "https://example.invalid/"},
		{"photo", `{"type":"photo","photo":[]}`, "", "MEDIA: photo"},
		{"caption", `{"type":"photo","photo":[],"caption":{"text":"DD"}}`, "DD", "MEDIA: photo"},
		{"map", `{"type":"map","location":{"latitude":42,"longitude":3},"caption":{"text":"Here"}}`, "Here", "LOCATION:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := opening().RawOriginal
			m.Text = ""
			if err := json.Unmarshal([]byte(`{"blocks":[`+tc.block+`]}`), &m.RichMessage); err != nil {
				t.Fatal(err)
			}
			if got := standaloneText(m); got != tc.visible {
				t.Fatalf("visible content = %q; want %q", got, tc.visible)
			}
			if got := richMessageSummary(m.RichMessage); !strings.Contains(got, tc.metadata) {
				t.Fatalf("primary moderation lost metadata: %q", got)
			}
		})
	}
}

func TestModeratorReportLength(t *testing.T) {
	const action = "Checked"
	m := opening()
	m.MessageTime = time.Unix(1000, 0)
	m.ReceivedAt = m.MessageTime
	var got string
	api := testProfileAPI(t, func(r *http.Request) (*http.Response, error) {
		if path.Base(r.URL.Path) == "sendMessage" {
			got = r.FormValue("text")
		}
		return &http.Response{Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{}}`))}, nil
	})
	b := Bot{api: api, logger: slog.Default(), config: &Config{}}
	send := func(reason string) {
		b.sendCheckResultMessage(action, m, structs.SpamCheckResult{Reasoning: reason}, m.MessageTime.Add(time.Second), -20, false, profileReport{})
	}
	send("")
	const timing = "\nTime to delete: 0.0/1.0 seconds"
	if !strings.HasSuffix(got, timing) {
		t.Fatal("missing deletion timing")
	}
	prefix := strings.TrimSuffix(got, timing)
	room := telegramTextLimit - utf8.RuneCountInString(got)
	reason := strings.Repeat("🍎", room)
	send(reason)
	if got != prefix+reason+timing {
		t.Fatal("report at the character limit was truncated")
	}
	send(reason + "!")
	if got != prefix+strings.Repeat("🍎", room-3)+"..."+timing {
		t.Fatal("oversized report did not preserve fields, UTF-8 and timing")
	}
}
