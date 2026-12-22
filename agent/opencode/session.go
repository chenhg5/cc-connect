package opencode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

// opencodeSession manages multi-turn conversations with the OpenCode CLI.
// Each Send() launches a new `opencode run --format json` process
// with --session for conversation continuity.
type opencodeSession struct {
	cmd                string
	extraArgs          []string // extra args from cmd, prepended before opencode args
	workDir            string
	model              string
	variant            string // --variant; set by the agent before the first Send
	mode               string
	agentName          string
	extraEnv           []string
	events             chan core.Event
	chatID             atomic.Value // stores string — OpenCode session ID
	ctx                context.Context
	cancel             context.CancelFunc
	wg                 sync.WaitGroup
	turnMu             sync.Mutex // held from Send through the matching readLoop exit
	launchMu           sync.Mutex // excludes Close while cmd.Start and wg.Add run
	permissionFlagOnce sync.Once
	permissionFlag     string
	closeOnce          sync.Once // concurrent Close calls share one shutdown
	alive              atomic.Bool
	expectingContinue  atomic.Bool // true when compaction_continue received, waiting for next step
	resultSent         atomic.Bool // true when EventResult has been sent for this turn
	errorSent          atomic.Bool // true when an explicit agent error has been sent for this turn
	textSent           atomic.Bool // true when this turn streamed visible answer text
	prepareMu          sync.Mutex
	prepared           bool // true once the resumed session's question permission is settled (applied or given up)
	prepareAttempts    int  // preparation attempts made so far; guarded by prepareMu, like prepared
	usageMu            sync.Mutex
	lastUsage          *core.ContextUsage // most recent step-finish usage, see GetContextUsage
	textPartsMu        sync.Mutex
	seenTextParts      map[string]struct{} // completed text part IDs already emitted, to suppress replays
	dedupeTextParts    bool                // run transport dedupes part IDs; server transport tracks tails itself
}

func newOpencodeSession(ctx context.Context, cmd string, extraArgs []string, workDir, model, mode, agentName, resumeID string, extraEnv []string) (*opencodeSession, error) {
	sessionCtx, cancel := context.WithCancel(ctx)

	s := &opencodeSession{
		cmd:             cmd,
		extraArgs:       extraArgs,
		workDir:         workDir,
		model:           model,
		mode:            mode,
		agentName:       agentName,
		extraEnv:        extraEnv,
		events:          make(chan core.Event, 64),
		seenTextParts:   make(map[string]struct{}),
		dedupeTextParts: true,
		ctx:             sessionCtx,
		cancel:          cancel,
	}
	s.alive.Store(true)

	if resumeID != "" && resumeID != core.ContinueSession {
		s.chatID.Store(resumeID)
	}

	return s, nil
}

func (s *opencodeSession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	// The turn flags and event stream belong to one subprocess at a time.
	// A later Send can otherwise reset textSent before the previous readLoop
	// checks it, turning a successful turn into a permanent session close.
	s.turnMu.Lock()
	started := false
	defer func() {
		if !started {
			s.turnMu.Unlock()
		}
	}()
	// Best effort: a failed preparation is logged and the turn goes on.
	chatID := s.CurrentSessionID()
	isResume := chatID != ""
	s.prepareHeadlessSession(chatID, isResume)

	if len(files) > 0 {
		filePaths := core.SaveFilesToDisk(s.workDir, messageID, files)
		prompt = core.AppendFileRefs(prompt, filePaths)
	}
	prompt, imagePaths, err := s.stageImages(prompt, images)
	if err != nil {
		return err
	}
	if !s.alive.Load() {
		return fmt.Errorf("session is closed")
	}

	s.resultSent.Store(false)
	s.errorSent.Store(false)
	s.textSent.Store(false)
	// Each Send launches a fresh run whose stream only replays its own parts,
	// so drop the previous turn's IDs instead of growing the set forever.
	s.textPartsMu.Lock()
	s.seenTextParts = make(map[string]struct{})
	s.textPartsMu.Unlock()
	s.expectingContinue.Store(false)

	args := s.buildRunArgs(prompt, imagePaths, chatID)

	slog.Debug("opencodeSession: launching", "resume", isResume, "args", core.RedactArgs(args))

	cmd := exec.CommandContext(s.ctx, s.cmd, args...)
	cmd.Dir = s.workDir
	// Bound how long cmd.Wait() may wait for the I/O goroutines. os/exec
	// copies the child's stderr into a buffer from its own goroutine, and
	// that goroutine only ends when the stderr pipe reaches EOF — a
	// descendant holding the pipe open would block the turn forever now
	// that readLoop waits for the process before delivering the result.
	// Same setting as the gemini/kimi/antigravity adapters.
	cmd.WaitDelay = 1 * time.Second
	cmd.Env = opencodeRunEnv(s.workDir, s.extraEnv)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("opencodeSession: stdout pipe: %w", err)
	}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	cmd.Stdin = strings.NewReader(prompt)

	s.launchMu.Lock()
	if !s.alive.Load() {
		s.launchMu.Unlock()
		return fmt.Errorf("session is closed")
	}
	if err := cmd.Start(); err != nil {
		s.launchMu.Unlock()
		return fmt.Errorf("opencodeSession: start: %w", err)
	}

	s.wg.Add(1)
	s.launchMu.Unlock()
	started = true
	go s.readLoop(cmd, stdout, &stderrBuf)

	return nil
}

