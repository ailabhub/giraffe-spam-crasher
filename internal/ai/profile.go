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

//go:embed prompts/profile.txt
var profilePrompt string

func (p *AnthropicProvider) MeaningScore(ctx context.Context, text string) (float64, error) {
	const key = "meaning_score"
	data, err := json.Marshal(text)
	if err != nil {
		return 0, err
	}
	body, err := p.shadowRequest(ctx, meaningPrompt, key, map[string]any{jsonSchemaTypeKey: "number"},
		[]structs.AnthropicContent{{Type: structs.AnthropicText, Text: string(data)}})
	if err != nil {
		return 0, err
	}
	var result struct {
		Score *float64 `json:"meaning_score"`
	}
	if json.Unmarshal([]byte(body), &result) != nil || result.Score == nil || *result.Score < 0 || *result.Score > 1 {
		return 0, errors.New("invalid shadow score")
	}
	return *result.Score, nil
}

func (p *AnthropicProvider) AssessProfile(ctx context.Context, text, sender string, profile structs.Profile) (string, error) {
	data, err := json.Marshal(struct {
		Text   string `json:"message_text"`
		Sender string `json:"sender_name"`
		structs.Profile
	}{text, sender, profile})
	if err != nil {
		return "", err
	}
	content := []structs.AnthropicContent{{Type: structs.AnthropicText, Text: string(data)}}
	if profile.Avatar != nil {
		content = append(content, profile.Avatar.ToAnthropicContent())
	}
	body, err := p.shadowRequest(ctx, profilePrompt, "decision", map[string]any{jsonSchemaTypeKey: "string", "enum": []string{structs.ProfileSpam, structs.ProfilePass}}, content)
	if err != nil {
		return "", err
	}
	var result struct {
		Decision string `json:"decision"`
	}
	if json.Unmarshal([]byte(body), &result) != nil || (result.Decision != structs.ProfileSpam && result.Decision != structs.ProfilePass) {
		return "", errors.New("invalid shadow decision")
	}
	return result.Decision, nil
}

// These calls are observational: they never use the moderation prompt, cache or retries.
func (p *AnthropicProvider) shadowRequest(ctx context.Context, prompt, key string, field map[string]any, content []structs.AnthropicContent) (string, error) {
	if err := p.rateLimiter.Wait(ctx); err != nil {
		return "", err
	}
	props := map[string]any{key: field}
	req := structs.AnthropicRequest{
		Model: p.model, System: prompt, MaxTokens: 256,
		Messages: []structs.AnthropicMessage{{Role: "user", Content: content}},
		OutputConfig: &structs.AnthropicOutputConfig{Format: structs.AnthropicOutputFormat{Type: "json_schema", Schema: map[string]any{
			jsonSchemaTypeKey: "object", "properties": props, "required": []string{key}, "additionalProperties": false,
		}}},
	}
	body, _, _, err := p.sendMessagesRequest(ctx, req, false)
	return body, err
}
