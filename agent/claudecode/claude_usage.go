package claudecode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

const (
	claudeUsageSessionWindowSeconds = 5 * 60 * 60
	claudeUsageWeekWindowSeconds    = 7 * 24 * 60 * 60
	claudeUsagePollInterval         = 100 * time.Millisecond
	claudeUsageStableFor            = 450 * time.Millisecond
	claudeUsageActionGap            = 250 * time.Millisecond
	claudeUsageStderrDrain          = 500 * time.Millisecond
	// A panel with only one parseable block may still be mid-redraw, so it
	// must stay unchanged longer than a complete panel before it is reported.
	claudeUsagePartialStableFor = 2 * time.Second
	// Bound each teardown wait so a probe that ignores the closed terminal
	// cannot keep the /usage handler past its budget.
	claudeUsageCleanupWait = 2 * time.Second
	// The pseudo-terminal's size. The Windows probe also emulates a screen of
	// this size (see newClaudeUsageProbeTerminal).
	claudeUsageRows = 40
	claudeUsageCols = 120
	// On Windows the probe's temp dir is removed in up to
	// claudeUsageWorkDirRemoveAttempts tries. The delay between tries starts
	// at claudeUsageWorkDirRemoveDelay and doubles, about 1.5 seconds in total.
	claudeUsageWorkDirRemoveAttempts = 5
	claudeUsageWorkDirRemoveDelay    = 100 * time.Millisecond
)

var (
	claudeUsagePercentRe    = regexp.MustCompile(`(?i)\b(\d{1,3})\s*%\s*used\b`)
	claudeUsageResetLineRe  = regexp.MustCompile(`(?i)^resets\s+(.+?)\s*$`)
	claudeUsageParenTZRe    = regexp.MustCompile(`^(.*?)\s*\(([^()]+)\)\s*$`)
	claudeUsageWhitespaceRe = regexp.MustCompile(`[\p{Zs}\t]+`)
	claudeUsageRuleLineRe   = regexp.MustCompile(`^[\p{Zs}\-─━_=]{4,}$`)
	claudeUsageSuggestionRe = regexp.MustCompile(`^❯ Try ".+"$`)
)

type claudeUsageProbeState struct {
	promptResponses int
	trustConfirmed  bool
	usageTyped      bool
	usageSubmitted  bool
	lastActionAt    time.Time
}

// lockedBuffer is a bytes.Buffer that can be written by os/exec's stderr copier goroutine
// while the probe loop reads it. A plain bytes.Buffer is a data race there, and -race
// reports it in TestRunClaudeUsageProbe_ReturnsWhenReaderFinishesFirst.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (a *Agent) GetUsage(ctx context.Context) (*core.UsageReport, error) {
	if _, err := exec.LookPath("claude"); err != nil {
		return nil, fmt.Errorf("claudecode: 'claude' CLI not found in PATH")
	}

	screen, err := a.runClaudeUsageProbe(ctx)
	if err != nil {
		return nil, err
	}
	return parseClaudeUsageReport(screen, time.Now())
}

type claudeUsagePTY interface {
	read(context.Context, []byte) (int, error)
	write(context.Context, []byte) error
	wait(context.Context) error
	// kill force-stops the probe's process group if it outlives cleanup.
	kill()
	Close() error
}

