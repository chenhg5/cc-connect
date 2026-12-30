package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// claudeSession manages a long-running Claude Code process using
// --input-format stream-json and --permission-prompt-tool stdio.
//
// In "auto" mode, permission requests are auto-approved internally
// (avoiding --dangerously-skip-permissions which fails under root).
type trackedClaudeSubagent struct {
	id               string
	taskID           string
	background       bool
	finished         bool
	hasForwardedStep bool
	lastProgressKey  string
}

type claudeSession struct {
	// subagents maps each canonical subagent id to its tracked lifecycle state.
	// Read loop only. Entries intentionally live until the session ends so a
	// later task_started for the same ID is recognized as a wake, not a new
	// subagent.
	subagents map[string]*trackedClaudeSubagent
	// subagentAlias maps task_id, secondary tool_use_id (on resume), and
	// agent_id to the canonical subagent id. Read loop only.
	subagentAlias map[string]string
	// streamTaskIDs records task_ids already tracked via stream-json so the
	// dynamic workflow transcript watcher does not duplicate them.
	streamTaskMu  sync.Mutex
	streamTaskIDs map[string]struct{}
	wfCancel      context.CancelFunc
	wfSubagents   *claudeWorkflowSubagents

	quotaReset       int64 // read-loop only; consumed by a terminal result
	quotaCredits     bool
	cmd              *exec.Cmd
	stdin            io.WriteCloser
	stdinMu          sync.Mutex
	events           chan core.Event
	sessionID        atomic.Value // stores string
	cwd              atomic.Value // stores string — working dir the CLI reports in its init event
	permissionMode   atomic.Value // stores string
	autoApprove      atomic.Bool
	acceptEditsOnly  atomic.Bool
	dontAsk          atomic.Bool
	workDir          string
	ctx              context.Context
	cancel           context.CancelFunc
	done             chan struct{}
	alive            atomic.Bool
	toolResultMaxLen int

	// activeModel stores the model id reported by the CLI's init event (e.g.
	// "claude-opus-4-7[1m]"). It may be empty if the init event hasn't
	// carried a model field yet; callers should fall back to the Agent's
	// configured model.
	activeModel atomic.Value // stores string
	// lastModelSwitch remembers the last model_refusal_fallback that was
	// reported, so a fallback the CLI announces twice (provisional, then final)
	// reaches the user once.
	lastModelSwitch atomic.Value // stores string

	// configuredEffort is the --effort value cc-connect passed at spawn time
	// ("" when it passed none). appliedEffort stores the effort the CLI
	// reports as actually in force via the get_settings control request, so
	// the reply footer shows the real level even when it comes from the
	// user's ~/.claude/settings.json rather than from cc-connect's config.
	configuredEffort  string
	effortMu          sync.Mutex
	appliedEffort     string
	settingsSequence  uint64
	settingsRequestID string

	// usageMu guards lastUsage. Populated from the most recent result event.
	usageMu   sync.Mutex
	lastUsage *core.ContextUsage
	// usageSource records where lastUsage came from, so an auto-compress
	// decision is never confused with a different data source:
	//   "event"                — a live stream-json assistant event (per-sub-call
	//                            prompt size; the most faithful snapshot)
	//   "transcript"           — the last per-call record read from the Claude
	//                            Code JSONL transcript. Used when the provider
	//                            sends an empty assistant usage block
	//                            (measured: MiniMax-M3)
	//   "transcript-recovered" — the same tail read, done once at attach time
	//                            after a --resume, before the first live number
	//   ""                     — lastUsage is nil
	//
	// The result event's own aggregate is deliberately NOT a source: its
	// cache_read sums every sub-call in the turn, so it overstates the final
	// prompt by a factor that grows with the sub-call count.
	usageSource string
	// recoverUsageOnce guards the one-shot transcript recovery performed when
	// the init event arrives (see handleSystem).
	recoverUsageOnce sync.Once
	// transcriptOverride, when non-empty, replaces the derived transcript path.
	// Test-only seam: transcriptPath() resolves through the real
	// ~/.claude/projects/<key>/ layout, which a unit test cannot fabricate.
	transcriptOverride string

	// ctxWindowOverride is the user-configured context window size used by
	// the "ctx N%" indicator. When > 0 it wins over reportedCtxWindow; when
	// <= 0, contextWindow uses reportedCtxWindow and then the model-name
	// heuristic (200K, 1M for [1m] variants). The Agent sets
	// this from `[projects.agent.options].context_window_tokens` at session
	// construction time and never mutates it afterwards.
	ctxWindowOverride int

	// reportedCtxWindow is the context window Claude Code reported for this
	// session's model in the most recent result event's modelUsage map.
	// Zero until a result event carries one; until then (and on CLIs that
	// omit the map) contextWindow falls back to the model-name heuristic.
	reportedCtxWindow atomic.Int64

	// gracefulStopTimeout is how long Close() waits for a clean exit
	// (stdin close → Stop hooks → process exit) before escalating to
	// SIGTERM and then SIGKILL. Default: 120s to match claude-mem's
	// Stop hook timeout. The wait ends as soon as the process exits,
	// so typical shutdowns take seconds, not the full timeout.
	gracefulStopTimeout time.Duration

	// turnActive is true between a successful Send and the result event that
	// terminates the turn. CancelTurn uses it to tell "there is a turn to
	// interrupt" from "the session is already idle" — an idle session must not
	// pay the cancel-confirmation timeout, because no result event is coming
	// and there is nothing to interrupt.
	turnActive atomic.Bool

	// cancelMu guards cancelWaiters. CancelTurn registers a waiter BEFORE
	// writing the interrupt request, because the CLI can emit the terminating
	// result event in the same millisecond as the control_response ack; a
	// waiter installed after the write would miss it and time out on a turn
	// that actually stopped. The terminating result belongs to the turn, not
	// to one caller, so concurrent cancels all register here and handleResult
	// wakes every one of them.
	cancelMu      sync.Mutex
	cancelWaiters map[chan struct{}]struct{}

	// cancelConfirmTimeout bounds how long CancelTurn waits for the CLI to
	// confirm the interrupted turn actually terminated. On expiry CancelTurn
	// returns an error and the engine falls back to Close() (stdin close →
	// SIGTERM → SIGKILL), so an interrupt the CLI silently ignored still
	// results in a stopped agent.
	cancelConfirmTimeout time.Duration

	ccHooks *ccPermissionHookRunner // Claude Code PermissionRequest hook runner

	// startupWarning holds a one-time message to surface to the IM user at
	// session start (e.g. when a permission mode was silently downgraded).
	startupWarning string

	// promptFilePath is the per-spawn temp file holding the merged
	// content for --append-system-prompt-file when this session needs
	// platform- or user-specific append text that the shared
	// cc-connect-system.md cannot represent. Removed on Close. Empty
	// when the session reuses the shared file (the common 99% case)
	// or when there is nothing to append.
	promptFilePath string
}

// StartupWarning implements core.StartupWarner. Returns a non-empty string
// when the session was started under degraded conditions that the user should
// know about (e.g. bypassPermissions downgraded to auto under root).
func (cs *claudeSession) StartupWarning() string { return cs.startupWarning }

// sharedSystemPromptRelPath is the location under ccDataDir where the
// shared cc-connect system prompt file lives. Reused across every spawn
// that doesn't need per-session customization (the 99% case).
const sharedSystemPromptRelPath = "agent-prompts/cc-connect-system.md"

