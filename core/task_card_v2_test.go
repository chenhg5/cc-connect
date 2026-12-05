package core

import (
	"strings"
	"testing"
	"time"
)

// allStubCards snapshots every card the stub has sent or updated. The child
// result cards are separate messages, so tests cannot rely on last() alone.
func allStubCards(p *taskCardStubPlatform) []*Card {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*Card, 0, len(p.sends)+len(p.updates))
	out = append(out, p.sends...)
	out = append(out, p.updates...)
	return out
}

func waitAnyCard(t *testing.T, p *taskCardStubPlatform, pred func(*Card) bool) *Card {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		for _, c := range allStubCards(p) {
			if c != nil && pred(c) {
				return c
			}
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for a matching card; cards=%d", len(allStubCards(p)))
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func newV2Engine(t *testing.T) (*Engine, *taskCardStubPlatform) {
	t.Helper()
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangChinese)
	e.display.CardMode = "unified"
	t.Cleanup(func() { _ = e.Stop() })
	return e, p
}

// newV2WaitingCard builds a unified main card that owns the given subagents and
// has already entered the waiting phase (the parent turn returned).
func newV2WaitingCard(t *testing.T, e *Engine, p *taskCardStubPlatform, key string, tasks ...TaskInfo) *turnCard {
	t.Helper()
	tc := newTurnCard(e, p, "ctx", key)
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card")
	}
	tc.SetUnified(true)
	tc.startDelay = 0
	// Keep tests deterministic: only the ticker test enables the heartbeat.
	e.SetWaitingTickInterval(0)
	tc.EnsureStarted()
	for _, task := range tasks {
		tc.UpsertTask(EventTaskStarted, task)
	}
	if !tc.BeginWaiting() {
		t.Fatal("BeginWaiting() = false, want a waiting card")
	}
	return tc
}

func v2Subagent(id, desc string) TaskInfo {
	return TaskInfo{
		TaskID:       id,
		TaskType:     "local_agent",
		SubagentType: "general-purpose",
		Description:  desc,
	}
}

func startV2Reader(t *testing.T, e *Engine, p *taskCardStubPlatform, tc *turnCard, key string) *controllableAgentSession {
	t.Helper()
	agentSession := newControllableSession(key)
	state := &interactiveState{
		agentSession: agentSession,
		platform:     p,
		replyCtx:     "ctx",
	}
	state.taskCard = tc
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	e.startUnsolicitedReader(state, e.sessions.GetOrCreateActive(key), e.sessions, key, "")
	t.Cleanup(func() { e.stopUnsolicitedReader(state) })
	return agentSession
}

func TestSubagentResultDigest(t *testing.T) {
	e, _ := newV2Engine(t)
	e.display.SubagentResultDigestChars = 2000
	if got := e.subagentResultDigest("短报告"); got != "短报告" {
		t.Fatalf("digest(short) = %q, want unchanged", got)
	}
	long := strings.Repeat("字", 30)
	e.display.SubagentResultDigestChars = 10
	got := e.subagentResultDigest(long)
	if !strings.HasPrefix(got, strings.Repeat("字", 10)) {
		t.Fatalf("digest(prefix) = %q", got)
	}
	if !strings.Contains(got, "完整结果共 30 字") {
		t.Fatalf("digest(notice) = %q, want full-length notice", got)
	}
	e.display.SubagentResultDigestChars = 0
	if got := e.subagentResultDigest(long); got != long {
		t.Fatal("digest(0) should keep the full result")
	}
}

