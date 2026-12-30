package antigravity

import (
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	agyScheduleSystemPromptAppend = "When scheduling a follow-up timer or cron with the `schedule` tool, invoke `schedule` first in a step with NO user-facing text. Wait for the `schedule` tool result (with the task ID) before writing any message saying a timer or scheduled follow-up has been set. Never state that a timer or scheduled follow-up is set unless `schedule` actually succeeded in the current step."

	agyScheduleGuardPrompt = "[System Guard] Your previous message stated that a timer or scheduled follow-up was set, but no `schedule` tool call was executed and no active `schedule` timer exists.\n" +
		"- If you intended to schedule a follow-up check, call the `schedule` tool NOW in a step with NO user-facing text, wait for the returned task ID, and then send a brief status confirmation.\n" +
		"- If no timer is actually needed, briefly correct your statement and finish."

	agyACPScheduleGuardMaxRetries = 1
	agyACPGuardPromptQueueCap     = 8
)

// agyACPScheduleGuardQuietDelay bounds how long an open-prompt session waits
// after usage_update before steering recovery for an unbacked schedule claim.
var agyACPScheduleGuardQuietDelay = 3 * time.Second

// agyScheduleExpiryGrace bounds how long a one-shot schedule stays tracked
// past its DurationSeconds before being pruned if agy omits tool_call_update.
var agyScheduleExpiryGrace = 60 * time.Second

type agyActiveSchedule struct {
	label       string
	isDaemon    bool
	expiresAt   time.Time
	taskID      string
	cancelCalls map[string]struct{}
}

type agyGuardPromptReq struct {
	id        string
	request   map[string]any
	turnSeq   uint64
	savedText string
	midTurn   bool
}

var (
	agyCodeFenceRe    = regexp.MustCompile("(?s)```.*?```")
	agyQuoteLineRe    = regexp.MustCompile(`(?m)^\s*>.*$`)
	agyInlineCodeRe   = regexp.MustCompile("`[^`\n]+`")
	agyQuotedTextRe   = regexp.MustCompile(`"[^"\n]{1,200}"|“[^”\n]{1,200}”|「[^」\n]{1,200}」`)
	agyClauseSplitRe  = regexp.MustCompile(`[。！？!\n]+`)
	agyExtTimerCCRe   = regexp.MustCompile(`\bcc-connect\b[^\n;|&]*\btimer\s+add\b`)
	agyScheduleNegRe  = regexp.MustCompile(`(忘了|忘记|未调用|没调用|没有调用|漏调|没挂上|未挂上|未设置|没设置|没有设置|无需设置|不用设置|不需要设置|不再设|不要设|严禁|禁止|已取消|已关闭|已停止|已清理|已撤销|已暂停|已到上限|无运行中|不存在|复现|排查|根因|兜底|误报|漏报|问题单|不要用|不要依赖)|(?i:\b(?:forgot|didn't call|did not call|omitted|without calling|never called|no timer|not needed|no longer|don't set|do not set|cancel(?:l?ed)?|stopped|removed|cleaned up|paused|issue|bug|repro)\b)`)
	agySchedulePosRes = []*regexp.Regexp{
		// 1. Verb + duration + timer/follow-up noun (deliberately excludes bare polling).
		regexp.MustCompile(`(?:已|已经|刚|重新|补|并|继续)?(?:设置|设定|设好|设了|设|挂上|挂了|挂好|定了|定好|开启|启动|安排|创建)(?:了|好|一个|个|下一个|下一次|新的|新)?\s*(?:约\s*)?\d+\s*(?:秒钟|秒|分钟|分|小时|s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours)\s*(?:后|之后|的)?\s*(?:自动|条件|安全|后台|定时)?\s*(?:定时器|定时|闹钟|复查|巡检|检查|跟进|唤醒|提醒|自检|timer|schedule)`),
		// 2. Accomplished verb + timer noun (with or without explicit duration).
		regexp.MustCompile(`(?:已|已经|刚|重新|补)(?:设置|设定|设好|设了|设|挂上|挂了|挂好|开启|启动|安排|创建)(?:了|好|一个|个|下一个|下一次|新的|新)?\s*(?:条件|安全|后台|复查|巡检|检查|跟进|兜底)?\s*(?:定时器|定时复查|定时巡检|定时检查|定时跟进|定时提醒|定时任务|timer)`),
		// 3. Relative-time auto-follow-up assertion.
		regexp.MustCompile(`(?:^|[，,。；;！!（(\s])\d+\s*(?:秒钟|秒|分钟|分|小时)(?:后|之后)(?:如仍在跑|若仍在跑|如未完成|若未完成)?\s*(?:自动|继续|再|将|会)?\s*(?:自动|继续|自检)?\s*(?:复查|巡检|检查|跟进|查看|确认|重试|唤醒|自检)`),
		// 4. Explicit checkpoint trigger phrase.
		regexp.MustCompile(`(?:或|等待)\s*\d+\s*(?:秒钟|秒|分钟|分|小时)\s*(?:检查点|定时器|定时)(?:触发|唤醒|到期)`),
		// 5. English explicit claims.
		regexp.MustCompile(`(?i)\b(?:have\s+|i['’]ve\s+)?(?:set|armed|scheduled|started|created|configured)\s+(?:a\s+|an\s+|another\s+)?(?:\d+\s*(?:s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours)\s+)?(?:follow-?up\s+|check-?in\s+|safety\s+|one-?shot\s+|recurring\s+|conditional\s+)?(?:timer|schedule|reminder|cron)\b`),
		regexp.MustCompile(`(?i)\b(?:timer|schedule)\s+(?:is\s+|has\s+been\s+)?(?:set|armed)\s+(?:for|to)\s+\d+\s*(?:s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours)\b`),
		regexp.MustCompile(`(?i)\bwill\s+(?:automatically\s+)?(?:check\s+back|re-?check|follow\s+up|poll\s+again)\s+in\s+\d+\s*(?:s|sec|secs|second|seconds|m|min|mins|minute|minutes|h|hr|hrs|hour|hours)\b`),
	}
)