// opencodeRunEnv builds the environment for `opencode run`. opencode takes its
// project directory from $PWD rather than the process cwd, and os/exec only
// syncs PWD with cmd.Dir when cmd.Env is nil. Without the override, `run`
// (which gets no --dir) would work in cc-connect's own directory instead of
// the session's work dir.
func opencodeRunEnv(workDir string, extraEnv []string) []string {
	env := os.Environ()
	if len(extraEnv) > 0 {
		env = core.MergeEnv(env, extraEnv)
	}
	if workDir != "" {
		pwd := workDir
		if abs, err := filepath.Abs(pwd); err == nil {
			pwd = abs
		}
		env = core.MergeEnv(env, []string{"PWD=" + pwd})
	}
	return env
}

// maxHeadlessPrepareAttempts bounds how often one opencodeSession tries to
// prepare a resumed session. A single attempt can take up to about a minute
// (server start plus the API calls), so a failed preparation gets exactly one
// more chance on a later Send, which covers a one-off hiccup, and is then
// given up for good instead of delaying every following message.
const maxHeadlessPrepareAttempts = 2

// The preparation runs in front of the turn it prepares, so its worst case is
// a delay the user sees on the first message of a resumed session. A loopback
// server that was just started is healthy in well under a second, so these
// stay small; together they bound one attempt to maxHeadlessPrepareDelay.
const (
	openCodeServerStartTimeout       = 8 * time.Second
	headlessPermissionRequestTimeout = 7 * time.Second
	maxHeadlessPrepareDelay          = openCodeServerStartTimeout + headlessPermissionRequestTimeout
)

var (
	// errOpenCodeServerStart marks a preparation failure where the temporary
	// `opencode serve` could not be started at all.
	errOpenCodeServerStart = errors.New("temporary opencode server did not start")
	// errQuestionDenyUnsupported marks a preparation that cannot work against
	// this OpenCode build (unknown route, rejected payload, unknown permission
	// shape). Retrying would not help.
	errQuestionDenyUnsupported = errors.New("session permission API not supported")
)

// prepareHeadlessSession makes sure a resumed OpenCode session cannot call the
// interactive `question` tool. It is best effort and never fails the turn: if
// the deny cannot be applied the message is still sent, which is the behavior
// cc-connect had before this check existed (the turn can only hang if the
// model really calls the tool).
//
// It runs until it succeeds or is given up: an unsupported OpenCode build is
// given up immediately, any other failure after maxHeadlessPrepareAttempts.
//
// New sessions need no preparation: OPENCODE_PERMISSION (see
// withHeadlessQuestionDenied) already denies the tool. A resumed session can
// carry its own persisted permission rules, which OpenCode evaluates after the
// config-level ones, so those are checked through the OpenCode server API.
func (s *opencodeSession) prepareHeadlessSession(sessionID string, resume bool) {
	s.prepareMu.Lock()
	defer s.prepareMu.Unlock()
	if s.prepared {
		return
	}
	if !resume {
		s.prepared = true
		return
	}

	s.prepareAttempts++
	err := s.denyHeadlessSessionQuestion(sessionID)
	if err == nil {
		s.prepared = true
		return
	}

	const consequence = "sending the message anyway; the turn can hang if the model calls the question tool"
	if errors.Is(err, errQuestionDenyUnsupported) {
		s.prepared = true
		slog.Warn("opencode: this OpenCode build does not support denying the question tool on a resumed session; "+consequence,
			"session", sessionID, "err", err)
		return
	}

	willRetry := s.prepareAttempts < maxHeadlessPrepareAttempts
	if !willRetry {
		s.prepared = true
	}
	if errors.Is(err, errOpenCodeServerStart) {
		slog.Warn("opencode: temporary `opencode serve` did not start, question tool not denied on the resumed session; "+consequence,
			"session", sessionID, "attempt", s.prepareAttempts, "will_retry", willRetry, "err", err)
		return
	}
	slog.Warn("opencode: question deny could not be applied to the resumed session; "+consequence,
		"session", sessionID, "attempt", s.prepareAttempts, "will_retry", willRetry, "err", err)
}