func TestTurnCard_WaitingTickerKeepsElapsedMoving(t *testing.T) {
	e, p := newV2Engine(t)
	tc := newTurnCard(e, p, "ctx", "k-wait-tick")
	if tc == nil {
		t.Fatal("newTurnCard() = nil")
	}
	tc.SetUnified(true)
	tc.startDelay = 0
	e.SetWaitingTickInterval(20 * time.Millisecond)
	tc.EnsureStarted()
	tc.UpsertTask(EventTaskStarted, v2Subagent("t1", "慢任务"))
	if !tc.BeginWaiting() {
		t.Fatal("BeginWaiting() = false")
	}

	before := p.updateCount()
	time.Sleep(120 * time.Millisecond)
	after := p.updateCount()
	if after <= before {
		t.Fatalf("waiting ticker did not refresh the card: before=%d after=%d", before, after)
	}
	last := p.last()
	if last == nil || last.Header == nil || !strings.Contains(last.Header.Title, "父Agent等待") {
		t.Fatalf("last card = %+v, want a waiting title", last)
	}

	tc.StopWaiting()
	tc.mu.Lock()
	doneNil := tc.waitingDone == nil
	tc.mu.Unlock()
	if !doneNil {
		t.Fatal("StopWaiting() must clear the waiting ticker channel")
	}
}

func TestTurnCard_WaitingTickerBacksOffAfterFailure(t *testing.T) {
	e, p := newV2Engine(t)
	tc := newV2WaitingCard(t, e, p, "k-wait-backoff", v2Subagent("t1", "慢任务"))

	oldGap := taskCardRetryGap
	taskCardRetryGap = 50 * time.Millisecond
	t.Cleanup(func() { taskCardRetryGap = oldGap })

	p.mu.Lock()
	p.failUpdates = 1
	p.mu.Unlock()

	tc.refreshWaitingTick()
	deadline := time.After(time.Second)
	for {
		tc.mu.Lock()
		fails := tc.failCount
		tc.mu.Unlock()
		if fails > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("waiting tick did not record the failed PATCH")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}

	before := p.updateCount()
	tc.refreshWaitingTick()
	if after := p.updateCount(); after != before {
		t.Fatalf("waiting tick ignored the failure backoff: before=%d after=%d", before, after)
	}
}

func TestTurnCard_FinishWaitingWithResult(t *testing.T) {
	e, p := newV2Engine(t)
	tc := newV2WaitingCard(t, e, p, "k-final", v2Subagent("t1", "CR 报价"))
	// The final aggregate arrives only after the last child reported.
	tc.UpsertTask(EventTaskNotification, TaskInfo{TaskID: "t1", Status: "completed"})
	if ok := tc.FinishWaitingWithResult("父Agent最终汇总正文", nil); !ok {
		t.Fatal("FinishWaitingWithResult() = false, want true")
	}
	card := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil &&
			strings.Contains(c.Header.Title, "父+子Agent全部完成") &&
			strings.Contains(allCardText(c), "父Agent最终汇总正文")
	})
	if card == nil {
		t.Fatal("final card not found")
	}
	if tc.HasRunningSubagents() {
		t.Fatal("final card must have no running subagents")
	}

	// A late waiting refresh must not resurrect the waiting frame.
	tc.refreshWaitingCard()
	time.Sleep(20 * time.Millisecond)
	last := p.last()
	if last == nil || last.Header == nil || !strings.Contains(last.Header.Title, "父+子Agent全部完成") {
		t.Fatalf("late waiting refresh overwrote the final card: %+v", last)
	}
}

func TestEngine_SubagentV2_FinalAggregateToMainCard(t *testing.T) {
	e, p := newV2Engine(t)
	const key = "test:v2-final:u1"
	tc := newV2WaitingCard(t, e, p, key, v2Subagent("t1", "CR 报价 open-price 分支"))
	agentSession := startV2Reader(t, e, p, tc, key)

	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t1", Status: "completed", Result: "子Agent自己的报价报告",
	}}
	agentSession.events <- Event{Type: EventResult, Content: "父Agent的全链路CR最终汇总", PendingTurns: 0, Done: true}

	child := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "CR 报价 open-price 分支")
	})
	if !strings.Contains(allCardText(child), "子Agent自己的报价报告") {
		t.Fatalf("child card body = %q, want the subagent's own result", allCardText(child))
	}
	if strings.Contains(allCardText(child), "父Agent的全链路CR最终汇总") {
		t.Fatal("final aggregate must not be placed on the child card")
	}

	main := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil &&
			strings.Contains(c.Header.Title, "父+子Agent全部完成") &&
			strings.Contains(allCardText(c), "父Agent的全链路CR最终汇总")
	})
	if main == nil {
		t.Fatal("main card did not receive the final aggregate")
	}
}