func (a *Agent) runClaudeUsageProbe(ctx context.Context) (string, error) {
	probeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	workDir, err := os.MkdirTemp("", "cc-connect-claude-usage-*")
	if err != nil {
		return "", fmt.Errorf("claudecode: create usage temp dir: %w", err)
	}
	defer removeClaudeUsageWorkDir(workDir)

	args := []string{
		"--tools", "",
		"--permission-mode", "plan",
		"--no-chrome",
	}
	if err := probeCtx.Err(); err != nil {
		return "", fmt.Errorf("claudecode: start Claude Code /usage: %w", err)
	}
	cmd := exec.Command("claude", args...)
	cmd.Dir = workDir
	// Do not let an inherited stderr pipe keep Wait blocked after Claude exits.
	cmd.WaitDelay = claudeUsageStderrDrain

	env := filterEnv(os.Environ(), "CLAUDECODE")
	env = append(env, "DISABLE_TELEMETRY=true")
	env = append(env, "DISABLE_COST_WARNINGS=true")
	if extra := a.usageProbeEnv(); len(extra) > 0 {
		env = core.MergeEnv(env, extra)
	}
	cmd.Env = env

	var stderr lockedBuffer
	cmd.Stderr = &stderr

	ptmx, err := startClaudeUsagePTY(cmd)
	if err != nil {
		return "", fmt.Errorf("claudecode: start Claude Code /usage in a pseudo-terminal: %w", err)
	}

	var waitErr error
	processDone := make(chan struct{})
	go func() {
		waitErr = ptmx.wait(probeCtx)
		close(processDone)
	}()

	terminal := newClaudeUsageProbeTerminal()
	// readDone carries the reader's single result and may be consumed by the
	// loop below; readerExited is closed when the reader returns, so cleanup can
	// wait on it no matter who received from readDone.
	readDone := make(chan error, 1)
	readerExited := make(chan struct{})
	go func() {
		defer close(readerExited)
		buf := make([]byte, 4096)
		for {
			n, err := ptmx.read(probeCtx, buf)
			if n > 0 {
				terminal.Write(buf[:n])
			}
			if err != nil {
				readDone <- err
				return
			}
		}
	}()

	defer func() {
		cancel()
		if err := ptmx.Close(); err != nil {
			slog.Warn("claudecode: close usage probe pseudo-terminal", "error", err)
		}
		waitClaudeUsageProbeCleanup(ptmx, processDone, readerExited, claudeUsageCleanupWait)
	}()

	ticker := time.NewTicker(claudeUsagePollInterval)
	defer ticker.Stop()

	var (
		state        claudeUsageProbeState
		lastScreen   string
		lastChange   = time.Now()
		bestScreen   string // latest screen with the most parseable usage blocks
		bestComplete bool   // bestScreen has both the session and weekly blocks
	)

	finish := func(readErr error) (string, error) {
		// The CLI can draw its final panel or error and exit between ticks.
		screen := normalizeClaudeUsageText(terminal.String())
		if blocks := claudeUsageBlocks(screen); blocks == 2 || (blocks > 0 && !bestComplete) {
			return screen, nil
		}
		if bestScreen != "" {
			// Report whatever usage blocks were seen rather than failing.
			return bestScreen, nil
		}
		if screenErr := detectClaudeUsageOutputError(screen, stderr.String()); screenErr != nil {
			return "", screenErr
		}
		if err := probeCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return "", fmt.Errorf("claudecode: timed out waiting for Claude Code /usage panel: %w", err)
			}
			return "", fmt.Errorf("claudecode: Claude Code /usage probe canceled: %w", err)
		}
		if !isClaudeUsagePTYClosed(readErr) {
			return "", fmt.Errorf("claudecode: read Claude Code /usage output: %w", readErr)
		}
		select {
		case <-processDone:
			if waitErr != nil {
				return "", fmt.Errorf("claudecode: Claude Code exited before /usage rendered: %w", waitErr)
			}
			return "", fmt.Errorf("claudecode: Claude Code exited before /usage rendered")
		default:
			return "", fmt.Errorf("claudecode: Claude Code closed its terminal before /usage rendered")
		}
	}

	for {
		select {
		case <-probeCtx.Done():
			return finish(nil)
		case err := <-readDone:
			if isClaudeUsagePTYClosed(err) {
				// Wait briefly for the exit status and stderr copier. A process
				// can close its terminal without exiting, so do not wait forever.
				select {
				case <-processDone:
				case <-probeCtx.Done():
				case <-time.After(claudeUsageStderrDrain):
				}
			}
			return finish(err)
		case <-processDone:
			// Wait for the PTY reader to collect the final frame, but do not
			// wait indefinitely if another process inherited the slave.
			select {
			case err := <-readDone:
				return finish(err)
			case <-probeCtx.Done():
				return finish(nil)
			case <-time.After(claudeUsageStderrDrain):
				return finish(io.EOF)
			}
		case <-ticker.C:
			screen := normalizeClaudeUsageText(terminal.String())
			if screen != lastScreen {
				lastScreen = screen
				lastChange = time.Now()
			}
			if blocks := claudeUsageBlocks(lastScreen); blocks == 2 || (blocks > 0 && !bestComplete) {
				bestScreen, bestComplete = lastScreen, blocks == 2
			}
			if screenErr := detectClaudeUsageOutputError(lastScreen, stderr.String()); screenErr != nil {
				return "", screenErr
			}
			stableFor := time.Since(lastChange)
			if bestScreen != "" && (stableFor >= claudeUsagePartialStableFor ||
				(bestComplete && stableFor >= claudeUsageStableFor)) {
				return bestScreen, nil
			}
			// The first frame can be visible before Claude starts accepting input.
			if time.Since(lastChange) < claudeUsageActionGap {
				continue
			}
			if action := nextClaudeUsageProbeAction(lastScreen, &state, time.Now()); action != "" {
				if err := ptmx.write(probeCtx, []byte(action)); err != nil && !isClaudeUsagePTYClosed(err) {
					if probeCtx.Err() != nil {
						return finish(nil)
					}
					return "", fmt.Errorf("claudecode: write Claude Code /usage probe input: %w", err)
				}
			}
		}
	}
}

