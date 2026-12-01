package protocol

import "encoding/json"

// ParseModel extracts the "model" field from an OpenAI-style request body.
// It returns an empty string when the body has no parseable model field,
// so callers can treat unlabelled requests as untargeted.
func ParseModel(body []byte) string {
	var v struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return ""
	}
	return v.Model
}