func TestEngine_SubagentV2_NonFinalChildUsesOwnResult(t *testing.T) {
	e, p := newV2Engine(t)
	const key = "test:v2-nonfinal:u1"
	tc := newV2WaitingCard(t, e, p, key,
		v2Subagent("t1", "CR 报价"),
		v2Subagent("t2", "CR 交易"),
	)
	agentSession := startV2Reader(t, e, p, tc, key)

	// First child finishes, the second is still running: this is not the final
	// turn, so the parent's short acknowledgement must be dropped and the
	// child card must carry the child's own report.
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t1", Status: "completed", Result: "报价子报告正文",
	}}
	agentSession.events <- Event{Type: EventResult, Content: "报价子报告已回，其余 1 个子 agent 还在跑", PendingTurns: 0, Done: true}

	child := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "CR 报价")
	})
	if !strings.Contains(allCardText(child), "报价子报告正文") {
		t.Fatalf("child card body = %q, want its own result", allCardText(child))
	}
	for _, c := range allStubCards(p) {
		if strings.Contains(allCardText(c), "报价子报告已回") {
			t.Fatalf("non-final parent acknowledgement was posted: %q", allCardText(c))
		}
	}

	// Last child finishes; the parent's aggregate goes to the main card.
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t2", Status: "completed", Result: "交易子报告正文",
	}}
	agentSession.events <- Event{Type: EventResult, Content: "最终全链路CR结论", PendingTurns: 0, Done: true}

	child2 := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "CR 交易")
	})
	if !strings.Contains(allCardText(child2), "交易子报告正文") {
		t.Fatalf("last child card body = %q, want its own result", allCardText(child2))
	}
	waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil &&
			strings.Contains(c.Header.Title, "父+子Agent全部完成") &&
			strings.Contains(allCardText(c), "最终全链路CR结论")
	})
	if strings.Contains(allCardText(child2), "最终全链路CR结论") {
		t.Fatal("final aggregate must not be placed on the last child card")
	}
}

func TestEngine_SubagentV2_LargeFinalFallsBackToDedicatedCard(t *testing.T) {
	e, p := newV2Engine(t)
	const key = "test:v2-large:u1"
	tc := newV2WaitingCard(t, e, p, key, v2Subagent("t1", "CR 大报告"))
	agentSession := startV2Reader(t, e, p, tc, key)

	// Over the main-card budget but under the dedicated final-card budget.
	huge := strings.Repeat("x", finalResultBodyMaxBytes+500)
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t1", Status: "completed", Result: "子报告",
	}}
	agentSession.events <- Event{Type: EventResult, Content: huge, PendingTurns: 0, Done: true}

	waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil &&
			strings.Contains(c.Header.Title, "父+子Agent全部完成")
	})
	final := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "最终结论")
	})
	if got := len(allCardText(final)); got < len(huge) {
		t.Fatalf("dedicated final card body = %d bytes, want the full aggregate", got)
	}
}

func TestEngine_SubagentV2_NoWaitingCardStillPostsChildResult(t *testing.T) {
	e, p := newV2Engine(t)
	const key = "test:v2-no-card:u1"
	agentSession := startV2Reader(t, e, p, nil, key)

	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t1", TaskType: "local_agent", SubagentType: "general-purpose",
		Description: "CR 无主卡分支", Status: "completed", Result: "子Agent自己的报告",
	}}
	agentSession.events <- Event{Type: EventResult, Content: "", PendingTurns: 0, Done: true}

	card := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "CR 无主卡分支")
	})
	if !strings.Contains(allCardText(card), "子Agent自己的报告") {
		t.Fatalf("child card body = %q, want the subagent result", allCardText(card))
	}
}