// waitClaudeUsageProbeCleanup waits for the probe process and PTY reader after
// the context is canceled and the PTY is closed. Each wait is bounded: if the
// process has not exited in time its group is force-killed, and if it still
// has not been reaped after a second wait the goroutines are left behind
// rather than blocking the caller. It reports whether both finished.
func waitClaudeUsageProbeCleanup(p claudeUsagePTY, processDone, readerExited <-chan struct{}, grace time.Duration) bool {
	bothDone := func(timer <-chan time.Time) bool {
		for processDone != nil || readerExited != nil {
			select {
			case <-processDone:
				processDone = nil
			case <-readerExited:
				readerExited = nil
			case <-timer:
				return false
			}
		}
		return true
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	if bothDone(timer.C) {
		return true
	}
	if processDone != nil {
		slog.Warn("claudecode: usage probe did not exit after its terminal closed; killing it")
		p.kill()
	}
	timer.Reset(grace)
	if bothDone(timer.C) {
		return true
	}
	slog.Warn("claudecode: usage probe cleanup timed out",
		"process_exited", processDone == nil, "reader_exited", readerExited == nil)
	return false
}

// removeClaudeUsageWorkDir removes the probe's temp dir and logs a failure,
// so a leaked directory is visible.
//
// One try is enough on Unix. Windows cannot remove a directory that a process
// still uses as its working directory, and a killed process releases it only
// some time after the kill returns, so the removal is retried there.
func removeClaudeUsageWorkDir(dir string) {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = claudeUsageWorkDirRemoveAttempts
	}
	if err := removeAllWithRetry(dir, os.RemoveAll, attempts, claudeUsageWorkDirRemoveDelay); err != nil {
		slog.Warn("claudecode: remove usage probe temp dir", "dir", dir, "error", err)
	}
}

// removeAllWithRetry calls remove(path) up to attempts times and returns the
// last error. It sleeps between tries, starting at delay and doubling.
func removeAllWithRetry(path string, remove func(string) error, attempts int, delay time.Duration) error {
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			time.Sleep(delay)
			delay *= 2
		}
		if err = remove(path); err == nil {
			return nil
		}
	}
	return err
}