// denyHeadlessSessionQuestion reads the persisted permission rules of an
// existing OpenCode session through a temporary loopback `opencode serve` and,
// unless the last rule matching the question tool is already a wildcard deny,
// appends one. Unrelated rules are left untouched.
//
// Errors wrap errOpenCodeServerStart when the server never came up and
// errQuestionDenyUnsupported when this OpenCode build does not offer the
// session permission API in a form we understand; anything else is a failure
// that may be transient.
func (s *opencodeSession) denyHeadlessSessionQuestion(sessionID string) error {
	const maxSessionResponseBytes = 8 << 20

	env := core.MergeEnv(os.Environ(), s.extraEnv)
	baseURL, stopServer, err := startOpenCodeServer(s.ctx, s.cmd, s.extraArgs, s.workDir, env)
	if err != nil {
		return fmt.Errorf("%w: %w", errOpenCodeServerStart, err)
	}
	defer stopServer()

	endpoint, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("opencode: parse session server URL: %w", err)
	}
	endpoint.Path = "/session/" + url.PathEscape(sessionID)
	query := endpoint.Query()
	query.Set("directory", s.workDir)
	endpoint.RawQuery = query.Encode()

	requestCtx, cancelRequest := context.WithTimeout(s.ctx, headlessPermissionRequestTimeout)
	defer cancelRequest()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("opencode: create session permission request: %w", err)
	}
	setOpenCodeServerAuth(req, env)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("opencode: get resumed session permissions: %w", err)
	}
	responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSessionResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("opencode: read resumed session permissions: %w", readErr)
	}
	if len(responseBody) > maxSessionResponseBytes {
		return fmt.Errorf("opencode: resumed session response exceeds %d bytes", maxSessionResponseBytes)
	}
	if err := openCodeSessionStatusError("get resumed session permissions", resp, responseBody); err != nil {
		return err
	}

	var sessionInfo struct {
		Permission json.RawMessage `json:"permission"`
	}
	if err := json.Unmarshal(responseBody, &sessionInfo); err != nil {
		// A 2xx answer that is not a session object (for example a web UI
		// fallback page) means the route is not the API we expect.
		return fmt.Errorf("%w: decode resumed session: %w", errQuestionDenyUnsupported, err)
	}
	denied, err := sessionQuestionDenied(sessionInfo.Permission)
	if err != nil {
		return err
	}
	if denied {
		return nil
	}

	denyRule := map[string]any{
		"permission": "question",
		"pattern":    "*",
		"action":     "deny",
	}
	body, err := json.Marshal(map[string]any{"permission": []map[string]any{denyRule}})
	if err != nil {
		return fmt.Errorf("opencode: encode resumed session permissions: %w", err)
	}
	req, err = http.NewRequestWithContext(requestCtx, http.MethodPatch, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("opencode: create session permission update: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	setOpenCodeServerAuth(req, env)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("opencode: update resumed session permissions: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	responseBody, _ = io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	return openCodeSessionStatusError("update resumed session permissions", resp, responseBody)
}

// openCodeSessionStatusError turns a non-2xx answer of the session API into an
// error. 400, 404, 405 and 422 mean this OpenCode build does not offer the
// route or rejects the payload, which no retry will fix, so they wrap
// errQuestionDenyUnsupported. Every other status (auth, timeout, rate limit,
// 5xx) may be transient.
func openCodeSessionStatusError(action string, resp *http.Response, body []byte) error {
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return nil
	}
	detail := truncate(strings.TrimSpace(string(body)), 300)
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusUnprocessableEntity:
		return fmt.Errorf("%w: %s returned %s: %s", errQuestionDenyUnsupported, action, resp.Status, detail)
	}
	return fmt.Errorf("opencode: %s returned %s: %s", action, resp.Status, detail)
}

// sessionQuestionDenied reports whether the `permission` value of an OpenCode
// session already denies the question tool.
//
// The value is an array of {permission, pattern, action} rules. It may also be
// absent or null: a session without rules of its own, or an older build that
// has no such field. Both count as "not denied". OpenCode applies the last
// matching rule, so only the final rule that targets the question tool (or
// every tool) decides the outcome. Any other shape wraps
// errQuestionDenyUnsupported.
func sessionQuestionDenied(raw json.RawMessage) (bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false, nil
	}
	var rules []map[string]any
	if err := json.Unmarshal(trimmed, &rules); err != nil {
		return false, fmt.Errorf("%w: unexpected session permission value %s", errQuestionDenyUnsupported, truncate(string(trimmed), 80))
	}
	for i := len(rules) - 1; i >= 0; i-- {
		permission, _ := rules[i]["permission"].(string)
		if permission != "question" && permission != "*" {
			continue
		}
		pattern, _ := rules[i]["pattern"].(string)
		action, _ := rules[i]["action"].(string)
		return pattern == "*" && action == "deny", nil
	}
	return false, nil
}

// openCodeRevertRequestTimeout bounds the message-list and revert API calls
// made by RevertLatestUserMessage once the temporary server is up.
const openCodeRevertRequestTimeout = 30 * time.Second

