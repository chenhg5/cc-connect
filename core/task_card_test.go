package core

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type taskCardStubPlatform struct {
	stubPlatformEngine
	mu          sync.Mutex
	sends       []*Card
	updates     []*Card
	deleted     []any
	failSend    bool
	failUpdates int // number of upcoming UpdateTaskCard calls to fail
	updateCalls int
}

func (p *taskCardStubPlatform) DeletePreviewMessage(_ context.Context, handle any) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleted = append(p.deleted, handle)
	return nil
}

func (p *taskCardStubPlatform) SendTaskCard(_ context.Context, _ any, card *Card) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failSend {
		return nil, context.DeadlineExceeded
	}
	p.sends = append(p.sends, card)
	return "handle-1", nil
}

func (p *taskCardStubPlatform) UpdateTaskCard(_ context.Context, _ any, card *Card) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.updateCalls++
	if p.failUpdates > 0 {
		p.failUpdates--
		return errors.New("feishu: update task card code=230429 msg=frequency limit")
	}
	p.updates = append(p.updates, card)
	return nil
}

func (p *taskCardStubPlatform) updateCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.updateCalls
}

func (p *taskCardStubPlatform) sendCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sends)
}

func (p *taskCardStubPlatform) last() *Card {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := len(p.updates); n > 0 {
		return p.updates[n-1]
	}
	if n := len(p.sends); n > 0 {
		return p.sends[n-1]
	}
	return nil
}

func cardBody(t *testing.T, card *Card) string {
	t.Helper()
	if card == nil || len(card.Elements) == 0 {
		t.Fatal("card has no elements")
	}
	md, ok := card.Elements[0].(CardMarkdown)
	if !ok {
		t.Fatalf("first element is %T, want CardMarkdown", card.Elements[0])
	}
	return md.Content
}

func hasStopButton(card *Card) bool {
	for _, el := range card.Elements {
		if actions, ok := el.(CardActions); ok && len(actions.Buttons) > 0 {
			return actions.Buttons[0].Value == "cmd:/stop"
		}
		if footer, ok := el.(CardFooter); ok && footer.Button != nil {
			return footer.Button.Value == "cmd:/stop"
		}
	}
	return false
}

func TestTurnCard_RendersRunningStateWithStopButton(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card for a TaskCardSender platform")
	}
	tc.Start()
	// Simulate the first-render delay elapsing.
	tc.render(true)
	defer tc.Finish(taskCardDone, "")

	card := p.last()
	if card == nil || card.Header == nil {
		t.Fatal("no card sent on start")
	}
	if !strings.Contains(card.Header.Title, "正在处理") {
		t.Fatalf("header = %q, want running title", card.Header.Title)
	}
	if body := cardBody(t, card); !strings.Contains(body, "当前步骤") {
		t.Fatalf("body = %q, want current step line", body)
	}
	if !hasStopButton(card) {
		t.Fatal("running card must expose the stop button")
	}
}

