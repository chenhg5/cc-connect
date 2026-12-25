package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ObserverTarget is an optional interface that platforms can implement to receive
// terminal observation messages. Currently only Slack implements this.
// Other platforms can implement it in the future without changes to core.
type ObserverTarget interface {
	SendObservation(ctx context.Context, channelID, text string) error
}

// observation represents a parsed user or assistant message from a JSONL session log.
type observation struct {
	role      string // "user" or "assistant"
	text      string
	sessionID string
}

// parseObservationLine parses a single JSONL line from a Claude Code session log.
// Returns nil if the line should be skipped (non-message type, sdk-cli entrypoint, etc).
func parseObservationLine(line []byte) *observation {
	var raw map[string]any
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil
	}

	eventType, _ := raw["type"].(string)
	if eventType != "user" && eventType != "assistant" {
		return nil
	}

	// Skip cc-connect's own sessions
	if ep, _ := raw["entrypoint"].(string); ep == "sdk-cli" {
		return nil
	}

	sessionID, _ := raw["sessionId"].(string)
	msg, _ := raw["message"].(map[string]any)
	if msg == nil {
		return nil
	}

	var text string
	content := msg["content"]
	switch c := content.(type) {
	case string:
		text = c
	case []any:
		// Extract text blocks, skip tool_use/thinking
		var parts []string
		for _, block := range c {
			b, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if bt, _ := b["type"].(string); bt == "text" {
				if t, _ := b["text"].(string); t != "" {
					parts = append(parts, t)
				}
			}
		}
		text = strings.Join(parts, "\n")
	}

	return &observation{
		role:      eventType,
		text:      text,
		sessionID: sessionID,
	}
}

// startObserver launches the terminal session observer if configured.
// Called from Engine.Start() after platforms are ready.
func (e *Engine) startObserver() {
	if !e.observeEnabled || e.observeProjectDir == "" {
		return
	}

	target := e.findObserverTarget()
	if target == nil {
		slog.Warn("observe: no platform supports observation; --observe ignored")
		return
	}

	channelID := extractChannelID(e.observeSessionKey)
	if channelID == "" {
		slog.Warn("observe: could not extract channel ID from session key", "key", e.observeSessionKey)
		return
	}

	ctx, cancel := context.WithCancel(e.ctx)
	e.observeCancel = cancel

	obs := newSessionObserver(e.observeProjectDir, target, channelID)
	go obs.run(ctx)

	slog.Info("observe: watching terminal sessions", "dir", e.observeProjectDir, "channel", channelID)
}

// sessionObserver watches Claude Code JSONL session logs and forwards
// user/assistant messages to an ObserverTarget (e.g. Slack).
type sessionObserver struct {
	projectDir string
	target     ObserverTarget
	channelID  string
	tails      map[string]tailState // file path -> read position
	mu         sync.Mutex
}

const (
	// maxObservedRecord caps one JSONL record. Longer ones (e.g. a session
	// entry with a large embedded image) are skipped.
	maxObservedRecord = 1 << 20

	// maxTailHead caps how much of the first record is kept in tailState.
	maxTailHead = 4096
)

// tailState is the read position in one session file.
type tailState struct {
	offset int64  // just past the last complete record that was handled
	head   []byte // start of the file's first record, to tell whether the content is still the same
}

// tailFromEnd returns the state for a file whose complete records are not to be
// forwarded.
func tailFromEnd(path string) (tailState, error) {
	f, err := os.Open(path)
	if err != nil {
		return tailState{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return tailState{}, err
	}
	offset, err := lastRecordEnd(f, info.Size())
	if err != nil {
		return tailState{}, err
	}
	head, err := readTailHead(f)
	return tailState{offset: offset, head: head}, err
}

// lastRecordEnd returns the offset just past the last newline within size bytes.
func lastRecordEnd(f io.ReaderAt, size int64) (int64, error) {
	buf := make([]byte, 64*1024)
	for end := size; end > 0; {
		start := max(end-int64(len(buf)), 0)
		chunk := buf[:end-start]
		if _, err := f.ReadAt(chunk, start); err != nil {
			return 0, err
		}
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		end = start
	}
	return 0, nil
}

// readTailHead returns the first record, cut at maxTailHead bytes.
func readTailHead(f io.ReaderAt) ([]byte, error) {
	head, err := io.ReadAll(io.NewSectionReader(f, 0, maxTailHead))
	if i := bytes.IndexByte(head, '\n'); i >= 0 {
		head = head[:i+1]
	}
	return head, err
}

func newSessionObserver(projectDir string, target ObserverTarget, channelID string) *sessionObserver {
	return &sessionObserver{
		projectDir: projectDir,
		target:     target,
		channelID:  channelID,
		tails:      make(map[string]tailState),
	}
}

// run starts the observation loop. It scans for JSONL files, seeks to end
// (for existing files), then polls for new content every 2 seconds.
// Blocks until ctx is cancelled.
func (o *sessionObserver) run(ctx context.Context) {
	// Initial scan: record current end-of-file offsets so we only see NEW content
	o.initOffsets()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.poll(ctx)
		}
	}
}