func isAgyScheduleTool(toolName string, rawInput map[string]any) bool {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if name == "schedule" || name == "run schedule" || name == "running schedule" ||
		strings.HasPrefix(name, "schedule ") ||
		strings.HasPrefix(name, "run schedule ") ||
		strings.HasPrefix(name, "running schedule ") {
		return true
	}
	if len(rawInput) == 0 {
		return false
	}
	for _, key := range []string{"DurationSeconds", "duration_seconds", "CronExpression", "cron_expression"} {
		if _, ok := rawInput[key]; ok {
			return true
		}
	}
	return false
}

func isAgyDaemonSchedule(rawInput map[string]any) bool {
	for _, key := range []string{"IsDaemon", "is_daemon"} {
		if v, ok := rawInput[key].(bool); ok && v {
			return true
		}
	}
	return false
}

func agyScheduleDuration(rawInput map[string]any) time.Duration {
	for _, key := range []string{"DurationSeconds", "duration_seconds"} {
		raw, ok := rawInput[key]
		if !ok || raw == nil {
			continue
		}
		switch n := raw.(type) {
		case float64:
			if n > 0 {
				return time.Duration(n) * time.Second
			}
		case int:
			if n > 0 {
				return time.Duration(n) * time.Second
			}
		case int64:
			if n > 0 {
				return time.Duration(n) * time.Second
			}
		case string:
			if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil && parsed > 0 {
				return time.Duration(parsed) * time.Second
			}
		}
	}
	return 0
}

func agyScheduleLabel(_ string, rawInput map[string]any) string {
	if dur := agyScheduleDuration(rawInput); dur > 0 {
		return fmt.Sprintf("schedule:%ds", int(dur/time.Second))
	}
	for _, key := range []string{"CronExpression", "cron_expression"} {
		if s, ok := rawInput[key].(string); ok && strings.TrimSpace(s) != "" {
			return "schedule:cron"
		}
	}
	return "schedule"
}

func isAgyExternalTimerCommand(toolName string, rawInput map[string]any) bool {
	if len(rawInput) == 0 {
		return false
	}
	command := ""
	for _, key := range []string{"CommandLine", "command", "command_line", "commandLine"} {
		if s, ok := rawInput[key].(string); ok && strings.TrimSpace(s) != "" {
			command = s
			break
		}
	}
	if command == "" {
		return false
	}
	_ = toolName
	return agyExtTimerCCRe.MatchString(command)
}

func claimsScheduledFollowUp(text string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	cleaned := agyCodeFenceRe.ReplaceAllString(text, " ")
	cleaned = agyQuoteLineRe.ReplaceAllString(cleaned, " ")
	cleaned = agyInlineCodeRe.ReplaceAllString(cleaned, " ")
	cleaned = agyQuotedTextRe.ReplaceAllString(cleaned, " ")
	for _, sent := range agyClauseSplitRe.Split(cleaned, -1) {
		sent = strings.TrimSpace(sent)
		if sent == "" {
			continue
		}
		if agyScheduleNegRe.MatchString(sent) {
			continue
		}
		for _, re := range agySchedulePosRes {
			if re.MatchString(sent) {
				return true
			}
		}
	}
	return false
}

var (
	agyScheduleTaskIDRe    = regexp.MustCompile(`(?m)^Tool is running as a background task with task id:[ 	]*(\S+)`)
	agyScheduleCancelledRe = regexp.MustCompile(`(?m)^Task "([^"\r\n]+)" (?:cancelled|is not running)\b`)
)

