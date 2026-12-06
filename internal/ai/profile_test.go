package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
)

func TestShadowScoringRequests(t *testing.T) {
	var logs bytes.Buffer
	p := NewAnthropicProvider("test-key", "test-model", 0, "PRIMARY MODERATION RULES", slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	avatar := structs.Image{255, 216, 255, 1}
	profile := structs.Profile{Title: "private example", Post: "Buy a phone", Bio: "private bio", Avatar: &avatar}
	var response, key string
	p.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload structs.AnthropicRequest
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		_ = req.Body.Close()
		assertShadowRequest(t, payload, key, p.prompt, profile)
		body := fmt.Sprintf(`{"content":[{"type":"text","text":%q}]}`, response)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	key, response = "meaning_score", `{"meaning_score":0.05}`
	if score, err := p.MeaningScore(t.Context(), "DD"); err != nil || score != 0.05 {
		t.Fatalf("score %v, error %v", score, err)
	}
	for _, invalid := range []string{`{}`, `{"meaning_score":null}`, `{"meaning_score":2}`, `{"meaning_score":"0.05"}`} {
		response = invalid
		if _, err := p.MeaningScore(t.Context(), "DD"); err == nil {
			t.Fatal("accepted", invalid)
		}
	}
	key = profileDecisionKey
	for _, want := range []structs.ProfileAssessment{
		{Decision: structs.ProfileSpam, Reason: "В посте предлагают купить телефон."},
		{Decision: structs.ProfilePass, Reason: "В посте обсуждают телефон, но не предлагают его купить."},
		{Decision: structs.ProfilePass},
	} {
		response = fmt.Sprintf(`{"decision":%q,"reason":%q}`, want.Decision, want.Reason)
		if got, err := p.AssessProfile(t.Context(), "DD", "Sender", profile); err != nil || got != want {
			t.Fatalf("assessment = %+v, error = %v", got, err)
		}
		profile.Avatar = nil
	}
	for _, invalid := range []string{`{}`, `{"decision":null}`, `{"decision":"unknown"}`, `{"decision":0.95}`} {
		response = invalid
		if _, err := p.AssessProfile(t.Context(), "DD", "Sender", profile); err == nil {
			t.Fatal("accepted invalid decision", invalid)
		}
	}
	for _, sensitive := range []string{profile.Title, profile.Post, profile.Bio, avatar.ToAnthropicContent().Source.Data} {
		if strings.Contains(logs.String(), sensitive) {
			t.Fatal("profile data in debug logs")
		}
	}
}

func assertProfileSchema(t *testing.T, schema map[string]any, key string) {
	t.Helper()
	props := schema["properties"].(map[string]any)
	required := []any{key}
	if key == profileDecisionKey {
		required = append(required, "reason")
		if !reflect.DeepEqual(props["reason"], map[string]any{"type": "string"}) {
			t.Fatal("missing explanation schema", props)
		}
	}
	if _, ok := props[key]; !ok || len(props) != len(required) || !reflect.DeepEqual(schema["required"], required) {
		t.Fatal("unexpected profile schema", schema)
	}
}

func assertShadowRequest(t *testing.T, payload structs.AnthropicRequest, key, primaryPrompt string, profile structs.Profile) {
	t.Helper()
	assertProfileSchema(t, payload.OutputConfig.Format.Schema, key)
	input := payload.Messages[0].Content[0].Text
	if payload.System == "" || strings.Contains(payload.System, primaryPrompt) || payload.Temperature != 0 {
		t.Fatal("unexpected shadow request", payload)
	}
	if key == profileDecisionKey {
		var fields map[string]string
		want := map[string]string{"message_text": "DD", "sender_name": "Sender", "bio": profile.Bio, "channel_title": profile.Title, "latest_channel_post": profile.Post}
		if err := json.Unmarshal([]byte(input), &fields); err != nil || !maps.Equal(fields, want) {
			t.Fatal("incorrect profile input", input)
		}
		var images []structs.AnthropicContent
		if profile.Avatar != nil {
			images = append(images, profile.Avatar.ToAnthropicContent())
		}
		content := payload.Messages[0].Content
		if len(content) != 1+len(images) || (len(images) != 0 && !reflect.DeepEqual(content[1:], images)) {
			t.Fatal("incorrect avatar")
		}
	} else if input != `"DD"` {
		t.Fatal("expected only the opening message", input)
	}
}