func waitCardWhere(t *testing.T, p *taskCardStubPlatform, pred func(*Card) bool) *Card {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		if card := p.last(); card != nil && pred(card) {
			return card
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for the card; last=%+v", p.last())
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func TestTurnCard_ReflectsStepQueueAndFinish(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.render(true)

	tc.SetStep("Bash · grep booking_check_fail_rate")
	tc.SetQueue([]string{"快点", "帮我看下 XX 订单"})
	// Throttled refreshes may be skipped within the 1.5s window; force one so
	// the assertions see the latest state.
	tc.render(true)

	card := p.last()
	body := cardBody(t, card)
	if !strings.Contains(body, "**当前步骤：** `Bash · grep booking_check_fail_rate`") {
		t.Fatalf("body = %q, want inline current step", body)
	}
	if !strings.Contains(body, "排队中 (2)") {
		t.Fatalf("body = %q, want queue header", body)
	}
	if !strings.Contains(body, "↳ 2. `帮我看下 XX 订单`") {
		t.Fatalf("body = %q, want queued item", body)
	}

	tc.Finish(taskCardDone, "")
	final := p.last()
	if final.Header == nil || !strings.Contains(final.Header.Title, "已完成") {
		t.Fatalf("final header = %+v, want done title", final.Header)
	}
	if hasStopButton(final) {
		t.Fatal("finished card must not keep the stop button")
	}
}

func TestTurnCard_NilForUnsupportedPlatform(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	if tc := newTurnCard(e, &stubPlatformEngine{n: "plain"}, "ctx", "k"); tc != nil {
		t.Fatal("newTurnCard() != nil for a platform without TaskCardSender")
	}
}

func TestFormatCardElapsed(t *testing.T) {
	cases := map[int]string{5: "0:05", 192: "3:12", 3730: "1:02:10"}
	for secs, want := range cases {
		if got := formatCardElapsed(time.Duration(secs) * time.Second); got != want {
			t.Errorf("formatCardElapsed(%ds) = %q, want %q", secs, got, want)
		}
	}
}

// A turn that finishes within the start delay must not leave a card behind.
func TestTurnCard_QuickTurnLeavesNoCard(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(100 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.Finish(taskCardDone, "")
	// The timer would have fired by now if Finish had not cancelled it.
	time.Sleep(150 * time.Millisecond)

	if tc.Visible() {
		t.Fatal("card became visible for a turn that finished before the delay")
	}
	if sends := p.sendCount(); sends != 0 {
		t.Fatalf("sent %d cards for a quick turn, want 0", sends)
	}
}

// A long turn gets the card at the threshold even without any tool or model
// event; step/queue updates recorded before the threshold land in that first
// post.
func TestTurnCard_DelayedStartPostsCardAfterThreshold(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(50 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetStep("Bash · git status")
	tc.SetQueue([]string{"帮我查下订单"})
	start := time.Now()
	tc.Start()

	deadline := time.After(2 * time.Second)
	for p.last() == nil {
		select {
		case <-deadline:
			t.Fatal("card was not posted after the start delay")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Fatalf("card posted after %v, want at least the 50ms delay", elapsed)
	}
	body := cardBody(t, p.last())
	if !strings.Contains(body, "**当前步骤：** `Bash · git status`") {
		t.Fatalf("body = %q, want the pre-threshold step in the first post", body)
	}
	if !strings.Contains(body, "↳ 1. `帮我查下订单`") {
		t.Fatalf("body = %q, want the pre-threshold queue in the first post", body)
	}
	tc.Finish(taskCardDone, "")
}

// Step and queue updates before the threshold only touch memory: they must not
// create the card on their own.
func TestTurnCard_UpdatesBeforeStartStayInMemory(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(5 * time.Second)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.SetStep("Bash · ls")
	tc.SetQueue([]string{"排队消息"})
	time.Sleep(20 * time.Millisecond)
	if p.last() != nil {
		t.Fatal("step/queue update posted the card before the start threshold")
	}

	// A forced start (manual EnsureStarted here) posts the accumulated state.
	tc.EnsureStarted()
	deadline := time.After(2 * time.Second)
	for p.last() == nil {
		select {
		case <-deadline:
			t.Fatal("card did not post after EnsureStarted")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	body := cardBody(t, p.last())
	if !strings.Contains(body, "**当前步骤：** `Bash · ls`") || !strings.Contains(body, "↳ 1. `排队消息`") {
		t.Fatalf("body = %q, want the accumulated step and queue", body)
	}
	tc.Finish(taskCardDone, "")
}

// delay 0 keeps the old immediate behavior for deployments that want a card on
// every turn.
func TestTurnCard_ZeroDelayStartsImmediately(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(0)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	deadline := time.After(2 * time.Second)
	for p.last() == nil {
		select {
		case <-deadline:
			t.Fatal("card did not post immediately with delay 0")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	tc.Finish(taskCardDone, "")
}

// A final result delivered before the threshold must not be followed by a
// card that appears during slow post-reply work.
func TestTurnCard_AbortStartPreventsCardAfterResult(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(30 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.AbortStart()
	time.Sleep(60 * time.Millisecond)
	if sends := p.sendCount(); sends != 0 {
		t.Fatalf("card sent %d times after the turn's result landed", sends)
	}
	tc.Finish(taskCardDone, "")
}

// A queued turn reusing the card after an abort gets a fresh threshold.
func TestTurnCard_RearmStartAfterAbort(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(30 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.AbortStart()
	tc.RearmStart()

	deadline := time.After(2 * time.Second)
	for p.last() == nil {
		select {
		case <-deadline:
			t.Fatal("card was not posted after re-arming the delayed start")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	if sends := p.sendCount(); sends != 1 {
		t.Fatalf("card sends = %d, want exactly 1 after re-arm", sends)
	}
	tc.Finish(taskCardDone, "")
}

// A queued entry that already started running must disappear from the queue
// mirror before the first card is posted.
func TestSyncTaskCardQueueClearsPoppedEntryBeforeStart(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(200 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	state := &interactiveState{taskCard: tc, pendingMessages: []queuedMessage{{content: "second message"}}}
	e.syncTaskCardQueue(state)

	// The drain pops the entry and starts it as the next turn.
	state.mu.Lock()
	state.pendingMessages = nil
	state.mu.Unlock()
	e.syncTaskCardQueue(state)

	tc.mu.Lock()
	queued := len(tc.queue)
	tc.mu.Unlock()
	if queued != 0 {
		t.Fatalf("queue mirror = %d entries, want 0 after the entry started running", queued)
	}

	tc.EnsureStarted()
	body := cardBody(t, p.last())
	if strings.Contains(body, "排队中") {
		t.Fatalf("body = %q, a running entry must not appear as queued", body)
	}
	tc.Finish(taskCardDone, "")
}

// Repeated Start calls arm the delay timer once: one scheduled log, one
// goroutine. EnsureStarted remains the single creator either way.
func TestTurnCard_StartTwiceSchedulesOnce(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(30 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.Start()
	tc.mu.Lock()
	scheduled := tc.startScheduled
	tc.mu.Unlock()
	if !scheduled {
		t.Fatal("startScheduled = false after Start")
	}

	deadline := time.After(2 * time.Second)
	for p.last() == nil {
		select {
		case <-deadline:
			t.Fatal("card was not posted")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	if got := p.sendCount(); got != 1 {
		t.Fatalf("card sends = %d, want 1", got)
	}
	tc.Finish(taskCardDone, "")
}

// The threshold and the elapsed clock are anchored to when the turn began, not
// when the card object was built: slow agent startup must not delay the card
// past the threshold, and the clock keeps the true elapsed time.
func TestTurnCard_StartDelayAnchoredToTurnStart(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardStartDelay(3 * time.Second)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	started := time.Now().Add(-5 * time.Second)
	tc := newTurnCardAt(e, p, "ctx", "k", started)
	if !tc.started.Equal(started) {
		t.Fatalf("started = %v, want the turn start %v", tc.started, started)
	}
	tc.Start()
	// Start posts on its own goroutine now, so give it a moment instead of
	// asserting synchronously (a blocked create must never stall the turn).
	waitUntil := time.Now().Add(time.Second)
	for p.sendCount() == 0 && time.Now().Before(waitUntil) {
		time.Sleep(5 * time.Millisecond)
	}
	if sends := p.sendCount(); sends != 1 {
		t.Fatalf("card sends = %d, want 1: the threshold already elapsed during startup", sends)
	}
	if title := p.last().Header.Title; strings.Contains(title, "0:00") {
		t.Fatalf("title = %q, want elapsed time counted from the turn start", title)
	}
	tc.Finish(taskCardDone, "")
}

// A follow-up that was queued behind a stopped turn must get its own live card.
func TestRotateTaskCardAfterStop(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	old := newTurnCard(e, p, "ctx", "k")
	state := &interactiveState{taskCard: old, turnActive: true}
	old.Finish(taskCardStopped, "")

	fresh := e.rotateTaskCardIfFinished(state, p, "ctx2", "k")
	if fresh == nil {
		t.Fatal("rotateTaskCardIfFinished() = nil for a stopped card")
	}
	if fresh == old {
		t.Fatal("card was not rotated; the follow-up would run under a stopped card")
	}
	if fresh.Finished() {
		t.Fatal("fresh card is already finished")
	}

	running := e.rotateTaskCardIfFinished(state, p, "ctx3", "k")
	if running != fresh {
		t.Fatal("rotateTaskCardIfFinished() replaced a running card")
	}
}

// EnsureStarted posts the card once; the engine no longer calls it on the
// first tool event (the start-delay timer is the only production trigger).
func TestTurnCardEnsureStartedPostsOnce(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start() // schedules the delayed post; nothing is sent yet
	if sends := p.sendCount(); sends != 0 {
		t.Fatalf("card sent before the start delay: %d", sends)
	}

	tc.EnsureStarted()
	if sends := p.sendCount(); sends != 1 {
		t.Fatalf("card sends = %d, want 1 after EnsureStarted", sends)
	}
	tc.EnsureStarted() // idempotent
	if sends := p.sendCount(); sends != 1 {
		t.Fatalf("card re-sent on repeat EnsureStarted: %d", sends)
	}
	tc.Finish(taskCardDone, "")
}

// Card steps keep the raw tool + command so the card stays a useful trace.
func TestTaskCardStepTextShowsRawCommand(t *testing.T) {
	cases := []struct{ name, tool, input, want string }{
		{"bash", "Bash", "git status", "Bash · git status"},
		{"shell_wrapper", "Bash", `bash -lc "go test ./..."`, "Bash · go test ./..."},
		{"drops_cd_prefix", "Bash", "cd /tmp/x && go test ./...", "Bash · go test ./..."},
		{"shortens_long_path", "Bash", "cat /var/folders/aa/bb/cc/project/file.go", "Bash · cat …/project/file.go"},
		{"shortens_home_path", "Bash", "ls ~/Documents/ObsidianNotes/AgentSync/cc-connect-arm64", "Bash · ls …/AgentSync/cc-connect-arm64"},
		{"shortens_dot_relative_path", "Bash", "cat ./demo-repo/src/components/profile.ts", "Bash · cat …/components/profile.ts"},
		{"shortens_path_in_flag", "Bash", "tool --config=/Users/me/projects/agent/config.toml run", "Bash · tool --config=…/agent/config.toml run"},
		{"shortens_quoted_path", "Bash", `node -e "require('/Users/me/projects/agent/lib/x.js')"`, `Bash · node -e "require('…/lib/x.js')"`},
		{"leaves_short_paths", "Bash", "ls /usr/local/bin", "Bash · ls /usr/local/bin"},
		{"leaves_urls", "Bash", "curl https://example.com/a/b/c/d", "Bash · curl https://example.com/a/b/c/d"},
		{"tool_only", "Read", "", "Read"},
		{"input_only", "", "ls -la", "ls -la"},
	}
	for _, c := range cases {
		if got := taskCardStepText(c.tool, c.input); got != c.want {
			t.Errorf("%s: taskCardStepText(%q, %q) = %q, want %q", c.name, c.tool, c.input, got, c.want)
		}
	}

	long := strings.Repeat("x", 200)
	got := taskCardStepText("Bash", long)
	if !strings.Contains(got, "…") || len([]rune(got)) > taskCardMaxStepLen {
		t.Errorf("long step not truncated to %d runes: %q", taskCardMaxStepLen, got)
	}
}

func TestCardInlineCode(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "hello [x](y) **b**", "`hello [x](y) **b**`"},
		{"collapses_newlines", "a\nb\tc", "`a b c`"},
		{"backtick_inside", "a `b`", "`` a `b` ``"},
	}
	for _, c := range cases {
		if got := cardInlineCode(c.in); got != c.want {
			t.Errorf("%s: cardInlineCode(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestTaskCardPreparingStaysOnOneLine(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.render(true)

	body := cardBody(t, p.last())
	if !strings.Contains(body, "**当前步骤：** 准备中") {
		t.Fatalf("body = %q, want preparing on the label line", body)
	}
	if strings.Contains(body, "**当前步骤：** \n") {
		t.Fatalf("body = %q, preparing must not break the line", body)
	}
	tc.Finish(taskCardDone, "")
}

func TestTaskCardInlineStepAndQueue(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetStep("Bash · cat <at id=all></at>")
	tc.SetQueue([]string{"[点我](http://x) **急**"})
	tc.render(true)

	card := p.last()
	if card == nil || len(card.Elements) == 0 {
		t.Fatal("no card rendered")
	}
	md, ok := card.Elements[0].(CardMarkdown)
	if !ok {
		t.Fatalf("first element = %T, want CardMarkdown", card.Elements[0])
	}
	if !strings.Contains(md.Content, "**当前步骤：** `Bash · cat <at id=all></at>`") {
		t.Fatalf("step is not inline-coded verbatim: %q", md.Content)
	}
	if strings.Contains(md.Content, "**当前步骤：** \n") {
		t.Fatalf("step label must stay on one line: %q", md.Content)
	}
	if !strings.Contains(md.Content, "↳ 1. `[点我](http://x) **急**`") {
		t.Fatalf("queued markdown was not inlined literally: %q", md.Content)
	}
	tc.Finish(taskCardDone, "")
}

// The progress card carries progress only: the body is exactly the step line
// plus the queue lines, never model output or the reply text.
func TestTaskCardBodyCarriesOnlyProgress(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetStep("Bash · git status")
	tc.SetQueue([]string{"再来一个"})
	tc.render(true)

	want := "**当前步骤：** `Bash · git status`\n📋 排队中 (1)\n↳ 1. `再来一个`"
	if body := cardBody(t, p.last()); body != want {
		t.Fatalf("body = %q, want exactly the progress lines %q", body, want)
	}
	tc.Finish(taskCardDone, "")
}

func withFastTerminalRetries(t *testing.T) {
	t.Helper()
	old := taskCardTerminalRetryDelays
	taskCardTerminalRetryDelays = []time.Duration{0, 0, 0}
	t.Cleanup(func() { taskCardTerminalRetryDelays = old })
}

func TestTurnCard_FinishRetriesTerminalUpdate(t *testing.T) {
	withFastTerminalRetries(t)
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}, failUpdates: 1}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.render(true)
	tc.Finish(taskCardDone, "")

	deadline := time.After(2 * time.Second)
	for {
		final := p.last()
		if final != nil && final.Header != nil && strings.Contains(final.Header.Title, "已完成") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("final card = %+v, want a done title after retry", final)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	if got := p.updateCount(); got < 2 {
		t.Fatalf("UpdateTaskCard calls = %d, want at least 2 (one failure + one retry)", got)
	}
}

func TestTurnCard_FinishFallsBackToTextWhenUpdatesFail(t *testing.T) {
	withFastTerminalRetries(t)
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}, failUpdates: 100}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.render(true)
	tc.Finish(taskCardDone, "")

	deadline := time.After(2 * time.Second)
	for {
		sent := p.getSent()
		if len(sent) > 0 && strings.Contains(sent[len(sent)-1], "已完成") {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("sent = %v, want a plain-text done fallback", sent)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func waitForUpdateCount(t *testing.T, p *taskCardStubPlatform, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.updateCount() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("UpdateTaskCard calls = %d, want at least %d", p.updateCount(), want)
}

func waitForSendCount(t *testing.T, p *taskCardStubPlatform, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.sendCount() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("SendTaskCard calls = %d, want at least %d", p.sendCount(), want)
}

// waitForRenderIdle waits until the card's in-flight platform call (and its
// failure-counter update) has fully completed.
func waitForRenderIdle(t *testing.T, tc *turnCard) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tc.mu.Lock()
		idle := !tc.rendering && !tc.creating
		tc.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("card render did not become idle")
}

func TestTurnCard_ForcedRenderRespectsFailureBackoff(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card")
	}
	tc.SetUnified(true)
	tc.startDelay = 0
	// Pretend the card was created and is live; no ticker is started.
	tc.mu.Lock()
	tc.cardStarted = true
	tc.visible = true
	tc.handle = "handle-1"
	tc.lastRender = time.Now()
	tc.mu.Unlock()

	// A healthy card still gets immediate forced renders (task transitions /
	// pending-state flushes are not subject to the 1.5s cadence gap).
	tc.render(true)
	waitForUpdateCount(t, p, 1)
	waitForRenderIdle(t, tc)

	// After a failure, forced renders must respect the retry backoff instead
	// of hammering the rate-limited message (Feishu 230020).
	tc.mu.Lock()
	tc.failCount = 1
	tc.lastRender = time.Now()
	tc.mu.Unlock()
	tc.render(true)
	tc.renderTaskUpdate()
	time.Sleep(50 * time.Millisecond)
	if got := p.updateCount(); got != 1 {
		t.Fatalf("UpdateTaskCard calls = %d, want 1 (forced renders bypassed the failure backoff)", got)
	}

	// Once the retry gap has elapsed, the next forced render goes through.
	tc.mu.Lock()
	tc.lastRender = time.Now().Add(-taskCardRetryGap - time.Second)
	tc.mu.Unlock()
	tc.renderTaskUpdate()
	waitForUpdateCount(t, p, 2)
}

func TestTurnCard_ForcedRenderRetriesAfterBackoffWithoutTicker(t *testing.T) {
	oldGap := taskCardRetryGap
	taskCardRetryGap = 50 * time.Millisecond
	t.Cleanup(func() { taskCardRetryGap = oldGap })

	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card")
	}
	tc.SetUnified(true)
	// Pretend the card was created and is live; no ticker is started, as with
	// card_tick_ms=0.
	tc.mu.Lock()
	tc.cardStarted = true
	tc.visible = true
	tc.handle = "handle-1"
	tc.failCount = 1
	tc.lastRender = time.Now()
	tc.mu.Unlock()

	// The forced render is suppressed by the retry gap, but a one-shot timer
	// must fire afterwards so the state change is not lost without a ticker.
	tc.render(true)
	waitForUpdateCount(t, p, 1)
	waitForRenderIdle(t, tc)

	// It must be a single deferred attempt, not a retry storm.
	time.Sleep(2 * taskCardRetryGap)
	if got := p.updateCount(); got != 1 {
		t.Fatalf("UpdateTaskCard calls = %d, want 1 (deferred retry must not storm)", got)
	}
}

func TestTurnCard_DegradedNoticeKeepsRetrying(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}, failUpdates: 100}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.render(true) // create the card (succeeds)
	waitForSendCount(t, p, 1)
	waitForRenderIdle(t, tc)

	for i := 0; i < taskCardDegradedThreshold; i++ {
		// Each retry is allowed only after the current backoff gap; the card
		// must not hammer the platform while it is rate-limited.
		tc.mu.Lock()
		tc.lastRender = time.Now().Add(-taskCardDegradedGap - time.Second)
		tc.mu.Unlock()
		before := p.updateCount()
		tc.render(true)
		waitForUpdateCount(t, p, before+1)
		waitForRenderIdle(t, tc)
	}

	deadline := time.After(2 * time.Second)
	for {
		sent := p.getSent()
		if len(sent) > 0 && strings.Contains(sent[len(sent)-1], "任务仍在继续") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("sent = %v, want a degraded-card notice for the user", sent)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Degraded cards back off further instead of retrying on every forced event.
	before := p.updateCount()
	tc.render(true)
	time.Sleep(50 * time.Millisecond)
	if got := p.updateCount(); got != before {
		t.Fatalf("UpdateTaskCard calls = %d, want %d (degraded backoff must hold)", got, before)
	}

	// ...but they are not permanently disabled: the next gap allows a retry.
	tc.mu.Lock()
	tc.lastRender = time.Now().Add(-taskCardDegradedGap - time.Second)
	tc.mu.Unlock()
	tc.render(true)
	waitForUpdateCount(t, p, before+1)
}

// If the turn ends while the initial card POST is still in flight, Finish must
// still queue the terminal update; otherwise the card lands as "处理中" and the
// heartbeat is already stopped.
func TestTurnCard_FinishWhileCreateInFlight(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.Start()
	tc.mu.Lock()
	tc.creating = true // initial POST enqueued but not completed
	tc.mu.Unlock()

	tc.Finish(taskCardDone, "")

	final := p.last()
	if final == nil || final.Header == nil || !strings.Contains(final.Header.Title, "已完成") {
		t.Fatalf("final card = %+v, want a done terminal card", final)
	}
}

func withFastCardThrottle(t *testing.T) {
	t.Helper()
	old := taskCardMinRenderGap
	taskCardMinRenderGap = 0
	t.Cleanup(func() { taskCardMinRenderGap = old })
}

// The card must keep ticking during a long tool call with no agent events.
func TestTurnCard_TickerRefreshesWithoutEvents(t *testing.T) {
	withFastCardThrottle(t)
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardTickInterval(20 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.EnsureStarted()

	deadline := time.After(2 * time.Second)
	for {
		if p.updateCount() > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("card did not refresh without agent events")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	tc.Finish(taskCardDone, "")
}

// Finish must stop the ticker; no updates may continue after the terminal card.
func TestTurnCard_FinishStopsTicker(t *testing.T) {
	withFastCardThrottle(t)
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardTickInterval(20 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.EnsureStarted()

	deadline := time.After(2 * time.Second)
	for {
		if p.updateCount() > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("card did not refresh before Finish")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}

	tc.Finish(taskCardDone, "")
	// Wait for the terminal card to land.
	for {
		final := p.last()
		if final != nil && final.Header != nil && strings.Contains(final.Header.Title, "已完成") {
			break
		}
		select {
		case <-deadline:
			t.Fatal("terminal card did not land")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	before := p.updateCount()
	time.Sleep(80 * time.Millisecond)
	if got := p.updateCount(); got != before {
		t.Fatalf("ticker kept refreshing after Finish: %d -> %d", before, got)
	}
}

// A slow card PATCH must not queue unbounded refreshes behind it; a request
// arriving while one is in flight is coalesced into one pending render.
func TestTurnCard_RenderCoalescesWhileInFlight(t *testing.T) {
	withFastCardThrottle(t)
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.render(true) // create the card

	tc.mu.Lock()
	tc.rendering = true // simulate an in-flight PATCH
	tc.mu.Unlock()
	before := p.updateCount()

	tc.render(true)
	tc.render(true)
	if got := p.updateCount(); got != before {
		t.Fatalf("UpdateTaskCard calls = %d, want %d (no new tasks while in flight)", got, before)
	}
	tc.mu.Lock()
	pending := tc.pendingRender
	tc.mu.Unlock()
	if !pending {
		t.Fatal("pendingRender = false, want a coalesced refresh")
	}
}

// The ticker must keep refreshing while the agent is active: the elapsed clock
// is user-visible and must not freeze between events.
func TestTurnCard_TickerRefreshesWhileAgentActive(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardTickInterval(20 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.EnsureStarted()
	time.Sleep(10 * time.Millisecond) // let the create land

	before := p.updateCount()
	time.Sleep(80 * time.Millisecond) // several ticks
	if got := p.updateCount(); got <= before {
		t.Fatalf("card did not refresh during an active turn: %d -> %d", before, got)
	}
	tc.Finish(taskCardDone, "")
}

// The ticker must keep a steady cadence: several ticks inside a short window,
// not just one refresh followed by silence.
func TestTurnCard_TickerCadence(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardTickInterval(50 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.EnsureStarted()
	time.Sleep(400 * time.Millisecond)
	updates := p.updateCount()
	tc.Finish(taskCardDone, "")

	// ~8 ticks expected; allow scheduling jitter and one coalesced render.
	if updates < 5 {
		t.Fatalf("UpdateTaskCard calls = %d in 400ms at 50ms tick, want a steady cadence", updates)
	}
}

// Regression: the card can become visible before EnsureStarted (early queue or
// step render). The ticker must still start, otherwise elapsed time freezes for
// the rest of the turn.
func TestTurnCard_TickerStartsWhenCardAlreadyVisible(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	e.SetCardTickInterval(20 * time.Millisecond)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.render(true) // card forced visible before EnsureStarted runs
	if !tc.Visible() {
		t.Fatal("card should be visible after a forced render")
	}

	tc.EnsureStarted()
	before := p.updateCount()
	time.Sleep(90 * time.Millisecond)
	if got := p.updateCount(); got <= before {
		t.Fatalf("ticker did not start for an already-visible card: %d -> %d", before, got)
	}
	tc.Finish(taskCardDone, "")
}

// A task card replaces the "正在思考..." placeholder entirely: the card posts
// on its start-delay timer even before the first event, so the placeholder
// must never be sent on card-capable platforms. Platforms without a task card
// keep the loading animation.
func TestShouldPreStartLoadingSuppressedByTaskCard(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	tc := newTurnCard(e, p, "ctx", "k")
	state := &interactiveState{taskCard: tc, platform: p, replyCtx: "ctx"}

	if e.shouldPreStartLoading(state, p) {
		t.Fatal("loading placeholder must be suppressed while a live task card exists")
	}
	tc.render(true)
	if e.shouldPreStartLoading(state, p) {
		t.Fatal("loading placeholder must stay suppressed once the card is visible")
	}
	tc.Finish(taskCardDone, "")
	// A finished card from an earlier turn must not suppress the placeholder:
	// proactive turns create no new card and rely on it.
	if !e.shouldPreStartLoading(state, p) {
		t.Fatal("loading placeholder must come back once the task card is finished")
	}

	plain := &stubPlatformEngine{n: "plain"}
	plainState := &interactiveState{platform: plain, replyCtx: "ctx"}
	if !e.shouldPreStartLoading(plainState, plain) {
		t.Fatal("platforms without a task card must keep the loading animation")
	}
}

// Neither an empty queue nor a pre-threshold step may create the "准备中"
// card; the delayed start owns the first post.
func TestSyncTaskCardQueueEmptyKeepsCardLazy(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	state := &interactiveState{taskCard: tc}
	e.syncTaskCardQueue(state)
	if sends := p.sendCount(); sends != 0 {
		t.Fatalf("card created for an empty queue: %d", sends)
	}

	tc.SetStep("Bash · true")
	if sends := p.sendCount(); sends != 0 {
		t.Fatalf("card sends = %d, want 0 before the start threshold", sends)
	}

	tc.EnsureStarted()
	if sends := p.sendCount(); sends != 1 {
		t.Fatalf("card sends = %d, want 1 after EnsureStarted", sends)
	}
	tc.Finish(taskCardDone, "")
}

// logHandle is a stub card handle that exposes a message id, mirroring the
// feishu handle used for log correlation.
type logHandle string

func (h logHandle) TaskCardMessageID() string { return string(h) }

// TestTaskCardHandleID locks the log-correlation helper: handles that expose a
// message id are reported, everything else degrades to an empty string.
func TestTaskCardHandleID(t *testing.T) {
	if got := taskCardHandleID(nil); got != "" {
		t.Fatalf("nil handle id = %q, want empty", got)
	}
	if got := taskCardHandleID("handle-1"); got != "" {
		t.Fatalf("plain handle id = %q, want empty", got)
	}
	if got := taskCardHandleID(logHandle("om_123")); got != "om_123" {
		t.Fatalf("handle id = %q, want om_123", got)
	}
}

// TestShouldAppendTerminalReceipt locks the staleness rule: the reply restates
// the terminal state only when the card's last accepted frame is old enough
// that the client is likely showing an outdated elapsed time. Fresh cards stay
// silent so healthy turns do not repeat "done" twice.
func TestShouldAppendTerminalReceipt(t *testing.T) {
	fresh := func() *turnCard {
		return &turnCard{visible: true, tickInterval: 5 * time.Second, lastRenderOK: time.Now()}
	}
	cases := []struct {
		name string
		card *turnCard
		want bool
	}{
		{"nil card", nil, false},
		{"card never visible", &turnCard{tickInterval: 5 * time.Second, lastRenderOK: time.Now().Add(-time.Minute)}, false},
		{"ticker disabled", &turnCard{visible: true, lastRenderOK: time.Now().Add(-time.Minute)}, false},
		{"no accepted frame", &turnCard{visible: true, tickInterval: 5 * time.Second}, false},
		{"fresh frame", fresh(), false},
		{"one tick behind", &turnCard{visible: true, tickInterval: 5 * time.Second, lastRenderOK: time.Now().Add(-6 * time.Second)}, false},
		{"two ticks behind", &turnCard{visible: true, tickInterval: 5 * time.Second, lastRenderOK: time.Now().Add(-12 * time.Second)}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := shouldAppendTerminalReceipt(c.card); got != c.want {
				t.Fatalf("shouldAppendTerminalReceipt() = %v, want %v", got, c.want)
			}
		})
	}
}

// TestEngineTerminalReceipt covers the reply restatement end to end at the
// helper level: only a live, visible card whose last accepted frame is stale
// produces a line, and the line carries the real duration.
func TestEngineTerminalReceipt(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)

	cases := []struct {
		name string
		card *turnCard
		want string
	}{
		{"no card", nil, ""},
		{"fresh card", &turnCard{visible: true, tickInterval: 5 * time.Second, lastRenderOK: time.Now()}, ""},
		{"finished card", &turnCard{visible: true, finished: true, tickInterval: 5 * time.Second, lastRenderOK: time.Now().Add(-time.Minute)}, ""},
		{"stale card", &turnCard{visible: true, tickInterval: 5 * time.Second, lastRenderOK: time.Now().Add(-20 * time.Second)}, "✅ 已完成 · 用时 2:43"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := e.terminalReceipt(c.card, 2*time.Minute+43*time.Second); got != c.want {
				t.Fatalf("terminalReceipt() = %q, want %q", got, c.want)
			}
		})
	}
}

func cardPanel(card *Card) *CardCollapsible {
	if card == nil {
		return nil
	}
	for _, el := range card.Elements {
		if panel, ok := el.(CardCollapsible); ok {
			return &panel
		}
	}
	return nil
}

// waitFinalCard waits for the terminal frame, which Finish delivers on the
// session outbox rather than inline.
func waitFinalCard(t *testing.T, p *taskCardStubPlatform) *Card {
	t.Helper()
	return waitCardWhere(t, p, func(card *Card) bool {
		return card.Header != nil && strings.Contains(card.Header.Title, "已完成")
	})
}

func TestTurnCard_UnifiedLiveTextAndProcessPanel(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.render(true)

	// Running: the latest streamed narrative is the bold body; the panel keeps
	// the tool step and the narrative in chronological order.
	tc.SetStep("Bash · grep 门店导出日志")
	tc.AppendStep("Bash", "grep 门店导出日志")
	tc.AppendStep("Bash", "grep 门店导出日志") // consecutive duplicate is ignored
	tc.ObserveLiveText("先查日志确认导出任务。\n\n")
	tc.render(true)

	running := p.last()
	if body := cardBody(t, running); !strings.Contains(body, "**先查日志确认导出任务。**") {
		t.Fatalf("running body = %q, want bold latest narrative", body)
	}
	panel := cardPanel(running)
	if panel == nil || panel.Expanded {
		t.Fatalf("running panel = %+v, want a collapsed panel", panel)
	}
	if !strings.Contains(panel.Title, "展开/收起") {
		t.Fatalf("panel title = %q, want the toggle hint", panel.Title)
	}
	if strings.Contains(panel.Title, "点击收起") {
		t.Fatalf("panel title = %q, want no collapse hint", panel.Title)
	}
	if len(panel.Rows) != 2 || panel.Rows[0].Name != "Bash" || panel.Rows[1].Name != "" {
		t.Fatalf("panel rows = %+v, want step then narrative", panel.Rows)
	}

	// A steered user message becomes a literal row in the same panel and the
	// running body shows it as the latest step (inline code, not markdown).
	tc.SetStep("再查一下投递回调")
	tc.AppendUserInsert("再查一下投递回调")
	tc.render(true)
	steered := p.last()
	if body := cardBody(t, steered); !strings.Contains(body, "再查一下投递回调") || strings.Contains(body, "`再查一下投递回调`") {
		t.Fatalf("steered body = %q, want the insert as plain text", body)
	}
	if panel := cardPanel(steered); panel == nil || len(panel.Rows) != 3 || panel.Rows[2].Name != "👤" {
		t.Fatalf("steered panel = %+v, want a user-insert row", panel)
	}

	// Finished: same card, conclusion bold in the body, panel collapsed.
	tc.FinalizeProcess("先查日志确认导出任务。", true)
	tc.SetScene("问答")
	tc.SetBody(BoldFirstLine("门店导出消息约 1/3 从未被消费。\n\n依据：..."))
	tc.Finish(taskCardDone, "")

	final := waitFinalCard(t, p)
	if !strings.Contains(final.Header.Title, "✅ 问答 · 已完成 · 用时 ") {
		t.Fatalf("final header = %+v, want scene title", final)
	}
	if body := cardBody(t, final); !strings.Contains(body, "**门店导出消息约 1/3 从未被消费。**") {
		t.Fatalf("final body = %q, want bold conclusion first", body)
	}
	if p := cardPanel(final); p == nil || p.Expanded {
		t.Fatalf("final panel = %+v, want collapsed", p)
	}
}

func TestTurnCard_UnifiedDropsProvisionalNarrativeWithoutBoundary(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.render(true)

	tc.AppendStep("Bash", "grep 日志")
	tc.ObserveLiveText("这段会先出现在面板里。\n\n")
	tc.FinalizeProcess("这段会先出现在面板里。", false) // no marker/结论 line: whole reply is the answer
	tc.SetBody(BoldFirstLine("整段就是答案。"))
	tc.Finish(taskCardDone, "")

	final := waitFinalCard(t, p)
	panel := cardPanel(final)
	if panel == nil {
		t.Fatal("want the step panel to survive")
	}
	if len(panel.Rows) != 1 || panel.Rows[0].Name != "Bash" {
		t.Fatalf("panel rows = %+v, want tool steps only without a boundary", panel.Rows)
	}
}

func TestLastVisibleParagraphSkipsMarkerTablesAndCode(t *testing.T) {
	got := lastVisibleParagraph([]string{
		"第一段",
		"<--- 结论 --->",
		"| a | b |",
		"```bash\ngrep x\n```",
	})
	if got != "第一段" {
		t.Fatalf("got %q, want the last readable paragraph", got)
	}
}

func TestRotateTaskCardIfFinishedAppliesUnified(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e.display.CardMode = "unified"
	state := &interactiveState{}

	tc := e.rotateTaskCardIfFinished(state, p, "ctx", "k")
	if tc == nil {
		t.Fatal("rotateTaskCardIfFinished() = nil")
	}
	if !tc.unified {
		t.Fatal("rotated card must inherit unified layout")
	}
	if tc.startDelay != 0 {
		t.Fatalf("startDelay = %v, want 0 in unified mode", tc.startDelay)
	}
}

func TestRearmStartClearsPerTurnState(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.AbortStart()
	tc.SetStep("Bash · grep")
	tc.AppendStep("Bash", "grep")
	tc.AppendUserInsert("再查一下")
	tc.SetKnowledgeAction("撤销", "kb-revert:keep:/tmp/x")
	tc.SetBody("上一轮的正文")
	tc.SetPreamble("上一轮的初判")

	tc.RearmStart()
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.step != "" || tc.progressText != "" || tc.body != "" || tc.kbActionValue != "" || tc.preamble != "" {
		t.Fatalf("per-turn state leaked: step=%q progress=%q body=%q action=%q preamble=%q", tc.step, tc.progressText, tc.body, tc.kbActionValue, tc.preamble)
	}
	if len(tc.process) != 0 || tc.stepCount != 0 {
		t.Fatalf("process leaked: rows=%d steps=%d", len(tc.process), tc.stepCount)
	}
}

func TestShouldPreStartLoadingSuppressedByUnifiedMode(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	e.display.CardMode = "unified"
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	state := &interactiveState{platform: p, replyCtx: "ctx"}
	if e.shouldPreStartLoading(state, p) {
		t.Fatal("unified mode must never start a separate loading preview")
	}
}

func TestStripProcessTokensRemovesTokensMarkersAndThinking(t *testing.T) {
	in := "过程\n<--- 结论 --->\n答案\nKNOWLEDGE_CACHE_DIR=/tmp/x\nCC_DELIVER_FILE_ROOT_CAUSE=/tmp/r\nCC_DELIVER_FILE=/tmp/o\n<think>secret</think>\n可见"
	got := stripProcessTokens(in)
	for _, bad := range []string{"KNOWLEDGE_CACHE_DIR", "CC_DELIVER_FILE", "<---", "secret"} {
		if strings.Contains(got, bad) {
			t.Fatalf("stripProcessTokens() = %q, still contains %q", got, bad)
		}
	}
	if !strings.Contains(got, "可见") {
		t.Fatalf("stripProcessTokens() = %q, lost the visible text", got)
	}

	// A marker glued to prose must be removed without swallowing the prose.
	glued := stripProcessTokens("前文" + PreambleStartMarker + "后文\n" + ConclusionMarker + "\n答案")
	if glued != "前文后文\n答案" {
		t.Fatalf("stripProcessTokens(glued) = %q, want the prose kept", glued)
	}

	// Missing angle brackets must still be stripped.
	missingBracket := stripProcessTokens("前文" + ConclusionMarker[:len(ConclusionMarker)-1] + "后文\n" + ConclusionMarker[1:])
	if missingBracket != "前文后文" {
		t.Fatalf("stripProcessTokens(missing bracket) = %q, want the prose kept", missingBracket)
	}

	// Markdown tables must survive: the |---|---| separator is not a marker, and
	// stripping it turned the table into raw pipe text on the card.
	table := "| 项目 | 内容 |\n|------|------|\n| **告警指标** | preSell_pay_monitor |"
	if got := stripProcessTokens(table); got != table {
		t.Fatalf("stripProcessTokens(table) = %q, want the table kept intact", got)
	}
}

func TestTurnCardDiscardDeletesPostedCard(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.render(true)
	tc.Discard()
	p.mu.Lock()
	deleted := len(p.deleted)
	p.mu.Unlock()
	if deleted != 1 {
		t.Fatalf("deleted = %d, want the task card removed", deleted)
	}
	tc.Finish(taskCardDone, "")
	p.mu.Lock()
	updates := p.updateCalls
	p.mu.Unlock()
	if updates != 0 {
		t.Fatalf("terminal update calls = %d, want none after Discard", updates)
	}
}

func TestTurnCard_UnifiedTextTriggersThrottledRender(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	oldGap := taskCardMinRenderGap
	taskCardMinRenderGap = 0
	t.Cleanup(func() { taskCardMinRenderGap = oldGap })

	before := p.updateCount()
	tc.ObserveLiveText("第一段进度。\n\n")
	deadline := time.After(2 * time.Second)
	for p.updateCount() <= before {
		select {
		case <-deadline:
			t.Fatal("streamed text did not trigger a card refresh")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	if body := cardBody(t, p.last()); !strings.Contains(body, "第一段进度") {
		t.Fatalf("body = %q, want the streamed narrative", body)
	}
	tc.Finish(taskCardDone, "")
}

func TestTurnCardFinishStepMarksStatus(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.AppendStep("Bash", "grep")
	tc.FinishStep("Bash", true)
	tc.AppendStep("Read", "配置")
	tc.FinishStep("Read", false)

	tc.mu.Lock()
	defer tc.mu.Unlock()
	if len(tc.process) != 2 {
		t.Fatalf("rows = %d, want 2", len(tc.process))
	}
	if tc.process[0].Status != "done" || tc.process[1].Status != "failed" {
		t.Fatalf("statuses = %q/%q, want done/failed", tc.process[0].Status, tc.process[1].Status)
	}
	if tc.process[0].Time == "" || tc.process[1].Time == "" {
		t.Fatalf("step times = %q/%q, want relative timestamps", tc.process[0].Time, tc.process[1].Time)
	}
}

func TestTurnCardUnifiedFailedHintAndRootCauseNote(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.SetRootCauseNote()
	tc.Finish(taskCardFailed, "")

	tc.mu.Lock()
	card := tc.buildCardLocked()
	tc.mu.Unlock()
	if body := cardBody(t, card); !strings.Contains(body, "任务失败") {
		t.Fatalf("body = %q, want the failed hint", body)
	}
	found := false
	for _, el := range card.Elements {
		if note, ok := el.(CardNote); ok && strings.Contains(note.Text, "根因分析") {
			found = true
		}
	}
	if !found {
		t.Fatal("failed card must point at the separate root-cause card")
	}
}

func TestStripReplyFooter(t *testing.T) {
	footer := "ctx: ~0% · deepseek-flash · ⏱ 17s"
	cases := []struct{ name, in, want string }{
		{"star footer", "答案\n\n*" + footer + "*", "答案"},
		{"footer only", "*" + footer + "*", ""},
		{"context line", "答案\n" + footer, "答案"},
		{"no footer", "答案", "答案"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stripReplyFooter(c.in, footer); got != c.want {
				t.Fatalf("stripReplyFooter() = %q, want %q", got, c.want)
			}
		})
	}
}

func findFooter(card *Card) *CardFooter {
	if card == nil {
		return nil
	}
	for _, el := range card.Elements {
		if f, ok := el.(CardFooter); ok {
			return &f
		}
	}
	return nil
}

func TestTurnCard_UnifiedRunningFooterHasStop(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	footer := findFooter(p.last())
	if footer == nil || footer.Button == nil || footer.Button.Value != "cmd:/stop" {
		t.Fatalf("running footer = %+v, want a stop button", footer)
	}
	if !strings.Contains(footer.Text, "可回复补充") {
		t.Fatalf("running footer text = %q, want the interjection hint", footer.Text)
	}
	tc.Finish(taskCardDone, "")
}

func TestTurnCard_UnifiedFinishedFooter(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()
	tc.SetFooter("deepseek-flash · ⏱ 31s")
	tc.SetKnowledgeAction("撤销知识库写入", "kb-revert:keep:/tmp/x")
	tc.SetScene("问答")
	tc.SetBody("答案")
	tc.Finish(taskCardDone, "")

	footer := findFooter(waitFinalCard(t, p))
	if footer == nil || !strings.Contains(footer.Text, "deepseek-flash") {
		t.Fatalf("finished footer = %+v, want the model line", footer)
	}
	if footer.Button == nil || footer.Button.Value != "kb-revert:keep:/tmp/x" {
		t.Fatalf("finished footer button = %+v, want the knowledge action", footer.Button)
	}
}

func TestTurnCard_UnifiedQueueNote(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()
	tc.SetQueue([]string{"A", "B"})
	tc.render(true)

	found := false
	for _, el := range p.last().Elements {
		if n, ok := el.(CardNote); ok && strings.Contains(n.Text, "排队中") {
			found = true
		}
	}
	if !found {
		t.Fatal("running card must show the queue note")
	}
	tc.SetScene("问答")
	tc.SetBody("答案")
	tc.Finish(taskCardDone, "")
	for _, el := range waitFinalCard(t, p).Elements {
		if n, ok := el.(CardNote); ok && strings.Contains(n.Text, "排队中") {
			t.Fatal("finished card must not keep the queue note")
		}
	}
}

func TestCardFooterHelpers(t *testing.T) {
	c := &Card{Elements: []CardElement{CardFooter{
		Text:   "footer",
		Button: &CardButton{Text: "btn", Value: "v"},
	}}}
	if !c.HasButtons() {
		t.Fatal("HasButtons() = false, want true for a footer button")
	}
	rows := c.CollectButtons()
	if len(rows) != 1 || rows[0][0].Text != "btn" {
		t.Fatalf("CollectButtons() = %+v, want the footer button", rows)
	}
	text := c.RenderText()
	if !strings.Contains(text, "footer") || !strings.Contains(text, "[btn]") {
		t.Fatalf("RenderText() = %q, want the footer text and button hint", text)
	}
}

func TestStepDisplayText(t *testing.T) {
	cases := []struct {
		name, tool, in, want string
	}{
		{"strip cd and pipes", "Bash", "cd /a/b && node qa.js 2>&1 | tail -5", "node qa.js"},
		{"strip echo noise", "Bash", `echo "=== x ==="; tail -n 20 /tmp/a.log`, "tail -n 20 /tmp/a.log"},
		{"skill name", "Skill", `{"args":{"查询":"x","skill":"qa-alert"}}`, "qa-alert"},
		{"plain", "Read", "/tmp/a", "/tmp/a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := stepDisplayText(c.tool, c.in); got != c.want {
				t.Fatalf("stepDisplayText() = %q, want %q", got, c.want)
			}
		})
	}
}

// cardPreamble returns the pinned assessment element (the markdown element
// rendered after the reply body and before the process panel).
func cardPreamble(card *Card) string {
	if card == nil {
		return ""
	}
	for i, el := range card.Elements {
		if i == 0 {
			continue
		}
		if md, ok := el.(CardMarkdown); ok {
			return md.Content
		}
	}
	return ""
}

func TestTurnCard_UnifiedPreamblePinnedAndNeverTruncated(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.render(true)

	longConclusion := strings.Repeat("延迟事件投递链路缺失，日志缺口导致看不到异常；", 8)
	live := PreambleStartMarker + "\n🔍 排查初判 · 待验证\n" + longConclusion + "\n" +
		PreambleEndMarker + "\n\n先查日志确认投递。\n\n"
	tc.ObserveLiveText(live)
	tc.render(true)

	running := p.last()
	if body := cardBody(t, running); !strings.Contains(body, "先查日志确认投递") {
		t.Fatalf("running body = %q, want the latest narrative", body)
	}
	if pre := cardPreamble(running); !strings.Contains(pre, longConclusion) {
		t.Fatalf("running preamble missing or truncated: %q", pre)
	}

	// The latest step / narrative must not overwrite the pinned block.
	tc.SetStep("Bash · grep 投递日志")
	tc.ObserveLiveText(live + "第二步查回调。\n\n")
	tc.render(true)
	again := p.last()
	if pre := cardPreamble(again); !strings.Contains(pre, longConclusion) {
		t.Fatalf("preamble overwritten by the latest step: %q", pre)
	}
	if body := cardBody(t, again); !strings.Contains(body, "第二步查回调") {
		t.Fatalf("running body = %q, want the latest narrative", body)
	}

	tc.FinalizeProcess("先查日志确认投递。\n\n第二步查回调。", true)
	tc.SetScene("问答")
	tc.SetBody(BoldFirstLine("结论：消息没发出去。"))
	tc.Finish(taskCardDone, "")

	final := waitFinalCard(t, p)
	if pre := cardPreamble(final); !strings.Contains(pre, longConclusion) {
		t.Fatalf("final preamble missing or truncated: %q", pre)
	}
	panel := cardPanel(final)
	if panel == nil {
		t.Fatal("want the process panel on the final card")
	}
	for _, row := range panel.Rows {
		if strings.Contains(row.Text, "初步结论") {
			t.Fatalf("preamble leaked into the folded panel: %+v", row)
		}
	}
}

// The first 初判 block must be pinned immediately, not on the next 5s ticker:
// render(false) is dropped when it lands inside taskCardMinRenderGap, which is
// exactly what happens on short Q&A turns.
func TestPreambleMarkdownUsesRealBlankLinesBetweenSections(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.SetPreamble("初步结论：A。触发机制：B。影响面：C。")

	md := tc.preambleMarkdown()
	if !strings.Contains(md, "> **初步结论**：A。\n\n> **触发机制**：B。") {
		t.Fatalf("preamble markdown = %q, want a real blank line between sections", md)
	}
}

func TestNormalizePreambleSectionsAddsBlankLines(t *testing.T) {
	in := "初步结论：A\n触发机制：B\n影响面：C\n候选原因：D\n历史参照：E"
	out := normalizePreambleSections(in)
	for _, label := range []string{"触发机制", "影响面", "候选原因", "历史参照"} {
		if !strings.Contains(out, "\n\n**"+label+"**") {
			t.Fatalf("normalizePreambleSections() = %q, want a blank line before %s", out, label)
		}
	}
}

func TestTurnCard_FirstPreambleForcesRender(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.render(true) // sets lastRender; a following render(false) would be throttled

	tc.ObserveLiveText(PreambleStartMarker + "\n🔍 排查初判 · 待验证\n初步结论：X\n" + PreambleEndMarker + "\n\n先查日志。\n\n")

	running := p.last()
	if pre := cardPreamble(running); !strings.Contains(pre, "初步结论") {
		t.Fatalf("running card preamble = %q, want the first block rendered without waiting for the ticker", pre)
	}
}

func TestTurnCard_UnifiedPreambleDroppedWithoutEndMarker(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.render(true)

	tc.ObserveLiveText(PreambleStartMarker + "\n初步结论：X\n\n先查日志。\n\n")
	tc.render(true)

	// The engine clears the pin when the closing marker is absent and folds
	// the block back into the process panel.
	tc.SetPreamble("")
	tc.FinalizeProcess("初步结论：X\n\n先查日志。", true)
	tc.SetBody(BoldFirstLine("答案"))
	tc.Finish(taskCardDone, "")

	final := waitFinalCard(t, p)
	if pre := cardPreamble(final); pre != "" {
		t.Fatalf("preamble = %q, want no pinned block without a closing marker", pre)
	}
	panel := cardPanel(final)
	found := false
	for _, row := range panel.Rows {
		if strings.Contains(row.Text, "初步结论") {
			found = true
		}
	}
	if !found {
		t.Fatalf("unclosed preamble must fold into the process panel: %+v", panel.Rows)
	}
}

func TestTurnCard_UnifiedPreambleKeepsBlockMarkdown(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.render(true)

	tc.SetPreamble("🔍 排查初判 · 待验证\n\n| 项 | 值 |\n|---|---|\n| a | b |\n\n```bash\ngrep x\n```")
	tc.render(true)

	pre := cardPreamble(p.last())
	if strings.Contains(pre, "> |") || strings.Contains(pre, "> ```") {
		t.Fatalf("block markdown was quoted and would lose its rendering: %q", pre)
	}
	if !strings.Contains(pre, "| 项 | 值 |") || !strings.Contains(pre, "```bash") {
		t.Fatalf("preamble lost table/code content: %q", pre)
	}
}

func TestTurnCard_UnifiedPreambleLengthCapped(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.render(true)

	tc.SetPreamble(strings.Repeat("甲", preambleMaxChars+500))
	tc.render(true)

	pre := cardPreamble(p.last())
	if !strings.HasSuffix(pre, "...") {
		t.Fatalf("preamble = %q, want the safety ellipsis", pre)
	}
	if got := strings.Count(pre, "甲"); got > preambleMaxChars {
		t.Fatalf("preamble kept %d runes, want <= %d", got, preambleMaxChars)
	}
}

func TestNormalizePreambleSections(t *testing.T) {
	in := "初步结论：A。触发机制（疑似）：B。影响面（3 维）：C。**候选原因（按可能性）**：D。历史参照：E"
	out := normalizePreambleSections(in)
	if !strings.HasPrefix(out, "**初步结论**：A。") {
		t.Fatalf("out = %q, want the first label bolded", out)
	}
	for _, want := range []string{
		"\n\n**触发机制（疑似）**：",
		"\n\n**影响面（3 维）**：",
		"\n\n**候选原因（按可能性）**：",
		"\n\n**历史参照**：",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("out = %q, want a blank line before %q", out, want)
		}
	}
	if strings.Count(out, "\n") != 8 {
		t.Fatalf("out = %q, want blank lines between the 5 sections", out)
	}
}

func TestCardFooterText(t *testing.T) {
	cases := []struct{ footer, want string }{
		{"glm-5.1 · ctx: ~14% · ~/code/x · ⏱ 03m12s", "glm-5.1 · ctx: ~14% · ~/code/x"},
		{"glm-5.1 · ctx: ~14% · ⏱ 03m12s", "glm-5.1 · ctx: ~14%"},
		{"glm-5.1 · ctx: ~14%", "glm-5.1 · ctx: ~14%"},
	}
	for _, c := range cases {
		if got := cardFooterText(c.footer); got != c.want {
			t.Fatalf("cardFooterText(%q) = %q, want %q", c.footer, got, c.want)
		}
	}
}

func TestStripCardFooterElapsed(t *testing.T) {
	cases := []struct{ in, want string }{
		{"deepseek-flash · max · 剩余 4% · ⏱ 03m12s", "deepseek-flash · max · 剩余 4%"},
		{"ctx: ~4% · deepseek-flash · max · ⏱ 03m12s", "ctx: ~4% · deepseek-flash · max"},
		{"ctx: ~4% · deepseek-flash", "ctx: ~4% · deepseek-flash"},
		{"", ""},
	}
	for _, c := range cases {
		if got := stripCardFooterElapsed(c.in); got != c.want {
			t.Fatalf("stripCardFooterElapsed(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestTurnCard_HeaderTitleAndPanelStatus(t *testing.T) {
	cases := []struct {
		name       string
		end        taskCardStatus
		statusText string
		panel      string
		panelColor string
	}{
		{"done", taskCardDone, "✅ 已完成", "已完成", "green"},
		{"stopped", taskCardStopped, "⏹ 已停止", "已停止", "grey"},
		{"failed", taskCardFailed, "❌ 执行失败", "已中断", "red"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
			t.Cleanup(e.cancel)
			p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

			tc := newTurnCard(e, p, "ctx", "k")
			tc.SetUnified(true)
			tc.Start()
			tc.SetStep("Bash · grep")
			tc.AppendStep("Bash", "grep")
			tc.render(true)

			running := p.last()
			if running == nil || running.Header == nil {
				t.Fatalf("running header = %+v", running)
			}
			if title := running.Header.Title; !strings.Contains(title, "正在处理") {
				t.Fatalf("running title = %q, want status", title)
			}
			if panel := cardPanel(running); panel == nil || !strings.Contains(panel.TitleMarkdown, "<font color='blue'>进行中</font>") {
				t.Fatalf("running panel = %+v, want a blue status segment", panel)
			}

			tc.Finish(c.end, "")
			final := waitCardWhere(t, p, func(card *Card) bool {
				return card.Header != nil && strings.Contains(card.Header.Title, c.statusText)
			})
			if final.Header == nil {
				t.Fatalf("final header = %+v", final)
			}
			if !strings.Contains(final.Header.Title, "用时 ") {
				t.Fatalf("final title = %q, want labelled elapsed", final.Header.Title)
			}
			panel := cardPanel(final)
			if panel == nil || !strings.Contains(panel.Title, c.panel) {
				t.Fatalf("final panel = %+v, want status %q", panel, c.panel)
			}
			wantStatus := "<font color='" + c.panelColor + "'>" + c.panel + "</font>"
			if !strings.Contains(panel.TitleMarkdown, wantStatus) {
				t.Fatalf("final panel markdown = %q, want %q", panel.TitleMarkdown, wantStatus)
			}
		})
	}
}

func TestTurnCard_UnifiedLatestProgressLabel(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.render(true)
	if body := cardBody(t, p.last()); strings.Contains(body, "最新进展") {
		t.Fatalf("starting body = %q, want no latest-progress label", body)
	}

	tc.SetStep("Bash · grep")
	tc.AppendStep("Bash", "grep")
	tc.ObserveLiveText("先查日志确认导出任务。\n\n")
	tc.render(true)
	body := cardBody(t, p.last())
	if !strings.Contains(body, "<font color='grey'>最新进展</font>") || !strings.Contains(body, "**先查日志确认导出任务。**") {
		t.Fatalf("running body = %q, want a muted latest-progress label", body)
	}
}

func TestTurnCard_UnifiedFailedHintIsMuted(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.Start()
	tc.SetBody("Agent 报错：exit code 1")
	tc.render(true)
	tc.Finish(taskCardFailed, "")

	final := waitCardWhere(t, p, func(card *Card) bool {
		return card.Header != nil && strings.Contains(card.Header.Title, "执行失败")
	})
	body := cardBody(t, final)
	hint := e.i18n.T(MsgTaskCardFailedHint)
	if !strings.Contains(body, "Agent 报错") || !strings.Contains(body, "**失败提示**") || !strings.Contains(body, "<font color='grey'>"+hint+"</font>") {
		t.Fatalf("failed body = %q, want the muted hint", body)
	}
}

func allCardText(card *Card) string {
	var sb strings.Builder
	for _, el := range card.Elements {
		switch v := el.(type) {
		case CardMarkdown:
			sb.WriteString(v.Content)
		case CardFooter:
			sb.WriteString(v.Text)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func TestTurnCard_WaitsForBackgroundSubagents(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card")
	}
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.SetFooter("model-x · ctx: ~10% · ⏱ 01s")
	tc.EnsureStarted()
	tc.AppendStep("Bash", "echo hi")

	task := TaskInfo{
		TaskID:       "t1",
		Description:  "CR order-remix TOB-15063",
		TaskType:     "local_agent",
		SubagentType: "general-purpose",
	}
	tc.UpsertTask(EventTaskStarted, task)
	tc.SyncTasks([]TaskInfo{task})

	if !tc.BeginWaiting() {
		t.Fatal("BeginWaiting() = false, want true with one running subagent")
	}
	card := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父Agent等待")
	})
	if !strings.Contains(card.Header.Title, "子Agent 0/1") || !strings.Contains(card.Header.Title, "用时 ") {
		t.Fatalf("waiting title = %q, want 子Agent 0/1 and elapsed time", card.Header.Title)
	}
	body := allCardText(card)
	if !strings.Contains(body, "CR order-remix TOB-15063") {
		t.Fatalf("card body missing subagent list: %q", body)
	}
	if !strings.Contains(body, "**🧩 子Agent 0/1**") {
		t.Fatalf("card body missing the bold subagent header: %q", body)
	}
	if !strings.Contains(body, "model-x") {
		t.Fatalf("card footer missing footer items: %q", body)
	}
	waitingPanel := cardPanel(card)
	if waitingPanel == nil || !strings.Contains(waitingPanel.Title, "子Agent运行中") {
		t.Fatalf("waiting panel = %+v, want 子Agent运行中", waitingPanel)
	}
	if card.Header.Color != "orange" {
		t.Fatalf("waiting header color = %q, want orange", card.Header.Color)
	}

	// Subagents finished, but the main agent is woken to process the report:
	// this is not "all done" yet.
	tc.SyncTasks(nil)
	processing := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "处理结果中")
	})
	if !strings.Contains(processing.Header.Title, "父Agent处理结果中") {
		t.Fatalf("processing title = %q, want 父Agent处理结果中", processing.Header.Title)
	}
	if processing.Header.Color != "blue" {
		t.Fatalf("processing header color = %q, want blue", processing.Header.Color)
	}
	processingPanel := cardPanel(processing)
	if processingPanel == nil || !strings.Contains(processingPanel.Title, "处理结果中") {
		t.Fatalf("processing panel = %+v, want 处理结果中", processingPanel)
	}
	if strings.Contains(processingPanel.Title, "子Agent运行中") {
		t.Fatalf("processing panel = %q, must not claim subAgents are still running", processingPanel.Title)
	}

	// The follow-up turn ends -> the whole task is done.
	tc.MarkResultsProcessed()
	done := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "全部完成")
	})
	if !strings.Contains(done.Header.Title, "父+子Agent全部完成") {
		t.Fatalf("done title = %q, want 父+子Agent全部完成", done.Header.Title)
	}
}

func TestTaskCardStatusVisualForProcessingResults(t *testing.T) {
	if got := taskCardStatusVisualFor(taskCardWaiting, true); got.panelKey != MsgTaskCardProcessStatusProcessing || got.panelColor != "blue" {
		t.Fatalf("processing visual = %+v, want processing/blue", got)
	}
	if got := taskCardStatusVisualFor(taskCardWaiting, false); got.panelKey != MsgTaskCardProcessStatusWaiting || got.panelColor != "orange" {
		t.Fatalf("waiting visual = %+v, want waiting/orange", got)
	}
}

func TestTurnCard_BackgroundNotificationWaitsForLevelDrop(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card")
	}
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	task := TaskInfo{
		TaskID:       "t1",
		Description:  "CR order-remix TOB-15063",
		TaskType:     "local_agent",
		SubagentType: "general-purpose",
	}
	tc.UpsertTask(EventTaskStarted, task)
	tc.SyncTasks([]TaskInfo{task})

	// A task_notification can be an interim/repeat frame. While the level
	// still lists the task it must not be treated as finished.
	tc.UpsertTask(EventTaskNotification, TaskInfo{
		TaskID: "t1", Status: "completed", Description: task.Description,
	})
	if got := tc.runningSubagentsLocked(); got != 1 {
		t.Fatalf("running subagents = %d, want 1 until the level drops the task", got)
	}
	if got := tc.subagents["t1"].status; got != "running" {
		t.Fatalf("subagent status = %q, want running until the level drops the task", got)
	}
	if got := tc.subagents["t1"].pendingFinalStatus; got != "completed" {
		t.Fatalf("pending final status = %q, want completed", got)
	}

	// The level snapshot now removes the task: this is the authoritative end.
	tc.SyncTasks(nil)
	if got := tc.runningSubagentsLocked(); got != 0 {
		t.Fatalf("running subagents = %d, want 0 after the level drops the task", got)
	}
	if got := tc.subagents["t1"].status; got != "completed" {
		t.Fatalf("subagent status = %q, want completed after the level drops the task", got)
	}
}

func TestIsInterimTaskSummary(t *testing.T) {
	for _, summary := range []string{
		`Agent "验证2-慢子Agent" is waiting on its own background work`,
		`Agent "child" is waiting on agents it started`,
	} {
		if !isInterimTaskSummary(summary) {
			t.Fatalf("isInterimTaskSummary(%q) = false, want true", summary)
		}
	}
	for _, summary := range []string{"", `Agent "child" finished`, "SLOW-DONE"} {
		if isInterimTaskSummary(summary) {
			t.Fatalf("isInterimTaskSummary(%q) = true, want false", summary)
		}
	}
}

func TestTurnCard_InterimNotificationStaysRunningUntilFinalReport(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card")
	}
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	task := TaskInfo{
		TaskID: "t1", Description: "验证2-慢子Agent",
		TaskType: "local_agent", SubagentType: "general-purpose",
	}
	tc.UpsertTask(EventTaskStarted, task)
	tc.SyncTasks([]TaskInfo{task})

	// The CLI reports status=completed but the summary says it is waiting on
	// its own background work; the real report is still pending.
	tc.UpsertTask(EventTaskNotification, TaskInfo{
		TaskID: "t1", Status: "completed",
		Summary: `Agent "验证2-慢子Agent" is waiting on its own background work`,
	})
	if got := tc.runningSubagentsLocked(); got != 1 {
		t.Fatalf("running subagents = %d, want 1 while the interim report is pending", got)
	}
	if got := tc.subagents["t1"].interimWaiting; !got {
		t.Fatal("interimWaiting = false, want true")
	}

	// A level drop while waiting for the background work must not finish it.
	tc.SyncTasks(nil)
	if got := tc.runningSubagentsLocked(); got != 1 {
		t.Fatalf("running subagents = %d, want 1 after the level drops an interim task", got)
	}
	if got := tc.subagents["t1"].status; got != "running" {
		t.Fatalf("subagent status = %q, want running after an interim level drop", got)
	}

	// The real report arrives; now it can finish.
	tc.UpsertTask(EventTaskNotification, TaskInfo{
		TaskID: "t1", Status: "completed", Summary: `Agent "验证2-慢子Agent" finished`,
	})
	if got := tc.runningSubagentsLocked(); got != 0 {
		t.Fatalf("running subagents = %d, want 0 after the final report", got)
	}
	if got := tc.subagents["t1"].status; got != "completed" {
		t.Fatalf("subagent status = %q, want completed after the final report", got)
	}
}

func TestTurnCard_ForegroundAgentDoesNotWait(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	fg := false
	tc.UpsertTask(EventTaskStarted, TaskInfo{
		TaskID: "f1", Description: "foreground agent", TaskType: "local_agent",
		SubagentType: "general-purpose", IsBackgrounded: &fg,
	})
	if tc.BeginWaiting() {
		t.Fatal("BeginWaiting() = true for a foreground agent, want false")
	}

	// Foreground agents block the parent turn, but the running title must
	// still show the child as running instead of claiming all children done.
	running := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父Agent运行中")
	})
	if !strings.Contains(running.Header.Title, "父Agent运行中") ||
		!strings.Contains(running.Header.Title, "子Agent 0/1") ||
		!strings.Contains(running.Header.Title, "用时 ") {
		t.Fatalf("running title = %q, want 父Agent运行中 · 子Agent 0/1 · 用时", running.Header.Title)
	}
	if strings.Contains(running.Header.Title, "子Agent1个运行中") {
		t.Fatalf("running title = %q, want the compact title without the child count", running.Header.Title)
	}

	tc.UpsertTask(EventTaskNotification, TaskInfo{TaskID: "f1", Status: "completed"})
	done := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父Agent处理中")
	})
	if !strings.HasPrefix(done.Header.Title, "⏳ 父Agent处理中 · 用时 ") {
		t.Fatalf("completed title = %q, want 父Agent处理中 · 用时 X", done.Header.Title)
	}
}

func TestTurnCard_SubagentTitleOverride(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.SetTitleOverride("🧩 子Agent · CR order-remix TOB-15063 · 已完成")
	tc.SetBody("result body")
	tc.EnsureStarted()
	tc.Finish(taskCardDone, "")

	card := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "🧩 子Agent")
	})
	if card.Header.Title != "🧩 子Agent · CR order-remix TOB-15063 · 已完成" {
		t.Fatalf("title = %q, want the subagent override verbatim", card.Header.Title)
	}
	if !strings.Contains(allCardText(card), "result body") {
		t.Fatalf("card body missing the subagent result")
	}
}

func TestTurnCard_BackfillTaskMeta(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card")
	}
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()
	tc.UpsertTask(EventTaskStarted, TaskInfo{
		TaskID:       "t1",
		TaskType:     "local_agent",
		SubagentType: "general-purpose",
		Description:  "父子Agent卡片测试",
	})

	repeat := &TaskInfo{TaskID: "t1", Status: "completed"}
	if !tc.BackfillTaskMeta(repeat) {
		t.Fatal("BackfillTaskMeta() = false, want true for a known subagent")
	}
	if repeat.TaskType != "local_agent" || repeat.SubagentType != "general-purpose" ||
		repeat.Description != "父子Agent卡片测试" {
		t.Fatalf("backfilled task = %+v, want the card's subagent metadata", repeat)
	}

	explicit := &TaskInfo{TaskID: "t1", TaskType: "shell", SubagentType: "explicit-type", Description: "explicit"}
	if tc.BackfillTaskMeta(explicit) {
		t.Fatal("BackfillTaskMeta() = true, want false when every field is already set")
	}
	if explicit.TaskType != "shell" || explicit.SubagentType != "explicit-type" || explicit.Description != "explicit" {
		t.Fatalf("backfill overwrote explicit fields: %+v", explicit)
	}

	unknown := &TaskInfo{TaskID: "t2"}
	if tc.BackfillTaskMeta(unknown) || unknown.TaskType != "" || unknown.Description != "" {
		t.Fatalf("backfill modified an unknown task: %+v", unknown)
	}
}

func TestUnsolicitedHasSubagent(t *testing.T) {
	sub := TaskInfo{TaskID: "s1", TaskType: "local_agent", SubagentType: "general-purpose"}
	shell := TaskInfo{TaskID: "b1", TaskType: "local_bash"}
	if !unsolicitedHasSubagent([]TaskInfo{sub}, TaskInfo{}) {
		t.Fatal("a local_agent notification must select the subagent card")
	}
	if unsolicitedHasSubagent([]TaskInfo{shell}, TaskInfo{}) {
		t.Fatal("a background shell must keep the plain-message path")
	}
	if !unsolicitedHasSubagent(nil, sub) {
		t.Fatal("a lone local_agent notification must select the subagent card")
	}
	if unsolicitedHasSubagent(nil, shell) {
		t.Fatal("a lone background shell must keep the plain-message path")
	}
}

func TestTurnCard_NewSubagentDuringProcessingResumesWaiting(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	sub1 := TaskInfo{TaskID: "t1", Description: "first", TaskType: "local_agent"}
	tc.UpsertTask(EventTaskStarted, sub1)
	tc.SyncTasks([]TaskInfo{sub1})
	if !tc.BeginWaiting() {
		t.Fatal("BeginWaiting() = false, want true")
	}
	tc.SyncTasks(nil)
	waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "处理结果中")
	})

	sub2 := TaskInfo{TaskID: "t2", Description: "second", TaskType: "local_agent"}
	tc.UpsertTask(EventTaskStarted, sub2)
	tc.SyncTasks([]TaskInfo{sub2})
	back := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父Agent等待")
	})
	if !strings.Contains(back.Header.Title, "父Agent等待") ||
		!strings.Contains(back.Header.Title, "子Agent 1/2") ||
		!strings.Contains(back.Header.Title, "用时 ") {
		t.Fatalf("title = %q, want back to waiting with 子Agent 1/2 and elapsed time", back.Header.Title)
	}

	tc.SyncTasks(nil)
	tc.MarkResultsProcessed()
	waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "全部完成")
	})
}

