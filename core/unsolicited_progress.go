package core

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

const unsolicitedProgressUpdateTimeout = 2 * time.Second

type unsolicitedProgressCard struct {
	engine       *Engine
	state        *interactiveState
	agentSession AgentSession
	workspaceDir string
	turnStart    time.Time
	lastUpdate   time.Time
	handle       any
	steps        []ToolStep

	activePlatform  Platform
	activeReplyCtx  any
	activeStarter   PreviewStarter
	activeUpdater   MessageUpdater
	activeSupporter RichCardSupporter
}

type unsolicitedProgressTarget struct {
	platform  Platform
	replyCtx  any
	starter   PreviewStarter
	updater   MessageUpdater
	supporter RichCardSupporter
	agent     Agent
}

func (e *Engine) newUnsolicitedProgressCard(state *interactiveState, agentSession AgentSession, workspaceDir string) *unsolicitedProgressCard {
	if !strings.EqualFold(e.display.CardMode, "rich") ||
		strings.EqualFold(e.display.Mode, "final") || strings.EqualFold(e.display.Mode, "quiet") {
		return nil
	}
	return &unsolicitedProgressCard{
		engine:       e,
		state:        state,
		agentSession: agentSession,
		workspaceDir: workspaceDir,
	}
}

func (c *unsolicitedProgressCard) active() bool {
	return c != nil && c.handle != nil
}

func (c *unsolicitedProgressCard) beginTurn(start time.Time) {
	if c == nil || !c.turnStart.IsZero() {
		return
	}
	c.turnStart = start
}

func (c *unsolicitedProgressCard) addThinking(content string, maxLen int) {
	if c == nil {
		return
	}
	thinking := strings.TrimSpace(truncateIf(content, maxLen))
	if thinking == "" {
		return
	}
	c.steps = append(c.steps, ToolStep{
		Kind:    ToolStepKindThinking,
		Name:    "Thinking",
		Summary: thinking,
		Done:    true,
	})
}

func (c *unsolicitedProgressCard) addTool(event Event, maxLen int) {
	if c == nil {
		return
	}
	c.steps = appendToolStep(c.steps, event.ToolName, truncateIf(formatToolInput(event.ToolName, event.ToolInput), maxLen))
}

func (c *unsolicitedProgressCard) addToolResult(event Event, maxLen int) {
	if c == nil {
		return
	}
	result := strings.TrimSpace(event.ToolResult)
	if result == "" {
		result = strings.TrimSpace(event.Content)
	}
	if result != "" {
		result = truncateIf(result, maxLen)
	}
	c.steps = mergeRichToolResult(c.steps, event, result, maxLen)
}

func (c *unsolicitedProgressCard) show(ctx context.Context, status CardStatus, body string) {
	if c == nil || c.state == nil {
		return
	}
	target, currentOK := c.currentTarget()
	if c.handle == nil {
		if !currentOK {
			return
		}
		c.create(ctx, target, status, body)
		return
	}

	interval := time.Second
	if throttler, ok := target.platform.(ProgressUpdateThrottler); ok {
		if configured := throttler.ProgressUpdateInterval(); configured > 0 {
			interval = configured
		}
	}
	if !c.lastUpdate.IsZero() && time.Since(c.lastUpdate) < interval {
		return
	}
	activeTarget := c.activeTarget()
	activeTarget.agent = target.agent
	callCtx, cancel := c.callContext(ctx)
	defer cancel()
	if err := c.updateWithContext(callCtx, activeTarget, status, body, false, c.steps); err != nil {
		slog.Debug("unsolicited rich card: update failed",
			"platform", activeTarget.platform.Name(), "status", status, "error", err)
	}
}

func (c *unsolicitedProgressCard) create(ctx context.Context, target unsolicitedProgressTarget, status CardStatus, body string) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	callCtx, cancel := c.callContext(ctx)
	defer cancel()
	card := c.build(callCtx, target, status, body, false, c.steps)
	handle, err := target.starter.SendPreviewStart(callCtx, target.replyCtx, card)
	if err != nil || handle == nil {
		slog.Debug("unsolicited rich card: creation failed",
			"platform", target.platform.Name(), "error", err)
		return
	}
	c.handle = handle
	c.activePlatform = target.platform
	c.activeReplyCtx = target.replyCtx
	c.activeStarter = target.starter
	c.activeUpdater = target.updater
	c.activeSupporter = target.supporter
	c.lastUpdate = time.Now()
}

func (c *unsolicitedProgressCard) updateWithContext(ctx context.Context, target unsolicitedProgressTarget, status CardStatus, body string, final bool, steps []ToolStep) error {
	err := target.updater.UpdateMessage(ctx, c.handle, c.build(ctx, target, status, body, final, steps))
	if err == nil {
		c.lastUpdate = time.Now()
	}
	return err
}