func (s *agyACPSession) trackScheduleCancelLocked(callID, name string, input map[string]any) {
	name = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(name, "?")))
	tool := strings.TrimPrefix(strings.TrimPrefix(name, "running "), "run ")
	if callID == "" || (tool != "manage_task" && !strings.HasPrefix(tool, "manage_task ")) {
		return
	}
	arg := func(keys ...string) string {
		for _, key := range keys {
			if value, ok := input[key].(string); ok && value != "" {
				return strings.TrimSpace(strings.Trim(value, `"`))
			}
		}
		return ""
	}
	taskID := arg("TaskId", "taskId", "task_id")
	if !strings.EqualFold(arg("Action", "action"), "kill") || taskID == "" {
		return
	}
	for id, schedule := range s.activeSchedules {
		if schedule.taskID != taskID {
			continue
		}
		if schedule.cancelCalls == nil {
			schedule.cancelCalls = make(map[string]struct{})
			s.activeSchedules[id] = schedule
		}
		schedule.cancelCalls[callID] = struct{}{}
	}
}

func (s *agyACPSession) settleScheduleCancelLocked(callID, status, result string) {
	for id, schedule := range s.activeSchedules {
		if _, pending := schedule.cancelCalls[callID]; !pending {
			continue
		}
		delete(schedule.cancelCalls, callID)
		if status == "completed" {
			if match := agyScheduleCancelledRe.FindStringSubmatch(result); len(match) > 0 && match[1] == schedule.taskID {
				delete(s.activeSchedules, id)
			}
		}
	}
}

func (s *agyACPSession) pruneExpiredSchedulesLocked(now time.Time) {
	for id, sched := range s.activeSchedules {
		if !sched.expiresAt.IsZero() && !now.Before(sched.expiresAt) {
			delete(s.activeSchedules, id)
		}
	}
}

func (s *agyACPSession) hasActiveNonDaemonScheduleLocked() bool {
	for _, sched := range s.activeSchedules {
		if !sched.isDaemon {
			return true
		}
	}
	return false
}

func (s *agyACPSession) stopScheduleGuardTimerLocked() {
	if s.scheduleGuardTimer != nil {
		s.scheduleGuardTimer.Stop()
		s.scheduleGuardTimer = nil
	}
	s.scheduleGuardStepGen++
}

func (s *agyACPSession) resetScheduleGuardStepTextLocked() {
	s.stepText.Reset()
	s.stepMessageID = ""
	s.stepSawQuietUsage = false
}

func (s *agyACPSession) resetScheduleGuardStepStateLocked() {
	s.stepHadScheduleTool = false
	s.stepHadExternalTimerCmd = false
	s.stepScheduleGuardRetries = 0
	s.resetScheduleGuardStepTextLocked()
}

func (s *agyACPSession) stripTrailingStepTextLocked(stepText string) {
	if stepText != "" {
		full := s.text.String()
		if strings.HasSuffix(full, stepText) {
			s.text.Reset()
			s.text.WriteString(full[:len(full)-len(stepText)])
		} else {
			s.text.Reset()
		}
	} else {
		s.text.Reset()
	}
	s.resetScheduleGuardStepTextLocked()
	s.thought.Reset()
}

func (s *agyACPSession) canTriggerScheduleGuardLocked() bool {
	s.pruneExpiredSchedulesLocked(time.Now())
	if len(s.prompts) == 0 || s.stepText.Len() == 0 {
		return false
	}
	if !s.Alive() || !s.ready || s.ctx.Err() != nil {
		return false
	}
	if s.turnCancelledSeq > 0 && s.turnCancelledSeq >= s.turnSequence {
		return false
	}
	if len(s.permissions) > 0 {
		return false
	}
	if s.hasActiveNonDaemonScheduleLocked() || s.stepHadScheduleTool || s.stepHadExternalTimerCmd {
		return false
	}
	if s.stepScheduleGuardRetries >= agyACPScheduleGuardMaxRetries {
		return false
	}
	if s.guardPrompts == nil {
		return false
	}
	return claimsScheduledFollowUp(s.stepText.String())
}

func (s *agyACPSession) shouldTriggerScheduleGuardOnEndTurnLocked(rpcErr error, stopReason string) bool {
	s.pruneExpiredSchedulesLocked(time.Now())
	if rpcErr != nil || s.turnError != nil || stopReason != "end_turn" {
		return false
	}
	if s.stepText.Len() == 0 || !s.Alive() || !s.ready || s.ctx.Err() != nil {
		return false
	}
	if s.turnCancelledSeq > 0 && s.turnCancelledSeq >= s.turnSequence {
		return false
	}
	if len(s.permissions) > 0 {
		return false
	}
	if s.hasActiveNonDaemonScheduleLocked() || s.stepHadScheduleTool || s.stepHadExternalTimerCmd {
		return false
	}
	if s.stepScheduleGuardRetries >= agyACPScheduleGuardMaxRetries {
		return false
	}
	if s.guardPrompts == nil {
		return false
	}
	return claimsScheduledFollowUp(s.stepText.String())
}