func TestTurnCard_ParentChildRunningTitle(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	// Before any child agent starts: the generic working title.
	waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "正在处理")
	})

	// A child agent enters the turn: switch to the parent/child wording.
	tc.UpsertTask(EventTaskStarted, TaskInfo{
		TaskID: "t1", Description: "child", TaskType: "local_agent",
	})
	card := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父Agent运行中")
	})
	if !strings.Contains(card.Header.Title, "子Agent 0/1") || !strings.Contains(card.Header.Title, "用时 ") {
		t.Fatalf("title = %q, want 子Agent 0/1 and elapsed time", card.Header.Title)
	}

	// The child finished but the parent is still working.
	tc.UpsertTask(EventTaskNotification, TaskInfo{
		TaskID: "t1", TaskType: "local_agent", Status: "completed",
	})
	solo := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父Agent处理中")
	})
	if !strings.Contains(solo.Header.Title, "父Agent处理中") {
		t.Fatalf("title = %q, want the parent processing wording", solo.Header.Title)
	}
}

func TestTurnCard_WaitingTitleShowsCompletedOverTotal(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	t1 := TaskInfo{TaskID: "t1", Description: "one", TaskType: "local_agent"}
	t2 := TaskInfo{TaskID: "t2", Description: "two", TaskType: "local_agent"}
	t3 := TaskInfo{TaskID: "t3", Description: "three", TaskType: "local_agent"}
	for _, task := range []TaskInfo{t1, t2, t3} {
		tc.UpsertTask(EventTaskStarted, task)
	}
	// Two children finished, one is still running.
	tc.SyncTasks([]TaskInfo{t3})
	if !tc.BeginWaiting() {
		t.Fatal("BeginWaiting() = false, want true with one running subagent")
	}
	card := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父Agent等待")
	})
	if !strings.Contains(card.Header.Title, "子Agent 2/3") {
		t.Fatalf("waiting title = %q, want 子Agent 2/3 (2 completed of 3)", card.Header.Title)
	}
	if body := allCardText(card); !strings.Contains(body, "**🧩 子Agent 2/3**") {
		t.Fatalf("card body = %q, want the bold 🧩 子Agent 2/3 section header", body)
	}

	// All children done -> the result-processing title drops the ratio.
	tc.SyncTasks(nil)
	processing := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "父Agent处理结果中")
	})
	if strings.Contains(processing.Header.Title, "子Agent ") {
		t.Fatalf("processing title = %q, want no child ratio once all are done", processing.Header.Title)
	}
}

