package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// inlineUXPlatform is an in-memory Platform that implements every capability
// the compact inline UX relies on (buttons, in-place edits, previews, text
// prompts) so command handlers can be exercised without a network adapter.
type inlineUXEdit struct {
	content string
	buttons [][]ButtonOption
	clear   bool
}

type inlineUXPrompt struct {
	prompt      string
	placeholder string
}

type inlineUXPlatform struct {
	stubPlatformEngine
	uxMu      sync.Mutex
	edits     []inlineUXEdit
	prompts   []inlineUXPrompt
	previews  []inlineUXEdit
	deletes   int
	previewID int
}

func newInlineUXPlatform() *inlineUXPlatform {
	return &inlineUXPlatform{stubPlatformEngine: stubPlatformEngine{n: "telegram"}}
}

func (p *inlineUXPlatform) SupportsInlineUX() bool            { return true }
func (p *inlineUXPlatform) ProgressStyle() string             { return progressStyleCompact }
func (p *inlineUXPlatform) SupportsProgressCardPayload() bool { return false }
func (p *inlineUXPlatform) KeepPreviewOnFinish() bool         { return true }

func (p *inlineUXPlatform) recordEdit(e inlineUXEdit) {
	p.uxMu.Lock()
	p.edits = append(p.edits, e)
	p.uxMu.Unlock()
}

func (p *inlineUXPlatform) SendWithButtons(_ context.Context, _ any, content string, buttons [][]ButtonOption) error {
	p.recordEdit(inlineUXEdit{content: content, buttons: buttons})
	return nil
}

func (p *inlineUXPlatform) UpdateMessage(_ context.Context, _ any, content string) error {
	p.recordEdit(inlineUXEdit{content: content})
	return nil
}

func (p *inlineUXPlatform) UpdateMessageWithButtons(_ context.Context, _ any, content string, buttons [][]ButtonOption) error {
	p.recordEdit(inlineUXEdit{content: content, buttons: buttons})
	return nil
}

func (p *inlineUXPlatform) ClearMessageButtons(_ context.Context, _ any) error {
	p.recordEdit(inlineUXEdit{clear: true})
	return nil
}

func (p *inlineUXPlatform) SendPreviewStart(_ context.Context, _ any, content string) (any, error) {
	p.uxMu.Lock()
	p.previewID++
	id := p.previewID
	p.previews = append(p.previews, inlineUXEdit{content: content})
	p.uxMu.Unlock()
	return id, nil
}

func (p *inlineUXPlatform) SendPreviewStartWithButtons(_ context.Context, _ any, content string, buttons [][]ButtonOption) (any, error) {
	p.uxMu.Lock()
	p.previewID++
	id := p.previewID
	p.previews = append(p.previews, inlineUXEdit{content: content, buttons: buttons})
	p.uxMu.Unlock()
	return id, nil
}

func (p *inlineUXPlatform) DeletePreviewMessage(_ context.Context, _ any) error {
	p.uxMu.Lock()
	p.deletes++
	p.uxMu.Unlock()
	return nil
}

func (p *inlineUXPlatform) PromptTextInput(_ context.Context, _ any, prompt, placeholder string) error {
	p.uxMu.Lock()
	p.prompts = append(p.prompts, inlineUXPrompt{prompt: prompt, placeholder: placeholder})
	p.uxMu.Unlock()
	return nil
}

func (p *inlineUXPlatform) lastEdit() inlineUXEdit {
	p.uxMu.Lock()
	defer p.uxMu.Unlock()
	if len(p.edits) == 0 {
		return inlineUXEdit{}
	}
	return p.edits[len(p.edits)-1]
}

func (p *inlineUXPlatform) editCount() int {
	p.uxMu.Lock()
	defer p.uxMu.Unlock()
	return len(p.edits)
}

func flattenButtons(rows [][]ButtonOption) []ButtonOption {
	var out []ButtonOption
	for _, row := range rows {
		out = append(out, row...)
	}
	return out
}

func buttonWithDataPrefix(t *testing.T, rows [][]ButtonOption, prefix string) ButtonOption {
	t.Helper()
	for _, b := range flattenButtons(rows) {
		if strings.HasPrefix(b.Data, prefix) {
			return b
		}
	}
	t.Fatalf("no button with data prefix %q in %+v", prefix, rows)
	return ButtonOption{}
}