// ensureSharedSystemPromptFile lazily writes <ccDataDir>/agent-prompts/
// cc-connect-system.md with the cc-connect default AgentSystemPrompt
// content, returning the path. The file is the workaround for the
// Windows 8192-byte command-line limit (issue #1376): cc-connect's
// built-in prompt is ~9KB on its own, so passing it inline via
// --append-system-prompt blows past the cap regardless of whether the
// user configured any customization.
//
// The file is only (re)written when missing or when its content differs
// from the current AgentSystemPrompt() — this lets cc-connect upgrades
// refresh the prompt automatically without per-spawn overhead. claude
// only reads the file at startup and never writes it, so there is no
// concurrent-write race even when multiple sessions spawn at once.
//
// If ccDataDir is empty (unlikely in production, but possible in tests),
// the file lands in os.TempDir.
func ensureSharedSystemPromptFile(ccDataDir, content string) (string, error) {
	base := ccDataDir
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "agent-prompts")
	path := filepath.Join(base, sharedSystemPromptRelPath)

	if existing, err := os.ReadFile(path); err == nil && string(existing) == content {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := writeFileAtomic(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// writeTempAppendPromptFile writes the merged prompt content to a
// per-spawn temp file under ccDataDir/agent-prompts/, returning the
// path. Used only when the prompt has session-specific bits (platform
// FormattingInstructions or user-configured append_system_prompt) that
// the shared file cannot represent. A unique name from CreateTemp
// avoids two concurrent customised sessions overwriting each other.
//
// The caller is responsible for removing the file on session Close.
func writeTempAppendPromptFile(ccDataDir, content string) (string, error) {
	base := ccDataDir
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "agent-prompts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "cc-connect-system-*.md")
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(content); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	// os.CreateTemp defaults to mode 0600 owned by the cc-connect process
	// user (often root when launched by systemd). When the agent is spawned
	// under run_as_user, the target user is different and gets EACCES on
	// 0600 root-owned files (issue #1429). The shared prompt file already
	// uses 0o644 (see ensureSharedSystemPromptFile → writeFileAtomic);
	// the per-spawn temp file is just a superset of the shared content
	// and is equally non-secret, so we mirror that mode here.
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("claudecode: chmod per-spawn prompt file 0o644: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// writeFileAtomic writes data to path via a temp file + rename, so a
// crash mid-write does not leave a half-written prompt file that the
// next spawn would mistake for valid content.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".cc-connect-system-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// buildAppendSystemPrompt concatenates the cc-connect functionality prompt,
// platform formatting instructions, and the user's custom append prompt into
// the single string passed to Claude's --append-system-prompt-file flag.
// That flag only honors its last occurrence (a second flag overwrites the
// first), so all appended content must be merged here. Returns "" when
// nothing is to append.
func buildAppendSystemPrompt(agentPrompt, platformPrompt, userAppend string) string {
	var parts []string
	if agentPrompt != "" {
		if platformPrompt != "" {
			agentPrompt += "\n## Formatting\n" + platformPrompt + "\n"
		}
		parts = append(parts, agentPrompt)
	}
	if userAppend != "" {
		parts = append(parts, userAppend)
	}
	return strings.Join(parts, "\n")
}

func newClaudeSession(ctx context.Context, workDir, cliBin string, cliExtraArgs []string, cmdArgsFlag string, model, effort, sessionID, mode, systemPrompt, appendSystemPrompt string, allowedTools, disallowedTools []string, pluginDirs []string, extraEnv []string, platformPrompt string, spawnOpts core.SpawnOptions, maxContextTokens int, ctxWindowTokens int, ccDataDir string, lang core.Language, toolResultMaxLen ...int) (*claudeSession, error) {
	sessionCtx, cancel := context.WithCancel(ctx)
	resultLimit := defaultToolResultMaxLen
	if len(toolResultMaxLen) > 0 && toolResultMaxLen[0] > 0 {
		resultLimit = toolResultMaxLen[0]
	}

	// Claude Code rejects bypassPermissions when running as root.
	// Downgrade to "auto" which auto-approves internally in cc-connect.
	var rootDowngradeWarning string
	if mode == "bypassPermissions" && os.Geteuid() == 0 {
		slog.Warn("claudeSession: bypassPermissions not allowed under root, downgrading to auto mode")
		mode = "auto"
		rootDowngradeWarning = "⚠️ Running as root: bypassPermissions mode is not supported and has been downgraded to auto. The agent may still pause on high-risk operations."
	}

	// innerArgs are Claude Code CLI flags — when a wrapper is used with
	// cmdArgsFlag these get bundled into a single passthrough string.
	// outerArgs are flags the wrapper itself understands (e.g. --model).
	//
	// We intentionally do NOT pass `--replay-user-messages`: that flag tells
	// Claude Code to drain queued stdin messages and exit, which breaks any
	// subsequent in-session slash command such as `/compact`, `/clear`, or
	// `/resume` — issue #1736. Without it the CLI keeps reading stdin until
	// either the user closes the session or `agent_session_idle_timeout_mins`
	// (#1338) reaps the idle process; both paths are already handled by the
	// engine and Close() below.
	innerArgs := []string{
		"--output-format", "stream-json",
		"--input-format", "stream-json",
		"--permission-prompt-tool", "stdio",
		"--verbose",
	}

	if mode != "" && mode != "default" {
		innerArgs = append(innerArgs, "--permission-mode", mode)
	}
	switch sessionID {
	case "", core.ContinueSession:
		// Truly fresh session — no resume, no continue.
	default:
		// Resuming a known session ID — this is cc-connect's own session
		// from a previous connection, safe to resume directly.
		innerArgs = append(innerArgs, "--resume", sessionID)
	}
	if len(allowedTools) > 0 {
		innerArgs = append(innerArgs, "--allowedTools", strings.Join(allowedTools, ","))
	}
	if len(disallowedTools) > 0 {
		innerArgs = append(innerArgs, "--disallowedTools", strings.Join(disallowedTools, ","))
	}

	// Load plugins from specified directories.
	for _, dir := range pluginDirs {
		innerArgs = append(innerArgs, "--plugin-dir", dir)
	}

	// Handle custom system prompt (replaces Claude's default system prompt).
	if systemPrompt != "" {
		innerArgs = append(innerArgs, "--system-prompt", systemPrompt)
	}

	// Append the cc-connect functionality prompt, platform formatting hints,
	// and the user's custom append prompt — via Claude's
	// --append-system-prompt-file flag (not --append-system-prompt). Writing
	// to a file avoids the Windows 8192-byte command-line limit (#1376):
	// AgentSystemPrompt is ~9KB on its own and grew past the cap in v1.3.3,
	// so even users with no customization need this workaround.
	//
	// Two paths exist to keep the common case zero-overhead:
	//   • 99% case (no platform formatting, no user append) — reuse the
	//     shared cc-connect-system.md file written once at startup; no
	//     per-spawn write, no cleanup needed.
	//   • 1% edge case (Slack/Weixin/MAX platform formatting or user-set
	//     append_system_prompt) — write a per-spawn temp file containing
	//     the merged content, removed on Close.
	//
	// Claude only reads the file at startup and never writes it, so the
	// shared file is safe under concurrent spawns.
	var promptFilePath string
	var promptFileIsShared bool
	// Issue #1655: when a.language is non-empty, this session gets the
	// localized cc-connect system prompt. When empty (legacy callers),
	// AgentSystemPromptForLang returns the English default — same bytes as
	// the pre-PR buildAppendSystemPrompt(core.AgentSystemPrompt(), ...) call.
	if appended := buildAppendSystemPrompt(core.AgentSystemPromptForLang(lang), platformPrompt, appendSystemPrompt); appended != "" {
		if platformPrompt == "" && appendSystemPrompt == "" {
			path, err := ensureSharedSystemPromptFile(ccDataDir, appended)
			if err != nil {
				cancel()
				return nil, fmt.Errorf("claudeSession: ensure shared prompt file: %w", err)
			}
			promptFilePath = path
			promptFileIsShared = true
		} else {
			path, err := writeTempAppendPromptFile(ccDataDir, appended)
			if err != nil {
				cancel()
				return nil, fmt.Errorf("claudeSession: write per-spawn prompt file: %w", err)
			}
			promptFilePath = path
		}
		innerArgs = append(innerArgs, "--append-system-prompt-file", promptFilePath)
	}

	if effort != "" {
		innerArgs = append(innerArgs, "--effort", effort)
	}
	if maxContextTokens > 0 {
		innerArgs = append(innerArgs, "--max-context-tokens", strconv.Itoa(maxContextTokens))
	}

	// outerArgs are understood by both the wrapper and Claude CLI directly.
	var outerArgs []string
	if model != "" {
		outerArgs = append(outerArgs, "--model", model)
	}

	slog.Debug("claudeSession: starting", "innerArgs", core.RedactArgs(innerArgs), "outerArgs", core.RedactArgs(outerArgs), "dir", workDir, "mode", mode, "run_as_user", spawnOpts.RunAsUser)

	// Per-spawn defense in depth: if run_as_user is set, re-run the cheap
	// preflight (sudo still works + target still can't escalate) right
	// before we build the command. This catches sudoers being edited
	// between startup preflight and now.
	if spawnOpts.IsolationMode() {
		verifyCtx, verifyCancel := context.WithTimeout(sessionCtx, 10*time.Second)
		err := core.VerifyRunAsUserCheap(verifyCtx, core.ExecSudoRunner{}, spawnOpts.RunAsUser)
		verifyCancel()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("claudeSession: run_as_user spawn refused: %w", err)
		}
	}

	// Build final argument list.
	// When cmdArgsFlag is set (e.g. "-a"), inner args are bundled into a
	// single passthrough string via that flag, while outer args (--model etc.)
	// are appended directly so the wrapper can also interpret them.
	// Args containing spaces/newlines are quoted so the wrapper's command-line
	// parser (e.g. splitCommandLine) keeps them as single tokens.
	// Result: my-cli code -t foo -a "--verbose --append-system-prompt 'long text'" --model x
	var allArgs []string
	if cmdArgsFlag != "" {
		allArgs = append(allArgs, cliExtraArgs...)
		allArgs = append(allArgs, cmdArgsFlag, shellJoinArgs(innerArgs))
		allArgs = append(allArgs, outerArgs...)
	} else {
		allArgs = append(allArgs, cliExtraArgs...)
		allArgs = append(allArgs, innerArgs...)
		allArgs = append(allArgs, outerArgs...)
	}
	// Under run_as_user isolation, sudo -i ignores cmd.Dir (it chdirs to the
	// target user's HOME), so the workspace must be re-applied inside the
	// spawn. WorkDir tells BuildSpawnCommand to wrap the command with a chdir;
	// the path itself is passed through RunAsChdirEnv below.
	spawnOpts.WorkDir = workDir
	cmd := core.BuildSpawnCommand(sessionCtx, spawnOpts, cliBin, allArgs...)
	cmd.Dir = workDir
	// Put the child into its own process group so Close() can terminate the
	// entire descendant tree (claude CLI → MCP server bridges → ...) with a
	// single signal. Without this, killing only the direct child can leave
	// MCP grandchildren (e.g. the Telegram bridge bun process) spinning at
	// 100% CPU after their parent's stdio pipe closes.
	prepareCmdForKill(cmd)
	// Filter out CLAUDECODE env var to prevent "nested session" detection,
	// since cc-connect is a bridge, not a nested Claude Code session.
	env := filterEnv(os.Environ(), "CLAUDECODE")
	if len(extraEnv) > 0 {
		env = core.MergeEnv(env, extraEnv)
	}
	// Signal to PermissionRequest hooks that they are running inside
	// cc-connect. Hooks can check this env var to skip LLM calls on
	// the Claude Code side (the hook result is ignored anyway when
	// --permission-prompt-tool stdio is active). cc-connect runs the
	// hook itself without this env var, so the real work happens only
	// once.
	env = core.MergeEnv(env, []string{"CC_CONNECT_PERMISSION_HOOK_SKIP=1"})
	// Carry the intended working directory across the sudo -i boundary so the
	// re-chdir wrapper in BuildSpawnCommand can restore it (sudo -i would
	// otherwise leave the agent in the target user's HOME). Only meaningful
	// under isolation; FilterEnvForSpawn keeps it because mergedAllowlist
	// includes RunAsChdirEnv whenever WorkDir is set.
	if spawnOpts.IsolationMode() && workDir != "" {
		env = core.MergeEnv(env, []string{core.RunAsChdirEnv + "=" + workDir})
	}
	// When run_as_user is set, strip the supervisor's environment down to
	// the allowlist before passing it to sudo. sudo --preserve-env also
	// enforces this, but filtering here makes the cc-connect spawn argv
	// the single source of truth.
	env = core.FilterEnvForSpawn(env, spawnOpts)
	cmd.Env = env

	var providerEnvSnapshot []string
	for _, e := range env {
		for _, prefix := range []string{"ANTHROPIC_", "CLAUDE_", "AWS_", "NO_PROXY", "DISABLE_"} {
			if strings.HasPrefix(e, prefix) {
				providerEnvSnapshot = append(providerEnvSnapshot, e)
				break
			}
		}
	}
	slog.Debug("claudeSession: spawn details",
		"bin", cliBin,
		"allArgs", core.RedactArgs(allArgs),
		"model", model,
		"providerEnv", core.RedactEnv(providerEnvSnapshot))

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("claudeSession: stdin pipe: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("claudeSession: stdout pipe: %w", err)
	}

	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	// 🔴 /stop「杀不死」的根因修复（2026-07-29）。
	//
	// 症状：taskkill /T /F 报成功，Close() 却在 10 秒后返回
	// "process tree (pid N) still alive 10s after SIGKILL reported success"，
	// engine 于是认定 teardown 失败 —— 用户按了 /stop，却像在跟另一个 session 说话。
	//
	// 机制：上面这行把 stderr 接到 *bytes.Buffer（不是 *os.File），os/exec 因此会
	// 自建一条管道 + 一个 io.Copy goroutine。**cmd.Wait() 不只等进程退出，还要等
	// 那个 goroutine 结束**，而它要等管道 EOF —— 只要**任何一个孙进程**
	// （Claude Code 拉起的 MCP server）继承了 stderr 写端还活着，管道就永不 EOF。
	// 于是：直接子进程早被杀死，Wait() 却永不返回 → cs.done 永不关闭 → Close() 只能超时。
	// **"还活着"的其实不是进程，是那根没人关的管道。**
	// （下面 startReadLoopWait 对 stdout 已经做了 50ms 后强关来躲这个坑，
	//   注释里还写着 "no descendants holding it" —— 唯独 stderr 漏了同样的处理。）
	//
	// 证据：同一个仓库的 gemini / kimi / antigravity / hooks **四个适配器全都设了
	// WaitDelay**（gemini 那行注释：「确保 I/O goroutine 在 context 结束后不会长时间阻塞」）
	// —— 唯独 claudecode 漏了。这不是新发明，是补上一致性。
	//
	// 取 3s 而非兄弟们的 1s：Claude Code 退出时可能还在吐最后一段 stderr（报错栈），
	// 太短会截掉有用的诊断；而 Close() 的兜底等待是 10s，3s 留足余量。
	// 超时后 Wait() 返回 ErrWaitDelay 并强制关管道 —— stderr 可能不全，
	// 但**进程状态是准的**。这正是要的取舍：宁可少一段日志，不要一个杀不死的会话。
	cmd.WaitDelay = 3 * time.Second

	if err := cmd.Start(); err != nil {
		if promptFilePath != "" && !promptFileIsShared {
			_ = os.Remove(promptFilePath)
		}
		cancel()
		return nil, fmt.Errorf("claudeSession: start: %w", err)
	}

	// Only remember the prompt path for cleanup when it is the per-spawn
	// temp variant. The shared cc-connect-system.md file is reused across
	// all sessions and must never be deleted by an individual session's
	// Close.
	var cleanupPromptPath string
	if !promptFileIsShared {
		cleanupPromptPath = promptFilePath
	}

	cs := &claudeSession{
		cmd:                  cmd,
		stdin:                stdin,
		events:               make(chan core.Event, 64),
		workDir:              workDir,
		ctx:                  sessionCtx,
		cancel:               cancel,
		done:                 make(chan struct{}),
		gracefulStopTimeout:  defaultGracefulStopTimeout,
		cancelConfirmTimeout: defaultCancelConfirmTimeout,
		ccHooks:              newCCPermissionHookRunner(workDir),
		startupWarning:       rootDowngradeWarning,
		promptFilePath:       cleanupPromptPath,
		ctxWindowOverride:    ctxWindowTokens,
		configuredEffort:     effort,
		toolResultMaxLen:     resultLimit,
	}
	cs.setPermissionMode(mode)
	cs.sessionID.Store(sessionID)
	cs.alive.Store(true)
	resumed := sessionID != "" && sessionID != core.ContinueSession
	wfCtx, wfCancel := context.WithCancel(sessionCtx)
	cs.wfCancel = wfCancel
	cs.wfSubagents = newClaudeWorkflowSubagents(wfCtx, cs.transcriptPath, cs.isStreamTrackedTask, resumed, func(ev core.Event) {
		select {
		case cs.events <- ev:
		case <-wfCtx.Done():
		case <-sessionCtx.Done():
		}
	})

	go cs.readLoop(stdout, &stderrBuf)
	cs.requestAppliedSettings()

	return cs, nil
}

func (cs *claudeSession) readLoop(stdout io.ReadCloser, stderrBuf *bytes.Buffer) {
	waitErrCh, waitDone := cs.startReadLoopWait(stdout)
	defer cs.finishReadLoop(waitErrCh, stderrBuf)

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	for scanner.Scan() {
		cs.handleReadLoopLine(scanner.Text())
	}

	cs.handleReadLoopScanErr(scanner.Err(), waitDone)
}

func (cs *claudeSession) startReadLoopWait(stdout io.ReadCloser) (<-chan error, <-chan struct{}) {
	waitErrCh := make(chan error, 1)
	waitDone := make(chan struct{})

	go func() {
		waitErrCh <- cs.cmd.Wait()
		close(waitDone)
	}()

	go func() {
		select {
		case <-cs.ctx.Done():
			_ = stdout.Close()
			return
		case <-waitDone:
		}

		// Grace period: give scanner a brief window to drain any data the
		// agent wrote to the pipe buffer before exiting. If scanner finishes
		// on its own (pipe fully closed, no descendants holding it),
		// cs.done fires first and we skip the force-close entirely
		select {
		case <-cs.done:
			return
		case <-time.After(50 * time.Millisecond):
		}
		_ = stdout.Close()
	}()

	return waitErrCh, waitDone
}

func (cs *claudeSession) finishReadLoop(waitErrCh <-chan error, stderrBuf *bytes.Buffer) {
	err := <-waitErrCh

	cs.alive.Store(false)
	// A dead process has no active turn; clear the flag so a later /stop
	// cannot take the idle fast path against a stale true.
	cs.turnActive.Store(false)
	if err != nil {
		stderrMsg := ""
		if stderrBuf != nil {
			stderrMsg = strings.TrimSpace(stderrBuf.String())
		}
		if stderrMsg != "" {
			slog.Error("claudeSession: process failed", "error", err, "stderr", stderrMsg)
			evt := core.Event{Type: core.EventError, Error: fmt.Errorf("%s", stderrMsg)}
			select {
			case cs.events <- evt:
			case <-cs.ctx.Done():
				// INVARIANT: readLoop must close cs.events and cs.done exactly once
				// on every termination path. Callers (engine event loop) rely on
				// these closures to observe session end.
			}
		}
	}
	if cs.wfCancel != nil {
		cs.wfCancel()
	}
	if cs.wfSubagents != nil {
		cs.wfSubagents.close()
	}
	close(cs.events)
	close(cs.done)
}

func (cs *claudeSession) handleReadLoopScanErr(err error, waitDone <-chan struct{}) {
	if err == nil {
		return
	}

	select {
	case <-cs.ctx.Done():
		return
	case <-waitDone:
		return
	default:
	}

	slog.Error("claudeSession: scanner error", "error", err)
	evt := core.Event{Type: core.EventError, Error: fmt.Errorf("read stdout: %w", err)}
	select {
	case cs.events <- evt:
	case <-cs.ctx.Done():
		return
	}
}

func (cs *claudeSession) handleReadLoopLine(line string) {
	if line == "" {
		return
	}

	var raw map[string]any
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		slog.Debug("claudeSession: non-JSON line", "bytes", len(line))
		return
	}

	eventType, _ := raw["type"].(string)
	slog.Debug("claudeSession: event", "type", eventType)

	// With CLAUDE_CODE_FORWARD_SUBAGENT_TEXT set, Claude Code also streams the
	// messages of its subagents, tagged with the Agent tool call they belong
	// to. They are progress, not the answer: see handleSubagent.
	if eventType == "assistant" || eventType == "user" {
		if parent, _ := raw["parent_tool_use_id"].(string); parent != "" {
			canonicalID, entry := cs.resolveSubagentID(parent)
			if canonicalID == "" {
				canonicalID = parent
			}
			if entry != nil {
				entry.hasForwardedStep = true
			}
			cs.handleSubagent(eventType, canonicalID, raw)
			return
		}
		if agentID := firstNonEmptyStr(raw, "agent_id", "agentId"); agentID != "" {
			if canonicalID, entry := cs.resolveSubagentID(agentID); entry != nil {
				entry.hasForwardedStep = true
				cs.handleSubagent(eventType, canonicalID, raw)
				return
			}
		}
		// Sidechain frames without a parent_tool_use_id must stay out of the main
		// turn so they neither leak into EventText/EventToolUse nor overwrite
		// lastUsage.
		if isSidechain, _ := raw["isSidechain"].(bool); isSidechain {
			slog.Debug("claudeSession: suppressing sidechain event", "type", eventType)
			return
		}
	}

	switch eventType {
	case "rate_limit_event":
		// Field names follow the CLI's SDKRateLimitEvent (status, resetsAt,
		// errorCode). A rejected snapshot alone does not mark the turn as
		// quota-exhausted; it only annotates a confirmed terminal refusal.
		info, _ := raw["rate_limit_info"].(map[string]any)
		status, _ := info["status"].(string)
		switch status {
		case "allowed", "allowed_warning":
			cs.quotaReset = 0
			cs.quotaCredits = false
		case "rejected":
			if reset, ok := info["resetsAt"].(float64); ok && reset > 0 && reset < 1e12 {
				cs.quotaReset = int64(reset)
			}
			code, _ := info["errorCode"].(string)
			cs.quotaCredits = code == "credits_required"
		}
	case "system":
		cs.handleSystem(raw)
	case "assistant":
		cs.handleAssistant(raw)
	case "user":
		cs.handleUser(raw)
	case "result":
		cs.handleResult(raw)
	case "control_request":
		cs.handleControlRequest(raw)
	case "control_response":
		// Never log raw here: the get_settings response carries the effective
		// env block, which includes provider credentials.
		cs.handleControlResponse(raw)
	case "control_cancel_request":
		requestID, _ := raw["request_id"].(string)
		slog.Debug("claudeSession: permission cancelled", "request_id", requestID)
	default:
		// Settings responses can contain credentials. Unknown or malformed
		// envelopes must not make the response body reach debug logs.
		slog.Debug("claudeSession: unrecognized event type", "bytes", len(line))
	}
}

// isCompactionResult reports whether a `type:"result"` event is actually
// a mid-turn compaction notification. Claude Code uses the value
// `compact` in newer CLI versions and `compaction` in older ones; we
// accept both to be safe across CLI rollouts (issue #481).
func isCompactionResult(raw map[string]any) bool {
	return resultSubtype(raw) == "compact" || resultSubtype(raw) == "compaction"
}

// isEmptyTaskNotificationResult reports whether a `type:"result"` event
// closes a CLI-internal task-notification turn that produced no output and
// made no model call. Such results are never a reply to a prompt sent by
// cc-connect (see handleResult).
func isEmptyTaskNotificationResult(raw map[string]any, content string) bool {
	if content != "" {
		return false
	}
	origin, _ := raw["origin"].(map[string]any)
	if kind, _ := origin["kind"].(string); kind != "task-notification" {
		return false
	}
	turns, ok := raw["num_turns"].(float64)
	return ok && turns == 0
}

// resultSubtype extracts the optional `subtype` field from a result
// event payload. Empty string when missing.
func resultSubtype(raw map[string]any) string {
	if s, ok := raw["subtype"].(string); ok {
		return s
	}
	return ""
}

func (cs *claudeSession) handleSystem(raw map[string]any) {
	if subtype, _ := raw["subtype"].(string); strings.HasPrefix(subtype, "task_") {
		cs.handleTask(subtype, raw)
	}
	if model, ok := raw["model"].(string); ok && model != "" {
		cs.updateActiveModel(model)
	}
	if subtype, _ := raw["subtype"].(string); subtype == "model_refusal_fallback" {
		cs.handleRefusalFallback(raw)
	}
	// The CLI reports its actual working directory in the init event. Capture it
	// so resume validation can locate the transcript under the real cwd's project
	// dir rather than assuming cwd == the configured work_dir (a custom agent cmd
	// may cd to any directory). Read defensively — absent on older CLIs.
	if cwd, ok := raw["cwd"].(string); ok && cwd != "" {
		cs.cwd.Store(cwd)
	}
	if sid, ok := raw["session_id"].(string); ok && sid != "" {
		cs.sessionID.Store(sid)
		if cs.wfSubagents != nil {
			cs.wfSubagents.pollSoon()
		}
		evt := core.Event{Type: core.EventText, SessionID: sid}
		select {
		case cs.events <- evt:
		case <-cs.ctx.Done():
			return
		}
	}
	// Attach-time recovery: after a --resume this fresh process has no usage
	// yet, but the resumed transcript already records the exact prompt size the
	// previous process ended on. Without this the first auto-compress decision
	// of every resumed session had only the text-length heuristic available.
	cs.recoverUsageOnce.Do(func() {
		if cs.GetContextUsage() != nil {
			return // already have live usage; nothing to recover
		}
		if u := cs.recoverUsageFromTranscript(); u != nil {
			cs.usageMu.Lock()
			if cs.lastUsage == nil {
				cs.lastUsage = u
				cs.usageSource = "transcript-recovered"
			}
			cs.usageMu.Unlock()
		}
	})
}

// handleRefusalFallback handles Claude Code's model_refusal_fallback event:
// the primary model's safeguards declined a request and the CLI re-ran it on a
// fallback model (claude-opus-5-5 falls back to claude-opus-4-8 for the "cyber"
// category, for example). With scope "session", or no scope from older CLIs,
// the CLI keeps the rest of the session on the fallback model until a model is
// picked again, so the active model follows it; the reply footer would
// otherwise keep naming a model that no longer answers. Scope "local" means
// only a subagent's or side question's response came from the fallback model.
//
// The CLI may announce one fallback twice (a provisional notice mid-turn and
// the final one at the end of the turn), so it is reported once per refused
// request and fallback target.
func (cs *claudeSession) handleRefusalFallback(raw map[string]any) {
	// "revert" and "sticky" are still in the CLI's enum for SDK compatibility
	// but are no longer emitted; only a retry moves the turn to another model.
	if direction, _ := raw["direction"].(string); direction != "" && direction != "retry" {
		slog.Debug("claudeSession: ignoring model_refusal_fallback", "direction", direction)
		return
	}
	from, _ := raw["original_model"].(string)
	to, _ := raw["fallback_model"].(string)
	if from == "" || to == "" {
		return
	}
	scope, _ := raw["scope"].(string)
	sessionWide := scope != "local"
	category, _ := raw["api_refusal_category"].(string)
	requestID, _ := raw["request_id"].(string)

	key := requestID + "\x00" + from + "\x00" + to
	if prev, _ := cs.lastModelSwitch.Load().(string); prev == key {
		return
	}
	cs.lastModelSwitch.Store(key)

	if sessionWide {
		cs.updateActiveModel(to)
		// The cached window was reported for the previous model; the next
		// result event reports the fallback model's own.
		cs.reportedCtxWindow.Store(0)
	}
	slog.Warn("claudeSession: safeguards fallback switched model",
		"from", from, "to", to, "category", category, "scope", scope, "request_id", requestID)

	evt := core.Event{Type: core.EventModelSwitch, ModelSwitch: &core.ModelSwitch{
		From:        from,
		To:          to,
		Reason:      "refusal",
		Category:    category,
		SessionWide: sessionWide,
	}}
	select {
	case cs.events <- evt:
	case <-cs.ctx.Done():
	}
}

// claudeUsageFromTranscriptLine parses one JSONL transcript line and returns
// the exact prompt size it records, or nil when the line is not an assistant
// event carrying a usable usage block.
//
// input + cache_creation + cache_read is the true prompt size of THAT call:
// on a transcript the cache_read of the next entry equals the previous entry's
// in+cc+cr (verified against live data: cr 38802 → in+cr 38948 → next cr 38948),
// so the value does NOT accumulate the way the result event's aggregate does.
func claudeUsageFromTranscriptLine(line []byte, override int) *core.ContextUsage {
	if len(line) == 0 || !bytes.Contains(line, []byte(`"usage"`)) {
		return nil
	}
	var raw map[string]any
	if err := json.Unmarshal(line, &raw); err != nil {
		return nil
	}
	if t, _ := raw["type"].(string); t != "assistant" {
		return nil
	}
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return nil
	}
	usageRaw, ok := msg["usage"].(map[string]any)
	if !ok {
		return nil
	}
	input, _, cc, cr := parseClaudeUsage(usageRaw)
	used := input + cc + cr
	if used <= 0 {
		return nil
	}
	model, _ := msg["model"].(string)
	return &core.ContextUsage{
		UsedTokens:               used,
		TotalTokens:              used,
		InputTokens:              input,
		CachedInputTokens:        cr,
		CacheCreationInputTokens: cc,
		ContextWindow:            claudeContextWindow(model, override),
	}
}

// transcriptInitialWindow is the first tail window we read. Each per-call usage
// line is a self-contained JSON object appended at the end of the transcript, so
// one record is all we need: measured across 11k real transcripts the last line
// is 478 bytes at the median and under 1.5 KiB at the 99th percentile. The window
// doubles when the last line is still being written, or when it is one of the
// rare multi-KiB ones.
const transcriptInitialWindow = 4 << 10 // 4KiB

// transcriptLineCap is the hard ceiling on the tail look-back, so a pathological
// transcript can never make this allocate without bound.
const transcriptLineCap = 64 << 20 // 64MiB

// tailUsageFromTranscript reads the tail of a Claude Code JSONL transcript and
// returns the LAST recorded per-call prompt size.
//
// This is deliberately a TAIL read, not a full scan: a long-lived session's
// transcript runs to hundreds of MiB (one measured at 136MiB), and auto-compress
// consults this every turn — a full rescan would be O(n²).
//
// windowBytes caps how far back we look before giving up and reporting "no
// data"; it is clamped by transcriptLineCap. found distinguishes "read the file
// and there was nothing usable" from "could not read it at all" — production
// callers only need usage != nil, but the distinction is what lets a test assert
// the reader actually opened and scanned the file rather than silently bailing.
func tailUsageFromTranscript(path string, windowBytes int64, override int) (usage *core.ContextUsage, found bool) {
	if path == "" {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	// Read-only handle: a Close error carries nothing actionable, and the
	// descriptor is released either way. errcheck wants that said explicitly.
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return nil, false
	}
	size := st.Size()
	if size == 0 {
		return nil, false
	}

	// Start small and grow only when a single line (a tool result embedding a
	// whole file, say) keeps the record out of reach. The common case is a
	// transcript whose newest record sits in the last few KiB, so the first read
	// usually settles it.
	//
	// windowBytes and transcriptLineCap are both ceilings: a caller that asks for
	// a narrow look-back gets exactly that, and never a silent wider search.
	limit := int64(transcriptLineCap)
	if windowBytes > 0 && windowBytes < limit {
		limit = windowBytes
	}
	window := int64(transcriptInitialWindow)
	if window > limit {
		window = limit
	}
	for window > 0 && window <= limit {
		start := size - window
		if start < 0 {
			start = 0
		}
		buf := make([]byte, window)
		n, err := f.ReadAt(buf, start)
		if err != nil && err != io.EOF {
			return nil, false
		}
		buf = buf[:n]

		// Walk lines from the newest backwards and take the first one that parses.
		//
		// No boundary bookkeeping is needed: a record only ever spans lines
		// Claude Code finished writing, so a truncated line either fails to parse
		// or fails the "type":"assistant" check, and the walk simply moves on.
		// That is what makes the multi-MiB tool-result case fall out for free
		// instead of needing a carry buffer.
		end := len(buf)
		if end > 0 && buf[end-1] == '\n' {
			end--
		}
		for end > 0 {
			nl := bytes.LastIndexByte(buf[:end], '\n')
			begin := 0
			if nl >= 0 {
				begin = nl + 1
			}
			if line := buf[begin:end]; len(line) > 0 {
				if u := claudeUsageFromTranscriptLine(line, override); u != nil {
					return u, true
				}
			}
			if nl < 0 {
				break
			}
			end = nl
		}

		if start == 0 || window == limit {
			// The whole file (or the caller's look-back limit) was searched and
			// held no record.
			return nil, true
		}
		window *= 2
		if window > limit {
			window = limit
		}
	}
	// The look-back limit was reached without a usable record.
	return nil, true
}

// recoverUsageFromTranscript restores the exact context-usage numbers from the
// Claude Code JSONL transcript at process attach time.
//
// Why this exists: every `--resume` spawns a NEW claudeSession whose lastUsage
// starts nil, so the first auto-compress decision of every resumed process had
// no exact number and silently fell back to the text-length heuristic. The
// heuristic counts cc-connect's own history text (which excludes tool results
// and the fixed system-prompt + tools overhead) and is routinely several times
// off — measured at 574,797 while the same session's real API-reported prompt
// never exceeded 229,783. Reading the transcript gives the exact number the
// previous process ended on, so the decision stays exact across restarts.
//
// Returns nil when the transcript is missing, unreadable, or carries no
// assistant event with a non-zero prompt. Callers must treat nil as "no exact
// data" and NOT substitute an estimate.
func (cs *claudeSession) recoverUsageFromTranscript() *core.ContextUsage {
	u, _ := tailUsageFromTranscript(cs.transcriptPath(), transcriptRecoveryWindow, cs.ctxWindowOverride)
	if u != nil {
		slog.Info("claudeSession: recovered context usage from transcript",
			"used", u.UsedTokens, "input", u.InputTokens,
			"cache_read", u.CachedInputTokens, "cache_creation", u.CacheCreationInputTokens,
			"context_window", u.ContextWindow)
	}
	return u
}

// transcriptRecoveryWindow is how far back the attach-time recovery looks. The
// last usable line is normally in the final chunk; this bound only matters for
// a transcript whose tail is one enormous tool result.
const transcriptRecoveryWindow = 64 << 20 // 64MiB

// GetUsageSource reports where GetContextUsage()'s value came from.
// Empty when there is no usage yet.
func (cs *claudeSession) GetUsageSource() string {
	cs.usageMu.Lock()
	defer cs.usageMu.Unlock()
	return cs.usageSource
}

// parseClaudeUsage extracts the four token counts Claude reports per API call.
// Missing fields default to zero.
func parseClaudeUsage(usage map[string]any) (input, output, cacheCreation, cacheRead int) {
	input = asInt(usage["input_tokens"])
	output = asInt(usage["output_tokens"])
	cacheCreation = asInt(usage["cache_creation_input_tokens"])
	cacheRead = asInt(usage["cache_read_input_tokens"])
	return
}

// asInt coerces a JSON-decoded value to int. json.Unmarshal defaults numeric
// fields to float64, but some CLI builds encode large token counts as strings
// (to avoid float64 precision loss past 2^53) or as json.Number. Without this
// shim, parseClaudeUsage would silently zero out non-float64 fields and the
// auto-compress trigger would fall back to the text-history heuristic.
func asInt(v any) int {
	switch x := v.(type) {
	case nil:
		return 0
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case float32:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
		if f, err := x.Float64(); err == nil {
			return int(f)
		}
		return 0
	case string:
		if n, err := strconv.ParseInt(x, 10, 64); err == nil {
			return int(n)
		}
		if f, err := strconv.ParseFloat(x, 64); err == nil {
			return int(f)
		}
		return 0
	default:
		return 0
	}
}

func (cs *claudeSession) handleAssistant(raw map[string]any) {
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return
	}

	// Capture per-sub-call input/cache values to drive the reply footer's
	// "ctx N%". Each tool-using turn produces several API sub-calls (one
	// per model turn between tool calls); the result event aggregates
	// usage across all of them, which sums cache_read_input_tokens — a
	// value that legitimately exceeds the context window once tool calls
	// recycle the same cached prefix many times. Using the LAST assistant
	// event's usage instead gives us the prompt size of the final
	// inference call, which is what "context used right now" actually
	// means.
	//
	// Note: `output_tokens` on stream-json assistant events is a placeholder
	// (typically 1), not the real per-call output. The accurate
	// turn-total output count only appears on the result event, so we
	// preserve any prior OutputTokens here and let handleResult populate
	// the final value.
	if usageRaw, ok := msg["usage"].(map[string]any); ok {
		input, _, cc, cr := parseClaudeUsage(usageRaw)
		used := input + cc + cr
		if used > 0 {
			window := cs.contextWindow(cs.GetModel())
			cs.usageMu.Lock()
			prevOutput := 0
			if cs.lastUsage != nil {
				prevOutput = cs.lastUsage.OutputTokens
			}
			cs.lastUsage = &core.ContextUsage{
				UsedTokens:               used,
				TotalTokens:              used + prevOutput,
				InputTokens:              input,
				CachedInputTokens:        cr,
				CacheCreationInputTokens: cc,
				OutputTokens:             prevOutput,
				ContextWindow:            window,
			}
			cs.usageSource = "event"
			cs.usageMu.Unlock()
		}
		// used == 0 means the usage block is present but empty — measured on
		// MiniMax-M3, which sends {"input_tokens":0,...} on every assistant
		// event. Deliberately leave lastUsage's previous value in place rather
		// than clearing it; handleResult consults the transcript tail instead.
	}

	contentArr, ok := msg["content"].([]any)
	if !ok {
		return
	}
	for _, contentItem := range contentArr {
		item, ok := contentItem.(map[string]any)
		if !ok {
			continue
		}
		contentType, _ := item["type"].(string)
		switch contentType {
		case "tool_use":
			toolName, _ := item["name"].(string)
			if toolName == "AskUserQuestion" {
				continue
			}
			inputSummary := summarizeInput(toolName, item["input"])
			evt := core.Event{Type: core.EventToolUse, ToolName: toolName, ToolInput: inputSummary}
			select {
			case cs.events <- evt:
			case <-cs.ctx.Done():
				return
			}
		case "thinking":
			if thinking, ok := item["thinking"].(string); ok && thinking != "" {
				evt := core.Event{Type: core.EventThinking, Content: thinking}
				select {
				case cs.events <- evt:
				case <-cs.ctx.Done():
					return
				}
			}
		case "text":
			if text, ok := item["text"].(string); ok && text != "" {
				text = stripClaudeInternalOutput(text)
				if text == "" {
					continue
				}
				evt := core.Event{Type: core.EventText, Content: text}
				select {
				case cs.events <- evt:
				case <-cs.ctx.Done():
					return
				}
			}
		}
	}
}

