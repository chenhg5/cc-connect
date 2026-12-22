package codex

import (
	"encoding/json"
	"strings"
)

// parseCodexErrorInfo extracts the variant name and optional httpStatusCode
// from Codex's codexErrorInfo union (string unit variant or single-key object).
func parseCodexErrorInfo(raw json.RawMessage) (string, int) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", 0
	}
	var code string
	if err := json.Unmarshal(raw, &code); err == nil {
		return strings.TrimSpace(code), 0
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil && len(obj) == 1 {
		for k, v := range obj {
			var detail struct {
				HTTPStatusCode *int `json:"httpStatusCode"`
			}
			_ = json.Unmarshal(v, &detail)
			status := 0
			if detail.HTTPStatusCode != nil && *detail.HTTPStatusCode >= 100 && *detail.HTTPStatusCode < 600 {
				status = *detail.HTTPStatusCode
			}
			return strings.TrimSpace(k), status
		}
	}
	return "", 0
}
