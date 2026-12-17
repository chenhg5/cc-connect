package codex

import (
	"encoding/json"
	"log/slog"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// Owned by the session's event reader. A thread keeps its card identity across
// turns, including work that continues after the parent's turn has ended.
// Finished threads are kept on purpose for the life of the session: that is
// how a background child that wakes after the parent's turn ended is still
// recognised as a descendant (and gets its card back) instead of being
// discarded as a foreign thread.
type codexSubagents struct {
	threads map[string]*codexSubagent
}

type codexSubagent struct {
	title, kind string
	prompt      string // the latest prompt shown on the card
	finished    bool
}

func (c *codexSubagents) has(id string) bool { return c.threads[id] != nil }

func (c *codexSubagents) live(id string) bool {
	a := c.threads[id]
	return a != nil && !a.finished
}

// prompted reports whether the thread's card already shows a prompt.
func (c *codexSubagents) prompted(id string) bool {
	a := c.threads[id]
	return a != nil && a.prompt != ""
}

func (c *codexSubagents) start(id, title, kind, prompt string, emit func(core.Event)) {
	if id == "" {
		return
	}
	if c.threads == nil {
		c.threads = make(map[string]*codexSubagent)
	}
	a := c.threads[id]
	if a != nil && !a.finished {
		c.refresh(id, a, title, kind, prompt, emit)
		return
	}
	if a == nil {
		a = &codexSubagent{title: id}
		c.threads[id] = a
	}
	if title != "" {
		a.title = title
	}
	if kind != "" {
		a.kind = kind
	}
	if prompt != "" {
		a.prompt = prompt
	}
	a.finished = false
	c.emit(core.SubagentEvent{ID: id, Phase: core.SubagentStarted, Title: a.title, Kind: a.kind, Prompt: prompt, Background: true}, emit)
}

// refresh carries details that arrive after a live thread was registered to
// its card. The registrations race: a collaboration item registers the child
// under its thread ID with the spawn prompt, while thread/started brings the
// nickname and role, and subAgentActivity the agent path. A later non-empty
// name relabels the card (core retitles a card on a SubagentStarted with a
// new title); a prompt the card does not show yet is added to it.
func (c *codexSubagents) refresh(id string, a *codexSubagent, title, kind, prompt string, emit func(core.Event)) {
	changed := false
	if title != "" && title != a.title {
		a.title, changed = title, true
	}
	if kind != "" && kind != a.kind {
		a.kind, changed = kind, true
	}
	if prompt == a.prompt {
		prompt = ""
	}
	if !changed && prompt == "" {
		return
	}
	if prompt != "" {
		a.prompt = prompt
	}
	c.emit(core.SubagentEvent{ID: id, Phase: core.SubagentStarted, Title: a.title, Kind: a.kind, Prompt: prompt, Background: true}, emit)
}

func (c *codexSubagents) finish(id, status, summary string, emit func(core.Event)) {
	a := c.threads[id]
	if a == nil || a.finished {
		return
	}
	a.finished = true
	c.emit(core.SubagentEvent{ID: id, Phase: core.SubagentFinished, Status: status, Summary: summary}, emit)
}

func (c *codexSubagents) emit(ev core.SubagentEvent, emit func(core.Event)) {
	emit(core.Event{Type: core.EventSubagent, Subagent: &ev})
}

// A completed collaboration tool call is not a completed subagent: spawning
// returns while the child is still running. Only the per-agent state ends it.
func (c *codexSubagents) collab(item map[string]any, emit func(core.Event)) {
	prompt, _ := item["prompt"].(string)
	tool, _ := item["tool"].(string)
	ids, _ := item["receiverThreadIds"].([]any)
	states, _ := item["agentsStates"].(map[string]any)
	for _, rawID := range ids {
		id, _ := rawID.(string)
		if !c.has(id) || c.live(id) {
			// Registers the child, or adds the spawn prompt to a card that
			// thread/started opened first. A finished child is only woken
			// by the wake tools below.
			c.start(id, "", "", prompt, emit)
		}
		state, _ := states[id].(map[string]any)
		status, _ := state["status"].(string)
		message, _ := state["message"].(string)
		switch status {
		case "completed":
			c.finish(id, "completed", message, emit)
		case "errored", "notFound", "not_found":
			c.finish(id, "failed", message, emit)
		case "interrupted", "shutdown":
			c.finish(id, "interrupted", message, emit)
		case "running", "pendingInit", "pending_init":
			// Tools that hand a child more work. Each may wake a child that
			// already finished; its per-agent state says whether it did.
			switch tool {
			case "sendInput", "send_input", "sendMessage", "send_message",
				"resumeAgent", "resume_agent", "followupTask", "followup_task":
				c.start(id, "", "", prompt, emit)
			}
		}
	}
}

func (c *codexSubagents) activity(item map[string]any, emit func(core.Event)) {
	id, _ := item["agentThreadId"].(string)
	kind, _ := item["kind"].(string)
	title, _ := item["agentPath"].(string)
	switch kind {
	case "started", "interacted":
		c.start(id, title, "", "", emit)
	case "completed":
		c.finish(id, "completed", "", emit)
	case "interrupted":
		c.finish(id, "interrupted", "", emit)
	}
}

// Route only descendants of this session. Foreign lifecycle and usage events
// must never end the parent's turn, clear its answer or replace its context.
func (s *appServerSession) handleSubagentNotification(method string, raw json.RawMessage) bool {
	if method == "thread/started" {
		var n struct {
			Thread struct {
				ID, ParentThreadID, AgentNickname, AgentRole, Preview string
				Source                                                struct {
					SubAgent struct {
						ThreadSpawn struct {
							ParentID string `json:"parent_thread_id"`
						} `json:"thread_spawn"`
					}
				}
			}
		}
		if json.Unmarshal(raw, &n) == nil {
			parent := n.Thread.ParentThreadID
			if parent == "" {
				parent = n.Thread.Source.SubAgent.ThreadSpawn.ParentID
			}
			if parent != "" && (parent == s.CurrentSessionID() || s.subagents.has(parent)) {
				// The preview only stands in for a prompt the card lacks: a
				// collaboration item may have shown the real one already.
				prompt := n.Thread.Preview
				if s.subagents.prompted(n.Thread.ID) {
					prompt = ""
				}
				s.subagents.start(n.Thread.ID, n.Thread.AgentNickname, n.Thread.AgentRole, prompt, s.emit)
			}
		}
		return true
	}
	switch method {
	case "turn/started", "turn/completed", "item/started", "item/completed",
		"thread/tokenUsage/updated", "error":
		// The thread-scoped methods the generic handler acts on: a child's
		// must be claimed here, or it would reach the parent's turn.
	default:
		// The generic handler ignores every other method, so a child's cannot
		// leak into the parent. Skip the probe: deltas are the bulk of the
		// stream.
		return false
	}
	// Inspect only the routing field first. Parent notifications are decoded by
	// the generic handler; do not allocate their item maps a second time here.
	var route struct {
		ThreadID string
	}
	parentID := s.CurrentSessionID()
	if json.Unmarshal(raw, &route) != nil || route.ThreadID == "" || route.ThreadID == parentID || parentID == "" {
		return false
	}
	if !s.subagents.has(route.ThreadID) {
		// Registration precedes child items on the ordered notification stream.
		// Until then, discard unknown threads rather than leaking foreign events.
		return true
	}
	var n struct {
		Item map[string]any
		Turn struct {
			Status string
			Error  *struct{ Message string }
		}
	}
	if err := json.Unmarshal(raw, &n); err != nil {
		// Valid JSON with an unexpected item/turn shape: drop it, but leave a
		// trace so a protocol change does not just look like "no output".
		slog.Debug("codex: dropping malformed subagent notification", "method", method, "thread", route.ThreadID, "error", err)
		return true
	}
	switch method {
	case "turn/started":
		s.subagents.start(route.ThreadID, "", "", "", s.emit)
	case "item/started", "item/completed":
		s.handleSubagentItem(route.ThreadID, method == "item/started", n.Item)
	case "turn/completed":
		status, summary := n.Turn.Status, ""
		if n.Turn.Error != nil {
			status, summary = "failed", n.Turn.Error.Message
		}
		s.subagents.finish(route.ThreadID, status, summary, s.emit)
	}
	// idle can precede an interrupted/failed turn/completed notification.
	// Wait for the authoritative outcome rather than closing the card early.
	return true
}

func (s *appServerSession) handleSubagentItem(id string, started bool, item map[string]any) {
	typ, _ := item["type"].(string)
	if typ == "collabAgentToolCall" {
		s.subagents.collab(item, s.emit)
		return
	}
	if typ == "subAgentActivity" {
		s.subagents.activity(item, s.emit)
		return
	}
	var step core.ProgressCardEntry
	if started {
		step.Kind = core.ProgressEntryToolUse
		switch typ {
		case "commandExecution":
			step.Tool, step.Text = "Bash", stringField(item, "command")
		case "mcpToolCall":
			step.Tool, step.Text = "MCP", stringField(item, "server")+":"+stringField(item, "tool")+"\n"+appServerJSON(item["arguments"])
		case "dynamicToolCall":
			step.Tool, step.Text = stringField(item, "tool"), appServerJSON(item["arguments"])
		case "webSearch":
			step.Tool, step.Text = "WebSearch", stringField(item, "query")
		case "fileChange":
			step.Tool, step.Text = "Patch", appServerJSON(item["changes"])
		default:
			return
		}
	} else {
		switch typ {
		case "agentMessage":
			step.Kind, step.Text = core.ProgressEntryInfo, stringField(item, "text")
		case "reasoning":
			step.Kind, step.Text = core.ProgressEntryThinking, appServerReasoningText(item)
		default:
			return
		}
	}
	if strings.TrimSpace(step.Text) != "" {
		s.subagents.emit(core.SubagentEvent{ID: id, Phase: core.SubagentStep, Step: step}, s.emit)
	}
}

func stringField(item map[string]any, key string) string { v, _ := item[key].(string); return v }

// exec's JSONL protocol uses snake_case for the same collaboration payload.
func (cs *codexSession) handleCollabItem(item map[string]any) {
	normalized := map[string]any{
		"tool": item["tool"], "prompt": item["prompt"],
		"receiverThreadIds": item["receiver_thread_ids"], "agentsStates": item["agents_states"],
	}
	cs.subagents.collab(normalized, func(e core.Event) {
		select {
		case cs.events <- e:
		case <-cs.ctx.Done():
		}
	})
}