// RevertLatestUserMessage reverts the latest real (non-synthetic) user message
// of the current OpenCode session, together with every message after it,
// through the temporary loopback server's native revert API. It is used by the
// engine's /retry command so a resend does not duplicate the turn in the
// agent-side context.
//
// It returns core.ErrNoRetryableMessage when there is no session or no user
// message to revert, and core.ErrRetryTurnHasTools when the reply to that
// message already called tools: reverting would roll back the conversation but
// not the tools' external side effects, and resending would repeat them.
// Unless the latest user message's non-synthetic text equals expectedText
// (ignoring surrounding whitespace), it returns core.ErrRetryTurnMismatch
// without reverting; a non-synthetic file part returns
// core.ErrRetryTurnHasAttachments.
// Only the latest retryMessageWindow messages are read. When none of them is
// a real user message, it returns core.ErrRetryTurnHasTools if any of them
// has a tool part, core.ErrRetryTurnTooLong if the window is full, and
// core.ErrNoRetryableMessage otherwise.
func (s *opencodeSession) RevertLatestUserMessage(expectedText string) error {
	const maxMessagesResponseBytes = 8 << 20

	sessionID := s.CurrentSessionID()
	if sessionID == "" {
		return core.ErrNoRetryableMessage
	}

	env := core.MergeEnv(os.Environ(), s.extraEnv)
	baseURL, stopServer, err := startOpenCodeServer(s.ctx, s.cmd, s.extraArgs, s.workDir, env)
	if err != nil {
		return fmt.Errorf("opencode: start revert server: %w", err)
	}
	defer stopServer()

	endpoint, err := url.Parse(baseURL)
	if err != nil {
		return fmt.Errorf("opencode: parse revert server URL: %w", err)
	}
	endpoint.Path = "/session/" + url.PathEscape(sessionID) + "/message"
	query := endpoint.Query()
	query.Set("directory", s.workDir)
	// OpenCode v1 (MessageV2.page) answers limit=N with the latest N
	// messages, ordered oldest to newest, so the search below walks the
	// window backwards from its newest entry.
	query.Set("limit", strconv.Itoa(retryMessageWindow))
	endpoint.RawQuery = query.Encode()

	requestCtx, cancelRequest := context.WithTimeout(s.ctx, openCodeRevertRequestTimeout)
	defer cancelRequest()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("opencode: create message list request: %w", err)
	}
	setOpenCodeServerAuth(req, env)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("opencode: list messages for retry: %w", err)
	}
	responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxMessagesResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("opencode: read messages for retry: %w", readErr)
	}
	if len(responseBody) > maxMessagesResponseBytes {
		return fmt.Errorf("opencode: message list exceeds %d bytes", maxMessagesResponseBytes)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("opencode: list messages for retry returned %s: %s", resp.Status, truncate(strings.TrimSpace(string(responseBody)), 300))
	}

	var messages []openCodeRetryMessage
	if err := json.Unmarshal(responseBody, &messages); err != nil {
		return fmt.Errorf("opencode: decode messages for retry: %w", err)
	}

	latestUser := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Info.Role != "user" {
			continue
		}
		// Skip user messages that OpenCode generated itself (every part is
		// synthetic, e.g. compaction continuations).
		synthetic := len(messages[i].Parts) > 0
		for _, part := range messages[i].Parts {
			if !part.Synthetic {
				synthetic = false
				break
			}
		}
		if !synthetic {
			latestUser = i
			break
		}
	}
	if latestUser < 0 {
		// No real user message in the window. If the window is full, the
		// latest turn is longer than the window: say so instead of
		// claiming there is nothing to retry. A tool part anywhere in it
		// still blocks the retry.
		if windowHasToolParts(messages) {
			return core.ErrRetryTurnHasTools
		}
		if len(messages) >= retryMessageWindow {
			return core.ErrRetryTurnTooLong
		}
		return core.ErrNoRetryableMessage
	}
	if messages[latestUser].Info.ID == "" {
		return core.ErrNoRetryableMessage
	}
	var text strings.Builder
	for _, part := range messages[latestUser].Parts {
		if part.Synthetic {
			continue
		}
		switch part.Type {
		case "file":
			return core.ErrRetryTurnHasAttachments
		case "text":
			if text.Len() > 0 {
				text.WriteString("\n")
			}
			text.WriteString(part.Text)
		}
	}
	if windowHasToolParts(messages[latestUser+1:]) {
		return core.ErrRetryTurnHasTools
	}
	want := strings.TrimSpace(expectedText)
	if want == "" || strings.TrimSpace(text.String()) != want {
		return core.ErrRetryTurnMismatch
	}

	body, err := json.Marshal(map[string]string{"messageID": messages[latestUser].Info.ID})
	if err != nil {
		return fmt.Errorf("opencode: encode revert request: %w", err)
	}
	endpoint.Path = "/session/" + url.PathEscape(sessionID) + "/revert"
	query.Del("limit")
	endpoint.RawQuery = query.Encode()
	req, err = http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("opencode: create revert request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	setOpenCodeServerAuth(req, env)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("opencode: revert latest message: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	responseBody, _ = io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("opencode: revert latest message returned %s: %s", resp.Status, truncate(strings.TrimSpace(string(responseBody)), 300))
	}
	return nil
}

// retryMessageWindow is how many of the latest messages /retry fetches when
// looking for the turn to revert.
const retryMessageWindow = 100

// openCodeRetryMessage is the subset of an OpenCode message that /retry reads.
type openCodeRetryMessage struct {
	Info struct {
		ID   string `json:"id"`
		Role string `json:"role"`
	} `json:"info"`
	Parts []struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Synthetic bool   `json:"synthetic"`
	} `json:"parts"`
}

// windowHasToolParts reports whether any message carries a tool part.
func windowHasToolParts(messages []openCodeRetryMessage) bool {
	for _, message := range messages {
		for _, part := range message.Parts {
			if strings.HasPrefix(strings.ToLower(part.Type), "tool") {
				return true
			}
		}
	}
	return false
}

func setOpenCodeServerAuth(req *http.Request, env []string) {
	if password := envValue(env, "OPENCODE_SERVER_PASSWORD"); password != "" {
		username := envValue(env, "OPENCODE_SERVER_USERNAME")
		if username == "" {
			username = "opencode"
		}
		req.SetBasicAuth(username, password)
	}
}

// startOpenCodeServer launches a temporary `opencode serve` bound to a free
// loopback port and waits until it answers health checks. The returned stop
// function kills the server. It is a variable so tests can substitute a fake.
var startOpenCodeServer = func(ctx context.Context, executable string, extraArgs []string, workDir string, env []string) (string, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("opencode: reserve server port: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return "", nil, fmt.Errorf("opencode: release server port: %w", err)
	}

	args := append(append([]string{}, extraArgs...), "serve", "--hostname", "127.0.0.1", "--port", strconv.Itoa(port))
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = workDir
	cmd.Env = env
	cmd.Stdout = io.Discard
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 1 * time.Second
	if err := cmd.Start(); err != nil {
		return "", nil, fmt.Errorf("opencode: start server: %w", err)
	}
	stop := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}

	baseURL := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if err := waitForOpenCodeServer(ctx, baseURL, env, openCodeServerStartTimeout); err != nil {
		stop()
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", nil, fmt.Errorf("opencode: server unavailable: %w: %s", err, truncate(msg, 300))
		}
		return "", nil, fmt.Errorf("opencode: server unavailable: %w", err)
	}
	return baseURL, stop, nil
}