func isClaudeUsagePTYClosed(err error) bool {
	// On Linux a PTY master reports EIO after the last slave closes.
	return errors.Is(err, syscall.EIO) || errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed)
}

func (a *Agent) usageProbeEnv() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.runtimeEnvLocked()
}

func nextClaudeUsageProbeAction(screen string, state *claudeUsageProbeState, now time.Time) string {
	if now.Sub(state.lastActionAt) < claudeUsageActionGap {
		return ""
	}

	lower := strings.ToLower(screen)
	if isClaudeUsageTrustPrompt(lower) {
		// Trust only the empty temporary directory created by the probe.
		// Act only once: a repeated Enter can land in the next input prompt.
		if state.trustConfirmed || !strings.Contains(lower, "yes, i trust this folder") {
			return ""
		}
		for _, line := range strings.Split(lower, "\n") {
			switch strings.TrimSpace(line) {
			case "❯ no, exit":
				state.trustConfirmed = true
				state.lastActionAt = now
				return "\x1b[B\r"
			case "❯ yes, i trust this folder":
				state.trustConfirmed = true
				state.lastActionAt = now
				return "\r"
			}
		}
		return ""
	}

	if action := promptActionForScreen(lower); action != "" && state.promptResponses < 6 {
		state.promptResponses++
		state.lastActionAt = now
		return action
	}

	if state.usageSubmitted || claudeUsageBlocks(screen) > 0 {
		return ""
	}
	for _, line := range strings.Split(screen, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case !state.usageTyped && (line == "❯" || claudeUsageSuggestionRe.MatchString(line)):
			// The empty composer may show a quoted Try placeholder.
			state.usageTyped = true
			state.lastActionAt = now
			return "/usage"
		case state.usageTyped && line == "❯ /usage":
			// Wait for the command to be rendered before pressing Enter.
			// Pasting both together can dispatch /usage as a model prompt.
			state.usageSubmitted = true
			return "\r"
		}
	}
	return ""
}

func promptActionForScreen(lower string) string {
	if (strings.Contains(lower, "telemetry") || strings.Contains(lower, "help improve") || strings.Contains(lower, "usage data")) &&
		(strings.Contains(lower, "2. no") || strings.Contains(lower, "2. disable") || strings.Contains(lower, "2. don't")) {
		return "\x1b[B\r"
	}
	if strings.Contains(lower, "enter to confirm") && claudeUsageBlocks(lower) == 0 {
		return "\r"
	}
	return ""
}

func isClaudeUsageTrustPrompt(lower string) bool {
	return strings.Contains(lower, "quick safety check") || strings.Contains(lower, "yes, i trust this folder")
}

// claudeUsageBlocks reports how many of the session and weekly blocks on the
// screen parse: 2 means the panel is complete, 1 means it can be reported
// partially, 0 means no usage panel is visible yet.
func claudeUsageBlocks(screen string) int {
	if !claudeUsagePercentRe.MatchString(screen) {
		return 0
	}
	lines := strings.Split(screen, "\n")
	now := time.Now()
	blocks := 0
	for _, w := range claudeUsageWindowSpecs {
		if _, err := parseClaudeUsageWindow(lines, w, now); err == nil {
			blocks++
		}
	}
	return blocks
}

// claudeUsageWindowSpec describes one usage block of the /usage panel.
type claudeUsageWindowSpec struct {
	name          string
	windowSeconds int
	// variants are header lines known to start this block, preferred over a
	// prefix match so that e.g. "Current week (all models)" wins over a
	// model-scoped weekly block rendered above it.
	variants []string
	// excluded rejects prefix matches that name a narrower block.
	excluded func(suffix string) bool
}

var claudeUsageWindowSpecs = []claudeUsageWindowSpec{
	{
		name:          "Current session",
		windowSeconds: claudeUsageSessionWindowSeconds,
		variants:      []string{"current session", "current session (all models)"},
	},
	{
		name:          "Current week",
		windowSeconds: claudeUsageWeekWindowSeconds,
		variants:      []string{"current week", "current week (all models)"},
		excluded:      isClaudeUsageModelScopedSuffix,
	},
}