func TestEngine_SubagentV2_EmptyParentTextWithNoResultsPostsNothing(t *testing.T) {
	e, p := newV2Engine(t)
	const key = "test:v2-empty:u1"
	tc := newV2WaitingCard(t, e, p, key,
		v2Subagent("t1", "CR 无结果"),
		v2Subagent("t2", "CR 仍在跑"),
	)
	agentSession := startV2Reader(t, e, p, tc, key)

	// t1 finishes without a result, t2 is still running, and the parent
	// returns an empty text: there is nothing to put on a child card and the
	// parent ack is empty, so no extra card/message should be posted.
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t1", TaskType: "local_agent", SubagentType: "general-purpose",
		Description: "CR 无结果", Status: "completed",
	}}
	agentSession.events <- Event{Type: EventResult, Content: "", PendingTurns: 0, Done: true}

	time.Sleep(80 * time.Millisecond)
	for _, c := range allStubCards(p) {
		if c.Header != nil && strings.Contains(c.Header.Title, "CR 无结果") {
			t.Fatalf("empty parent text posted a junk child card: %q", allCardText(c))
		}
	}
}

func TestTurnCard_MarkResultsProcessedResolvesStalePending(t *testing.T) {
	e, p := newV2Engine(t)
	tc := newV2WaitingCard(t, e, p, "k-stale", v2Subagent("t1", "CR 缺 level 帧"))
	tc.SyncTasks([]TaskInfo{v2Subagent("t1", "CR 缺 level 帧")})
	tc.UpsertTask(EventTaskNotification, TaskInfo{
		TaskID: "t1", TaskType: "local_agent", SubagentType: "general-purpose",
		Status: "completed",
	})
	if !tc.HasRunningSubagents() {
		t.Fatal("pending terminal status should still count as running before the level drop")
	}
	tc.MarkResultsProcessed()
	if tc.HasRunningSubagents() {
		t.Fatal("MarkResultsProcessed should resolve the stale pending status")
	}
	card := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父+子Agent全部完成")
	})
	if card == nil {
		t.Fatal("main card did not reach all-done")
	}
}

func TestEngine_SubagentV2_EmptyResultDoesNotBlockLaterReport(t *testing.T) {
	e, p := newV2Engine(t)
	const key = "test:v2-late-result:u1"
	tc := newV2WaitingCard(t, e, p, key,
		v2Subagent("t1", "CR 后补报告"),
		v2Subagent("t2", "CR 先完成"),
		v2Subagent("t3", "CR 仍在跑"),
	)
	agentSession := startV2Reader(t, e, p, tc, key)

	// t1 sends a non-interim stop with no result; t2 has a real report; t3 is
	// still running so the turn is not final.
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t1", TaskType: "local_agent", SubagentType: "general-purpose",
		Description: "CR 后补报告", Status: "stopped",
	}}
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t2", TaskType: "local_agent", SubagentType: "general-purpose",
		Description: "CR 先完成", Status: "completed", Result: "先完成的报告",
	}}
	agentSession.events <- Event{Type: EventResult, Content: "中间确认", PendingTurns: 0, Done: true}

	time.Sleep(50 * time.Millisecond)
	for _, c := range allStubCards(p) {
		if c.Header != nil && strings.Contains(c.Header.Title, "CR 后补报告") {
			t.Fatalf("empty result was claimed before the real report: %q", allCardText(c))
		}
	}

	// The later completed notification carries the real report and must get
	// its own card.
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t1", TaskType: "local_agent", SubagentType: "general-purpose",
		Description: "CR 后补报告", Status: "completed", Result: "后补的真实报告",
	}}
	agentSession.events <- Event{Type: EventResult, Content: "", PendingTurns: 0, Done: true}

	card := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "CR 后补报告")
	})
	if !strings.Contains(allCardText(card), "后补的真实报告") {
		t.Fatalf("late child card body = %q, want its real report", allCardText(card))
	}
}