func waitForOpenCodeServer(ctx context.Context, baseURL string, env []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		requestCtx, cancel := context.WithTimeout(ctx, time.Second)
		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, baseURL+"/global/health", nil)
		if err == nil {
			setOpenCodeServerAuth(req, env)
			resp, requestErr := http.DefaultClient.Do(req)
			if requestErr == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
					cancel()
					return nil
				}
				lastErr = fmt.Errorf("health returned %s", resp.Status)
			} else {
				lastErr = requestErr
			}
		} else {
			lastErr = err
		}
		cancel()
		if time.Now().After(deadline) {
			return lastErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// envValue returns the value of key in env, preferring the last occurrence.
func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimPrefix(env[i], prefix)
		}
	}
	return ""
}

func (s *opencodeSession) stageImages(prompt string, images []core.ImageAttachment) (string, []string, error) {
	if len(images) == 0 {
		return prompt, nil, nil
	}

	imgDir := filepath.Join(s.workDir, ".cc-connect", "images")
	if err := os.MkdirAll(imgDir, 0o755); err != nil {
		return "", nil, fmt.Errorf("opencodeSession: create image dir: %w", err)
	}

	imagePaths := make([]string, 0, len(images))
	for i, img := range images {
		ext := opencodeImageExt(img.MimeType)
		fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixMilli(), i, ext)
		fpath := filepath.Join(imgDir, fname)
		if err := os.WriteFile(fpath, img.Data, 0o644); err != nil {
			return "", nil, fmt.Errorf("opencodeSession: save image: %w", err)
		}
		imagePaths = append(imagePaths, fpath)
	}

	if prompt == "" {
		prompt = "Please analyze the attached image(s)."
	}

	return prompt, imagePaths, nil
}

func opencodeImageExt(mimeType string) string {
	switch mimeType {
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".png"
	}
}

func (s *opencodeSession) buildRunArgs(prompt string, imagePaths []string, chatID string) []string {
	args := append(append([]string{}, s.extraArgs...), "run", "--format", "json")

	if chatID != "" {
		args = append(args, "--session", chatID)
	}
	if s.agentName != "" {
		args = append(args, "--agent", s.agentName)
	}
	if s.model != "" {
		args = append(args, "--model", s.model)
	}
	if s.variant != "" {
		args = append(args, "--variant", s.variant)
	}
	// The working directory reaches opencode as the process cwd and $PWD in
	// Send (see opencodeRunEnv). `opencode run` has no --dir flag in
	// opencode v2 and rejects it ("Unrecognized flag: --dir").

	// Enable thinking blocks.
	args = append(args, "--thinking")

	// Current clients auto-approve requests subject to explicit deny rules.
	if s.mode == "yolo" {
		s.permissionFlagOnce.Do(func() {
			s.permissionFlag = s.detectRunPermissionFlag()
		})
		args = append(args, s.permissionFlag)
	}

	for _, imagePath := range imagePaths {
		if imagePath == "" {
			continue
		}
		args = append(args, "--file", imagePath)
	}

	return args
}

// detectRunPermissionFlag preserves the legacy option for older CLI builds.
func (s *opencodeSession) detectRunPermissionFlag() string {
	ctx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	args := append(append([]string(nil), s.extraArgs...), "run", "--help")
	cmd := exec.CommandContext(ctx, s.cmd, args...)
	cmd.Dir = s.workDir
	cmd.Env = opencodeRunEnv(s.workDir, s.extraEnv)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		for _, field := range strings.Fields(string(out)) {
			if strings.TrimRight(field, ",") == "--auto" {
				return "--auto"
			}
		}
	}
	return "--dangerously-skip-permissions"
}

func (s *opencodeSession) readLoop(cmd *exec.Cmd, stdout io.ReadCloser, stderrBuf *bytes.Buffer) {
	defer s.turnMu.Unlock()
	defer s.wg.Done()
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Wait()
		}
	}()

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

	var explicitError error
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}

		var raw map[string]any
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			slog.Debug("opencodeSession: non-JSON line", "line", line)
			continue
		}

		// Core treats an error as terminal too. Retain the first CLI error
		// until the process has exited, just like a normal result.
		if raw["type"] == "error" {
			if explicitError == nil {
				explicitError = fmt.Errorf("%s", extractErrorMessage(raw))
			}
			continue
		}
		s.handleEvent(raw)
	}

	if err := scanner.Err(); err != nil {
		if !s.alive.Load() || s.ctx.Err() != nil {
			return
		}
		s.alive.Store(false)
		slog.Error("opencodeSession: scanner error", "error", err)
		evt := core.Event{Type: core.EventError, Error: fmt.Errorf("read stdout: %w", err)}
		select {
		case s.events <- evt:
		case <-s.ctx.Done():
			return
		}
		return
	}

	// exec copies stderr into stderrBuf from its own goroutine until Wait
	// returns, so the buffer is only safe to read after that.
	waitErr := cmd.Wait()
	waited = true
	if !s.alive.Load() || s.ctx.Err() != nil {
		return
	}

	stderrMsg := stderrBuf.String()
	if s.resultSent.Load() || s.errorSent.Load() {
		return
	}
	if waitErr != nil && !errors.Is(waitErr, exec.ErrWaitDelay) {
		s.alive.Store(false)
		slog.Error("opencodeSession: process error", "error", waitErr, "stderr", truncate(stderrMsg, 500))
		if strings.Contains(stderrMsg, "Session not found") {
			s.chatID.Store("")
			slog.Warn("opencodeSession: cleared stale session ID")
		}
		if explicitError == nil {
			explicitError = fmt.Errorf("opencode exited without a result: %w", waitErr)
			if stderrMsg != "" {
				explicitError = fmt.Errorf("opencode exited without a result: %w: %s", waitErr, stderrMsg)
			}
		}
	}
	if explicitError != nil {
		s.errorSent.Store(true)
		select {
		case s.events <- core.Event{Type: core.EventError, Error: explicitError}:
		case <-s.ctx.Done():
		}
		return
	}

	// Check if we received compaction_continue before readLoop ended.
	// If so, OpenCode will continue with a new turn - do NOT send EventResult.
	// The subsequent process will send its own EventResult when it finishes.
	if s.expectingContinue.Load() {
		slog.Info("opencodeSession: readLoop ended after compaction_continue, skipping EventResult", "session_id", s.CurrentSessionID())
		s.expectingContinue.Store(false)
		return
	}

	if s.textSent.Load() {
		s.sendEventResult()
		return
	}
	s.alive.Store(false)
	err := fmt.Errorf("opencode exited without a result")
	if stderrMsg != "" {
		err = fmt.Errorf("opencode exited without a result: %s", stderrMsg)
	}
	slog.Error("opencodeSession: turn ended without a result", "error", err, "session_id", s.CurrentSessionID())
	select {
	case s.events <- core.Event{Type: core.EventError, Error: err}:
	case <-s.ctx.Done():
	}
}

