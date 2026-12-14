package antigravity

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

type agyOutputParser struct {
	resultReceived    bool
	resultHasResponse bool
	resultSucceeded   bool
	checkpointDone    bool
	sessionID         string
	// hasText tracks model-authored text only; synthetic update_steps
	// progress never counts as an answer.
	hasText           bool
	stepProgress      bool // opt-in: surface update_steps checklist progress
	textSinceLastTool bool
	toolSteps         map[int]bool
	prevStepStatus    map[string]string
	lastStepSummary   string
	pendingResponse   strings.Builder
	responseStep      int
	// commentary records each fragment already delivered as EventCommentary
	// in this turn, so the result-envelope fallback cannot deliver it again.
	commentary []string
}

type agyOutputEnvelope struct {
	Event          string           `json:"event"`
	ConversationID string           `json:"conversation_id"`
	StepUpdate     agyStepUpdate    `json:"step_update"`
	Result         *agyStreamResult `json:"result"`
}

type agyStepUpdate struct {
	ConversationID string       `json:"conversation_id"`
	StepIndex      int          `json:"step_index"`
	State          string       `json:"state"`
	StepType       string       `json:"step_type"`
	ToolName       string       `json:"tool_name"`
	TextDelta      string       `json:"text_delta"`
	ToolInfo       *agyToolInfo `json:"tool_info"`
}

type agyToolInfo struct {
	Name       string         `json:"name"`
	Parameters map[string]any `json:"parameters"`
	Output     any            `json:"output"`
	Error      *agyToolError  `json:"error"`
}

type agyToolError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type agyStreamResult struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
}

func newAgyOutputParser() *agyOutputParser {
	return &agyOutputParser{
		toolSteps:      make(map[int]bool),
		prevStepStatus: make(map[string]string),
	}
}

// parseLine returns recognized=false for ordinary text output so older CLI
// versions and wrappers can still be consumed as a plain response.
func (p *agyOutputParser) parseLine(line []byte) (recognized bool, events []core.Event) {
	var header struct {
		Event string `json:"event"`
	}
	if err := json.Unmarshal(line, &header); err != nil || header.Event == "" {
		return false, nil
	}

	var envelope agyOutputEnvelope
	if err := json.Unmarshal(line, &envelope); err != nil {
		return true, nil
	}

	// The first terminal result is authoritative; ignore duplicate or late events.
	if p.resultReceived {
		return true, nil
	}

	sessionID := envelope.ConversationID
	if sessionID == "" {
		sessionID = envelope.StepUpdate.ConversationID
	}
	if sessionID == "" && envelope.Result != nil {
		sessionID = envelope.Result.ConversationID
	}
	if sessionID != "" && sessionID != p.sessionID {
		p.sessionID = sessionID
		events = append(events, core.Event{Type: core.EventText, SessionID: sessionID})
	}

	switch envelope.Event {
	case "step_update":
		step := envelope.StepUpdate
		switch step.StepType {
		case "checkpoint":
			p.checkpointDone = p.checkpointDone || strings.EqualFold(step.State, "DONE")
		case "agent_response":
			if step.TextDelta != "" {
				if strings.TrimSpace(step.TextDelta) != "" {
					p.textSinceLastTool = true
				}
				// AGY has no commentary/final phase marker. Keep response
				// deltas together until a later tool proves they are progress.
				p.pendingResponse.WriteString(step.TextDelta)
				p.responseStep = step.StepIndex
			}
		case "tool":
			// A late or same-index tool must not consume a newer answer. AGY
			// supplies no phase marker; only a strictly later tool establishes
			// commentary. Ambiguous text remains on the final-answer path.
			if step.StepIndex > p.responseStep {
				events = append(events, p.flushResponse(core.EventCommentary)...)
			}
			toolName := step.ToolName
			var input map[string]any
			if step.ToolInfo != nil {
				if toolName == "" {
					toolName = step.ToolInfo.Name
				}
				input = step.ToolInfo.Parameters
			}
			if toolName == "" {
				toolName = "tool"
			}
			if !p.toolSteps[step.StepIndex] {
				p.toolSteps[step.StepIndex] = true
				if p.stepProgress && toolName == "update_steps" && input != nil {
					steps := parseUpdateStepsParam(input)
					if summary := formatUpdateStepsProgress(steps, p.prevStepStatus); !p.textSinceLastTool && summary != "" && summary != p.lastStepSummary {
						p.lastStepSummary = summary
						events = append(events, core.Event{Type: core.EventText, Content: summary})
					}
				}
				p.textSinceLastTool = false
				toolInput := ""
				if input != nil {
					toolInput = formatAgyToolInput(input)
				}
				events = append(events, core.Event{
					Type:         core.EventToolUse,
					ToolName:     toolName,
					ToolInput:    toolInput,
					ToolInputRaw: input,
				})
			}
			if strings.EqualFold(step.State, "DONE") {
				result := core.Event{
					Type:       core.EventToolResult,
					ToolName:   toolName,
					ToolStatus: "completed",
				}
				success := true
				if step.ToolInfo != nil {
					result.ToolResult = formatAgyOutputValue(step.ToolInfo.Output)
					if step.ToolInfo.Error != nil {
						result.ToolStatus = "failed"
						result.ToolResult = step.ToolInfo.Error.Message
						success = false
					}
				}
				result.ToolSuccess = &success
				events = append(events, result)
			}
		}
	case "result":
		result := envelope.Result
		if result == nil {
			break
		}
		p.resultReceived = true
		p.resultSucceeded = result.Error == "" && strings.EqualFold(result.Status, "SUCCESS")
		events = append(events, p.flushResponse(core.EventText)...)
		if strings.TrimSpace(result.Response) != "" {
			p.resultHasResponse = true
			if !p.hasText && !p.deliveredAsCommentary(result.Response) {
				p.hasText = true
				events = append(events, core.Event{Type: core.EventText, Content: result.Response})
			}
			if result.Error != "" || strings.EqualFold(result.Status, "ERROR") {
				slog.Warn("antigravitySession: suppressed error accompanying a non-empty result response", "status", result.Status)
			}
		} else if result.Error != "" || strings.EqualFold(result.Status, "ERROR") {
			message := strings.TrimSpace(result.Error)
			if message == "" {
				message = "agy reported status " + result.Status
			}
			ev := core.Event{Type: core.EventError, Error: fmt.Errorf("agy: %s", message)}
			if isAgyQuotaExhaustion(result.Error) {
				ev.Error = fmt.Errorf("quota exhausted")
				ev.Metadata = map[string]any{"quota_exhausted": true}
			}
			events = append(events, ev)
		}
	}
	return true, events
}