func TestSubagentTitleKey(t *testing.T) {
	cases := []struct {
		status string
		want   MsgKey
	}{
		{"completed", MsgTaskCardSubagentDone},
		{"", MsgTaskCardSubagentDone},
		{"failed", MsgTaskCardSubagentFailed},
		{"stopped", MsgTaskCardSubagentStopped},
		{"killed", MsgTaskCardSubagentStopped},
	}
	for _, c := range cases {
		if got := subagentTitleKey(c.status); got != c.want {
			t.Errorf("subagentTitleKey(%q) = %q, want %q", c.status, got, c.want)
		}
	}
}

func TestSubagentMarkdown_StatusStyledLikeProcessPanel(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	tc := newTurnCard(e, p, "ctx", "k")
	if tc == nil {
		t.Fatal("newTurnCard() = nil, want a card")
	}
	tc.SetUnified(true)

	tc.mu.Lock()
	tc.subagents = map[string]*subagentEntry{
		"s1": {taskID: "s1", description: "复杂场景子Agent", subagentType: "general-purpose", taskType: "local_agent", status: "running"},
		"s2": {taskID: "s2", description: "done child", subagentType: "general-purpose", taskType: "local_agent", status: "completed"},
		"s3": {taskID: "s3", description: "failed child", subagentType: "general-purpose", taskType: "local_agent", status: "failed"},
		"s4": {taskID: "s4", description: "stopped child", subagentType: "general-purpose", taskType: "local_agent", status: "stopped"},
	}
	tc.subagentOrder = []string{"s1", "s2", "s3", "s4"}
	md := tc.subagentMarkdownLocked()
	tc.mu.Unlock()

	wants := []string{
		"🕐 复杂场景子Agent · <font color='blue'>进行中</font>",
		"✅ done child · <font color='green'>已完成</font>",
		"❌ failed child · <font color='red'>已中断</font>",
		"⏹ stopped child · <font color='grey'>已停止</font>",
	}
	for _, want := range wants {
		if !strings.Contains(md, want) {
			t.Errorf("subagent markdown missing %q in:\n%s", want, md)
		}
	}
	if strings.Contains(md, "运行中") {
		t.Errorf("subagent markdown still uses 运行中:\n%s", md)
	}
}

