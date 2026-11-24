package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
)

func TestShadowScoringRequests(t *testing.T) {
	var logs bytes.Buffer
	p := NewAnthropicProvider("test-key", "test-model", 0, "PRIMARY MODERATION RULES", slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	channel := structs.ProfileChannel{Title: "private example", Post: "Buy a phone"}
	var response, key string
	p.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var payload structs.AnthropicRequest
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		_ = req.Body.Close()
		assertShadowRequest(t, payload, key, p.prompt, channel.Title)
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
	key, response = "channel_score", `{"channel_score":0.95}`
	out, err := p.AssessChannel(t.Context(), "DD", "example", channel)
	if err != nil || out != 0.95 {
		t.Fatalf("out %+v, error %v", out, err)
	}
	response = `{"channel_score":null}`
	if _, err := p.AssessChannel(t.Context(), "DD", "example", channel); err == nil {
		t.Fatal("accepted missing channel score")
	}
	if strings.Contains(logs.String(), channel.Title) || strings.Contains(logs.String(), channel.Post) {
		t.Fatal("raw channel contents in debug logs")
	}
}

func assertShadowRequest(t *testing.T, payload structs.AnthropicRequest, key, primaryPrompt, title string) {
	t.Helper()
	props := payload.OutputConfig.Format.Schema["properties"].(map[string]any)
	input := payload.Messages[0].Content[0].Text
	if _, ok := props[key]; !ok || len(props) != 1 || payload.System == "" || strings.Contains(payload.System, primaryPrompt) || payload.Temperature != 0 {
		t.Fatal("unexpected shadow request", payload)
	}
	if (key == "channel_score") != strings.Contains(input, title) {
		t.Fatal("channel context on wrong request", input)
	}
}
