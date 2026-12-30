package claudecode

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	claudeWorkflowActivePollInterval = 250 * time.Millisecond
	claudeWorkflowIdlePollInterval   = 1 * time.Second
	claudeWorkflowMaxReadBytes       = 256 * 1024
	claudeWorkflowMaxPartialBytes    = 2 * 1024 * 1024
	claudeWorkflowMaxTrackedAgents   = 256
	claudeWorkflowMaxDrainChunks     = 64
)

type claudeWorkflowTailer struct {
	offset  int64
	partial string
}

type claudeWorkflowAgent struct {
	runName       string
	agentID       string
	canonicalID   string
	title         string
	kind          string
	prompt        string
	metaLoaded    bool
	tail          claudeWorkflowTailer
	started       bool
	emittedStart  bool
	finished      bool
	promptEmitted bool
	lastText      string
	terminalState string
	terminalNote  string
}

type claudeWorkflowRun struct {
	name           string
	journalTail    claudeWorkflowTailer
	journalStarted int
	recordStatus   string
	recordCount    int
	hasRecord      bool
	finalized      bool
	agents         map[string]*claudeWorkflowAgent
	agentOrder     []string
}

// workflowSubagentsDir returns `<project>/<sid>/subagents` for a session transcript.
func workflowSubagentsDir(transcript string) string {
	if transcript == "" {
		return ""
	}
	return filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents")
}

// claudeWorkflowSubagents discovers and tails Claude Code dynamic workflow
// subagents under `<sid>/subagents/workflows/<run>/`, emitting structured
// core.EventSubagent lifecycle events without replaying pre-resume history.
type claudeWorkflowSubagents struct {
	transcriptPath  func() string
	isStreamTracked func(string) bool
	emit            func(core.Event)

	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	notify    chan struct{}
	syncReq   chan chan struct{}
	closeOnce sync.Once

	mu           sync.Mutex
	runs         map[string]*claudeWorkflowRun
	runOrder     []string
	trackedCount int
	baselined    bool
}

func newClaudeWorkflowSubagents(
	parentCtx context.Context,
	transcriptPath func() string,
	isStreamTracked func(string) bool,
	resumed bool,
	emit func(core.Event),
) *claudeWorkflowSubagents {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)
	wf := &claudeWorkflowSubagents{
		transcriptPath:  transcriptPath,
		isStreamTracked: isStreamTracked,
		emit:            emit,
		ctx:             ctx,
		cancel:          cancel,
		done:            make(chan struct{}),
		notify:          make(chan struct{}, 1),
		syncReq:         make(chan chan struct{}),
		runs:            make(map[string]*claudeWorkflowRun),
	}
	if resumed {
		wf.mu.Lock()
		wf.pollLocked(true)
		wf.baselined = true
		wf.mu.Unlock()
	}
	go wf.run()
	return wf
}

func (wf *claudeWorkflowSubagents) run() {
	defer close(wf.done)
	interval := claudeWorkflowIdlePollInterval
	timer := time.NewTimer(interval)
	defer timer.Stop()

	resetTimer := func(d time.Duration) {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
	}

	for {
		select {
		case <-wf.ctx.Done():
			return
		case done := <-wf.syncReq:
			var active bool
			for i := 0; i < claudeWorkflowMaxDrainChunks; i++ {
				events, runActive, hasMore := wf.poll()
				active = runActive
				wf.emitAll(events)
				if !hasMore || wf.ctx.Err() != nil {
					break
				}
			}
			close(done)
			if active {
				interval = claudeWorkflowActivePollInterval
			} else {
				interval = claudeWorkflowIdlePollInterval
			}
			resetTimer(interval)
		case <-wf.notify:
			events, active, _ := wf.poll()
			wf.emitAll(events)
			if active {
				interval = claudeWorkflowActivePollInterval
			} else {
				interval = claudeWorkflowIdlePollInterval
			}
			resetTimer(interval)
		case <-timer.C:
			events, active, _ := wf.poll()
			wf.emitAll(events)
			if active {
				interval = claudeWorkflowActivePollInterval
			} else {
				interval = claudeWorkflowIdlePollInterval
			}
			resetTimer(interval)
		}
	}
}