// handleSubagent turns a subagent's text, thinking and tool calls into
// EventSubagent steps. The engine shows each subagent on its own card, apart
// from the turn: none of it may become EventText (it would be spliced into
// the reply), its usage is the subagent's own context window and must not
// drive the ctx indicator, and its prompt and tool results stay out (the
// prompt arrives with task_started; Claude Code's tool results carry no tool
// name to pair them with the right step).
func (cs *claudeSession) handleSubagent(eventType, parent string, raw map[string]any) {
	if eventType != "assistant" {
		return
	}
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return
	}
	contentArr, ok := msg["content"].([]any)
	if !ok {
		return
	}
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
			step = core.ProgressCardEntry{Kind: core.ProgressEntryToolUse, Tool: toolName, Text: summarizeInput(toolName, item["input"])}
		case "thinking":
			thinking, _ := item["thinking"].(string)
			if strings.TrimSpace(thinking) == "" {
				continue
			}
			step = core.ProgressCardEntry{Kind: core.ProgressEntryThinking, Text: thinking}
		case "text":
			text, _ := item["text"].(string)
			if strings.TrimSpace(text) == "" {
				continue
			}
			step = core.ProgressCardEntry{Kind: core.ProgressEntryInfo, Text: text}
		default:
			continue
		}
		if !cs.emitSubagent(core.SubagentEvent{ID: parent, Phase: core.SubagentStep, Step: step}) {
			return
		}
	}
}

func firstNonEmptyStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func isSubagentTaskType(kind string) bool {
	switch kind {
	case "local_agent", "remote_agent", "in_process_teammate", "local_workflow", "workflow":
		return true
	default:
		return false
	}
}

func isTerminalTaskStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "done", "failed", "error", "killed", "cancelled", "canceled", "stopped", "timeout", "timed_out":
		return true
	default:
		return false
	}
}

func normalizeTaskStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "done":
		return "completed"
	case "cancelled", "canceled":
		return "cancelled"
	case "killed", "stopped":
		return "killed"
	case "timeout", "timed_out":
		return "timeout"
	default:
		return "failed"
	}
}

func (cs *claudeSession) recordStreamTaskID(taskID string) {
	if taskID == "" {
		return
	}
	cs.streamTaskMu.Lock()
	if cs.streamTaskIDs == nil {
		cs.streamTaskIDs = make(map[string]struct{})
	}
	cs.streamTaskIDs[taskID] = struct{}{}
	cs.streamTaskMu.Unlock()
}

func (cs *claudeSession) isStreamTrackedTask(taskID string) bool {
	if taskID == "" {
		return false
	}
	cs.streamTaskMu.Lock()
	_, ok := cs.streamTaskIDs[taskID]
	cs.streamTaskMu.Unlock()
	return ok
}