func TestWaitingCardReconcilesAcrossTurns(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	state := &interactiveState{}

	card1 := newTurnCard(e, p, "ctx", "k1")
	card1.SetUnified(true)
	card1.startDelay = 0
	card1.EnsureStarted()
	sub := TaskInfo{TaskID: "t1", Description: "child", TaskType: "local_agent"}
	card1.UpsertTask(EventTaskStarted, sub)
	card1.SyncTasks([]TaskInfo{sub})
	if !card1.BeginWaiting() {
		t.Fatal("BeginWaiting() = false, want true")
	}
	e.registerWaitingCard(state, card1)
	if len(state.waitingCards) != 1 {
		t.Fatalf("waitingCards = %d, want 1", len(state.waitingCards))
	}

	// A new user turn starts; the old card must still follow its task events.
	card2 := newTurnCard(e, p, "ctx", "k2")
	card2.SetUnified(true)
	card2.startDelay = 0
	card2.EnsureStarted()

	foreign := TaskInfo{TaskID: "t2", Description: "other turn", TaskType: "local_agent"}
	e.reconcileWaitingTasks(state, card2, EventTasksChanged, nil, []TaskInfo{sub, foreign})
	if !card1.IsWaiting() {
		t.Fatal("old waiting card must stay waiting while the child still runs")
	}
	card1.mu.Lock()
	_, hasForeign := card1.subagents["t2"]
	card1.mu.Unlock()
	if hasForeign {
		t.Fatal("old waiting card must ignore tasks from other turns")
	}
	foreignStart := TaskInfo{TaskID: "t3", Description: "other turn start", TaskType: "local_agent"}
	e.reconcileWaitingTasks(state, card2, EventTaskStarted, &foreignStart, nil)
	card1.mu.Lock()
	_, hasForeignStart := card1.subagents["t3"]
	card1.mu.Unlock()
	if hasForeignStart {
		t.Fatal("old waiting card must ignore foreign task_started events")
	}

	e.reconcileWaitingTasks(state, card2, EventTasksChanged, nil, nil)
	if !card1.IsWaiting() {
		t.Fatal("old card should be in the processing phase, not closed")
	}

	e.reconcileWaitingOnResult(state, card2, 0)
	if card1.IsWaiting() {
		t.Fatal("old waiting card was not closed by the later result")
	}
	if len(state.waitingCards) != 0 {
		t.Fatalf("waitingCards = %d, want 0 after pruning", len(state.waitingCards))
	}
}