func (c *unsolicitedProgressCard) finalize(ctx context.Context, status CardStatus, body string) bool {
	if !c.active() {
		return false
	}
	callCtx, cancel := c.finalizeContext(ctx)
	defer cancel()

	activeTarget := c.activeTarget()
	currentTarget, currentOK := c.currentTarget()
	if currentOK {
		activeTarget.agent = currentTarget.agent
	}

	parts := []string{body}
	if body != "" {
		if splitter, ok := activeTarget.platform.(MarkdownTableSplitter); ok {
			if splitParts := splitter.SplitMarkdownByTables(body); len(splitParts) > 0 {
				parts = splitParts
			}
		}
	}

	err := c.updateWithContext(callCtx, activeTarget, status, parts[0], true, c.steps)
	if err == nil {
		for _, overflow := range parts[1:] {
			card := c.build(callCtx, activeTarget, status, overflow, true, nil)
			if sendErr := activeTarget.platform.Send(callCtx, activeTarget.replyCtx, card); sendErr != nil {
				slog.Error("unsolicited rich card: overflow send failed",
					"platform", activeTarget.platform.Name(), "error", sendErr)
			}
		}
	} else {
		slog.Debug("unsolicited rich card: final update failed",
			"platform", activeTarget.platform.Name(), "status", status, "error", err)
		if body != "" {
			cleanupErr := c.updateWithContext(callCtx, activeTarget, status, "", true, c.steps)
			if cleanupErr != nil {
				slog.Debug("unsolicited rich card: failed to settle after final update error",
					"platform", activeTarget.platform.Name(), "status", status, "error", cleanupErr)
				if cleaner, ok := activeTarget.platform.(PreviewCleaner); ok {
					if deleteErr := cleaner.DeletePreviewMessage(callCtx, c.handle); deleteErr != nil {
						slog.Debug("unsolicited rich card: failed to delete stale card",
							"platform", activeTarget.platform.Name(), "error", deleteErr)
					}
				}
			}
		}
	}

	c.clearActive()
	c.lastUpdate = time.Time{}
	return err == nil
}

func (c *unsolicitedProgressCard) resetTurn() {
	if c == nil {
		return
	}
	c.clearActive()
	c.steps = nil
	c.turnStart = time.Time{}
	c.lastUpdate = time.Time{}
}

func (c *unsolicitedProgressCard) clearActive() {
	c.handle = nil
	c.activePlatform = nil
	c.activeReplyCtx = nil
	c.activeStarter = nil
	c.activeUpdater = nil
	c.activeSupporter = nil
}

func (c *unsolicitedProgressCard) build(ctx context.Context, target unsolicitedProgressTarget, status CardStatus, body string, final bool, steps []ToolStep) string {
	render := func(content string) string {
		return c.engine.renderOutgoingContentForWorkspace(target.platform, content, c.workspaceDir)
	}
	renderedSteps := renderToolStepReferences(steps, render)
	body = render(body)
	if resolver, ok := target.platform.(RichCardMarkdownResolver); ok && body != "" {
		body = resolver.ResolveRichCardMarkdown(ctx, body, final)
	}
	footer := ""
	if final && !c.turnStart.IsZero() {
		agent := target.agent
		footer = c.engine.composeRichStatusFooter(false, c.turnStart, agent, c.agentSession, c.workspaceDir)
	}
	return target.supporter.BuildRichCard(status, "", renderedSteps, body, !final, footer)
}

func (c *unsolicitedProgressCard) currentTarget() (unsolicitedProgressTarget, bool) {
	target := c.targetSnapshot()
	starter, canStart := target.platform.(PreviewStarter)
	updater, canUpdate := target.platform.(MessageUpdater)
	supporter, canRender := target.platform.(RichCardSupporter)
	if target.platform == nil || !canStart || !canUpdate || !canRender {
		return target, false
	}
	target.starter = starter
	target.updater = updater
	target.supporter = supporter
	return target, true
}

func (c *unsolicitedProgressCard) activeTarget() unsolicitedProgressTarget {
	target := c.targetSnapshot()
	target.platform = c.activePlatform
	target.replyCtx = c.activeReplyCtx
	target.starter = c.activeStarter
	target.updater = c.activeUpdater
	target.supporter = c.activeSupporter
	return target
}

func (c *unsolicitedProgressCard) targetSnapshot() unsolicitedProgressTarget {
	if c.state == nil {
		return unsolicitedProgressTarget{agent: c.engine.agent}
	}
	c.state.mu.Lock()
	platform := c.state.platform
	replyCtx := c.state.replyCtx
	agent := c.state.agent
	c.state.mu.Unlock()
	if agent == nil {
		agent = c.engine.agent
	}
	return unsolicitedProgressTarget{
		platform: platform,
		replyCtx: replyCtx,
		agent:    agent,
	}
}

func (c *unsolicitedProgressCard) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, unsolicitedProgressUpdateTimeout)
}

func (c *unsolicitedProgressCard) finalizeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	} else {
		ctx = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(ctx, unsolicitedProgressUpdateTimeout)
}

func unsolicitedCardBody(parts []string, hideFooter bool) string {
	return unsolicitedCardBodyText(unsolicitedResponseText(parts), hideFooter)
}

func unsolicitedCardBodyText(body string, hideFooter bool) string {
	if hideFooter {
		body = stripAgentFooterLines(body)
	}
	body = strings.TrimRight(ctxSelfReportRe.ReplaceAllString(body, ""), "\n ")
	if stripped, ok := stripTrailingSilent(body); ok {
		body = strings.TrimRight(stripped, " \t\r\n")
	}
	if couldBeSilentPrefix(body) {
		return ""
	}
	return body
}

func unsolicitedResponseText(parts []string) string {
	visible := make([]string, 0, len(parts))
	for _, part := range parts {
		if isSilentReply(part) {
			continue
		}
		visible = append(visible, part)
	}
	return strings.Join(visible, "")
}