func (cs *claudeSession) resolveSubagentID(candidates ...string) (string, *trackedClaudeSubagent) {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if entry, ok := cs.subagents[c]; ok && entry != nil {
			return entry.id, entry
		}
		if canonical, ok := cs.subagentAlias[c]; ok {
			if entry, ok := cs.subagents[canonical]; ok && entry != nil {
				return entry.id, entry
			}
		}
	}
	return "", nil
}

func (cs *claudeSession) ensureSubagentAliasLocked(alias, canonical string) {
	if alias == "" || canonical == "" {
		return
	}
	if cs.subagentAlias == nil {
		cs.subagentAlias = make(map[string]string)
	}
	cs.subagentAlias[alias] = canonical
}

// handleTask follows the life of Claude Code subagents through task events
// (local_agent, remote_agent, in_process_teammate, local_workflow, workflow;
// background shells, monitors, and cron tasks are left alone).
func (cs *claudeSession) handleTask(subtype string, raw map[string]any) {
	toolUseID, _ := raw["tool_use_id"].(string)
	taskID, _ := raw["task_id"].(string)
	switch subtype {
	case "task_started":
		kind, _ := raw["task_type"].(string)
		if !isSubagentTaskType(kind) {
			return
		}
		var id string
		var entry *trackedClaudeSubagent
		if taskID != "" {
			id, entry = cs.resolveSubagentID(taskID)
		}
		if id == "" && toolUseID != "" {
			id = toolUseID
		} else if id == "" && taskID != "" {
			id = taskID
		}
		if id == "" {
			return
		}
		if cs.subagents == nil {
			cs.subagents = make(map[string]*trackedClaudeSubagent)
		}
		woken := entry != nil
		if entry == nil {
			entry = cs.subagents[id]
			woken = entry != nil
		}
		background, hasBg := raw["is_backgrounded"].(bool)
		if !hasBg && (kind == "in_process_teammate" || kind == "remote_agent") {
			background = true
		}
		if entry == nil {
			entry = &trackedClaudeSubagent{id: id, taskID: taskID, background: background}
			cs.subagents[id] = entry
		} else {
			if taskID != "" && entry.taskID == "" {
				entry.taskID = taskID
			}
			entry.background = entry.background || background
			entry.finished = false
		}
		cs.ensureSubagentAliasLocked(id, id)
		if taskID != "" {
			cs.ensureSubagentAliasLocked(taskID, id)
			cs.recordStreamTaskID(taskID)
		}
		if toolUseID != "" {
			cs.ensureSubagentAliasLocked(toolUseID, id)
		}
		ev := core.SubagentEvent{ID: id, Phase: core.SubagentStarted, Background: entry.background}
		ev.Title = firstNonEmptyStr(raw, "description", "name", "agent_name")
		ev.Kind = firstNonEmptyStr(raw, "subagent_type")
		if ev.Kind == "" && kind != "local_agent" {
			if kind == "in_process_teammate" {
				ev.Kind = "teammate"
			} else {
				ev.Kind = kind
			}
		}
		if !woken {
			// A woken subagent's prompt is the notification that woke it.
			ev.Prompt, _ = raw["prompt"].(string)
		}
		if cs.wfSubagents != nil {
			cs.wfSubagents.pollSoon()
		}
		cs.emitSubagent(ev)
	case "task_progress":
		id, entry := cs.resolveSubagentID(toolUseID, taskID)
		if entry == nil || entry.finished {
			return
		}
		lastTool := firstNonEmptyStr(raw, "last_tool_name")
		desc := firstNonEmptyStr(raw, "description")
		summary := firstNonEmptyStr(raw, "summary")
		if entry.hasForwardedStep {
			if summary == "" {
				return
			}
			key := "summary:" + summary
			if key == entry.lastProgressKey {
				return
			}
			entry.lastProgressKey = key
			cs.emitSubagent(core.SubagentEvent{
				ID:    id,
				Phase: core.SubagentStep,
				Step:  core.ProgressCardEntry{Kind: core.ProgressEntryInfo, Text: summary},
			})
			return
		}
		key := lastTool + "\x00" + summary + "\x00" + desc
		if key == "\x00\x00" || key == entry.lastProgressKey {
			return
		}
		entry.lastProgressKey = key
		text := summary
		if text == "" {
			text = desc
		}
		if lastTool != "" {
			cs.emitSubagent(core.SubagentEvent{
				ID:    id,
				Phase: core.SubagentStep,
				Step:  core.ProgressCardEntry{Kind: core.ProgressEntryToolUse, Tool: lastTool, Text: text},
			})
			return
		}
		if text != "" {
			cs.emitSubagent(core.SubagentEvent{
				ID:    id,
				Phase: core.SubagentStep,
				Step:  core.ProgressCardEntry{Kind: core.ProgressEntryInfo, Text: text},
			})
		}
	case "task_updated":
		id, entry := cs.resolveSubagentID(toolUseID, taskID)
		if entry == nil {
			return
		}
		status := strings.ToLower(firstNonEmptyStr(raw, "status"))
		if (status == "running" || status == "in_progress") && entry.finished {
			entry.finished = false
			cs.emitSubagent(core.SubagentEvent{
				ID:         id,
				Phase:      core.SubagentStarted,
				Background: entry.background,
				Title:      firstNonEmptyStr(raw, "description"),
			})
		} else if isTerminalTaskStatus(status) && !entry.finished {
			entry.finished = true
			cs.emitSubagent(core.SubagentEvent{
				ID:      id,
				Phase:   core.SubagentFinished,
				Status:  normalizeTaskStatus(status),
				Summary: firstNonEmptyStr(raw, "summary", "error"),
			})
		}
	case "task_notification":
		id, entry := cs.resolveSubagentID(toolUseID, taskID)
		if entry == nil {
			return
		}
		entry.finished = true
		ev := core.SubagentEvent{ID: id, Phase: core.SubagentFinished}
		ev.Status, _ = raw["status"].(string)
		ev.Summary, _ = raw["summary"].(string)
		cs.emitSubagent(ev)
	}
}

// finishForegroundSubagent closes a foreground subagent's card when the
// Agent tool call returns, in case no task_notification reports it. The
// tool result of a background subagent only says it was launched.
func (cs *claudeSession) finishForegroundSubagent(item map[string]any, isError bool) {
	rawID, _ := item["tool_use_id"].(string)
	id, entry := cs.resolveSubagentID(rawID)
	if entry == nil || entry.background || entry.finished {
		return
	}
	entry.finished = true
	status := "completed"
	if isError {
		status = "failed"
	}
	cs.emitSubagent(core.SubagentEvent{ID: id, Phase: core.SubagentFinished, Status: status})
}

func (cs *claudeSession) emitSubagent(ev core.SubagentEvent) bool {
	evt := core.Event{
		Type:     core.EventSubagent,
		Subagent: &ev,
		Metadata: map[string]any{core.MetaParentToolUseID: ev.ID},
	}
	select {
	case cs.events <- evt:
		return true
	case <-cs.ctx.Done():
		return false
	}
}

func (cs *claudeSession) handleUser(raw map[string]any) {
	msg, ok := raw["message"].(map[string]any)
	if !ok {
		return
	}
	contentArr, ok := msg["content"].([]any)
	if !ok {
		return
	}
	for _, contentItem := range contentArr {
		item, ok := contentItem.(map[string]any)
		if !ok {
			continue
		}
		contentType, _ := item["type"].(string)
		if contentType == "text" {
			text, _ := item["text"].(string)
			if strings.HasPrefix(text, "Stop hook feedback:") {
				evt := core.Event{Type: core.EventHookRejected}
				select {
				case cs.events <- evt:
				case <-cs.ctx.Done():
					return
				}
			}
			continue
		}
		if contentType == "tool_result" {
			isError, _ := item["is_error"].(bool)
			cs.finishForegroundSubagent(item, isError)
			var result string
			switch c := item["content"].(type) {
			case string:
				result = c
			case []any:
				var parts []string
				for _, elem := range c {
					if m, ok := elem.(map[string]any); ok {
						if t, _ := m["text"].(string); t != "" {
							parts = append(parts, t)
						}
					}
				}
				result = strings.Join(parts, "\n")
			}
			if isError {
				slog.Debug("claudeSession: tool error", "content_bytes", len(result))
			}
			success := !isError
			code := 0
			if isError {
				code = 1
			}
			evt := core.Event{
				Type:         core.EventToolResult,
				ToolResult:   truncateToolResult(strings.TrimSpace(result), cs.toolResultMaxLen),
				ToolExitCode: &code,
				ToolSuccess:  &success,
			}
			select {
			case cs.events <- evt:
			case <-cs.ctx.Done():
				return
			}
		}
	}
}