func TestAutoTurnTitleKey(t *testing.T) {
	cases := []struct {
		origin string
		want   MsgKey
	}{
		{"scheduled-task", MsgTaskCardLoopDone},
		{"loop-wakeup", MsgTaskCardLoopDone},
		{"auto_continuation", MsgTaskCardLoopDone},
		{"", MsgTaskCardLoopDone},
	}
	for _, c := range cases {
		if got := autoTurnTitleKey(c.origin); got != c.want {
			t.Errorf("autoTurnTitleKey(%q) = %q, want %q", c.origin, got, c.want)
		}
	}
}

func TestSyncTasksKeepsForegroundAgentRunning(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	fg := false
	tc.UpsertTask(EventTaskStarted, TaskInfo{
		TaskID: "f1", Description: "foreground", TaskType: "local_agent", IsBackgrounded: &fg,
	})
	// The level signal only lists background tasks; its absence must not mark
	// a foreground agent as completed.
	tc.SyncTasks(nil)

	tc.mu.Lock()
	a := tc.subagents["f1"]
	status, bg := a.status, a.background
	tc.mu.Unlock()
	if status != "running" {
		t.Fatalf("foreground status = %q, want running", status)
	}
	if bg {
		t.Fatal("foreground agent must not be marked background")
	}
}