// isClaudeUsageModelScopedSuffix reports whether a header suffix such as
// "(Sonnet only)" or "(Opus)" names a single-model limit rather than the
// account-wide one.
func isClaudeUsageModelScopedSuffix(suffix string) bool {
	for _, word := range []string{"only", "sonnet", "opus", "haiku"} {
		if strings.Contains(suffix, word) {
			return true
		}
	}
	return false
}

// findClaudeUsageHeader returns the line index that starts the block, or -1.
// Known variants win; otherwise the first line that starts with the block
// name at a word boundary is accepted, unless the spec excludes its suffix.
func findClaudeUsageHeader(lines []string, w claudeUsageWindowSpec) int {
	prefix := strings.ToLower(w.name)
	fallback := -1
	for i, line := range lines {
		lower := strings.ToLower(strings.TrimSpace(line))
		for _, v := range w.variants {
			if lower == v {
				return i
			}
		}
		if fallback >= 0 || !strings.HasPrefix(lower, prefix) {
			continue
		}
		suffix := strings.TrimSpace(lower[len(prefix):])
		if next, _ := utf8.DecodeRuneInString(lower[len(prefix):]); unicode.IsLetter(next) || unicode.IsDigit(next) {
			// "current sessions" is not the "current session" block.
			continue
		}
		if claudeUsagePercentRe.MatchString(suffix) {
			// A header and its bar drawn on one line is not a header line.
			continue
		}
		if w.excluded != nil && w.excluded(suffix) {
			continue
		}
		fallback = i
	}
	return fallback
}

func normalizeClaudeUsageText(raw string) string {
	raw = strings.ReplaceAll(raw, "\r", "\n")
	lines := strings.Split(raw, "\n")

	out := make([]string, 0, len(lines))
	lastBlank := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if !lastBlank {
				out = append(out, "")
				lastBlank = true
			}
			continue
		}
		line = claudeUsageWhitespaceRe.ReplaceAllString(line, " ")
		if claudeUsageRuleLineRe.MatchString(line) {
			continue
		}
		out = append(out, line)
		lastBlank = false
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

func parseClaudeUsageReport(text string, now time.Time) (*core.UsageReport, error) {
	text = normalizeClaudeUsageText(text)
	if text == "" {
		return nil, fmt.Errorf("claudecode: Claude Code /usage produced empty output")
	}
	if err := detectClaudeUsageOutputError(text, ""); err != nil {
		return nil, err
	}

	report := &core.UsageReport{
		Provider: "claudecode",
	}

	lines := strings.Split(text, "\n")
	var (
		windows  []core.UsageWindow
		firstErr error
	)
	for _, w := range claudeUsageWindowSpecs {
		window, err := parseClaudeUsageWindow(lines, w, now)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		windows = append(windows, window)
	}
	if len(windows) == 0 {
		return nil, firstErr
	}
	if firstErr != nil {
		// Degrade to the block that parsed instead of failing the whole report.
		slog.Warn("claudecode: Claude Code /usage panel parsed partially", "error", firstErr)
	}

	report.Buckets = []core.UsageBucket{{
		Name:    "Usage",
		Allowed: true,
		Windows: windows,
	}}
	return report, nil
}