// stripClaudeInternalOutput removes CLI-internal instructions that sometimes
// arrive inside assistant text and would otherwise be relayed to chat. An
// unclosed reminder is discarded through the end of the block: forwarding a
// partial internal instruction is worse than losing that malformed tail.
func stripClaudeInternalOutput(text string) string {
	const opening = "<system-reminder>"
	const closing = "</system-reminder>"
	var clean strings.Builder
	for {
		start := strings.Index(text, opening)
		if start < 0 {
			clean.WriteString(text)
			break
		}
		clean.WriteString(text[:start])
		text = text[start+len(opening):]
		end := strings.Index(text, closing)
		if end < 0 {
			break
		}
		text = text[end+len(closing):]
	}
	lines := strings.Split(clean.String(), "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.TrimSpace(strings.TrimSuffix(line, ".")) == "Continue from where you left off" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func (cs *claudeSession) handleResult(raw map[string]any) {
	var content string
	if result, ok := raw["result"].(string); ok {
		content = stripClaudeInternalOutput(result)
	}
	if sid, ok := raw["session_id"].(string); ok && sid != "" {
		cs.sessionID.Store(sid)
	}

	// On --resume, Claude Code first replays task notifications for
	// background shell tasks that did not finish before the previous process
	// exited ("Background shell command didn't finish before the previous
	// session ended"). Each one is closed with a synthetic result that has
	// origin.kind == "task-notification", no model call (num_turns == 0) and
	// an empty result. It is emitted right after the process starts — i.e.
	// after cc-connect has already written the user's prompt to stdin — so
	// forwarding it as EventResult{Done:true} makes the engine finish the
	// user's turn with "(empty response)" and push the real reply into the
	// unsolicited relay. It carries nothing to deliver, so drop it.
	if isEmptyTaskNotificationResult(raw, content) {
		slog.Info("claudeSession: dropping empty task-notification result (no model call)",
			"session_id", cs.CurrentSessionID())
		return
	}

	// Compaction events arrive as `type:"result"` with `subtype:"compact"`
	// or `subtype:"compaction"`. They are NOT turn completion — the CLI
	// is mid-task and will continue streaming subsequent tool calls and
	// assistant messages after the compaction step. Treating these as
	// Done=true would make the engine's processInteractiveEvents return
	// early and drop the rest of the turn (issue #481).
	status := sdkResultStatus(raw)
	isCompaction := isCompactionResult(raw) && status != core.ResultStatusError
	cancelledByInterrupt := false
	if isCompaction {
		slog.Info("claudeSession: mid-turn compaction event; continuing turn", "subtype", resultSubtype(raw))
	} else {
		// A non-compaction result terminates the turn, whatever its subtype.
		// `error_during_execution` is what the CLI emits for a turn ended by
		// our own interrupt; `success` is a turn that completed on its own.
		// Either way the turn is over, so release anything waiting on that fact.
		// Signalled before the cs.events send below, which can block on a slow
		// consumer — a blocked consumer must not delay the interrupt ack.
		cs.turnActive.Store(false)
		interrupted := cs.signalTurnTerminated()
		// Claude Code acknowledges our own interrupt (/stop → CancelTurn) with
		// subtype=error_during_execution and is_error=true. That is the
		// expected end of a cancelled turn, not a failure to report: keep it on
		// the EventResult path so the engine finishes the turn silently as it
		// does for any cancelled turn. Only the subtype the CLI uses for an
		// interrupt is exempt, and only while CancelTurn is waiting for it; the
		// same subtype without a pending interrupt is still a real failure.
		if interrupted && status == core.ResultStatusError && resultSubtype(raw) == "error_during_execution" {
			slog.Info("claudeSession: interrupted turn acknowledged; not reporting as an error",
				"session_id", cs.CurrentSessionID())
			cancelledByInterrupt = true
		}
	}

	// Exact context size, in order of preference:
	//
	//   1. the in-process stream-json assistant event (handleAssistant) — a
	//      per-sub-call prompt size, and the freshest thing available;
	//   2. the Claude Code JSONL transcript tail — the same per-sub-call
	//      figure, recovered from disk. This is the path that matters for
	//      providers whose assistant events carry an EMPTY usage block
	//      (measured: MiniMax-M3 sends {"input_tokens":0,"output_tokens":0}
	//      on every assistant event), where path 1 writes nothing at all.
	//
	// We deliberately do NOT use this event's own `usage` as the fallback.
	// That object is the result aggregate: its cache_read_input_tokens sums
	// every sub-call in the turn (measured: in+cc+cr walked 38377 → 38538 →
	// 38671 within one turn), so it overstates the final prompt by a factor
	// that grows with the number of sub-calls — roughly 2x on a short turn,
	// and the user's own estimate is 5-7x on a session of a dozen iterations.
	// The transcript carries the true per-call figure instead. The aggregate
	// stays in use ONLY for the EventResult billing fields below.
	//
	// output_tokens is taken from this event because output is additive (never
	// recycled across sub-calls) and the per-assistant-event output_tokens in
	// stream-json is a placeholder (typically 1). The result is the only
	// authoritative source of total tokens generated for this turn.
	var inputTokens, outputTokens, cacheCreationTokens, cacheReadTokens int
	if usage, ok := raw["usage"].(map[string]any); ok {
		inputTokens, outputTokens, cacheCreationTokens, cacheReadTokens = parseClaudeUsage(usage)
	}

	// The result event's modelUsage map is where Claude Code reports each
	// model's real context window. Remember the session model's entry so this
	// snapshot and every later one use it instead of the model-name guess,
	// which knows nothing about models with a native 1M window and no "[1m]"
	// suffix (claude-opus-5-5 reports contextWindow 1000000).
	if w := claudeModelUsageContextWindow(raw, cs.GetModel()); w > 0 {
		cs.reportedCtxWindow.Store(int64(w))
	}

	// Path 2: consult the transcript when the in-process snapshot is absent.
	cs.usageMu.Lock()
	haveExact := cs.lastUsage != nil && cs.usageSource == "event"
	cs.usageMu.Unlock()

	if !haveExact {
		if u, _ := tailUsageFromTranscript(cs.transcriptPath(), transcriptRecoveryWindow, cs.ctxWindowOverride); u != nil {
			cs.usageMu.Lock()
			// A recovered snapshot is a placeholder and a result snapshot is an
			// aggregate — the transcript's per-call figure supersedes both.
			cs.lastUsage = u
			cs.usageSource = "transcript"
			cs.usageMu.Unlock()
		}
		// A nil u means the transcript is absent, unreadable, or carries no
		// usable assistant record yet (the first turn of a fresh session).
		// Leave lastUsage alone rather than substituting this event's
		// aggregate — that substitution is what produced the overestimate.
	}

	cs.usageMu.Lock()
	if cs.lastUsage != nil {
		// The snapshot was taken before this event (by handleAssistant, or
		// read from the transcript tail by the model id recorded there), so
		// on the first turn it still carries the guess. Correct it now, before
		// EventResult makes the engine render the footer.
		if w := cs.knownContextWindow(); w > 0 {
			cs.lastUsage.ContextWindow = w
		}
		if outputTokens > 0 {
			cs.lastUsage.OutputTokens = outputTokens
			cs.lastUsage.TotalTokens = cs.lastUsage.UsedTokens + outputTokens
		}
	}
	cs.usageMu.Unlock()

	if !isCompaction && cs.wfSubagents != nil {
		cs.wfSubagents.syncNow()
	}

	evt := core.Event{
		Type:                     core.EventResult,
		Content:                  content,
		SessionID:                cs.CurrentSessionID(),
		Done:                     !isCompaction,
		ResultStatus:             status,
		InputTokens:              inputTokens,
		OutputTokens:             outputTokens,
		CacheCreationInputTokens: cacheCreationTokens,
		CacheReadInputTokens:     cacheReadTokens,
	}
	switch {
	case cancelledByInterrupt:
		// The interrupt result carries no answer of its own. Drop any text so
		// the engine delivers only what was already streamed, or nothing.
		evt.Content = ""
	case status == core.ResultStatusError:
		evt.Type = core.EventError
		evt.Error = sdkResultError(raw)
		// Keep provider payloads out of user-visible terminal replies.
		evt.Content = evt.Error.Error()
	}
	if !isCompaction {
		// Claude Code sets the typed api_error kind "usage_limit_reached" on
		// the turn's result when the account's usage limit refused the request
		// (checked against CLI 2.1.308); api_error_status is the HTTP status.
		// Result text and a bare HTTP 429 are deliberately not enough. This
		// more specific classification overrides the generic SDK failure.
		isError, _ := raw["is_error"].(bool)
		code, _ := raw["api_error"].(string)
		httpStatus, hasStatus := raw["api_error_status"].(float64)
		if isError && code == "usage_limit_reached" && (!hasStatus || httpStatus == 429 || httpStatus == 402) {
			evt.Type = core.EventError
			evt.Content = ""
			evt.Error = fmt.Errorf("quota exhausted")
			evt.Metadata = map[string]any{"quota_exhausted": true, "quota_resets_at": cs.quotaReset, "quota_credits_required": cs.quotaCredits}
		}
		cs.quotaReset = 0
		cs.quotaCredits = false
	}
	select {
	case cs.events <- evt:
	case <-cs.ctx.Done():
		return
	}
}

func (cs *claudeSession) handleControlRequest(raw map[string]any) {
	requestID, _ := raw["request_id"].(string)
	request, _ := raw["request"].(map[string]any)
	if request == nil {
		return
	}
	subtype, _ := request["subtype"].(string)
	if subtype != "can_use_tool" {
		slog.Debug("claudeSession: unknown control request subtype", "subtype", subtype)
		return
	}

	toolName, _ := request["tool_name"].(string)
	input, _ := request["input"].(map[string]any)
	isAskUserQuestion := toolName == "AskUserQuestion"
	// An explicit hook ask takes precedence over automatic allows.
	reasonType, _ := request["decision_reason_type"].(string)
	requiresReview := reasonType == "hook"

	if cs.autoApprove.Load() && !isAskUserQuestion && !requiresReview {
		slog.Debug("claudeSession: auto-approving", "request_id", requestID, "tool", toolName)
		_ = cs.RespondPermission(requestID, core.PermissionResult{
			Behavior:     "allow",
			UpdatedInput: input,
		})
		return
	}
	if cs.dontAsk.Load() && !isAskUserQuestion {
		slog.Debug("claudeSession: auto-denying", "request_id", requestID, "tool", toolName)
		_ = cs.RespondPermission(requestID, core.PermissionResult{
			Behavior: "deny",
			Message:  "Permission mode is set to dontAsk.",
		})
		return
	}
	if cs.acceptEditsOnly.Load() && isClaudeEditTool(toolName) && !requiresReview {
		slog.Debug("claudeSession: auto-approving edit tool", "request_id", requestID, "tool", toolName)
		_ = cs.RespondPermission(requestID, core.PermissionResult{
			Behavior:     "allow",
			UpdatedInput: input,
		})
		return
	}

	// Do not replay hooks after Claude Code has already explicitly requested review.
	if !requiresReview {
		hctx := hookContext{
			sessionID:      cs.CurrentSessionID(),
			toolName:       toolName,
			toolInput:      input,
			cwd:            cs.workDir,
			permissionMode: cs.permissionModeValue(),
			transcriptPath: cs.transcriptPath(),
		}
		if decision, ok := cs.ccHooks.tryHook(cs.ctx, hctx); ok {
			slog.Info("claudeSession: hook decided",
				"request_id", requestID, "tool", toolName, "behavior", decision.Behavior)
			result := core.PermissionResult{
				Behavior:     decision.Behavior,
				UpdatedInput: input,
			}
			if decision.Behavior == "deny" && decision.Message != "" {
				result.Message = decision.Message
			}
			_ = cs.RespondPermission(requestID, result)
			return
		}
	}

	slog.Info("claudeSession: permission request", "request_id", requestID, "tool", toolName)
	evt := core.Event{
		Type:                     core.EventPermissionRequest,
		PermissionRequiresReview: requiresReview,
		RequestID:                requestID,
		ToolName:                 toolName,
		ToolInput:                summarizeInput(toolName, input),
		ToolInputRaw:             input,
	}

	if isAskUserQuestion {
		evt.Questions = parseUserQuestions(input)
	}

	select {
	case cs.events <- evt:
	case <-cs.ctx.Done():
		return
	}
}

// Send writes a user message (with optional images and files) to the Claude process stdin.
// Images are sent as base64 in the multimodal content array.
// Files are saved to local temp files and referenced in the text prompt
// so Claude Code can read them with its built-in tools.
func (cs *claudeSession) Send(prompt string, messageID string, images []core.ImageAttachment, files []core.FileAttachment) error {
	if !cs.alive.Load() {
		return fmt.Errorf("session process is not running")
	}

	// Refresh before each turn to pick up settings reloaded by the CLI.
	// This is best effort: sending the prompt never waits for a response.
	cs.requestAppliedSettings()

	if len(images) == 0 && len(files) == 0 {
		return cs.writeJSON(map[string]any{
			"type":    "user",
			"message": map[string]any{"role": "user", "content": prompt},
		})
	}

	attachDir := filepath.Join(cs.workDir, ".cc-connect", "attachments")
	if err := os.MkdirAll(attachDir, 0o755); err != nil {
		slog.Warn("claudeSession: mkdir attachments failed", "error", err, "path", attachDir)
	}

	var parts []map[string]any
	var savedPaths []string

	// Save and encode images
	for i, img := range images {
		ext := core.ExtFromMime(img.MimeType)
		fname := fmt.Sprintf("img_%d_%d%s", time.Now().UnixMilli(), i, ext)
		fpath := filepath.Join(attachDir, fname)
		if err := os.WriteFile(fpath, img.Data, 0o644); err != nil {
			slog.Error("claudeSession: save image failed", "error", err)
			continue
		}
		savedPaths = append(savedPaths, fpath)
		slog.Debug("claudeSession: image saved", "path", fpath, "size", len(img.Data))

		mimeType := img.MimeType
		if mimeType == "" {
			mimeType = "image/png"
		}
		parts = append(parts, map[string]any{
			"type": "image",
			"source": map[string]any{
				"type":       "base64",
				"media_type": mimeType,
				"data":       base64.StdEncoding.EncodeToString(img.Data),
			},
		})
	}

	// Save files to disk so Claude Code can read them
	filePaths := core.SaveFilesToDisk(cs.workDir, messageID, files)

	// Build text part: user prompt + file path references
	textPart := prompt
	if textPart == "" && len(filePaths) > 0 {
		textPart = "Please analyze the attached file(s)."
	} else if textPart == "" {
		textPart = "Please analyze the attached image(s)."
	}
	if len(savedPaths) > 0 {
		textPart += "\n\n(Images also saved locally: " + strings.Join(savedPaths, ", ") + ")"
	}
	if len(filePaths) > 0 {
		textPart += "\n\n(Files saved locally, please read them: " + strings.Join(filePaths, ", ") + ")"
	}
	parts = append(parts, map[string]any{"type": "text", "text": textPart})

	return cs.writeJSON(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": parts},
	})
}

