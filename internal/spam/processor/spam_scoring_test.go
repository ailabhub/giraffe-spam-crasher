package processor

import (
	"fmt"
	"math"
	"testing"

	"github.com/ailabhub/giraffe-spam-crasher/internal/structs"
)

func TestParseSpamClassificationPlainJSON(t *testing.T) {
	t.Parallel()

	resp := `{"spam_score":0.88,"value_score":0.00,"reasoning":"vpn promo"}`
	got, err := parseSpamClassification(resp)
	if err != nil {
		t.Fatalf("parseSpamClassification returned error: %v", err)
	}
	if got.SpamScore != 0.88 {
		t.Fatalf("unexpected spam_score: got %v want %v", got.SpamScore, 0.88)
	}
	if got.ValueScore == nil || *got.ValueScore != 0 {
		t.Fatal("explicit zero must be distinguishable from a missing value_score")
	}
}

func TestParseSpamClassificationProseThenJSON(t *testing.T) {
	t.Parallel()

	resp := "I'll analyze this.\n\n{\"spam_score\":0.91,\"value_score\":0.08,\"reasoning\":\"promo\"}"
	got, err := parseSpamClassification(resp)
	if err != nil {
		t.Fatalf("parseSpamClassification returned error: %v", err)
	}
	if got.SpamScore != 0.91 {
		t.Fatalf("unexpected spam_score: got %v want %v", got.SpamScore, 0.91)
	}
	if got.ValueScore == nil || *got.ValueScore != 0.08 {
		t.Fatal("missing value_score in fallback response")
	}
}

func TestValueScoreCannotOverrideSpamVerdict(t *testing.T) {
	for _, field := range []string{"", `,"value_score":null`, `,"value_score":-0.01`, `,"value_score":1.01`, `,"value_score":"0.75"`, `,"value_score":1e999`} {
		got, err := parseSpamClassification(`{"spam_score":0.95` + field + `}`)
		if err != nil || got.SpamScore != 0.95 || got.ValueScore != nil {
			t.Errorf("field %q: result = %+v, error = %v", field, got, err)
		}
	}
	for _, resp := range []string{`{"value_score":1}`, `{"spam_score":null,"value_score":1}`} {
		if _, err := parseSpamClassification(resp); err == nil {
			t.Errorf("accepted missing spam score: %s", resp)
		}
	}
}

func TestParseSpamClassificationScoreRange(t *testing.T) {
	t.Parallel()

	for _, score := range []float64{0, 1, 0.5, -0.01, 1.01, math.Nextafter(0, -1), math.Nextafter(1, 2)} {
		for _, prefix := range []string{"", "Analysis:\n"} {
			t.Run(fmt.Sprintf("score=%g/prose=%t", score, prefix != ""), func(t *testing.T) {
				t.Parallel()
				resp := prefix + fmt.Sprintf(`{"spam_score":%g,"reasoning":"test"}`, score)
				got, err := parseSpamClassification(resp)
				wantError := score < 0 || score > 1
				if (err != nil) != wantError {
					t.Fatalf("score %g: error = %v, wantError = %t", score, err, wantError)
				}
				if !wantError && got.SpamScore != score {
					t.Fatalf("got score %g, want %g", got.SpamScore, score)
				}
			})
		}
	}
}

func TestValidateSpamClassificationRejectsNonFinite(t *testing.T) {
	t.Parallel()

	for _, score := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		t.Run(fmt.Sprint(score), func(t *testing.T) {
			t.Parallel()
			if _, err := validateSpamClassification(structs.SpamCheckResult{SpamScore: score}); err == nil {
				t.Fatal("expected error for non-finite spam_score")
			}
		})
	}
}

func TestParseSpamClassificationNoJSON(t *testing.T) {
	t.Parallel()

	resp := "Only text, no json"
	_, err := parseSpamClassification(resp)
	if err == nil {
		t.Fatal("expected parse error, got nil")
	}
}
