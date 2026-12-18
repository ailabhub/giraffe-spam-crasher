package ai

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
)

//go:embed prompts/meaning.txt
var meaningPrompt string

//go:embed prompts/profile.txt
var profilePrompt string

const (
	profileDecisionKey = "decision"
	schemaStringType   = "string"
)

func (p *AnthropicProvider) MeaningScore(ctx context.Context, text string) (float64, error) {
	const key = "meaning_score"
	data, err := json.Marshal(text)
	if err != nil {
		return 0, err
	}
	body, err := p.profileRequest(ctx, meaningPrompt, map[string]any{key: map[string]any{jsonSchemaTypeKey: schemaNumberType}},
		[]structs.AnthropicContent{{Type: structs.AnthropicText, Text: string(data)}})
	if err != nil {
		return 0, err
	}
	var result struct {
		Score *float64 `json:"meaning_score"`
	}
	if json.Unmarshal([]byte(body), &result) != nil || result.Score == nil || *result.Score < 0 || *result.Score > 1 {
		return 0, errors.New("invalid meaning score")
	}
	return *result.Score, nil
}

func (p *AnthropicProvider) AssessProfile(ctx context.Context, text, sender string, profile structs.Profile) (structs.ProfileAssessment, error) {
	var result structs.ProfileAssessment
	data, err := json.Marshal(struct {
		Text   string `json:"message_text"`
		Sender string `json:"sender_name"`
		structs.Profile
	}{text, sender, profile})
	if err != nil {
		return result, err
	}
	content := []structs.AnthropicContent{{Type: structs.AnthropicText, Text: string(data)}}
	if profile.Avatar != nil {
		content = append(content, profile.Avatar.ToAnthropicContent())
	}
	body, err := p.profileRequest(ctx, profilePrompt, map[string]any{
		profileDecisionKey: map[string]any{jsonSchemaTypeKey: schemaStringType, "enum": []string{structs.ProfileSpam, structs.ProfilePass}},
		"reason":           map[string]any{jsonSchemaTypeKey: schemaStringType},
	}, content)
	if err != nil {
		return result, err
	}
	if json.Unmarshal([]byte(body), &result) != nil || (result.Decision != structs.ProfileSpam && result.Decision != structs.ProfilePass) {
		return structs.ProfileAssessment{}, errors.New("invalid profile decision")
	}
	return result, nil
}

// These profile checks never use the moderation prompt, cache or retries.
func (p *AnthropicProvider) profileRequest(ctx context.Context, prompt string, props map[string]any, content []structs.AnthropicContent) (string, error) {
	if err := p.rateLimiter.Wait(ctx); err != nil {
		return "", err
	}
	req := structs.AnthropicRequest{
		Model: p.model, System: prompt, MaxTokens: 256,
		Messages: []structs.AnthropicMessage{{Role: "user", Content: content}},
		OutputConfig: &structs.AnthropicOutputConfig{Format: structs.AnthropicOutputFormat{Type: "json_schema", Schema: map[string]any{
			jsonSchemaTypeKey: "object", "properties": props, "required": slices.Sorted(maps.Keys(props)), "additionalProperties": false,
		}}},
	}
	body, _, _, err := p.sendMessagesRequest(ctx, req, false)
	return body, err
}