func TestCombinedTaskStatus(t *testing.T) {
	cases := []struct {
		completed []TaskInfo
		last      TaskInfo
		want      string
	}{
		{[]TaskInfo{{Status: "completed"}, {Status: "completed"}}, TaskInfo{}, "completed"},
		{[]TaskInfo{{Status: "completed"}, {Status: "failed"}}, TaskInfo{}, "failed"},
		{[]TaskInfo{{Status: "completed"}, {Status: "stopped"}}, TaskInfo{}, "stopped"},
		{[]TaskInfo{{Status: "killed"}}, TaskInfo{}, "stopped"},
		{nil, TaskInfo{Status: "completed"}, "completed"},
		{nil, TaskInfo{Status: ""}, "completed"},
	}
	for _, c := range cases {
		if got := combinedTaskStatus(c.completed, c.last); got != c.want {
			t.Errorf("combinedTaskStatus(%v, %+v) = %q, want %q", c.completed, c.last, got, c.want)
		}
	}
}

func TestTurnCard_HeaderColorOverride(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.SetTitleOverride("❌ 子Agent · demo · 失败")
	tc.SetHeaderColor("red")
	tc.EnsureStarted()
	tc.Finish(taskCardDone, "")

	card := waitCardWhere(t, p, func(c *Card) bool {
		return c.Header != nil && strings.Contains(c.Header.Title, "demo")
	})
	if card.Header.Color != "red" {
		t.Fatalf("header color = %q, want red", card.Header.Color)
	}
}