// initOffsets scans existing JSONL files and records their current size
// so we don't replay historical content on startup.
func (o *sessionObserver) initOffsets() {
	files, err := filepath.Glob(filepath.Join(o.projectDir, "*.jsonl"))
	if err != nil {
		slog.Warn("observe: glob failed", "dir", o.projectDir, "error", err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, f := range files {
		state, err := tailFromEnd(f)
		if err != nil {
			continue
		}
		o.tails[f] = state
	}
}

// poll checks all JSONL files for new content since last read.
func (o *sessionObserver) poll(ctx context.Context) {
	files, err := filepath.Glob(filepath.Join(o.projectDir, "*.jsonl"))
	if err != nil {
		slog.Warn("observe: glob failed", "dir", o.projectDir, "error", err)
		return
	}
	for _, f := range files {
		o.mu.Lock()
		state, known := o.tails[f]
		o.mu.Unlock()
		if !known {
			// New file appeared — start at EOF so we do not replay pre-existing
			// session history that was already on disk when we first saw the file.
			if state, err = tailFromEnd(f); err != nil {
				continue
			}
		}

		state = o.tailFile(ctx, f, state)
		o.mu.Lock()
		o.tails[f] = state
		o.mu.Unlock()
	}
}

// tailFile forwards the complete records added since state and returns the new
// state. The offset always sits between two records, so one that is still being
// written is picked up by a later poll.
func (o *sessionObserver) tailFile(ctx context.Context, path string, state tailState) tailState {
	f, err := os.Open(path)
	if err != nil {
		return state
	}
	defer f.Close()

	retry := func(err error) tailState {
		slog.Warn("observe: read failed; retrying on next poll", "path", path, "error", err)
		return state
	}
	info, err := f.Stat()
	if err != nil {
		return retry(err)
	}
	if info.Size() == state.offset || info.Size() == 0 {
		// Nothing new. An empty file may be in the middle of a rewrite, so keep
		// the state to compare with what comes next.
		return state
	}
	head, err := readTailHead(f)
	if err != nil {
		return retry(err)
	}
	if n := min(len(head), len(state.head)); !bytes.Equal(head[:n], state.head[:n]) {
		// Truncated and rewritten, or replaced: none of this was read yet.
		state.offset = 0
	} else if info.Size() < state.offset {
		// The same session with records taken out. Go on from its new end
		// instead of sending the whole history again.
		end, err := lastRecordEnd(f, info.Size())
		if err != nil {
			return retry(err)
		}
		state.offset = end
	}
	state.head = head
	if _, err := f.Seek(state.offset, io.SeekStart); err != nil {
		return retry(err)
	}

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		record, size, err := readObservedRecord(reader)
		if err == io.EOF {
			return state
		}
		if err != nil {
			return retry(err)
		}
		state.offset += size
		if record == nil {
			slog.Warn("observe: skipping oversized record", "path", path, "bytes", size)
			continue
		}
		if obs := parseObservationLine(record); obs != nil && obs.text != "" {
			o.forward(ctx, obs)
		}
	}
}

// readObservedRecord reads one newline-terminated record and its size in bytes.
// The record is nil when it exceeds maxObservedRecord. An error means that the
// input ended, or failed, before the newline.
func readObservedRecord(r *bufio.Reader) ([]byte, int64, error) {
	var record []byte
	var size int64
	for {
		chunk, err := r.ReadSlice('\n')
		size += int64(len(chunk))
		if size <= maxObservedRecord {
			record = append(record, chunk...)
		} else {
			record = nil
		}
		if err != bufio.ErrBufferFull {
			return record, size, err
		}
	}
}

// forward sends a parsed observation to the target platform.
func (o *sessionObserver) forward(ctx context.Context, obs *observation) {
	var msg string
	switch obs.role {
	case "user":
		msg = fmt.Sprintf("user: %s", obs.text)
	case "assistant":
		msg = fmt.Sprintf("\nClaude: %s", obs.text)
	default:
		return
	}

	// Slack has a 4000 char limit per message; truncate if needed
	const maxLen = 3900
	if len(msg) > maxLen {
		truncated := msg[:maxLen]
		// Ensure we don't cut mid-rune
		for len(truncated) > 0 && !utf8.ValidString(truncated) {
			truncated = truncated[:len(truncated)-1]
		}
		msg = truncated + "\n... (truncated)"
	}

	if err := o.target.SendObservation(ctx, o.channelID, msg); err != nil {
		slog.Warn("observe: forward failed", "error", err)
	}
}