// flushResponse is also used at EOF by wrappers that omit the result envelope.
func (p *agyOutputParser) flushResponse(kind core.EventType) []core.Event {
	if p.pendingResponse.Len() == 0 {
		return nil
	}
	text := p.pendingResponse.String()
	p.pendingResponse.Reset()
	switch kind {
	case core.EventText:
		// Whitespace belongs in the stream but does not replace a terminal response.
		if strings.TrimSpace(text) != "" {
			p.hasText = true
		}
	case core.EventCommentary:
		p.commentary = append(p.commentary, text)
		return []core.Event{{Type: kind, FallbackType: core.EventText, Content: text}}
	}
	return []core.Event{{Type: kind, Content: text}}
}

// deliveredAsCommentary reports whether a result-envelope response only
// repeats text that was already delivered as commentary. In a tool-only turn
// the last assistant text is the pre-tool narration, and AGY echoes it as the
// result response; re-emitting it as EventText would show it twice. The echo
// may be the last fragment or every fragment of the turn. Fragments are
// compared with whitespace collapsed and joined with a separator, so an echo
// that puts a line break between two narrations matches exactly; the
// separator-free concatenation is still accepted for streams that already
// carry their own whitespace.
func (p *agyOutputParser) deliveredAsCommentary(response string) bool {
	echo := collapseAgyWhitespace(response)
	if echo == "" || len(p.commentary) == 0 {
		return false
	}
	return echo == collapseAgyWhitespace(p.commentary[len(p.commentary)-1]) ||
		echo == collapseAgyWhitespace(strings.Join(p.commentary, "\n")) ||
		echo == collapseAgyWhitespace(strings.Join(p.commentary, ""))
}

// collapseAgyWhitespace trims s and replaces each whitespace run with one space.
func collapseAgyWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func formatAgyOutputValue(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(data)
}

type agyProgressStep struct {
	Title  string `json:"title"`
	Status string `json:"status"`
}