func TestSyncTasksIgnoresForeignTasks(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	own := TaskInfo{TaskID: "t1", Description: "own", TaskType: "local_agent"}
	foreign := TaskInfo{TaskID: "t2", Description: "foreign", TaskType: "local_agent"}
	tc.UpsertTask(EventTaskStarted, own)
	tc.SyncTasks([]TaskInfo{own, foreign})

	tc.mu.Lock()
	_, hasForeign := tc.subagents["t2"]
	tc.mu.Unlock()
	if hasForeign {
		t.Fatal("level signal from another turn must not add tasks to this card")
	}
}

func TestTurnCard_TaskUpdatedPendingPausedStaysRunning(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	sub := TaskInfo{TaskID: "t1", Description: "child", TaskType: "local_agent"}
	tc.UpsertTask(EventTaskStarted, sub)
	if !tc.BeginWaiting() {
		t.Fatal("BeginWaiting() = false")
	}
	for _, st := range []string{"paused", "pending", "running"} {
		tc.UpsertTask(EventTaskUpdated, TaskInfo{TaskID: "t1", Status: st})
		tc.mu.Lock()
		status := tc.subagents["t1"].status
		running := tc.runningAgents["t1"]
		tc.mu.Unlock()
		if status != "running" || !running {
			t.Fatalf("status %q -> entry=%q running=%v, want running/true", st, status, running)
		}
	}
	tc.UpsertTask(EventTaskUpdated, TaskInfo{TaskID: "t1", Status: "completed"})
	tc.mu.Lock()
	status := tc.subagents["t1"].status
	running := tc.runningAgents["t1"]
	tc.mu.Unlock()
	if status != "completed" || running {
		t.Fatalf("completed -> entry=%q running=%v, want completed/false", status, running)
	}
}

func TestTurnCard_LevelDoesNotDowngradeTerminal(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()

	sub := TaskInfo{TaskID: "t1", Description: "child", TaskType: "local_agent"}
	tc.UpsertTask(EventTaskStarted, sub)
	tc.UpsertTask(EventTaskNotification, TaskInfo{TaskID: "t1", TaskType: "local_agent", Status: "failed"})
	// A stale level frame still lists the task after the notification.
	tc.SyncTasks([]TaskInfo{sub})

	tc.mu.Lock()
	status := tc.subagents["t1"].status
	tc.mu.Unlock()
	if status != "failed" {
		t.Fatalf("status = %q, want failed (level must not downgrade a terminal status)", status)
	}
}

func TestTurnCard_TaskEventDoesNotBypassStartDelay(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = time.Hour // quick answers must stay card-free
	tc.UpsertTask(EventTaskStarted, TaskInfo{TaskID: "t1", Description: "child", TaskType: "local_agent"})
	if n := p.sendCount(); n != 0 {
		t.Fatalf("task event posted %d cards before the start threshold", n)
	}
	tc.Finish(taskCardStopped, "")
}

func TestCloseStateCardsStopsWaiting(t *testing.T) {
	e := NewEngine("test", &resultAgent{session: newResultAgentSession("ok")}, []Platform{&stubPlatformEngine{n: "test"}}, "", LangChinese)
	t.Cleanup(e.cancel)
	p := &taskCardStubPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	state := &interactiveState{}

	tc := newTurnCard(e, p, "ctx", "k")
	tc.SetUnified(true)
	tc.startDelay = 0
	tc.EnsureStarted()
	tc.UpsertTask(EventTaskStarted, TaskInfo{TaskID: "t1", Description: "child", TaskType: "local_agent"})
	if !tc.BeginWaiting() {
		t.Fatal("BeginWaiting() = false")
	}
	e.registerWaitingCard(state, tc)

	e.closeStateCards(state)
	if tc.IsWaiting() {
		t.Fatal("closeStateCards left a waiting card open")
	}
	if len(state.waitingCards) != 0 {
		t.Fatalf("waitingCards = %d, want 0", len(state.waitingCards))
	}
}
