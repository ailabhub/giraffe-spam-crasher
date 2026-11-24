package ai

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"

	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
)

//go:embed prompts/meaning.txt
var meaningPrompt string

//go:embed prompts/channel.txt
var channelPrompt string

func (p *AnthropicProvider) MeaningScore(ctx context.Context, text string) (float64, error) {
	return p.reviewScore(ctx, meaningPrompt, "meaning_score", text)
}

func (p *AnthropicProvider) AssessChannel(ctx context.Context, text, sender string, channel structs.ProfileChannel) (float64, error) {
	input := struct {
		Text   string `json:"message_text"`
		Sender string `json:"sender_name"`
		structs.ProfileChannel
	}{text, sender, channel}
	return p.reviewScore(ctx, channelPrompt, "channel_score", input)
}

// These calls are observational: they never use the moderation prompt, cache or retries.
func (p *AnthropicProvider) reviewScore(ctx context.Context, prompt, key string, input any) (float64, error) {
	if err := p.rateLimiter.Wait(ctx); err != nil {
		return 0, err
	}
	data, err := json.Marshal(input)
	if err != nil {
		return 0, err
	}
	props := map[string]any{key: map[string]string{jsonSchemaTypeKey: "number"}}
	req := structs.AnthropicRequest{
		Model: p.model, System: prompt, MaxTokens: 256,
		Messages: []structs.AnthropicMessage{{Role: "user", Content: []structs.AnthropicContent{{Type: structs.AnthropicText, Text: string(data)}}}},
		OutputConfig: &structs.AnthropicOutputConfig{Format: structs.AnthropicOutputFormat{Type: "json_schema", Schema: map[string]any{
			jsonSchemaTypeKey: "object", "properties": props, "required": []string{key}, "additionalProperties": false,
		}}},
	}
	body, _, _, err := p.sendMessagesRequest(ctx, req, false)
	if err != nil {
		return 0, err
	}
	var scores map[string]*float64
	if json.Unmarshal([]byte(body), &scores) != nil || scores[key] == nil || *scores[key] < 0 || *scores[key] > 1 {
		return 0, errors.New("invalid shadow score")
	}
	return *scores[key], nil
}
