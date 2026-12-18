package bot

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"

	tgbotapi "github.com/OvyFlash/telegram-bot-api"
	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
	"github.com/redis/go-redis/v9"
)

// Keep counters and edit watches between updates while exercising the real handlers.
type trustRedis struct {
	redisRecorder
	values map[string]int
}

func (r *trustRedis) ProcessHook(redis.ProcessHook) redis.ProcessHook {
	return func(_ context.Context, cmd redis.Cmder) error {
		key := fmt.Sprint(cmd.Args()[1])
		n, exists := r.values[key]
		switch cmd.Name() {
		case "get":
			if !exists {
				return redis.Nil
			}
			cmd.(*redis.StringCmd).SetVal(strconv.Itoa(n))
		case "incr":
			r.values[key]++
		case "setnx":
			if !exists {
				r.values[key] = cmd.Args()[2].(int)
			}
		case "set":
			r.values[key] = 1
		case "exists":
			if exists {
				cmd.(*redis.IntCmd).SetVal(1)
			}
		case "del":
			delete(r.values, key)
		default:
			return fmt.Errorf("unexpected Redis command %v", cmd.Args())
		}
		return nil
	}
}

func TestGreetingThenSpam(t *testing.T) {
	var methods []string
	var report string
	rdb := redis.NewClient(&redis.Options{})
	t.Cleanup(func() { _ = rdb.Close() })
	state := &trustRedis{values: map[string]int{}}
	rdb.AddHook(state)
	reviewer := &stubReviewer{meaning: 0.95}
	primary := &primaryResult{structs.SpamCheckResult{SpamScore: 0.10, ValueScore: new(0.02)}}
	b := Bot{
		api: moderationAPI(t, false, &methods, &report), redis: rdb, logger: slog.Default(),
		spamProcessor: primary, profileReviewer: reviewer, reviewSlots: make(chan struct{}, 1),
		config:     &Config{Threshold: 0.59, NewUserThreshold: 1, LogChannels: map[int64]int64{-10: -20}},
		adminCache: map[int64]AdminRights{-10: {CanDeleteMessages: true}},
	}
	me := &b.api.Self
	msg := &tgbotapi.Message{MessageID: 1, From: &tgbotapi.User{ID: 42}, Chat: tgbotapi.Chat{ID: -10}, Text: "Здравствуйте"}
	for id := 1; id <= 4; id++ {
		msg.MessageID = id
		report = ""
		b.handleNewMessage(msg, me)
		if !strings.Contains(report, "Value score: 0.02 / 0.50") || slices.Contains(methods, "deleteMessage") {
			t.Fatalf("greeting %d: methods=%v, report=%s", id, methods, report)
		}
	}
	if reviewer.calls != 1 {
		t.Fatalf("meaning checked %d times, want only the first greeting", reviewer.calls)
	}
	msg.MessageID, msg.Text = 5, "Реклама аккаунтов"
	primary.SpamScore, primary.ValueScore = 0.99, new(0.90)
	b.handleNewMessage(msg, me)
	if !slices.Contains(methods, "deleteMessage") || !strings.Contains(report, "Value score: 0.90 / 0.50") {
		t.Fatalf("spam escaped moderation: methods=%v, report=%s", methods, report)
	}
	if count, ok := state.values["42:-10"]; !ok || count != 0 {
		t.Fatalf("unexpected trust counters: %v", state.values)
	}
}

func TestTrustWithoutLogChannel(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{})
	t.Cleanup(func() { _ = rdb.Close() })
	state := &trustRedis{values: map[string]int{}}
	rdb.AddHook(state)
	primary := &primaryResult{structs.SpamCheckResult{SpamScore: 0.10}}
	b := Bot{redis: rdb, logger: slog.Default(), spamProcessor: primary, config: &Config{Threshold: 0.59, NewUserThreshold: 2}}
	me := &tgbotapi.User{ID: 2}
	msg := &tgbotapi.Message{From: &tgbotapi.User{ID: 42}, Chat: tgbotapi.Chat{ID: -10}, Text: "Ответ"}
	for i, tc := range []struct {
		value *float64
		count int
	}{
		{nil, 0}, {new(0.0), 0}, {new(0.49), 0}, {new(0.50), 1}, {new(0.05), 1}, {new(1.0), 2}, {new(0.90), 2},
	} {
		msg.MessageID = i + 1
		primary.ValueScore = tc.value
		primary.FromCache = i == 3
		b.handleNewMessage(msg, me)
		if got := state.values["42:-10"]; got != tc.count {
			t.Fatalf("step %d: count = %d, want %d", i, got, tc.count)
		}
	}
	// A slower greeting must not reset trust after a concurrent substantive message.
	b.recordAcceptedMessage(t.Context(), opening(), new(0.02), true)
	msg.MessageID = 1
	b.handleEditedMessage(msg, me)
	if state.values["42:-10"] != 2 || state.values["stats:checked_count:-10"] != 6 || state.values["stats:ai_checked_count:-10"] != 6 {
		t.Fatalf("expected six new checks (one cached) and one edit without extra trust: %v", state.values)
	}
}
