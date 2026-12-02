package antigravity

import (
	"slices"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// collapseAgyModelVariants keeps one option per model family only for effort
// values the CLI can select separately. The display name must confirm the suffix.
func collapseAgyModelVariants(models []core.ModelOption, efforts []string, current string) []core.ModelOption {
	if len(efforts) == 0 {
		return models
	}

	var families []core.ModelOption
	indices := make(map[string]int, len(models))
	for _, model := range models {
		original := model.Name
		if idx := strings.LastIndex(model.Desc, " ("); idx >= 0 {
			effort, ok := strings.CutSuffix(strings.ToLower(model.Desc[idx+2:]), ")")
			if base, found := strings.CutSuffix(original, "-"+effort); ok && found && base != "" && slices.Contains(efforts, effort) {
				model.Name = base
				model.Desc = model.Desc[:idx]
			}
		}

		index, seen := indices[model.Name]
		if !seen {
			index = len(families)
			indices[model.Name] = index
			families = append(families, model)
		}
		if original == current && original != model.Name {
			families[index].CurrentVariantID = original
		}
	}
	return families
}