func TestEngine_SubagentV2_SilentFinalTurnDoesNotCloseOrWriteMarker(t *testing.T) {
	e, p := newV2Engine(t)
	const key = "test:v2-silent:u1"
	tc := newV2WaitingCard(t, e, p, key,
		v2Subagent("t1", "快速子Agent"),
		v2Subagent("t2", "慢速子Agent"),
	)
	agentSession := startV2Reader(t, e, p, tc, key)

	// t1 has a real report; t2 leaves the running level without a real report
	// yet (the CLI's interim "waiting on its own background work" stop). The
	// card must not treat that as all-done.
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t1", TaskType: "local_agent", SubagentType: "general-purpose",
		Description: "快速子Agent", Status: "completed", Result: "FAST-AGENT-OK",
	}}
	agentSession.events <- Event{Type: EventTasksChanged, Tasks: nil}
	// The parent turn is silent.
	agentSession.events <- Event{Type: EventResult, Content: "NO_REPLY", PendingTurns: 0, Done: true}

	waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "快速子Agent")
	})
	time.Sleep(80 * time.Millisecond)
	for _, c := range allStubCards(p) {
		if strings.Contains(allCardText(c), "NO_REPLY") {
			t.Fatalf("silent sentinel leaked into a card: %q", allCardText(c))
		}
		if c.Header != nil && strings.Contains(c.Header.Title, "父+子Agent全部完成") {
			t.Fatalf("silent turn closed the waiting card prematurely: %q", c.Header.Title)
		}
	}

	// The slow agent's real report arrives; the parent now produces the final
	// aggregate, which must land on the main card.
	agentSession.events <- Event{Type: EventTaskNotification, Task: &TaskInfo{
		TaskID: "t2", TaskType: "local_agent", SubagentType: "general-purpose",
		Description: "慢速子Agent", Status: "completed", Result: "SLOW-AGENT-OK",
	}}
	agentSession.events <- Event{Type: EventResult, Content: "最终真实汇总", PendingTurns: 0, Done: true}

	main := waitAnyCard(t, p, func(c *Card) bool {
		return c.Header != nil &&
			strings.Contains(c.Header.Title, "父+子Agent全部完成") &&
			strings.Contains(allCardText(c), "最终真实汇总")
	})
	if main == nil {
		t.Fatal("main card did not receive the real final aggregate")
	}
}

func TestIsInterimTaskInfoCoversBackgroundCommandSummaries(t *testing.T) {
	cases := []string{
		`Agent "x" is waiting on its own background work`,
		`Agent "x" is waiting on background commands`,
		`Agent "x" is waiting on background tasks`,
		`Agent "x" is waiting for a background task`,
		`Agent "x" is waiting on agents it started`,
		`Agent "x" is waiting on something it started`,
	}
	for _, s := range cases {
		if !isInterimTaskInfo(TaskInfo{Summary: s}) {
			t.Errorf("isInterimTaskInfo(%q) = false, want true", s)
		}
	}
	if isInterimTaskInfo(TaskInfo{Summary: `Agent "x" finished`}) {
		t.Error("finished notification must not be classified as interim")
	}
	if !isInterimTaskInfo(TaskInfo{Result: `Agent "x" is waiting on its own background work`}) {
		t.Error("interim phrase in result must be detected")
	}
}

func TestEngine_SubagentV2_SilentUnsolicitedTurnPostsNothing(t *testing.T) {
	e, p := newV2Engine(t)
	const key = "test:v2-silent-fallback:u1"
	agentSession := newControllableSession(key)
	state := &interactiveState{
		agentSession: agentSession,
		platform:     p,
		replyCtx:     "ctx",
	}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()
	e.startUnsolicitedReader(state, e.sessions.GetOrCreateActive(key), e.sessions, key, "")
	t.Cleanup(func() { e.stopUnsolicitedReader(state) })

	// No subagent in the batch: the parent/child handler declines and the
	// plain fallback would post the sentinel as a message.
	agentSession.events <- Event{Type: EventResult, Content: "NO_REPLY", PendingTurns: 0, Done: true}

	time.Sleep(80 * time.Millisecond)
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("silent unsolicited turn sent %q, want nothing", sent)
	}
	for _, c := range allStubCards(p) {
		if strings.Contains(allCardText(c), "NO_REPLY") {
			t.Fatalf("silent sentinel leaked into a card: %q", allCardText(c))
		}
	}
}