// RespondPermission writes a control_response to the Claude process stdin.
func (cs *claudeSession) RespondPermission(requestID string, result core.PermissionResult) error {
	if !cs.alive.Load() {
		return fmt.Errorf("session process is not running")
	}

	var permResponse map[string]any
	if result.Behavior == "allow" {
		updatedInput := result.UpdatedInput
		if updatedInput == nil {
			updatedInput = make(map[string]any)
		}
		permResponse = map[string]any{
			"behavior":     "allow",
			"updatedInput": updatedInput,
		}
	} else {
		msg := result.Message
		if msg == "" {
			msg = "The user denied this tool use. Stop and wait for the user's instructions."
		}
		permResponse = map[string]any{
			"behavior": "deny",
			"message":  msg,
		}
	}

	controlResponse := map[string]any{
		"type": "control_response",
		"response": map[string]any{
			"subtype":    "success",
			"request_id": requestID,
			"response":   permResponse,
		},
	}

	slog.Debug("claudeSession: permission response", "request_id", requestID, "behavior", result.Behavior)
	return cs.writeJSON(controlResponse)
}

func (cs *claudeSession) writeJSON(v any) error {
	cs.stdinMu.Lock()
	defer cs.stdinMu.Unlock()

	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if _, err := cs.stdin.Write(append(data, '\n')); err != nil {
		return fmt.Errorf("write stdin: %w", err)
	}
	// A successfully delivered user message opens a turn. Recorded here rather
	// than in Send so both Send paths (plain text and attachment) are covered,
	// and so a failed write never marks a turn that the CLI will never see.
	// handleResult clears it when the turn terminates.
	if m, ok := v.(map[string]any); ok && m["type"] == "user" {
		cs.turnActive.Store(true)
	}
	return nil
}

func isClaudeEditTool(toolName string) bool {
	switch toolName {
	case "Edit", "Write", "NotebookEdit", "MultiEdit":
		return true
	default:
		return false
	}
}

// setPermissionMode configures automatic permission handling. AskUserQuestion
// remains interactive even in bypassPermissions and dontAsk modes.
func (cs *claudeSession) setPermissionMode(mode string) {
	cs.permissionMode.Store(mode)
	cs.autoApprove.Store(mode == "bypassPermissions")
	cs.acceptEditsOnly.Store(mode == "acceptEdits")
	cs.dontAsk.Store(mode == "dontAsk")
}

func (cs *claudeSession) SetLiveMode(mode string) bool {
	current, _ := cs.permissionMode.Load().(string)
	if mode == "auto" || mode == "plan" || current == "auto" || current == "plan" {
		return false
	}
	cs.setPermissionMode(mode)
	return true
}

func (cs *claudeSession) Events() <-chan core.Event {
	return cs.events
}

func (cs *claudeSession) CurrentSessionID() string {
	v, _ := cs.sessionID.Load().(string)
	return v
}

func (cs *claudeSession) CurrentCwd() string {
	v, _ := cs.cwd.Load().(string)
	return v
}

func (cs *claudeSession) permissionModeValue() string {
	v, _ := cs.permissionMode.Load().(string)
	return v
}

// transcriptPath returns the path to the Claude Code JSONL transcript
// for the current session, or "" if it cannot be determined.
func (cs *claudeSession) transcriptPath() string {
	if cs.transcriptOverride != "" {
		return cs.transcriptOverride
	}
	sessionID := cs.CurrentSessionID()
	if sessionID == "" || cs.workDir == "" {
		return ""
	}
	// Resolve the config home from the session process env so a per-project
	// CLAUDE_CONFIG_DIR lands on the right projects tree; cmd may be nil for
	// externally-attached sessions, in which case we fall back to ~/.claude.
	configHome := configHomeFromEnv(cs.cmdEnv())
	if configHome == "" {
		return ""
	}
	absWorkDir, err := filepath.Abs(cs.workDir)
	if err != nil {
		return ""
	}
	projectDir := findProjectDir(configHome, absWorkDir)
	if projectDir == "" {
		return ""
	}
	return filepath.Join(projectDir, sessionID+".jsonl")
}

// cmdEnv returns the environment of the underlying claude process (empty
// when the process is not available).
func (cs *claudeSession) cmdEnv() []string {
	if cs.cmd == nil || cs.cmd.Env == nil {
		return nil
	}
	return cs.cmd.Env
}

// getSettingsRequestID prefixes cc-connect's own settings request IDs.
const getSettingsRequestID = "cc-connect-get-settings"

// requestAppliedSettings invalidates the previous snapshot and asks the CLI
// for its current applied effort. Unsupported requests need no response and
// never block waiting for one; the footer falls back to the spawn-time flag.
func (cs *claudeSession) requestAppliedSettings() {
	cs.effortMu.Lock()
	cs.settingsSequence++
	requestID := fmt.Sprintf("%s-%d", getSettingsRequestID, cs.settingsSequence)
	cs.settingsRequestID = requestID
	cs.appliedEffort = ""
	cs.effortMu.Unlock()
	if cs.stdin == nil {
		return
	}
	if err := cs.writeJSON(map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request":    map[string]any{"subtype": "get_settings"},
	}); err != nil {
		slog.Debug("claudeSession: get_settings request failed")
	}
}

// updateActiveModel discards settings read for a previous model. Settings
// requests are sequenced so a late response cannot restore that stale value.
func (cs *claudeSession) updateActiveModel(model string) {
	previous, _ := cs.activeModel.Load().(string)
	cs.activeModel.Store(model)
	if previous != "" && previous != model {
		cs.requestAppliedSettings()
	}
}

// handleControlResponse reads only the applied effort. The full response,
// error text and other untrusted fields may contain credentials; never log
// them, including for unsupported requests or changed protocol envelopes.
func (cs *claudeSession) handleControlResponse(raw map[string]any) {
	resp, _ := raw["response"].(map[string]any)
	cs.effortMu.Lock()
	defer cs.effortMu.Unlock()
	if id, _ := resp["request_id"].(string); id == "" || id != cs.settingsRequestID {
		return
	}
	if subtype, _ := resp["subtype"].(string); subtype != "success" {
		slog.Debug("claudeSession: get_settings unavailable")
		return
	}
	payload, _ := resp["response"].(map[string]any)
	applied, _ := payload["applied"].(map[string]any)
	effort, _ := applied["effort"].(string)
	// These are display values, deliberately independent of normalizeEffort:
	// the CLI may support levels not yet offered by cc-connect's menu.
	switch effort = strings.TrimSpace(effort); effort {
	case "low", "medium", "high", "xhigh", "max":
		cs.appliedEffort = effort
	}
}

// GetReasoningEffort returns the latest effort reported by the CLI, falling
// back to the spawn-time --effort flag until a current response is available.
func (cs *claudeSession) GetReasoningEffort() string {
	cs.effortMu.Lock()
	defer cs.effortMu.Unlock()
	if cs.appliedEffort != "" {
		return cs.appliedEffort
	}
	return cs.configuredEffort
}

// GetModel returns the model id reported by the CLI's init event (e.g.
// "claude-opus-4-7[1m]"). Returns "" until the init event has been seen.
func (cs *claudeSession) GetModel() string {
	if v, ok := cs.activeModel.Load().(string); ok {
		return v
	}
	return ""
}

// GetWorkDir returns the working directory this session was started in.
func (cs *claudeSession) GetWorkDir() string {
	return cs.workDir
}

// GetContextUsage returns a snapshot of the most recent per-turn context
// usage, or nil if no result event has been observed yet.
func (cs *claudeSession) GetContextUsage() *core.ContextUsage {
	cs.usageMu.Lock()
	defer cs.usageMu.Unlock()
	if cs.lastUsage == nil {
		return nil
	}
	clone := *cs.lastUsage
	return &clone
}

func (cs *claudeSession) Alive() bool {
	return cs.alive.Load()
}

// CancelTurn implements core.AgentSessionCanceller. Asks Claude Code
// to interrupt the current generation over the existing stream-json
// stdin channel — `{"type":"control_request","request":{"subtype":
// "interrupt"}, "request_id": "..."}`. The CLI replies with a
// `control_response`, emits a `result` event that terminates the turn
// (subtype="error_during_execution"), and returns to its idle-waiting
// state with the same Claude session ID. The subprocess stays alive
// and stdin stays open so the next user message can be delivered
// without a re-spawn — matching TUI Esc/Ctrl+C semantics through the
// stream-json wire protocol instead of an in-process AbortController
// (TUI-only) or an OS signal (which closes stdin in stream-json mode
// and is unreliable on Windows).
//
// Verified empirically against Claude Code v2.x in --input-format
// stream-json mode; see /tmp/cc-cancel-verify/v7 in the local fork.
//
// 🔴 2026-10-01 加了确认步骤（原实现是 fire-and-forget，PR #1765 评审时
// 被标为 P3 "no protocol handshake to detect this"）。
//
// 症状：写完 interrupt 就返回 nil，飞书秒回「执行已停止」，但 bot 还在继续
// 干活。生产日志（2026-10-01，9 次 interrupt）显示**只有约一半真的停了**：
// 停的那几次 interrupt 之后 5~20s 无事件；没停的那几次在 0.00~1.42s 后
// 事件流原样继续（system → assistant → user …），全程没有 result 事件。
//
// 为什么不能只看 control_response：它只表示「请求收到了、队列是空的」
// （`still_queued: []`），**不表示这一轮结束了**。没停的那些次里
// control_response 照样是 subtype=success。
//
// 真正的终止信号是随后的 result 事件。对照实验（CLI 2.1.245，stream-json）：
// interrupt 打在正在生成的 turn 上，同一毫秒内就收到
// `result / error_during_execution`，进程保持存活 —— 正是这里想要的语义。
// 所以协议本身没问题，缺的是「等它，并兜底」。
//
// 现在：装 waiter → 写 interrupt → 等 result。
//   - 收到 result          → 真的停了，返回 nil，session 留着复用
//   - 超时 / 进程退出       → 返回 error，engine 走 normalCleanup → Close()
//     （stdin close → SIGTERM → SIGKILL）
//
// 空闲 session（turnActive=false）直接返回 nil：没有 turn 可中断，也不会有
// result 事件，不该白白等满超时。
func (cs *claudeSession) CancelTurn() error {
	cs.stdinMu.Lock()
	stdinClosed := cs.stdin == nil
	cs.stdinMu.Unlock()
	if stdinClosed {
		return fmt.Errorf("claudecode: stdin closed, session torn down")
	}
	if !cs.alive.Load() {
		return fmt.Errorf("claudecode: process not alive")
	}
	// Nothing is running: no result event is coming, so waiting would just add
	// the timeout to every idle /stop. The session is already in the state the
	// caller asked for.
	if !cs.turnActive.Load() {
		return nil
	}

	timeout := cs.cancelConfirmTimeout
	if timeout <= 0 {
		timeout = defaultCancelConfirmTimeout
	}

	// Install the waiter BEFORE the write. The CLI can emit the terminating
	// result in the same millisecond as the control_response ack, so a waiter
	// installed after writeJSON returns could miss it and time out on a turn
	// that actually stopped.
	wait, waiting := cs.beginCancelWait()
	if !waiting {
		// The turn ended between the check above and the registration; no
		// result is coming, so there is nothing left to wait for.
		return nil
	}
	defer cs.endCancelWait(wait)

	requestID := fmt.Sprintf("interrupt-%d", time.Now().UnixNano())
	if err := cs.writeJSON(map[string]any{
		"type":       "control_request",
		"request_id": requestID,
		"request":    map[string]any{"subtype": "interrupt"},
	}); err != nil {
		return fmt.Errorf("claudecode: write interrupt: %w", err)
	}

	select {
	case <-wait:
		slog.Info("claudeSession: interrupt confirmed, turn terminated",
			"request_id", requestID)
		return nil
	case <-cs.done:
		return fmt.Errorf("claudecode: process exited while cancelling turn")
	case <-time.After(timeout):
		return fmt.Errorf("claudecode: no result event within %s of interrupt "+
			"(request_id=%s) — the turn is probably still running; "+
			"falling back to Close()", timeout, requestID)
	}
}