func parseUpdateStepsParam(params map[string]any) []agyProgressStep {
	if len(params) == 0 {
		return nil
	}
	rawSteps, ok := params["steps"]
	if !ok || rawSteps == nil {
		return nil
	}

	var parsed []agyProgressStep
	switch v := rawSteps.(type) {
	case string:
		if err := json.Unmarshal([]byte(v), &parsed); err != nil {
			return nil
		}
	case []any:
		parsed = make([]agyProgressStep, 0, len(v))
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			title, _ := m["title"].(string)
			status, _ := m["status"].(string)
			parsed = append(parsed, agyProgressStep{Title: title, Status: status})
		}
	default:
		return nil
	}

	steps := make([]agyProgressStep, 0, len(parsed))
	for _, s := range parsed {
		title := strings.TrimSpace(s.Title)
		if title == "" {
			continue
		}
		steps = append(steps, agyProgressStep{
			Title:  title,
			Status: strings.ToLower(strings.TrimSpace(s.Status)),
		})
	}
	return steps
}

func formatUpdateStepsProgress(steps []agyProgressStep, prev map[string]string) string {
	total := len(steps)
	var (
		doneCount          int
		newlyDone          []string
		newlyFailed        []string
		inProgress         []string
		hasActiveOrPending bool
	)

	current := make(map[string]string, total)
	for _, s := range steps {
		title := strings.TrimSpace(s.Title)
		if title == "" {
			continue
		}
		status := strings.ToLower(strings.TrimSpace(s.Status))
		prevStatus := ""
		if prev != nil {
			prevStatus = prev[title]
		}
		current[title] = status

		switch status {
		case "done":
			doneCount++
			if prevStatus != "done" {
				newlyDone = append(newlyDone, title)
			}
		case "in_progress":
			inProgress = append(inProgress, title)
			hasActiveOrPending = true
		case "pending":
			hasActiveOrPending = true
		case "failed":
			if prevStatus != "failed" {
				newlyFailed = append(newlyFailed, title)
			}
		}
	}

	if prev != nil {
		for k := range prev {
			if _, ok := current[k]; !ok {
				delete(prev, k)
			}
		}
		for k, v := range current {
			prev[k] = v
		}
	}

	if total == 0 || (!hasActiveOrPending && len(newlyFailed) == 0) {
		return ""
	}
	if len(newlyDone) == 0 && len(newlyFailed) == 0 && len(inProgress) == 0 {
		return ""
	}

	lines := []string{fmt.Sprintf("📋 %d/%d", doneCount, total)}
	if len(newlyDone) > 0 {
		lines = append(lines, "✅ "+strings.Join(newlyDone, ", "))
	}
	if len(newlyFailed) > 0 {
		lines = append(lines, "❌ "+strings.Join(newlyFailed, ", "))
	}
	if len(inProgress) > 0 {
		lines = append(lines, "🔄 "+strings.Join(inProgress, ", "))
	}
	return strings.Join(lines, "\n")
}

var agyQuotaMarkers = []string{
	"quota_exhausted",
	"resource_exhausted",
	"quota exceeded",
	"out of quota",
	"usage limit exceeded",
	"quota depleted",
	"insufficient quota",
	"weekly quota exceeded",
	"weekly quota exhausted",
	"weekly quota reached",
	"daily quota exceeded",
	"daily quota exhausted",
	"daily quota reached",
}

// isAgyQuotaExhaustion separates confirmed terminal quota exhaustion from
// ordinary retryable rate-limit throttles.
func isAgyQuotaExhaustion(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return false
	}
	for _, marker := range agyQuotaMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	if strings.Contains(lower, "rate_limit_exceeded") ||
		strings.Contains(lower, "rate_limit_error") ||
		strings.Contains(lower, "too many requests") ||
		strings.Contains(lower, "requests per minute") {
		return false
	}
	return false
}

func extractAgyStderrErrorLine(stderrMsg string) string {
	lines := strings.Split(stderrMsg, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var obj struct {
			Error  string `json:"error"`
			Result *struct {
				Error string `json:"error"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(line), &obj) == nil {
			if msg := strings.TrimSpace(obj.Error); msg != "" {
				return msg
			}
			if obj.Result != nil {
				if msg := strings.TrimSpace(obj.Result.Error); msg != "" {
					return msg
				}
			}
		}
		return line
	}
	return ""
}