// OpenCode NDJSON event structure:
//
//	{ "type": "text|tool_use|reasoning|step_start|step_finish",
//	  "part": { "type": "text|tool|reasoning|step-start|step-finish", ... } }
func (s *opencodeSession) handleEvent(raw map[string]any) {
	eventType, _ := raw["type"].(string)

	switch eventType {
	case "text":
		s.handleText(raw)
	case "tool_use":
		s.handleToolUse(raw)
	case "reasoning":
		s.handleReasoning(raw)
	case "step_start":
		s.handleStepStart(raw)
	case "step_finish":
		s.handleStepFinish(raw)
	case "error":
		s.handleError(raw)
	default:
		slog.Debug("opencodeSession: unhandled event", "type", eventType, "raw_fields", len(raw))
	}
}

func (s *opencodeSession) handleText(raw map[string]any) {
	part, _ := raw["part"].(map[string]any)
	if part == nil {
		return
	}
	text, _ := part["text"].(string)
	partID, _ := part["id"].(string)

	// Extract metadata and synthetic flags to identify compaction_continue
	metadata, _ := part["metadata"].(map[string]any)
	synthetic, _ := part["synthetic"].(bool)

	// Check for compaction_continue: this is OpenCode's auto-continuation signal.
	// When received, we should NOT send EventText to engine, but mark that we expect
	// a continuation (next step_start will start a new turn without EventResult).
	if synthetic && metadata != nil {
		if cc, ok := metadata["compaction_continue"].(bool); ok && cc {
			slog.Info("opencodeSession: compaction_continue detected, marking expectingContinue", "session_id", s.CurrentSessionID())
			s.expectingContinue.Store(true)
			// Do NOT send EventText - this is internal continuation signal
			return
		}
	}

	if text != "" {
		if partID != "" && s.dedupeTextParts {
			s.textPartsMu.Lock()
			if s.seenTextParts == nil {
				s.seenTextParts = make(map[string]struct{})
			}
			if _, seen := s.seenTextParts[partID]; seen {
				s.textPartsMu.Unlock()
				slog.Debug("opencodeSession: ignoring replayed text part", "part_id", partID)
				return
			}
			s.seenTextParts[partID] = struct{}{}
			s.textPartsMu.Unlock()
		}
		evt := core.Event{
			Type:      core.EventText,
			Content:   text,
			PartID:    partID,
			TextPhase: opencodeTextPhase(metadata),
			Metadata:  metadata,
			Synthetic: synthetic,
		}
		select {
		case s.events <- evt:
			if !synthetic {
				// A real answer after the marker means the same process
				// continued, so its exit can now finish the turn.
				s.expectingContinue.Store(false)
				s.textSent.Store(true)
			}
		case <-s.ctx.Done():
			return
		}
	}
}

func opencodeTextPhase(metadata map[string]any) string {
	for _, provider := range []string{"openai", "azure"} {
		providerMetadata, _ := metadata[provider].(map[string]any)
		phase, _ := providerMetadata["phase"].(string)
		if phase == core.TextPhaseCommentary || phase == core.TextPhaseFinalAnswer {
			return phase
		}
	}
	return ""
}

func (s *opencodeSession) handleToolUse(raw map[string]any) {
	part, _ := raw["part"].(map[string]any)
	if part == nil {
		return
	}

	toolName, _ := part["tool"].(string)

	state, _ := part["state"].(map[string]any)
	status := ""
	if state != nil {
		status, _ = state["status"].(string)
	}

	// Extract tool input summary for display
	input := extractToolInput(state)

	if status == "completed" {
		// OpenCode bundles call + result in one event; emit both for UI.
		useEvt := core.Event{Type: core.EventToolUse, ToolName: toolName, ToolInput: input}
		select {
		case s.events <- useEvt:
		case <-s.ctx.Done():
			return
		}

		output, _ := state["output"].(string)
		resultEvt := core.Event{Type: core.EventToolResult, ToolName: toolName, Content: truncate(output, 500)}
		select {
		case s.events <- resultEvt:
		case <-s.ctx.Done():
			return
		}
	} else {
		evt := core.Event{Type: core.EventToolUse, ToolName: toolName, ToolInput: input}
		select {
		case s.events <- evt:
		case <-s.ctx.Done():
			return
		}

		// When a tool call is rejected (e.g. permission denied in default mode),
		// opencode exits without generating any follow-up text. Surface the rejection
		// reason so the engine has something meaningful to send rather than "(空响应)".
		// This covers the common case where the user has not configured tool permissions
		// and needs guidance to use mode="yolo" or update opencode settings.
		if status == "error" && state != nil {
			errMsg, _ := state["error"].(string)
			if errMsg != "" {
				slog.Info("opencodeSession: tool rejected, surfacing error as text", "tool", toolName, "error", errMsg)
				errEvt := core.Event{Type: core.EventText, Content: toolRejectionNotice(toolName, errMsg)}
				select {
				case s.events <- errEvt:
				case <-s.ctx.Done():
					return
				}
			}
		}
	}
}

