package core

import "strings"

// ParsePermissionButton accepts perm:<action> and perm:<request>:<action>.
// Adapters forward a scoped callback intact so the engine can verify its ID.
func ParsePermissionButton(data string) (request, action string, ok bool) {
	raw, ok := strings.CutPrefix(data, "perm:")
	if !ok {
		return "", "", false
	}
	request, action, scoped := strings.Cut(raw, ":")
	if !scoped {
		request, action = "", raw
	} else if request == "" {
		return "", "", false
	}
	switch action {
	case "allow", "deny", "allow_all":
		return request, action, true
	}
	return "", "", false
}
