package structs

type SpamCheckResult struct {
	Reasoning  string   `json:"reasoning,omitempty"`
	SpamScore  float64  `json:"spam_score"`
	ValueScore *float64 `json:"value_score,omitempty"`
	FromCache  bool     `json:"-"`
}