func extractToolInput(state map[string]any) string {
	if state == nil {
		return ""
	}
	switch input := state["input"].(type) {
	case string:
		return input
	case map[string]any:
		// Preserve structured input for downstream card renderers. They apply
		// their own allowlist and redaction; reducing this to title/command here
		// loses useful fields such as grep include/path and read offset/limit.
		// The size cap prevents an unusually large tool payload from flooding cards.
		b, _ := json.Marshal(input)
		return truncate(string(b), 2000)
	}
	// Fall back to the human-readable title only when the event has no structured
	// input to preserve.
	if title, ok := state["title"].(string); ok && title != "" {
		return title
	}
	return ""
}

func (s *opencodeSession) handleReasoning(raw map[string]any) {
	part, _ := raw["part"].(map[string]any)
	if part == nil {
		return
	}
	text, _ := part["text"].(string)
	if text != "" {
		evt := core.Event{Type: core.EventThinking, Content: text}
		select {
		case s.events <- evt:
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *opencodeSession) handleError(raw map[string]any) {
	errMsg := extractErrorMessage(raw)
	slog.Error("opencodeSession: agent error", "error", errMsg)
	s.errorSent.Store(true)
	evt := core.Event{Type: core.EventError, Error: fmt.Errorf("%s", errMsg), SessionID: s.CurrentSessionID()}
	select {
	case s.events <- evt:
	case <-s.ctx.Done():
		return
	}
}

// extractErrorMessage tries to pull a human-readable message from various
// OpenCode error JSON shapes.
func extractErrorMessage(raw map[string]any) string {
	// Shape: {"error": {"data": {"message": "..."}, "name": "..."}}
	if errObj, ok := raw["error"].(map[string]any); ok {
		if data, ok := errObj["data"].(map[string]any); ok {
			if msg, ok := data["message"].(string); ok && msg != "" {
				name, _ := errObj["name"].(string)
				if name != "" {
					return name + ": " + msg
				}
				return msg
			}
		}
		if msg, ok := errObj["message"].(string); ok && msg != "" {
			return msg
		}
		if name, ok := errObj["name"].(string); ok && name != "" {
			return name
		}
	}
	// Shape: {"error": "string message"}
	if errStr, ok := raw["error"].(string); ok && errStr != "" {
		return errStr
	}
	// Shape: {"part": {"error": "...", "message": "..."}}
	if part, ok := raw["part"].(map[string]any); ok {
		if msg, ok := part["error"].(string); ok && msg != "" {
			return msg
		}
		if msg, ok := part["message"].(string); ok && msg != "" {
			return msg
		}
	}
	if msg, ok := raw["message"].(string); ok && msg != "" {
		return msg
	}
	b, _ := json.Marshal(raw)
	return string(b)
}

func (s *opencodeSession) handleStepStart(raw map[string]any) {
	sessionID, _ := raw["sessionID"].(string)
	if sessionID == "" {
		part, _ := raw["part"].(map[string]any)
		if part != nil {
			sessionID, _ = part["sessionID"].(string)
		}
	}
	if sessionID != "" {
		s.chatID.Store(sessionID)
		slog.Debug("opencodeSession: session started", "session_id", sessionID)
	}
}

func (s *opencodeSession) handleStepFinish(raw map[string]any) {
	part, _ := raw["part"].(map[string]any)
	reason := ""
	if part != nil {
		reason, _ = part["reason"].(string)
	}
	s.recordStepUsage(part)
	slog.Debug("opencodeSession: step finished", "reason", reason, "session_id", s.CurrentSessionID())

	// "length" means the provider stopped the turn at the output cap before it
	// could finish. Only report it when the turn has not produced an answer
	// yet: once text has been sent, a trailing step must not turn a delivered
	// answer into an error.
	if reason == "length" && !s.textSent.Load() {
		s.errorSent.Store(true)
		err := fmt.Errorf("opencode turn truncated (finish reason: %s)", reason)
		evt := core.Event{Type: core.EventError, Error: err, SessionID: s.CurrentSessionID()}
		select {
		case s.events <- evt:
		case <-s.ctx.Done():
		}
		return
	}

	// A step is not a process boundary. The read loop emits the result
	// after Wait so a queued turn cannot overlap this CLI process.
}

// ── ContextUsageReporter ─────────────────────────────────────

// defaultContextWindow mirrors the pi adapter's fallback: OpenCode's run
// output does not carry the model's context window, so assume a common
// 200k window instead of leaving the reply footer at "ctx: ?". The
// percentage may overstate for larger-window models, but the used-token
// counts stay exact and a real number beats no number.
const defaultContextWindow = 200_000

// recordStepUsage captures the tokens block of a step-finish part.
//
// OpenCode emits one step-finish per LLM call with that call's usage:
//
//	"tokens": {"input": N, "output": N, "reasoning": N,
//	           "cache": {"read": N, "write": N}}
//
// input + cache.read + cache.write are disjoint subsets that sum to the
// prompt the model saw on that call — i.e. the current context footprint.
// Keeping only the most recent step therefore yields exactly what the
// reply footer and auto-compress need, even after multi-step tool loops.
func (s *opencodeSession) recordStepUsage(part map[string]any) {
	if part == nil {
		return
	}
	tokens, _ := part["tokens"].(map[string]any)
	if tokens == nil {
		return
	}
	input := intFromAny(tokens["input"])
	output := intFromAny(tokens["output"])
	reasoning := intFromAny(tokens["reasoning"])
	cacheRead, cacheWrite := 0, 0
	if cache, ok := tokens["cache"].(map[string]any); ok {
		cacheRead = intFromAny(cache["read"])
		cacheWrite = intFromAny(cache["write"])
	}
	used := input + cacheRead + cacheWrite
	if used <= 0 && output <= 0 && reasoning <= 0 {
		return
	}
	usage := &core.ContextUsage{
		UsedTokens:               used,
		TotalTokens:              used + output + reasoning,
		InputTokens:              input,
		OutputTokens:             output,
		CachedInputTokens:        cacheRead,
		CacheCreationInputTokens: cacheWrite,
		ReasoningOutputTokens:    reasoning,
		ContextWindow:            defaultContextWindow,
	}
	s.usageMu.Lock()
	s.lastUsage = usage
	s.usageMu.Unlock()
}

// GetContextUsage implements core.ContextUsageReporter with the most recent
// step-finish token usage. Returns nil before the first step finishes so the
// engine can tell "not reported yet" apart from "reported zero".
func (s *opencodeSession) GetContextUsage() *core.ContextUsage {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	if s.lastUsage == nil {
		return nil
	}
	u := *s.lastUsage
	return &u
}

// intFromAny converts a decoded JSON number to int; anything else is 0.
func intFromAny(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 0
}

func (s *opencodeSession) sendEventResult() {
	if !s.resultSent.CompareAndSwap(false, true) {
		slog.Debug("opencodeSession: EventResult already sent, skipping", "session_id", s.CurrentSessionID())
		return
	}
	sid := s.CurrentSessionID()
	evt := core.Event{Type: core.EventResult, SessionID: sid, Done: true}
	select {
	case s.events <- evt:
	case <-s.ctx.Done():
	}
}

// RespondPermission is a no-op — OpenCode handles permissions internally.
func (s *opencodeSession) RespondPermission(_ string, _ core.PermissionResult) error {
	return nil
}

func (s *opencodeSession) Events() <-chan core.Event {
	return s.events
}

func (s *opencodeSession) CurrentSessionID() string {
	v, _ := s.chatID.Load().(string)
	return v
}

// SpawnsProcessPerTurn reports that each Send runs its own `opencode run`.
// A second one on a busy conversation pre-empts the running turn (its tool
// call loses its work) instead of joining it, so /ps queues instead.
func (s *opencodeSession) SpawnsProcessPerTurn() bool {
	return true
}

var _ core.PerTurnProcessSession = (*opencodeSession)(nil)

// GetModel returns the model this session was started with.
func (s *opencodeSession) GetModel() string { return s.model }

// GetReasoningEffort returns the variant this session runs with, which can
// differ from the agent default when the effort is pinned per session.
func (s *opencodeSession) GetReasoningEffort() string { return s.variant }

func (s *opencodeSession) Alive() bool {
	return s.alive.Load()
}

func (s *opencodeSession) Close() error {
	s.closeOnce.Do(func() {
		s.closeInternal(true)
	})
	return nil
}

// closeInternal cancels the session and waits for its workers. Server transport
// closes the shared event channel only after its own stream worker has stopped;
// closing it here would race a server-side event sender that outlives this wait.
func (s *opencodeSession) closeInternal(closeEvents bool) bool {
	s.alive.Store(false)
	s.cancel()
	done := make(chan struct{})
	// Wait for any in-progress Start/Add pair before waiting on the process
	// goroutines. A Send still preparing will see alive=false before Start.
	s.launchMu.Lock()
	go func() {
		s.wg.Wait()
		if closeEvents {
			close(s.events)
		}
		close(done)
	}()
	s.launchMu.Unlock()
	select {
	case <-done:
		return true
	case <-time.After(8 * time.Second):
		slog.Warn("opencodeSession: close timed out, waiting for readLoop in background")
		return false
	}
}

func truncate(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + "..."
}

// toolRejectionNotice renders a bounded, user-facing notice for a rejected
// tool call. opencode embeds its entire permission ruleset in the error
// message (tens of KB); forwarding that verbatim flooded the chat with huge
// split messages and polluted the model's context, so keep only the leading
// explanation and cap the length. The full error is still logged by the
// callers.
func toolRejectionNotice(toolName, errMsg string) string {
	const rulesMarker = " Here are"
	if i := strings.Index(errMsg, rulesMarker); i > 0 {
		errMsg = errMsg[:i]
	}
	errMsg = strings.TrimSpace(errMsg)
	if errMsg == "" {
		errMsg = "tool call rejected by the permission policy"
	}
	if toolName != "" {
		errMsg = "tool " + toolName + ": " + errMsg
	}
	return truncate(errMsg, 300)
}
