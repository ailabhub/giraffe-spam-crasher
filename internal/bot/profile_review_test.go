package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tgbotapi "github.com/OvyFlash/telegram-bot-api"
	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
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
	calls   int
	channel structs.ProfileChannel
	err     error
}

func (s *stubReviewer) MeaningScore(context.Context, string) (float64, error) {
	s.calls++
	return s.meaning, nil
}

func (s *stubReviewer) AssessChannel(_ context.Context, _, _ string, c structs.ProfileChannel) (float64, error) {
	s.channel = c
	return 0.95, s.err
}

func opening() *structs.Message {
	return &structs.Message{UserID: 42, ChannelID: -10, MessageID: 5,
		RawOriginal: &tgbotapi.Message{From: &tgbotapi.User{ID: 42}, Text: "DD"}}
}

func TestShadowReportInModeratorChannel(t *testing.T) {
	var report, methods []string
	client := profileHTTP(func(r *http.Request) (*http.Response, error) {
		method := path.Base(r.URL.Path)
		methods = append(methods, method)
		var result string
		switch method {
		case "getMe":
			result = `{"id":2,"is_bot":true}`
		case "forwardMessage":
			result = `{"message_id":12}`
		case "getUserPersonalChatMessages":
			if r.FormValue("user_id") != "42" || r.FormValue("limit") != "1" {
				t.Fatal("unexpected channel lookup", r.Form)
			}
			result = `[{"chat":{"title":"Phone shop"},"caption":"sale"}]`
		case "sendMessage":
			if r.FormValue("chat_id") != "-20" || !strings.Contains(r.FormValue("reply_parameters"), `"message_id":12`) {
				t.Fatal("report not attached to forwarded message in moderator channel", r.Form)
			}
			report = append(report, r.FormValue("text"))
			result = `{"message_id":13}`
		default:
			t.Fatalf("unexpected Telegram action: %s", method)
		}
		return &http.Response{Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":` + result + "}"))}, nil
	})
	api := testProfileAPI(t, client)
	s := &stubReviewer{meaning: 0.05}
	b := Bot{api: api, logger: slog.Default(), config: &Config{Threshold: 0.59, LogChannels: map[int64]int64{-10: -20}}, profileReviewer: s, reviewSlots: make(chan struct{}, 1)}
	b.forwardMessageToLogChannel(t.Context(), opening(), structs.SpamCheckResult{SpamScore: 0.10}, true, false)
	if len(report) != 1 || s.channel != (structs.ProfileChannel{Title: "Phone shop", Post: "sale"}) || len(methods) != 4 {
		t.Fatalf("report = %v, channel = %+v, methods = %v", report, s.channel, methods)
	}
	for _, want := range []string{"New user check", "Spam Score: 0.10 / 0.59", "Meaning score: 0.05", "Profile channel (shadow only): 0.95 (title and post) | Phone shop"} {
		if !strings.Contains(report[0], want) {
			t.Errorf("missing %q in %q", want, report[0])
		}
	}
}

func TestShadowGate(t *testing.T) {
	s := &stubReviewer{meaning: 0.051}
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
	if s.calls != 1 || r.meaning == nil || !strings.Contains(r.status, "not triggered") {
		t.Fatalf("unexpected report: %+v", r)
	}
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
	const unavailable = `{"ok":false,"error_code":400,"description":"not found"}`
	const rateLimited = `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":30}}`
	for _, tc := range []struct{ name, posts, chat, status string }{
		{"empty", `{"ok":true,"result":[]}`, `{"ok":true,"result":{}}`, "no visible channel content"},
		{"missing", unavailable, unavailable, "profile data unavailable"},
		{"title only", unavailable, `{"ok":true,"result":{"personal_chat":{"title":"Shop"}}}`, "0.95 (title only) | Shop"},
		{"post only", `{"ok":true,"result":[{"text":"Sale"}]}`, unavailable, "0.95 (post only)"},
		{"post lookup rate-limited", rateLimited, "", profileRateLimitStatus},
		{"title lookup rate-limited", `{"ok":true,"result":[]}`, rateLimited, profileRateLimitStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := testProfileAPI(t, func(r *http.Request) (*http.Response, error) {
				body, ok := map[string]string{"getMe": `{"ok":true,"result":{}}`, "getChat": tc.chat, "getUserPersonalChatMessages": tc.posts}[path.Base(r.URL.Path)]
				if !ok {
					return nil, fmt.Errorf("unexpected endpoint %s", r.URL.Path)
				}
				if body == "" {
					t.Fatalf("unexpected fallback call %s after 429", r.URL.Path)
				}
				return &http.Response{Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			s := &stubReviewer{}
			b := Bot{api: api, profileReviewer: s, reviewSlots: make(chan struct{}, 1)}
			r := b.inspectOpening(t.Context(), opening(), true)
			if r.status != tc.status {
				t.Fatalf("unexpected report: %+v", r)
			}
			if s.channel != (structs.ProfileChannel{}) {
				s.err = errors.New("review unavailable")
				if failed := b.inspectOpening(t.Context(), opening(), true); failed.status != "channel assessment unavailable" {
					t.Fatalf("unexpected error report: %+v", failed)
				}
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
		b.sendCheckResultMessage(action, m, structs.SpamCheckResult{Reasoning: reason}, m.MessageTime.Add(time.Second), -20, false, shadowReport{})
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
