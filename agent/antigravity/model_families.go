package antigravity

import (
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// collapseAgyModelVariants keeps one option per model family. Only strip a
// suffix when the CLI's display name independently identifies it as effort.
func collapseAgyModelVariants(models []core.ModelOption) []core.ModelOption {
	var families []core.ModelOption
	seen := make(map[string]bool, len(models))
	for _, model := range models {
		if separator := strings.LastIndexByte(model.Name, '-'); separator > 0 {
			base, effort := model.Name[:separator], model.Name[separator+1:]
			suffix := " (" + effort + ")"
			if isAgyEffortSuffix(effort) && strings.HasSuffix(strings.ToLower(model.Desc), suffix) {
				model.Name = base
				model.Desc = model.Desc[:len(model.Desc)-len(suffix)]
			}
		}
		if !seen[model.Name] {
			families = append(families, model)
			seen[model.Name] = true
		}
	}
	return families
}

func isAgyEffortSuffix(effort string) bool {
	switch effort {
	case "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}