func (wf *claudeWorkflowSubagents) pollSoon() {
	if wf == nil {
		return
	}
	select {
	case wf.notify <- struct{}{}:
	default:
	}
}

func (wf *claudeWorkflowSubagents) syncNow() {
	if wf == nil || wf.ctx.Err() != nil {
		return
	}
	done := make(chan struct{})
	select {
	case wf.syncReq <- done:
	case <-wf.ctx.Done():
		return
	}
	select {
	case <-done:
	case <-wf.ctx.Done():
	}
}

func (wf *claudeWorkflowSubagents) close() {
	if wf == nil {
		return
	}
	wf.closeOnce.Do(func() {
		wf.cancel()
		<-wf.done
	})
}

func (wf *claudeWorkflowSubagents) emitAll(events []core.Event) {
	if wf.emit == nil {
		return
	}
	for _, ev := range events {
		if wf.ctx.Err() != nil {
			return
		}
		wf.emit(ev)
	}
}

func (wf *claudeWorkflowSubagents) poll() ([]core.Event, bool, bool) {
	wf.mu.Lock()
	defer wf.mu.Unlock()
	return wf.pollLocked(false)
}

func safeWorkflowEntryName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsRune(name, filepath.Separator) && !strings.ContainsRune(name, '/') && !strings.ContainsRune(name, '\\')
}

func isRegularNoSymlink(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

func isDirNoSymlink(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSymlink == 0 && info.Mode().IsDir()
}

func readConfinedFileCapped(dirPath, fileName string, maxBytes int64) ([]byte, bool) {
	if !safeWorkflowEntryName(fileName) {
		return nil, false
	}
	fullPath := filepath.Join(dirPath, fileName)
	if !isRegularNoSymlink(fullPath) {
		return nil, false
	}
	root, err := os.OpenRoot(dirPath)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	f, err := root.Open(fileName)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return nil, false
	}
	return data, true
}

func (t *claudeWorkflowTailer) seekToEnd(dirPath, fileName string) {
	if !safeWorkflowEntryName(fileName) {
		return
	}
	fullPath := filepath.Join(dirPath, fileName)
	if !isRegularNoSymlink(fullPath) {
		return
	}
	root, err := os.OpenRoot(dirPath)
	if err != nil {
		return
	}
	defer root.Close()
	f, err := root.Open(fileName)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	t.offset = info.Size()
	t.partial = ""
}

func (t *claudeWorkflowTailer) readNewLines(dirPath, fileName string) ([][]byte, bool) {
	if !safeWorkflowEntryName(fileName) {
		return nil, false
	}
	fullPath := filepath.Join(dirPath, fileName)
	if !isRegularNoSymlink(fullPath) {
		return nil, false
	}
	root, err := os.OpenRoot(dirPath)
	if err != nil {
		return nil, false
	}
	defer root.Close()
	f, err := root.Open(fileName)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	if info.Size() < t.offset {
		t.offset = 0
		t.partial = ""
	}
	if info.Size() == t.offset {
		return nil, false
	}
	if _, err := f.Seek(t.offset, io.SeekStart); err != nil {
		return nil, false
	}
	chunk, err := io.ReadAll(io.LimitReader(f, claudeWorkflowMaxReadBytes))
	if err != nil || len(chunk) == 0 {
		return nil, false
	}
	t.offset += int64(len(chunk))
	hasMore := t.offset < info.Size()
	data := t.partial + string(chunk)
	var lines [][]byte
	for {
		idx := strings.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimSuffix(data[:idx], "\r")
		data = data[idx+1:]
		if strings.TrimSpace(line) != "" {
			lines = append(lines, []byte(line))
		}
	}
	t.partial = data
	if len(t.partial) > claudeWorkflowMaxPartialBytes {
		t.partial = ""
	}
	return lines, hasMore
}