func parseClaudeUsageWindow(lines []string, w claudeUsageWindowSpec, now time.Time) (core.UsageWindow, error) {
	header, windowSeconds := w.name, w.windowSeconds
	start := findClaudeUsageHeader(lines, w)
	if start < 0 {
		return core.UsageWindow{}, fmt.Errorf("claudecode: missing %s block in Claude Code /usage output", header)
	}

	var (
		usedPercent *int
		resetRaw    string
	)
	for i := start + 1; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "current ") || strings.HasPrefix(lower, "extra usage") {
			break
		}
		if usedPercent == nil {
			if m := claudeUsagePercentRe.FindStringSubmatch(line); len(m) == 2 {
				v, _ := strconv.Atoi(m[1])
				if v > 100 {
					return core.UsageWindow{}, fmt.Errorf("claudecode: invalid usage percentage in %s block", header)
				}
				usedPercent = &v
				continue
			}
		}
		if resetRaw == "" {
			if m := claudeUsageResetLineRe.FindStringSubmatch(line); len(m) == 2 {
				resetRaw = strings.TrimSpace(m[1])
			}
		}
	}

	if usedPercent == nil {
		return core.UsageWindow{}, fmt.Errorf("claudecode: missing usage percentage in %s block", header)
	}

	window := core.UsageWindow{
		Name:          header,
		UsedPercent:   *usedPercent,
		WindowSeconds: windowSeconds,
	}

	if resetRaw != "" {
		resetAt, err := parseClaudeUsageResetTime(resetRaw, now)
		if err == nil {
			resetAfter := int(resetAt.Sub(now).Round(time.Second).Seconds())
			if resetAfter < 0 {
				resetAfter = 0
			}
			window.ResetAfterSeconds = resetAfter
			window.ResetAtUnix = resetAt.Unix()
		}
	}

	return window, nil
}

func parseClaudeUsageResetTime(raw string, now time.Time) (time.Time, error) {
	label := strings.TrimSpace(raw)
	loc := now.Location()
	if m := claudeUsageParenTZRe.FindStringSubmatch(label); len(m) == 3 {
		label = strings.TrimSpace(m[1])
		tzName := strings.TrimSpace(m[2])
		tzLoc, err := time.LoadLocation(tzName)
		if err != nil {
			return time.Time{}, fmt.Errorf("unknown timezone %q", tzName)
		}
		loc = tzLoc
	}

	nowInLoc := now.In(loc)
	for _, layout := range []string{"3:04pm", "3pm"} {
		parsed, err := time.ParseInLocation(layout, label, loc)
		if err != nil {
			continue
		}
		resetAt := time.Date(nowInLoc.Year(), nowInLoc.Month(), nowInLoc.Day(), parsed.Hour(), parsed.Minute(), 0, 0, loc)
		if !resetAt.After(nowInLoc) {
			resetAt = resetAt.Add(24 * time.Hour)
		}
		return resetAt, nil
	}

	for _, layout := range []string{"Jan 2, 3:04pm", "Jan 2, 3pm"} {
		parsed, err := time.ParseInLocation(layout, label, loc)
		if err != nil {
			continue
		}
		resetAt := time.Date(nowInLoc.Year(), parsed.Month(), parsed.Day(), parsed.Hour(), parsed.Minute(), 0, 0, loc)
		if !resetAt.After(nowInLoc) {
			resetAt = resetAt.AddDate(1, 0, 0)
		}
		return resetAt, nil
	}

	return time.Time{}, fmt.Errorf("unsupported reset time (chars=%d)", len([]rune(raw)))
}

func detectClaudeUsageOutputError(screen, stderr string) error {
	joined := strings.ToLower(strings.TrimSpace(screen + "\n" + stderr))
	switch {
	case joined == "":
		return nil
	case strings.Contains(joined, "unknown command") && strings.Contains(joined, "/usage"):
		return fmt.Errorf("claudecode: this Claude Code version does not support /usage; please upgrade Claude Code")
	case strings.Contains(joined, "auth login") || strings.Contains(joined, "not logged in") || strings.Contains(joined, "sign in") || strings.Contains(joined, "select login method"):
		return fmt.Errorf("claudecode: Claude Code is not logged in for /usage; run `claude auth login`")
	case strings.Contains(joined, "this folder isn't trusted"):
		return fmt.Errorf("claudecode: Claude Code didn't start because the probe folder isn't trusted")
	case strings.Contains(joined, "usage page is rate limited"), strings.Contains(joined, "usage endpoint is rate limited"):
		return fmt.Errorf("claudecode: Claude Code /usage is rate limited; try again later")
	case strings.Contains(joined, "/usage") && (strings.Contains(joined, "not available") || strings.Contains(joined, "not supported") || strings.Contains(joined, "subscription")):
		return fmt.Errorf("claudecode: current Claude account does not support /usage")
	case strings.Contains(joined, "failed to load usage data") && !claudeUsagePercentRe.MatchString(joined):
		// Claude Code's own usage request failed and the panel shows an error
		// instead of the usage bars, which will not appear on this screen.
		return fmt.Errorf("claudecode: Claude Code could not load usage data (its /usage panel shows \"Failed to load usage data\")")
	default:
		return nil
	}
}