// beginCancelWait registers a waiter for the current turn's terminating result
// and returns it. The confirmation is a property of the turn, not of the
// caller, so concurrent cancels all share it: every registered waiter is woken
// when the result arrives. A caller that stops waiting early removes its own
// waiter with endCancelWait.
//
// The turnActive check and the registration happen under cancelMu, which
// signalTurnTerminated also takes. Either the waiter is registered before the
// terminating result clears the set and is woken, or the turn already ended and
// the caller is told there is nothing to wait for. A separate check outside the
// lock would leave a window where the result arrives between the check and the
// registration, and the caller would wait out the full timeout for an event
// that has already happened.
func (cs *claudeSession) beginCancelWait() (chan struct{}, bool) {
	cs.cancelMu.Lock()
	defer cs.cancelMu.Unlock()
	if !cs.turnActive.Load() {
		return nil, false
	}
	ch := make(chan struct{})
	if cs.cancelWaiters == nil {
		cs.cancelWaiters = make(map[chan struct{}]struct{})
	}
	cs.cancelWaiters[ch] = struct{}{}
	return ch, true
}

// endCancelWait removes this caller's waiter, and only this caller's: with
// concurrent cancels the set holds every caller's waiter.
func (cs *claudeSession) endCancelWait(ch chan struct{}) {
	cs.cancelMu.Lock()
	delete(cs.cancelWaiters, ch)
	cs.cancelMu.Unlock()
}

// signalTurnTerminated wakes every caller waiting on the turn. Safe to call
// with no waiters registered. It reports whether a CancelTurn caller was
// waiting, i.e. whether the turn ended while our interrupt was pending.
func (cs *claudeSession) signalTurnTerminated() bool {
	cs.cancelMu.Lock()
	waiters := cs.cancelWaiters
	cs.cancelWaiters = nil
	cs.cancelMu.Unlock()
	for ch := range waiters {
		close(ch)
	}
	return len(waiters) > 0
}

// defaultCancelConfirmTimeout bounds how long CancelTurn waits for the CLI to
// confirm the interrupted turn actually ended, before handing off to Close().
//
// The CLI emits the terminating result in the same millisecond as the
// control_response ack when it is able to interrupt at all (measured on
// 2.1.245), so the wait is only ever paid in the failure case. 5s matches
// defaultGracefulStopTimeout so the worst-case /stop cost — confirm timeout
// plus the Close() escalation ladder — stays in the same ballpark as the
// pre-#1765 behaviour, instead of stacking two long waits.
const defaultCancelConfirmTimeout = 5 * time.Second

// defaultGracefulStopTimeout 是 Close() Phase 1「关掉 stdin、等它自己干净退出」
// 的等待上限。
//
// 🔴 2026-07-31 从 120s 降到 5s（Cheney 实测逼出来的）。
//
// 症状：按 /stop，飞书**立刻**回「执行已停止」，但 bot **还在继续干活、继续说话**，
// 连按好几次都一样。实测时间线：
//
//	17:45:20 /stop → 17:47:20 graceful 超时才发 SIGTERM → 17:47:29 真死，**用时 2 分 09 秒**。
//
// 那 2 分钟里它照常写库、照常推消息 —— 而用户按 /stop 的原因恰恰是**它正在做错的事**。
//
// 为什么原来是 120s：注释写着「to match claude-mem's Stop hook timeout」——
// 留时间给 Stop 钩子（如 claude-mem 的会话摘要）跑完。
// 🔴 但这台机器上**根本没有任何 Stop hook**（全局 settings 只有 PreToolUse + SessionStart，
// 五个 bot 项目也都没有，claude-mem 未安装）。**那 120 秒在等一个不存在的东西。**
//
// 为什么 graceful 对"正在干活"根本不管用：Claude Code 只有在**当前这一轮跑完**之后
// 才会理会 stdin EOF。它要是正卡在一个长工具调用里，等多久都没用 —— 等的不是"它快好了"，
// 是"这一轮什么时候结束"。所以对 /stop 这个语义（**现在就停**），graceful 窗口只该覆盖
// 「它本来就闲着」这一种情况，剩下的一律交给 SIGTERM/SIGKILL。
//
// 5s 的取舍：闲置会话关 stdin 后 1s 内就退，5s 是宽裕的余量；真在跑的会话则
// 5s + 5s(SIGTERM) ≈ **10 秒内**被强杀，用户体感是"按了就停"。
//
// ⚠️ **哪天真装了 Stop hook（claude-mem 之类），必须回来重新评估这个值** ——
// 5s 会把钩子切掉，而且是无声的。届时正确做法是按"用户主动 /stop"和"系统内部回收"
// 分成两个窗口，而不是把这个数字调回 120s。
const defaultGracefulStopTimeout = 5 * time.Second

func (cs *claudeSession) Close() error {
	// Best-effort cleanup of the --append-system-prompt-file temp file on
	// every exit path. The file is small (~9KB) and OS temp cleanup also
	// eventually claims it, but explicit removal keeps workdirs tidy.
	defer func() {
		if cs.promptFilePath != "" {
			_ = os.Remove(cs.promptFilePath)
		}
	}()

	// Phase 1: Close stdin to signal EOF. Claude Code exits cleanly on
	// stdin close, running Stop hooks (e.g. claude-mem session summary).
	cs.stdinMu.Lock()
	if err := cs.stdin.Close(); err != nil {
		slog.Warn("claudeSession: close stdin", "error", err)
	}
	cs.stdinMu.Unlock()

	graceful := cs.gracefulStopTimeout
	if graceful <= 0 {
		graceful = 8 * time.Second // legacy fallback
	}

	select {
	case <-cs.done:
		slog.Info("claudeSession: exited cleanly after stdin close")
		return nil
	case <-time.After(graceful):
		slog.Warn("claudeSession: graceful stop timed out, sending SIGTERM",
			"timeout", graceful)
	}

	// Phase 2: SIGTERM the whole process group — gives the process and its
	// descendants (e.g. MCP server bridges) a second chance to run cleanup
	// handlers that respond to signals but not stdin EOF.
	if err := signalProcessGroup(cs.cmd, syscall.SIGTERM); err != nil {
		slog.Warn("claudeSession: signal SIGTERM", "error", err)
	}

	select {
	case <-cs.done:
		slog.Info("claudeSession: exited after SIGTERM")
		return nil
	case <-time.After(5 * time.Second):
		slog.Warn("claudeSession: SIGTERM timed out, sending SIGKILL")
	}

	// Phase 3: SIGKILL the whole process group — last resort. Using a
	// group-wide kill ensures grandchildren (Claude Code's MCP servers
	// such as the Telegram bridge) are reaped along with the direct child;
	// otherwise they can survive as orphans and spin at 100% CPU.
	//
	// A single taskkill /T /F attempt can lose a race against a
	// still-forking descendant tree (e.g. an MCP server process spawned
	// moments earlier) and report a PID as "could not be terminated" even
	// though a repeat attempt kills it cleanly. Retry a few times before
	// giving up, and bound the final wait so a kill that silently failed
	// to take effect cannot hang this goroutine — and by extension the
	// caller's abandon-timeout — forever.
	cs.cancel()
	const killAttempts = 3
	var killErr error
	for attempt := 1; attempt <= killAttempts; attempt++ {
		if killErr = forceKillCmd(cs.cmd); killErr == nil {
			break
		}
		slog.Warn("claudeSession: force kill attempt failed",
			"attempt", attempt, "max_attempts", killAttempts, "error", killErr)
		select {
		case <-cs.done:
			slog.Info("claudeSession: exited during force-kill retries")
			return nil
		case <-time.After(2 * time.Second):
		}
	}

	select {
	case <-cs.done:
		return nil
	case <-time.After(10 * time.Second):
		pid := -1
		if cs.cmd != nil && cs.cmd.Process != nil {
			pid = cs.cmd.Process.Pid
		}
		if killErr != nil {
			return fmt.Errorf("process tree (pid %d) still alive after SIGKILL retries: %w", pid, killErr)
		}
		return fmt.Errorf("process tree (pid %d) still alive 10s after SIGKILL reported success", pid)
	}
}

// shellJoinArgs joins args into a single string, quoting any arg that
// contains whitespace so that a shell-style splitter (like my_cli's
// splitCommandLine) preserves each arg as one token.
//
// Uses single quotes because some splitters (e.g. my_cli) don't support
// backslash escapes inside double quotes. For values containing single
// quotes, we close the single-quoted segment, add an escaped single
// quote, and reopen: 'it'\”s' → it's
func shellJoinArgs(args []string) string {
	var b strings.Builder
	for i, a := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		if !strings.ContainsAny(a, " \t\n\r'\"\\") {
			b.WriteString(a)
			continue
		}
		b.WriteByte('\'')
		for _, c := range a {
			if c == '\'' {
				b.WriteString("'\\''")
			} else {
				b.WriteRune(c)
			}
		}
		b.WriteByte('\'')
	}
	return b.String()
}

// contextWindow returns the window the "ctx N%" indicator divides by: the
// configured override, then the size Claude Code reported for this session's
// model, then the model-name heuristic applied to model.
func (cs *claudeSession) contextWindow(model string) int {
	if w := cs.knownContextWindow(); w > 0 {
		return w
	}
	return claudeContextWindow(model, 0)
}

// knownContextWindow returns the window that needs no guessing — the
// configured context_window_tokens override, else the size Claude Code
// reported in a result event's modelUsage — or 0 when neither is available.
// The override wins because it is an explicit operator choice.
func (cs *claudeSession) knownContextWindow() int {
	if cs.ctxWindowOverride > 0 {
		return cs.ctxWindowOverride
	}
	return int(cs.reportedCtxWindow.Load())
}

// claudeModelUsageContextWindow returns the contextWindow that a result
// event's modelUsage map reports for model, or 0 when it reports none.
//
// The map has one entry per model the turn used, keyed by the id the init
// event reports ("claude-opus-5-5", "claude-sonnet-5-5[1m]"). A turn that ran
// a subagent on another model therefore carries that model's entry too, and
// its window can differ from the session's. Only the session model's entry
// counts: when model is known but absent from the map the answer is 0, never
// whichever other entry happens to be there. A sole entry is taken only while
// the session model is still unknown.
func claudeModelUsageContextWindow(raw map[string]any, model string) int {
	byModel, _ := raw["modelUsage"].(map[string]any)
	if len(byModel) == 0 {
		return 0
	}
	windowOf := func(v any) int {
		entry, _ := v.(map[string]any)
		if w := asInt(entry["contextWindow"]); w > 0 {
			return w
		}
		return 0
	}
	if model == "" {
		if len(byModel) == 1 {
			for _, v := range byModel {
				return windowOf(v)
			}
		}
		return 0
	}
	if v, ok := byModel[model]; ok {
		return windowOf(v)
	}
	for k, v := range byModel {
		if strings.EqualFold(k, model) {
			return windowOf(v)
		}
	}
	return 0
}

// claudeContextWindow returns the context window size (tokens) that best
// matches the given Claude model id. Used as a fallback when the stream-json
// result event does not carry a modelUsage map. The "[1m]" suffix
// (case-insensitive) signals the 1M-context variants; everything else
// defaults to the standard 200k window.
// override (set from `[projects.agent.options].context_window_tokens`)
// wins over the model-name heuristic when > 0. This lets operators pin a
// specific window size for custom routers, fine-tuned models, or non-Claude
// endpoints whose model id does not match Claude Code's naming scheme.
func claudeContextWindow(model string, override int) int {
	if override > 0 {
		return override
	}
	lower := strings.ToLower(strings.TrimSpace(model))
	if lower == "" {
		return 200_000
	}
	if strings.Contains(lower, "[1m]") {
		return 1_000_000
	}
	return 200_000
}

// filterEnv returns a copy of env with entries matching the given key removed.
func filterEnv(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}