func (wf *claudeWorkflowSubagents) pollLocked(suppressEmit bool) ([]core.Event, bool, bool) {
	if wf.transcriptPath == nil {
		return nil, false, false
	}
	transcript := wf.transcriptPath()
	if transcript == "" {
		return nil, false, false
	}
	sessionDir := strings.TrimSuffix(transcript, ".jsonl")
	wfRoot := filepath.Join(workflowSubagentsDir(transcript), "workflows")
	recordsDir := filepath.Join(sessionDir, "workflows")
	if !isDirNoSymlink(wfRoot) {
		return nil, false, false
	}
	entries, err := os.ReadDir(wfRoot)
	if err != nil {
		return nil, false, false
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var events []core.Event
	var active bool
	var anyHasMore bool
	for _, entry := range entries {
		runName := entry.Name()
		if !safeWorkflowEntryName(runName) {
			continue
		}
		runDir := filepath.Join(wfRoot, runName)
		if !isDirNoSymlink(runDir) {
			continue
		}
		run := wf.runs[runName]
		if run == nil {
			run = &claudeWorkflowRun{
				name:   runName,
				agents: make(map[string]*claudeWorkflowAgent),
			}
			wf.runs[runName] = run
			wf.runOrder = append(wf.runOrder, runName)
		}
		runEvents, runActive, runHasMore := wf.pollRunLocked(run, runDir, recordsDir, suppressEmit)
		events = append(events, runEvents...)
		if runActive {
			active = true
		}
		if runHasMore {
			anyHasMore = true
		}
	}
	return events, active, anyHasMore
}

func (wf *claudeWorkflowSubagents) ensureAgentLocked(run *claudeWorkflowRun, agentID string) *claudeWorkflowAgent {
	if !safeWorkflowEntryName(agentID) {
		return nil
	}
	if wf.isStreamTracked != nil && wf.isStreamTracked(agentID) {
		return nil
	}
	if ag, ok := run.agents[agentID]; ok {
		return ag
	}
	if wf.trackedCount >= claudeWorkflowMaxTrackedAgents {
		return nil
	}
	ag := &claudeWorkflowAgent{
		runName:     run.name,
		agentID:     agentID,
		canonicalID: "wf:" + run.name + ":" + agentID,
		kind:        "workflow",
	}
	run.agents[agentID] = ag
	run.agentOrder = append(run.agentOrder, agentID)
	wf.trackedCount++
	return ag
}

func (wf *claudeWorkflowSubagents) readRunRecord(recordsDir, runName string) (status string, count int, ok bool) {
	if !isDirNoSymlink(recordsDir) {
		return "", 0, false
	}
	data, found := readConfinedFileCapped(recordsDir, runName+".json", 64*1024)
	if !found {
		return "", 0, false
	}
	var rec struct {
		Status     string `json:"status"`
		AgentCount int    `json:"agentCount"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return "", 0, false
	}
	status = strings.ToLower(strings.TrimSpace(rec.Status))
	if status == "" {
		return "", 0, false
	}
	return status, rec.AgentCount, true
}

func (wf *claudeWorkflowSubagents) loadAgentMetaLocked(runDir string, ag *claudeWorkflowAgent) {
	if ag.metaLoaded {
		return
	}
	data, ok := readConfinedFileCapped(runDir, "agent-"+ag.agentID+".meta.json", 64*1024)
	if !ok {
		return
	}
	ag.metaLoaded = true
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil {
		return
	}
	if v := firstNonEmptyStr(meta, "description", "title", "role", "name"); v != "" {
		ag.title = v
	}
	if v := firstNonEmptyStr(meta, "agentType", "agent_type", "subagent_type"); v != "" {
		ag.kind = v
	}
	if v := firstNonEmptyStr(meta, "prompt"); v != "" && ag.prompt == "" {
		ag.prompt = v
	}
}

func (wf *claudeWorkflowSubagents) pollRunLocked(
	run *claudeWorkflowRun,
	runDir string,
	recordsDir string,
	suppressEmit bool,
) ([]core.Event, bool, bool) {
	var events []core.Event
	reopenedAgents := make(map[string]bool)

	maxJournalChunks := 1
	if suppressEmit {
		maxJournalChunks = claudeWorkflowMaxDrainChunks
	}
	journalHasMore := false
	for i := 0; i < maxJournalChunks; i++ {
		journalLines, more := run.journalTail.readNewLines(runDir, "journal.jsonl")
		journalHasMore = more
		for _, line := range journalLines {
			var rec map[string]any
			if err := json.Unmarshal(line, &rec); err != nil {
				continue
			}
			evType := strings.ToLower(firstNonEmptyStr(rec, "type", "event"))
			agentID := firstNonEmptyStr(rec, "agentId", "agent_id")
			if evType == "started" {
				run.journalStarted++
			}
			if agentID == "" {
				continue
			}
			ag := wf.ensureAgentLocked(run, agentID)
			if ag == nil {
				continue
			}
			wf.loadAgentMetaLocked(runDir, ag)
			if ag.title == "" {
				ag.title = firstNonEmptyStr(rec, "description", "title", "role", "name")
			}
			if v := firstNonEmptyStr(rec, "agentType", "agent_type", "subagent_type"); v != "" {
				ag.kind = v
			}
			if v := firstNonEmptyStr(rec, "prompt"); v != "" && ag.prompt == "" {
				ag.prompt = v
			}
			switch evType {
			case "started":
				if ag.finished {
					ag.finished = false
					ag.terminalState = ""
					ag.terminalNote = ""
					ag.emittedStart = false
					reopenedAgents[agentID] = true
					run.finalized = false
				}
				ag.started = true
			case "completed", "done", "failed", "error", "killed", "cancelled", "canceled":
				ag.terminalState = normalizeTaskStatus(evType)
				if s := firstNonEmptyStr(rec, "status"); s != "" {
					ag.terminalState = normalizeTaskStatus(s)
				}
				ag.terminalNote = firstNonEmptyStr(rec, "summary", "error")
			}
		}
		if !more {
			break
		}
	}

	if dirEntries, err := os.ReadDir(runDir); err == nil {
		sort.Slice(dirEntries, func(i, j int) bool { return dirEntries[i].Name() < dirEntries[j].Name() })
		for _, de := range dirEntries {
			name := de.Name()
			if !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			if de.Type()&fs.ModeSymlink != 0 {
				continue
			}
			if !isRegularNoSymlink(filepath.Join(runDir, name)) {
				continue
			}
			agentID := strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")
			ag := wf.ensureAgentLocked(run, agentID)
			if ag == nil {
				continue
			}
			wf.loadAgentMetaLocked(runDir, ag)
		}
	}

	if status, count, ok := wf.readRunRecord(recordsDir, run.name); ok {
		run.hasRecord = true
		run.recordStatus = status
		run.recordCount = count
	}
	runComplete := run.hasRecord && isTerminalTaskStatus(run.recordStatus) &&
		!(run.recordStatus == "killed" && run.journalStarted > run.recordCount)
	if !runComplete {
		run.finalized = false
	}

	anyHasMore := journalHasMore
	for _, agentID := range run.agentOrder {
		ag := run.agents[agentID]
		if ag == nil {
			continue
		}
		if wf.isStreamTracked != nil && wf.isStreamTracked(agentID) {
			continue
		}
		if suppressEmit {
			ag.tail.seekToEnd(runDir, "agent-"+agentID+".jsonl")
			ag.promptEmitted = true
			if runComplete || ag.terminalState != "" {
				ag.started = true
				ag.emittedStart = true
				ag.finished = true
			} else {
				ag.started = false
				ag.emittedStart = false
			}
			continue
		}
		newLines, hasMore := ag.tail.readNewLines(runDir, "agent-"+agentID+".jsonl")
		if hasMore {
			anyHasMore = true
		}
		if len(newLines) > 0 && ag.finished && !runComplete {
			ag.finished = false
			ag.terminalState = ""
			ag.terminalNote = ""
			ag.emittedStart = false
			reopenedAgents[agentID] = true
		}

		var parsedSteps []core.Event
		for _, line := range newLines {
			var raw map[string]any
			if err := json.Unmarshal(line, &raw); err != nil {
				continue
			}
			evType, _ := raw["type"].(string)
			if evType == "user" {
				if prompt := extractWorkflowUserPrompt(raw); prompt != "" && ag.prompt == "" {
					ag.prompt = prompt
				}
			} else if evType == "assistant" {
				stepEvents, lastText := parseWorkflowAssistantSteps(ag, raw)
				if lastText != "" {
					ag.lastText = lastText
				}
				parsedSteps = append(parsedSteps, stepEvents...)
			}
		}

		if !ag.emittedStart && (ag.started || len(newLines) > 0 || reopenedAgents[agentID]) {
			ag.started = true
			ag.emittedStart = true
			title := ag.title
			if title == "" {
				title = ag.agentID
			}
			prompt := ""
			if !ag.promptEmitted {
				prompt = ag.prompt
				ag.promptEmitted = true
			}
			events = append(events, workflowSubagentEvent(core.SubagentEvent{
				ID:         ag.canonicalID,
				Phase:      core.SubagentStarted,
				Title:      title,
				Kind:       ag.kind,
				Background: true,
				Prompt:     prompt,
			}))
		}

		if !ag.finished && ag.emittedStart {
			events = append(events, parsedSteps...)
		}

		if !ag.finished && ag.emittedStart && !hasMore && !journalHasMore {
			if ag.terminalState != "" {
				ag.finished = true
				summary := ag.terminalNote
				if summary == "" {
					summary = ag.lastText
				}
				events = append(events, workflowSubagentEvent(core.SubagentEvent{
					ID:      ag.canonicalID,
					Phase:   core.SubagentFinished,
					Status:  ag.terminalState,
					Summary: summary,
				}))
			} else if runComplete {
				ag.finished = true
				events = append(events, workflowSubagentEvent(core.SubagentEvent{
					ID:      ag.canonicalID,
					Phase:   core.SubagentFinished,
					Status:  normalizeTaskStatus(run.recordStatus),
					Summary: ag.lastText,
				}))
			}
		}
	}

	if runComplete && !anyHasMore {
		run.finalized = true
	} else {
		run.finalized = false
	}
	return events, !run.finalized || anyHasMore, anyHasMore
}

func workflowSubagentEvent(ev core.SubagentEvent) core.Event {
	return core.Event{
		Type:     core.EventSubagent,
		Subagent: &ev,
		Metadata: map[string]any{core.MetaParentToolUseID: ev.ID},
	}
}

func extractWorkflowUserPrompt(raw map[string]any) string {
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return ""
	}
	if s, ok := msg["content"].(string); ok {
		return strings.TrimSpace(s)
	}
	contentArr, ok := msg["content"].([]any)
	if !ok {
		return ""
	}
	for _, item := range contentArr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t == "text" {
			if txt, _ := m["text"].(string); strings.TrimSpace(txt) != "" {
				return strings.TrimSpace(txt)
			}
		}
	}
	return ""
}

func parseWorkflowAssistantSteps(ag *claudeWorkflowAgent, raw map[string]any) ([]core.Event, string) {
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return nil, ""
	}
	contentArr, ok := msg["content"].([]any)
	if !ok {
		return nil, ""
	}
	var events []core.Event
	var lastText string
	for _, contentItem := range contentArr {
		item, ok := contentItem.(map[string]any)
		if !ok {
			continue
		}
		var step core.ProgressCardEntry
		switch contentType, _ := item["type"].(string); contentType {
		case "tool_use":
			toolName, _ := item["name"].(string)
			if toolName == "" {
				continue
			}
			step = core.ProgressCardEntry{
				Kind: core.ProgressEntryToolUse,
				Tool: toolName,
				Text: summarizeInput(toolName, item["input"]),
			}
		case "thinking":
			thinking, _ := item["thinking"].(string)
			if strings.TrimSpace(thinking) == "" {
				continue
			}
			step = core.ProgressCardEntry{
				Kind: core.ProgressEntryThinking,
				Text: thinking,
			}
		case "text":
			text, _ := item["text"].(string)
			trimmed := strings.TrimSpace(text)
			if trimmed == "" {
				continue
			}
			lastText = trimmed
			step = core.ProgressCardEntry{
				Kind: core.ProgressEntryInfo,
				Text: text,
			}
		default:
			continue
		}
		events = append(events, workflowSubagentEvent(core.SubagentEvent{
			ID:    ag.canonicalID,
			Phase: core.SubagentStep,
			Step:  step,
		}))
	}
	return events, lastText
}