type claudeUsageEscape uint8

const (
	claudeUsageText claudeUsageEscape = iota
	claudeUsageEscapeLead
	claudeUsageCSI
	claudeUsageOSC
	claudeUsageOSCEscape
)

type claudeUsageTerminal struct {
	mu    sync.RWMutex
	lines [][]rune
	row   int
	col   int

	// width and height are zero unless the terminal emulates a fixed-size
	// screen (see newClaudeUsageScreenTerminal); wrapPending is only used then.
	width       int
	height      int
	wrapPending bool

	escape      claudeUsageEscape
	csi         [128]byte
	csiLen      int
	utf8Tail    [utf8.UTFMax]byte
	utf8TailLen int
}

func newClaudeUsageTerminal() *claudeUsageTerminal {
	return &claudeUsageTerminal{
		lines: [][]rune{nil},
	}
}

func (t *claudeUsageTerminal) Write(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.utf8TailLen > 0 {
		p = append(t.utf8Tail[:t.utf8TailLen:t.utf8TailLen], p...)
		t.utf8TailLen = 0
	}
	for i := 0; i < len(p); {
		if t.escape != claudeUsageText {
			t.consumeEscapeByte(p[i])
			i++
			continue
		}
		switch p[i] {
		case 0x1b:
			t.escape = claudeUsageEscapeLead
			i++
		case '\r':
			t.col = 0
			t.wrapPending = false
			i++
		case '\n':
			t.lineFeed()
			i++
		case '\b':
			if t.col > 0 {
				t.col--
			}
			t.wrapPending = false
			i++
		case '\t':
			advance := 4 - (t.col % 4)
			for j := 0; j < advance; j++ {
				t.writeRune(' ')
			}
			i++
		default:
			if p[i] < 0x20 || p[i] == 0x7f {
				i++
				continue
			}
			if !utf8.FullRune(p[i:]) {
				t.utf8TailLen = copy(t.utf8Tail[:], p[i:])
				return
			}
			r, size := utf8.DecodeRune(p[i:])
			if r == utf8.RuneError && size == 1 {
				i++
				continue
			}
			t.writeRune(r)
			i += size
		}
	}
}

func (t *claudeUsageTerminal) String() string {
	t.mu.RLock()
	defer t.mu.RUnlock()

	lines := make([]string, 0, len(t.lines))
	for _, line := range t.lines {
		lines = append(lines, strings.TrimRight(string(line), " "))
	}
	return strings.Join(lines, "\n")
}