func (s *agyACPSession) enqueueGuardPromptLocked(savedText string, midTurn bool) bool {
	if s.guardPrompts == nil || s.ctx.Err() != nil {
		return false
	}
	id, request := s.requestACP("session/prompt", map[string]any{
		"sessionId": s.CurrentSessionID(),
		"prompt":    []any{map[string]any{"type": "text", "text": agyScheduleGuardPrompt}},
	})
	s.prompts[id] = &agyACPPrompt{}
	req := agyGuardPromptReq{
		id:        id,
		request:   request,
		turnSeq:   s.turnSequence,
		savedText: savedText,
		midTurn:   midTurn,
	}
	select {
	case s.guardPrompts <- req:
		return true
	default:
		delete(s.prompts, id)
		return false
	}
}

func (s *agyACPSession) maybeArmScheduleGuardQuietTimerLocked() {
	if s.scheduleGuardTimer != nil {
		s.scheduleGuardTimer.Stop()
		s.scheduleGuardTimer = nil
	}
	if !s.canTriggerScheduleGuardLocked() {
		return
	}
	delay := agyACPScheduleGuardQuietDelay
	if delay <= 0 {
		delay = 3 * time.Second
	}
	turnSeq := s.turnSequence
	stepGen := s.scheduleGuardStepGen
	s.scheduleGuardTimer = time.AfterFunc(delay, func() {
		s.onScheduleGuardQuietTimeout(turnSeq, stepGen)
	})
}

func (s *agyACPSession) onScheduleGuardQuietTimeout(turnSeq, stepGen uint64) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.ctx.Err() != nil || !s.Alive() || !s.ready {
		return
	}
	if s.turnSequence != turnSeq || s.scheduleGuardStepGen != stepGen {
		return
	}
	s.scheduleGuardTimer = nil
	if !s.canTriggerScheduleGuardLocked() {
		return
	}
	savedText := s.stepText.String()
	if !s.enqueueGuardPromptLocked(savedText, true) {
		return
	}
	s.stepScheduleGuardRetries++
	s.scheduleGuardStepGen++
	s.stripTrailingStepTextLocked(savedText)
	slog.Warn("antigravity ACP phantom schedule detected during open-prompt wait; steering recovery",
		"session_id", s.CurrentSessionID(), "turn_seq", turnSeq)
}

func (s *agyACPSession) settleDroppedGuardPromptLocked(req agyGuardPromptReq) {
	if _, ok := s.prompts[req.id]; !ok {
		return
	}
	delete(s.prompts, req.id)
	cancelled := s.turnCancelledSeq > 0 && s.turnCancelledSeq >= s.turnSequence
	if !cancelled && s.stepText.Len() == 0 && req.savedText != "" {
		s.text.WriteString(req.savedText)
	}
	if len(s.prompts) == 0 {
		if s.ctx.Err() == nil && s.Alive() {
			s.finishACPTurn()
		} else {
			s.turnTerminalPending = false
		}
	}
}

func (s *agyACPSession) writeACPGuardPrompts() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case req := <-s.guardPrompts:
			if s.ctx.Err() != nil {
				return
			}
			s.stateMu.Lock()
			_, stillPending := s.prompts[req.id]
			cancelled := s.turnCancelledSeq > 0 && s.turnCancelledSeq >= req.turnSeq
			stale := !stillPending || s.turnSequence != req.turnSeq || cancelled || !s.Alive() || s.ctx.Err() != nil
			blockedByPerm := !stale && req.midTurn && len(s.permissions) > 0
			if stale || blockedByPerm {
				if stillPending {
					if s.turnSequence == req.turnSeq {
						s.settleDroppedGuardPromptLocked(req)
					} else {
						delete(s.prompts, req.id)
					}
				}
				s.stateMu.Unlock()
				continue
			}
			s.stateMu.Unlock()
			if err := s.writeACP(req.request); err != nil {
				slog.Warn("antigravity ACP schedule guard prompt write failed; restoring saved text",
					"session_id", s.CurrentSessionID(), "turn_seq", req.turnSeq, "mid_turn", req.midTurn, "error", err)
				s.stateMu.Lock()
				s.settleDroppedGuardPromptLocked(req)
				s.stateMu.Unlock()
			}
		}
	}
}