func assertButtonDataFits(t *testing.T, rows [][]ButtonOption) {
	t.Helper()
	for _, b := range flattenButtons(rows) {
		if len(b.Data) > maxCallbackDataBytes {
			t.Fatalf("button %q data len %d exceeds %d: %q", b.Text, len(b.Data), maxCallbackDataBytes, b.Data)
		}
		if strings.TrimSpace(b.Text) == "" || strings.TrimSpace(b.Data) == "" {
			t.Fatalf("empty button field: %+v", b)
		}
	}
}

func newInlineTestEngine(t *testing.T, agent Agent, p Platform) *Engine {
	t.Helper()
	e := NewEngine("test", agent, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	return e
}

func testMsg(key string, callback bool) *Message {
	return &Message{
		SessionKey: key, Platform: "telegram", UserID: "u1",
		ReplyCtx: "ctx", FromCallback: callback,
	}
}

func TestInlineCmdListCompactLayoutAndJump(t *testing.T) {
	p := newInlineUXPlatform()
	var infos []AgentSessionInfo
	for i := 1; i <= 12; i++ {
		infos = append(infos, AgentSessionInfo{
			ID:           "session-" + string(rune('a'+i-1)),
			Summary:      "Task number " + string(rune('a'+i-1)),
			MessageCount: i,
		})
	}
	agent := &stubListAgent{sessions: infos}
	e := newInlineTestEngine(t, agent, p)
	key := "test:u1:1"
	trackAgentSessionsForTest(e.sessions, key, infos)
	e.sessions.GetOrCreateActive(key).SetAgentSessionID(infos[1].ID, "stub")

	msg := testMsg(key, false)
	e.cmdList(p, msg, nil)
	edit := p.lastEdit()
	if !strings.Contains(edit.content, "#2 ") || !strings.Contains(edit.content, "2 msgs") {
		t.Fatalf("current session summary missing from list body: %q", edit.content)
	}
	if strings.Contains(edit.content, "Task number a") {
		t.Fatalf("compact body should not list every session row: %q", edit.content)
	}
	assertButtonDataFits(t, edit.buttons)
	var sessionRows int
	foundCurrent := false
	for _, row := range edit.buttons {
		for _, b := range row {
			if strings.HasPrefix(b.Data, "cmd:/switch ") {
				sessionRows++
				if strings.HasPrefix(b.Text, "▶") {
					foundCurrent = true
				}
			}
		}
		if len(row) > 2 {
			t.Fatalf("button row has %d buttons, want <=2: %+v", len(row), row)
		}
	}
	if sessionRows != 10 {
		t.Fatalf("page 1 session buttons = %d, want 10", sessionRows)
	}
	if !foundCurrent {
		t.Fatal("current session button is not marked with ▶")
	}
	buttonWithDataPrefix(t, edit.buttons, "cmd:/list 2")

	// Active session on page 2 adds a one-tap jump to the current page.
	e.sessions.GetOrCreateActive(key).SetAgentSessionID(infos[10].ID, "stub")
	e.cmdList(p, msg, nil)
	edit = p.lastEdit()
	jump := buttonWithDataPrefix(t, edit.buttons, "cmd:/list 2")
	if !strings.Contains(jump.Text, "#11") && !strings.Contains(jump.Text, "11") {
		t.Fatalf("jump button label = %q, want current index 11", jump.Text)
	}
	if !strings.Contains(edit.content, "#11 ") {
		t.Fatalf("current line missing #11: %q", edit.content)
	}

	// Explicit page 2 renders the remaining 2 sessions.
	e.cmdList(p, msg, []string{"2"})
	edit = p.lastEdit()
	sessionRows = 0
	for _, b := range flattenButtons(edit.buttons) {
		if strings.HasPrefix(b.Data, "cmd:/switch ") {
			sessionRows++
		}
	}
	if sessionRows != 2 {
		t.Fatalf("page 2 session buttons = %d, want 2", sessionRows)
	}
}

func TestInlineSwitchCompactAndStale(t *testing.T) {
	p := newInlineUXPlatform()
	infos := []AgentSessionInfo{
		{ID: "secret-session-1", Summary: "One", MessageCount: 3},
		{ID: "secret-session-2", Summary: "Two", MessageCount: 7},
	}
	agent := &stubListAgent{sessions: infos}
	e := newInlineTestEngine(t, agent, p)
	key := "test:u1:1"
	trackAgentSessionsForTest(e.sessions, key, infos)
	msg := testMsg(key, true)

	query := sessionPickerQuery(e.sessions, "secret-session-2")
	e.cmdSwitch(p, msg, []string{query})
	edit := p.lastEdit()
	if !strings.Contains(edit.content, "Two") || !strings.Contains(edit.content, "7 msgs") {
		t.Fatalf("switch confirmation = %q, want compact name+count", edit.content)
	}
	if strings.Contains(edit.content, "secret-session") || strings.Contains(edit.content, query) {
		t.Fatalf("switch confirmation leaked session id/token: %q", edit.content)
	}
	assertButtonDataFits(t, edit.buttons)
	buttonWithDataPrefix(t, edit.buttons, "cmd:/history")
	buttonWithDataPrefix(t, edit.buttons, "cmd:/list")
	buttonWithDataPrefix(t, edit.buttons, "cmd:/name")

	// Rotating the store scope makes the old button stale; the reply must not
	// echo the opaque token and must offer a refresh button.
	e.sessions.invalidatePickerScope()
	e.cmdSwitch(p, msg, []string{query})
	edit = p.lastEdit()
	if edit.content != e.i18n.T(MsgListStale) {
		t.Fatalf("stale switch text = %q, want %q", edit.content, e.i18n.T(MsgListStale))
	}
	if strings.Contains(edit.content, query) {
		t.Fatalf("stale reply leaked opaque query: %q", edit.content)
	}
	refresh := buttonWithDataPrefix(t, edit.buttons, "cmd:/list")
	if !strings.Contains(refresh.Text, "Refresh") && !strings.Contains(refresh.Text, "刷新") {
		t.Fatalf("stale refresh button = %+v", refresh)
	}
}

func TestInlineDeleteFlowAndOpaqueTokens(t *testing.T) {
	p := newInlineUXPlatform()
	infos := []AgentSessionInfo{
		{ID: "session-one-secret", Summary: "One", MessageCount: 2},
		{ID: "session-two-secret", Summary: "Two", MessageCount: 2},
		{ID: "session-three-secret", Summary: "Three", MessageCount: 2},
	}
	agent := &stubDeleteAgent{stubListAgent: stubListAgent{sessions: infos}}
	e := newInlineTestEngine(t, agent, p)
	key := "test:u1:1"
	trackAgentSessionsForTest(e.sessions, key, infos)
	e.sessions.GetOrCreateActive(key).SetAgentSessionID(infos[0].ID, "stub")

	msg := testMsg(key, true)
	e.cmdDelete(p, msg, nil)
	edit := p.lastEdit()
	assertButtonDataFits(t, edit.buttons)
	if strings.Contains(edit.content, "session-two-secret") {
		t.Fatalf("delete panel leaked raw session id: %q", edit.content)
	}
	for _, b := range flattenButtons(edit.buttons) {
		if strings.Contains(b.Data, "session-") || strings.Contains(b.Data, "secret") {
			t.Fatalf("delete button data leaked session id: %+v", b)
		}
	}
	var twoBtn, activeBtn ButtonOption
	for _, b := range flattenButtons(edit.buttons) {
		if strings.Contains(b.Text, "Two") {
			twoBtn = b
		}
		if strings.HasPrefix(b.Text, "▶") {
			activeBtn = b
		}
	}
	if twoBtn.Data == "" || activeBtn.Data == "" {
		t.Fatalf("missing expected delete buttons: %+v", edit.buttons)
	}
	if !strings.HasPrefix(twoBtn.Data, "cmd:/delete ~t ") {
		t.Fatalf("session button data = %q, want opaque toggle token", twoBtn.Data)
	}
	if !strings.Contains(activeBtn.Data, "~p ") {
		t.Fatalf("active session button data = %q, want re-render action", activeBtn.Data)
	}
	scope := strings.TrimPrefix(buttonWithDataPrefix(t, edit.buttons, "cmd:/delete ~c ").Data, "cmd:/delete ~c ")

	// Toggle select session Two.
	e.cmdDelete(p, msg, []string{"~t", strings.TrimPrefix(twoBtn.Data, "cmd:/delete ~t ")})
	edit = p.lastEdit()
	if !strings.Contains(edit.content, "1") {
		t.Fatalf("selection count missing after toggle: %q", edit.content)
	}
	var selected bool
	for _, b := range flattenButtons(edit.buttons) {
		if strings.Contains(b.Text, "Two") && strings.HasPrefix(b.Text, "☑") {
			selected = true
		}
	}
	if !selected {
		t.Fatalf("selected session not marked ☑: %+v", edit.buttons)
	}

	// Active session cannot be toggled even with a crafted token.
	activeToken := inlineDeleteToken(scope, infos[0].ID)
	e.cmdDelete(p, msg, []string{"~t", activeToken})
	edit = p.lastEdit()
	if !strings.Contains(edit.content, e.i18n.T(MsgDeleteActiveDenied)) {
		t.Fatalf("active toggle response = %q, want active denied", edit.content)
	}

	// Confirm panel.
	e.cmdDelete(p, msg, []string{"~c", scope})
	edit = p.lastEdit()
	if !strings.Contains(edit.content, "Two") || strings.Contains(edit.content, "session-two-secret") {
		t.Fatalf("confirm panel = %q", edit.content)
	}
	assertButtonDataFits(t, edit.buttons)
	buttonWithDataPrefix(t, edit.buttons, "cmd:/delete ~s "+scope)
	buttonWithDataPrefix(t, edit.buttons, "cmd:/delete ~b "+scope)

	// Stale scope must not act on the current selection.
	e.cmdDelete(p, msg, []string{"~s", "deadbeef"})
	edit = p.lastEdit()
	if edit.content != e.i18n.T(MsgDeleteModeStale) {
		t.Fatalf("stale delete text = %q, want %q", edit.content, e.i18n.T(MsgDeleteModeStale))
	}
	buttonWithDataPrefix(t, edit.buttons, "cmd:/delete")

	// Submit deletes only the selected session and shows a back-to-list action.
	e.cmdDelete(p, msg, []string{"~s", scope})
	edit = p.lastEdit()
	if len(agent.deleted) != 1 || agent.deleted[0] != infos[1].ID {
		t.Fatalf("deleted = %v, want only %q", agent.deleted, infos[1].ID)
	}
	if !strings.Contains(edit.content, "Two") || strings.Contains(edit.content, infos[1].ID) {
		t.Fatalf("result content = %q", edit.content)
	}
	buttonWithDataPrefix(t, edit.buttons, "cmd:/list")

	// A session that disappears between selection and submit must be reported
	// without exposing its raw ID.
	agent.sessions = []AgentSessionInfo{infos[0], infos[2]}
	e.cmdDelete(p, msg, nil)
	edit = p.lastEdit()
	scope = strings.TrimPrefix(buttonWithDataPrefix(t, edit.buttons, "cmd:/delete ~c ").Data, "cmd:/delete ~c ")
	threeToken := inlineDeleteToken(scope, infos[2].ID)
	e.cmdDelete(p, msg, []string{"~t", threeToken})
	e.cmdDelete(p, msg, []string{"~c", scope})
	agent.sessions = []AgentSessionInfo{infos[0]}
	e.cmdDelete(p, msg, []string{"~s", scope})
	edit = p.lastEdit()
	if strings.Contains(edit.content, infos[2].ID) || strings.Contains(edit.content, "session-three") {
		t.Fatalf("missing-session result leaked raw id: %q", edit.content)
	}
	if !strings.Contains(edit.content, "1") {
		t.Fatalf("missing-session result should mention skipped count: %q", edit.content)
	}
}

func TestInlineNewUndoButton(t *testing.T) {
	p := newInlineUXPlatform()
	old := AgentSessionInfo{ID: "old-agent-session", Summary: "Old task", MessageCount: 4}
	agent := &stubListAgent{sessions: []AgentSessionInfo{old}}
	e := newInlineTestEngine(t, agent, p)
	key := "test:u1:1"
	trackAgentSessionsForTest(e.sessions, key, []AgentSessionInfo{old})
	e.sessions.GetOrCreateActive(key).SetAgentSessionID(old.ID, "stub")

	msg := testMsg(key, true)
	e.cmdNew(p, msg, nil)
	edit := p.lastEdit()
	assertButtonDataFits(t, edit.buttons)
	undo := buttonWithDataPrefix(t, edit.buttons, "cmd:/switch id:")
	if !strings.Contains(undo.Text, "Back to previous session") && !strings.Contains(undo.Text, "返回刚才会话") {
		t.Fatalf("undo button = %+v", undo)
	}
	buttonWithDataPrefix(t, edit.buttons, "cmd:/list")

	// Tapping the undo button switches back to the archived session.
	query := strings.TrimPrefix(undo.Data, "cmd:/switch ")
	e.cmdSwitch(p, msg, []string{query})
	if got := e.sessions.GetOrCreateActive(key).GetAgentSessionID(); got != old.ID {
		t.Fatalf("active agent session after undo = %q, want %q", got, old.ID)
	}
}

func TestInlineNamePromptAndPendingInput(t *testing.T) {
	p := newInlineUXPlatform()
	infos := []AgentSessionInfo{{ID: "session-1", Summary: "Task one", MessageCount: 2}}
	agent := &stubListAgent{sessions: infos}
	e := newInlineTestEngine(t, agent, p)
	key := "test:u1:1"
	trackAgentSessionsForTest(e.sessions, key, infos)
	e.sessions.GetOrCreateActive(key).SetAgentSessionID("session-1", "stub")

	msg := testMsg(key, true)
	e.cmdName(p, msg, nil)
	p.uxMu.Lock()
	promptCount := len(p.prompts)
	lastPrompt := p.prompts[len(p.prompts)-1]
	p.uxMu.Unlock()
	if promptCount != 1 || !strings.Contains(lastPrompt.prompt, "Task one") {
		t.Fatalf("prompt = %+v, count %d", lastPrompt, promptCount)
	}
	key2 := e.interactiveKeyForMessage(msg)
	// Another user's message is not consumed and leaves the prompt pending.
	other := &Message{SessionKey: key, Platform: "telegram", UserID: "u2", ReplyCtx: "ctx2"}
	if e.handlePendingTextInput(p, other, "hijack", key2) {
		t.Fatal("pending input consumed another user's message")
	}
	if e.sessions.GetSessionName("session-1") == "hijack" {
		t.Fatal("another user renamed the session")
	}
	// The original user's reply is consumed.
	reply := &Message{SessionKey: key, Platform: "telegram", UserID: "u1", ReplyCtx: "ctx2"}
	if !e.handlePendingTextInput(p, reply, "Renamed task", key2) {
		t.Fatal("pending rename was not consumed")
	}
	if got := e.sessions.GetSessionName("session-1"); got != "Renamed task" {
		t.Fatalf("session name = %q, want Renamed task", got)
	}
	// A slash command clears the pending prompt instead of capturing it.
	e.cmdName(p, msg, nil)
	if e.handlePendingTextInput(p, reply, "/list", key2) {
		t.Fatal("slash command consumed pending input")
	}
	e.setPendingTextInput(msg, &pendingTextInputState{kind: "name", userID: "u1", targetID: "session-1", expiresAt: time.Now().Add(-time.Second)})
	if e.handlePendingTextInput(p, reply, "late", key2) {
		t.Fatal("expired pending input was consumed")
	}
}

func TestInlineSearchPromptAndResultsHideToken(t *testing.T) {
	p := newInlineUXPlatform()
	infos := []AgentSessionInfo{{ID: "secret-search-id", Summary: "One", MessageCount: 2}}
	agent := &stubListAgent{sessions: infos}
	e := newInlineTestEngine(t, agent, p)
	key := "test:u1:1"
	trackAgentSessionsForTest(e.sessions, key, infos)
	msg := testMsg(key, true)
	e.cmdSearch(p, msg, nil)
	p.uxMu.Lock()
	gotPrompt := len(p.prompts) == 1
	p.uxMu.Unlock()
	if !gotPrompt {
		t.Fatal("empty /search did not send a text prompt")
	}
	reply := &Message{SessionKey: key, Platform: "telegram", UserID: "u1", ReplyCtx: "ctx2"}
	if !e.handlePendingTextInput(p, reply, "One", e.interactiveKeyForMessage(msg)) {
		t.Fatal("search keyword reply was not consumed")
	}
	edit := p.lastEdit()
	if strings.Contains(edit.content, "/switch id:") || strings.Contains(edit.content, "secret-search-id") {
		t.Fatalf("search results leaked opaque token or session id: %q", edit.content)
	}
	assertButtonDataFits(t, edit.buttons)
	buttonWithDataPrefix(t, edit.buttons, "cmd:/switch id:")
}

func TestInlineHelpPanelsMapActions(t *testing.T) {
	p := newInlineUXPlatform()
	e := newInlineTestEngine(t, &stubAgent{}, p)
	msg := testMsg("test:u1:1", true)

	e.cmdHelpWithArgs(p, msg, nil)
	edit := p.lastEdit()
	assertButtonDataFits(t, edit.buttons)
	buttonWithDataPrefix(t, edit.buttons, "cmd:/help session")

	e.cmdHelpWithArgs(p, msg, []string{"session"})
	edit = p.lastEdit()
	assertButtonDataFits(t, edit.buttons)
	buttonWithDataPrefix(t, edit.buttons, "cmd:/list")
	buttonWithDataPrefix(t, edit.buttons, "cmd:/help")
	for _, b := range flattenButtons(edit.buttons) {
		if strings.HasPrefix(b.Data, "nav:") || strings.HasPrefix(b.Data, "act:") {
			t.Fatalf("inline help emitted card-only action: %+v", b)
		}
	}
}

func TestInlineDirPanelAndStaleCallback(t *testing.T) {
	p := newInlineUXPlatform()
	base := t.TempDir()
	dirA := filepath.Join(base, "alpha")
	dirB := filepath.Join(base, "beta")
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	agent := &stubWorkDirAgent{workDir: dirB}
	e := newInlineTestEngine(t, agent, p)
	e.dirHistory = NewDirHistory(t.TempDir())
	e.dirHistory.Add(e.name, dirB)
	e.dirHistory.Add(e.name, dirA)
	key := "test:u1:1"
	msg := testMsg(key, false)
	e.cmdDir(p, msg, nil)
	edit := p.lastEdit()
	assertButtonDataFits(t, edit.buttons)
	buttonWithDataPrefix(t, edit.buttons, "cmd:/dir 1")
	buttonWithDataPrefix(t, edit.buttons, "cmd:/dir reset")

	cbMsg := testMsg(key, true)
	e.cmdDir(p, cbMsg, []string{"1"})
	if got := agent.GetWorkDir(); got == dirB {
		t.Fatalf("dir history selection did not change workdir")
	}
	edit = p.lastEdit()
	assertButtonDataFits(t, edit.buttons)

	// An invalid history index from a button offers a refresh instead of
	// leaving the user with stale buttons.
	e.cmdDir(p, cbMsg, []string{"99"})
	edit = p.lastEdit()
	buttonWithDataPrefix(t, edit.buttons, "cmd:/dir")
}

func TestInlinePanelsButtonDataFits(t *testing.T) {
	p := newInlineUXPlatform()
	e := newInlineTestEngine(t, &stubAgent{}, p)
	long := strings.Repeat("x", 120)
	jobs := []*CronJob{{ID: "abc12345", Description: long, CronExpr: "0 9 * * *", Enabled: true}}
	assertButtonDataFits(t, e.cronListButtons(jobs))
	timers := []*TimerJob{{ID: "def67890", Description: long}}
	assertButtonDataFits(t, e.timerListButtons(timers))
	cmds := []*CustomCommand{{Name: long, Prompt: "hi"}}
	assertButtonDataFits(t, e.commandsListButtons(cmds))
	names := []string{long}
	aliases := map[string]string{long: "/" + long}
	assertButtonDataFits(t, e.aliasListButtons(names, aliases))
	providers := []ProviderConfig{{Name: long}}
	assertButtonDataFits(t, e.providerInlineButtons(providers, &providers[0]))
	assertButtonDataFits(t, e.configInlineButtons())

	// Short identifiers still produce the expected actions.
	shortJobs := []*CronJob{{ID: "abc12345", Description: "daily", CronExpr: "0 9 * * *", Enabled: true}}
	cronButtons := e.cronListButtons(shortJobs)
	buttonWithDataPrefix(t, cronButtons, "cmd:/cron exec abc12345")
	buttonWithDataPrefix(t, cronButtons, "cmd:/cron disable abc12345")
	buttonWithDataPrefix(t, cronButtons, "cmd:/cron delete abc12345")
	buttonWithDataPrefix(t, cronButtons, "cmd:/cron mute abc12345")
	shortTimers := []*TimerJob{{ID: "def67890", Description: "soon"}}
	timerButtons := e.timerListButtons(shortTimers)
	buttonWithDataPrefix(t, timerButtons, "cmd:/timer mute def67890")
	buttonWithDataPrefix(t, timerButtons, "cmd:/timer delete def67890")
}

func TestStopButtonHelpersAndWriterGuards(t *testing.T) {
	p := newInlineUXPlatform()
	e := newInlineTestEngine(t, &stubAgent{}, p)
	state := &interactiveState{}
	if btns := e.stopTaskButtons(p, state); len(btns) != 1 || len(btns[0]) != 1 || btns[0][0].Data != "cmd:/stop" {
		t.Fatalf("stop buttons = %+v", btns)
	}
	state.background.Store(true)
	if btns := e.stopTaskButtons(p, state); len(btns) != 0 {
		t.Fatalf("background lane should not get a stop button: %+v", btns)
	}
	state.background.Store(false)

	stop := &turnStopState{state: state}
	cp := newCompactProgressWriter(context.Background(), p, "ctx", "stub", LangEnglish, nil)
	sp := newStreamPreview(StreamPreviewCfg{}, p, "ctx", context.Background(), nil)
	e.attachTurnStopButtons(p, state, stop, cp, sp)
	if !cp.AppendStructured(ProgressCardEntry{Kind: ProgressEntryToolUse, Text: "running tool"}, "running tool") {
		t.Fatal("progress writer did not accept event")
	}
	p.uxMu.Lock()
	if len(p.previews) != 1 || len(p.previews[0].buttons) != 1 || p.previews[0].buttons[0][0].Data != "cmd:/stop" {
		t.Fatalf("progress preview did not start with stop button: %+v", p.previews)
	}
	p.uxMu.Unlock()

	// After a successful inline stop, updates/finalize must not overwrite the
	// "stopped" confirmation; only the keyboard is detached.
	state.mu.Lock()
	state.stopButtonConfirmed = true
	state.mu.Unlock()
	before := p.editCount()
	cp.AppendStructured(ProgressCardEntry{Kind: ProgressEntryToolUse, Text: "late event"}, "late event")
	cp.Finalize(ProgressCardStateCompleted)
	if p.editCount() != before+1 {
		t.Fatalf("expected only a button-detach edit after stop, got %d new edits", p.editCount()-before)
	}
	if last := p.lastEdit(); !last.clear {
		t.Fatalf("expected ClearMessageButtons after stop, got %+v", last)
	}
}

func TestStreamPreviewStopButtonLifecycle(t *testing.T) {
	p := newInlineUXPlatform()
	e := newInlineTestEngine(t, &stubAgent{}, p)
	state := &interactiveState{}
	stop := &turnStopState{state: state}
	sp := newStreamPreview(StreamPreviewCfg{Enabled: true, MaxChars: 4000, IntervalMs: 1, MinDeltaChars: 1}, p, "ctx", context.Background(), nil)
	e.attachTurnStopButtons(p, state, stop, newCompactProgressWriter(context.Background(), p, "ctx", "stub", LangEnglish, nil), sp)
	sp.appendText("hello")
	p.uxMu.Lock()
	if len(p.previews) != 1 || len(p.previews[0].buttons) != 1 {
		t.Fatalf("stream preview did not start with buttons: %+v", p.previews)
	}
	p.uxMu.Unlock()

	// Stop is confirmed: finish must leave the stop confirmation intact.
	state.mu.Lock()
	state.stopButtonConfirmed = true
	state.mu.Unlock()
	ok := sp.finish("final response", "")
	if ok {
		t.Fatal("finish after stop should return false so the caller sends fresh text")
	}
	if last := p.lastEdit(); !last.clear {
		t.Fatalf("finish after stop should only clear buttons, got %+v", last)
	}

	// Normal completion clears buttons while writing the final text.
	sp2 := newStreamPreview(StreamPreviewCfg{Enabled: true, MaxChars: 4000, IntervalMs: 1, MinDeltaChars: 1}, p, "ctx", context.Background(), nil)
	sp2.setButtons([][]ButtonOption{{{Text: "stop", Data: "cmd:/stop"}}})
	sp2.appendText("partial")
	ok = sp2.finish("done response", "")
	if !ok {
		t.Fatalf("normal finish failed (previews=%d edits=%d)", len(p.previews), len(p.edits))
	}
	last := p.lastEdit()
	if last.content != "done response" || len(last.buttons) != 0 {
		t.Fatalf("finish edit = %+v, want final text without buttons", last)
	}
}