// A PTY read can split ESC, its arguments, or the OSC terminator. Store only
// bounded CSI parameters; OSC contents never become visible screen text.
func (t *claudeUsageTerminal) consumeEscapeByte(b byte) {
	switch t.escape {
	case claudeUsageEscapeLead:
		switch b {
		case '[':
			t.escape, t.csiLen = claudeUsageCSI, 0
		case ']':
			t.escape = claudeUsageOSC
		case 0x1b:
		default:
			t.escape = claudeUsageText
		}
	case claudeUsageCSI:
		switch {
		case b >= '@' && b <= '~':
			if t.csiLen < len(t.csi) {
				t.applyCSI(string(t.csi[:t.csiLen]), b)
			}
			t.escape = claudeUsageText
		case b == 0x1b:
			t.escape = claudeUsageEscapeLead
		case t.csiLen < len(t.csi):
			t.csi[t.csiLen] = b
			t.csiLen++
		}
	case claudeUsageOSC:
		switch b {
		case '\a':
			t.escape = claudeUsageText
		case 0x1b:
			t.escape = claudeUsageOSCEscape
		}
	case claudeUsageOSCEscape:
		switch b {
		case '\\', '\a':
			t.escape = claudeUsageText
		case 0x1b:
		default:
			t.escape = claudeUsageOSC
		}
	}
}

func (t *claudeUsageTerminal) applyCSI(params string, final byte) {
	if csiCancelsPendingWrap(final) {
		t.wrapPending = false
	}
	defer t.clampCursorToScreen()

	switch final {
	case 'A', 'B', 'C', 'D':
		n := parseCSIInt(params, 1)
		switch final {
		case 'A':
			t.row -= n
			if t.row < 0 {
				t.row = 0
			}
		case 'B':
			t.row += n
			t.ensureRow(t.row)
		case 'C':
			t.col += n
		case 'D':
			t.col -= n
			if t.col < 0 {
				t.col = 0
			}
		}
	case 'G':
		// Claude's renderer uses horizontal absolute positioning instead of
		// emitting spaces between words, including in the trust and usage panels.
		t.col = parseCSIInt(params, 1) - 1
	case 'H', 'f':
		row, col := parseCSICursor(params)
		if row < 0 {
			row = 0
		}
		if col < 0 {
			col = 0
		}
		t.row, t.col = row, col
		t.ensureRow(t.row)
	case 'J':
		if params == "2" || params == "" {
			t.lines = [][]rune{nil}
			t.row, t.col = 0, 0
		}
	case 'K':
		t.ensureRow(t.row)
		switch params {
		case "", "0":
			if t.col < len(t.lines[t.row]) {
				t.lines[t.row] = t.lines[t.row][:t.col]
			}
		case "2":
			t.lines[t.row] = nil
			t.col = 0
		}
	case 'X':
		t.eraseScreenChars(parseCSIInt(params, 1))
	case 'd':
		t.setScreenRow(parseCSIInt(params, 1) - 1)
	default:
	}
}

func (t *claudeUsageTerminal) writeRune(r rune) {
	if t.width > 0 {
		t.writeScreenRune(r)
		return
	}
	if t.row >= maxTerminalRows || t.col >= maxTerminalCols {
		return
	}
	t.ensureCell(t.row, t.col)
	if t.row < len(t.lines) && t.col < len(t.lines[t.row]) {
		t.lines[t.row][t.col] = r
	}
	t.col++
}

const maxTerminalRows = 500
const maxTerminalCols = 500

func (t *claudeUsageTerminal) ensureRow(row int) {
	if row >= maxTerminalRows || (t.height > 0 && row >= t.height) {
		return
	}
	for len(t.lines) <= row {
		t.lines = append(t.lines, nil)
	}
}

func (t *claudeUsageTerminal) ensureCell(row, col int) {
	if row >= maxTerminalRows || col >= maxTerminalCols {
		return
	}
	t.ensureRow(row)
	for len(t.lines[row]) <= col {
		t.lines[row] = append(t.lines[row], ' ')
	}
}

func parseCSIInt(raw string, fallback int) int {
	raw = strings.TrimPrefix(raw, "?")
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func parseCSICursor(raw string) (int, int) {
	raw = strings.TrimPrefix(raw, "?")
	if raw == "" {
		return 0, 0
	}
	parts := strings.Split(raw, ";")
	row := parseCSIInt(parts[0], 1) - 1
	col := 0
	if len(parts) > 1 {
		col = parseCSIInt(parts[1], 1) - 1
	}
	return row, col
}
