# Usage Guide

[English](usage.md) | [中文](usage.zh-CN.md) | [Русский](usage.ru.md)

Complete guide to using cc-connect features.

## Table of Contents

- [Session Management](#session-management)
  - [Background tasks](#background-tasks)
- [Permission Modes](#permission-modes)
- [API Provider Management](#api-provider-management)
- [Model Selection](#model-selection)
- [Work Directory Switching (`/dir`, `/cd`)](#work-directory-switching-dir-cd)
- [Feishu Setup CLI](#feishu-setup-cli)
- [Weixin (personal) Setup CLI](#weixin-personal-setup-cli)
- [Claude Code Router Integration](#claude-code-router-integration)
- [Claude Code PermissionRequest Hooks](#claude-code-permissionrequest-hooks)
- [Voice Messages (STT)](#voice-messages-speech-to-text)
- [Voice Reply (TTS)](#voice-reply-text-to-speech)
- [Image and File Send-Back](#image-and-file-send-back)
- [Lifecycle Hooks](#lifecycle-hooks)
- [Scheduled Tasks (Cron)](#scheduled-tasks-cron)
- [Shell Configuration](#shell-configuration)
- [Multi-Bot Relay](#multi-bot-relay)
- [Daemon Mode](#daemon-mode)
- [Multi-Workspace Mode](#multi-workspace-mode)
- [Web Admin Dashboard (Beta)](#web-admin-dashboard-beta)
- [Bridge — External Adapter Access (Beta)](#bridge--external-adapter-access-beta)
- [Configuration Reference](#configuration-reference)

---

## Session Management

Each user gets an independent session with full conversation context. Manage sessions via slash commands:

| Command | Description |
|---------|-------------|
| `/new [name]` | Start a new session |
| `/list` | List sessions in the current conversation |
| `/switch <id>` | Switch to a different session |
| `/current` | Show current session info |
| `/history [n]` | Show last n messages (default 10; each entry follows `[display].history_max_len`, default 1000) |
| `/usage` | Show account/model quota usage (if supported) |
| `/compress` | Compact the current conversation (if supported) |
| `/provider [...]` | Manage API providers |
| `/model` | Choose an available model |
| `/model list` | Show the full model list as text |
| `/model switch <alias>` | Switch by model name, alias, or list number |
| `/dir [path]` | Show or switch the agent work directory |
| `/allow <tool>` | Pre-allow a tool (next session) |
| `/reasoning [level]` | View or switch reasoning effort (for example, Codex or Antigravity with `--effort`) |
| `/mode [name]` | View or switch permission mode |
| `/retry [new text]` | Revert the latest turn and resend it, optionally with new text (OpenCode). Alias: `/redo` |
| `/stop` | Stop current execution |
| `/ps <message>` / `/btw <message>` | Send a supplement to the running task |
| `/bg` | Move the running task to the background and open a new conversation. When idle, show existing tasks. |
| `/bg list [page]` | Show the foreground number, quota, tasks needing attention, running tasks and recent results |
| `/bg history [page]` | Browse current and archived background conversations, 10 per page |
| `/bg show <n>` | Read the latest question and saved result without switching conversations |
| `/bg stop <n>` | Stop task `n` and keep the conversation |
| `/bg allow <n>` / `/bg deny <n>` | Decide a pending tool request for task `n` |
| `/fg [n]` | Return to task `n` or show the overview if you omit the number |
| `/help` | Show available commands |

The `/bg` and `/fg` commands are opt-in. Enable `[background] enabled = true` before using them; see [Background tasks](#background-tasks).

For a foreground tool request, reply **allow**, **deny** or **allow all**. Background approvals use the numbered commands above or the original prompt’s buttons.

With Antigravity, `/usage` displays the remaining quota and reset times for all model groups reported by `agy usage`. `/compress` sends Antigravity's native `/compact` command in the current session (in print mode, `agy` CLI 1.2.15 or newer validates a completed checkpoint; on ACP-capable builds, `/compact` is forwarded directly to the active ACP session).

Use `/ps` (or `/btw`) to add instructions while a task is running. An idle session rejects the command. The delivery confirmation means the bridge sent the request, not that the agent has finished processing it.

With Pi, enable `rpc = true` for native steering: the supplement is queued for the next model call, after the current assistant turn's tool calls. If Pi has already finished while the bridge is still delivering its reply, the supplement is queued for a follow-up turn. Pi's default JSON mode keeps its existing one-shot sending behavior; it cannot inject into an already running process.

Codex `/ps` steering requires an app-server that implements `turn/steer` (codex-cli 0.166.0 or newer). Older CLIs return a method-not-supported error; upgrade the Codex CLI to use this feature.

Use `/retry` (alias `/redo`) when the latest reply failed or went wrong. For OpenCode sessions it reverts the latest user message and its reply through OpenCode's native revert API, then sends the same text again; `/retry <new text>` sends the replacement text instead. Only the latest turn can be retried. A turn that already called tools is refused so external side effects are not repeated, and nothing is reverted if OpenCode's latest message does not match the last message in cc-connect's history. If the latest turn has 100 or more messages after the user message, its user message is out of reach and `/retry` says so instead of reverting. Attachments are not resent, only the text. Agents without a revert API reply that the command is not supported.

### Resume a Claude Code session in a terminal

For an active Claude Code session, `/current` includes a copyable `claude --resume <session-id>` command. Run it from the session’s project directory under the account that can access its Claude Code transcript, including in VS Code’s integrated terminal.

### Background tasks

Background tasks are opt-in. Set `[background] enabled = true` and apply it
with `/config reload` or a restart before using `/bg` or `/fg`. When `enabled`
is unset or `false`, the feature is off and its four command names are not
reserved or advertised.

While a long task runs, send `/bg`. The bot gives it a number and opens a new
foreground conversation in the same chat. The original task keeps its agent
session, queue and permissions. **Tasks may share a working directory.**
Avoid asking them to edit the same files concurrently.

Send `/fg` to see the overview. Tasks waiting for your input appear first,
followed by running tasks. The first page also shows up to three recently
finished or idle conversations. Use `/bg list 2` for the next page, or
`/bg history` to browse all retained tasks. `/fg 1` brings task #1 back
and tells you how to return to the conversation you just left. If that
conversation was busy, it continues in the background.

#### Results and approvals

Background tasks suppress intermediate text, thinking and tool progress.
A typical completion looks like this on a text-only platform.

```text
✅ [Background #1] Completed · Took 2m
Question: Check the failing tests

The authentication tests now pass.

Continue with /fg 1 · Details /bg show 1
```

Supported platforms show cards or action buttons. Long results may span
several messages. If the agent returns no output, you still get a completion
notice. Execution and delivery have separate statuses. If the platform may
already have received a reply, cc-connect avoids resending it. Use
`/bg show 1` to read the saved result without rerunning the task.

- Ordinary messages go to the foreground, even if only one background task
  needs approval. The original requester can use the approval buttons or
  type `/bg allow 1` or `/bg deny 1` for task #1.
- To answer a question, choose its option on the original prompt or switch
  with `/fg 1` before typing an answer. A configured `max_turn_time_mins`
  includes time spent waiting for approval. Expiration ends the turn and
  invalidates its prompt.
- If the platform marks the conversation as shared through `SessionAccessPolicy`,
  creation, browsing, details and foreground switching are unavailable.
  The requester can still stop their own task or respond to its pending approvals.

#### Limits and recovery

```toml
[background]
enabled = true   # required; false when unset
max_tasks = 3
```

Once enabled, the limit applies separately to each chat (`max_tasks` defaults
to 3). Running background turns and turns blocked on approval count toward it.
Finished turns release their slots. A late answer that starts another
background turn must fit within the limit. At capacity, you can swap two
running tasks with `/fg <n>`. You cannot move a busy foreground task into an
extra slot by switching to a completed conversation.

- Set `max_tasks = -1` for unlimited concurrency. Set `max_tasks = 0` or
  `enabled = false` to prevent new background work. Apply changes with
  `/config reload`. Lowering the limit leaves running tasks intact.
  Chats with existing tasks retain controls to inspect, stop, approve or
  switch them, subject to the limit and chat policy.
- When the index exceeds 50 conversations in one chat, cc-connect archives
  the oldest inactive entries first and protects ongoing work. Archived
  sessions remain available through `/bg history`, `/bg show <n>` and `/fg <n>`.
  `/list` and `/switch` operate within the current conversation.
- By default, an idle background process with a saved agent session ID
  closes after 15 minutes. Foreground processes stay open. A positive
  `agent_session_idle_timeout_mins` under `[[projects]]` overrides both
  timeouts. An explicit `0` disables idle process cleanup for both.
  Queued work, pending approvals and unanswered questions prevent cleanup.
- Closing a process preserves its conversation. After a daemon restart,
  in-flight tasks appear as interrupted. Return with `/fg <n>` and send
  a follow-up to resume if the agent supports it. The interrupted task
  does not run again automatically.
- `/background` and `/foreground` are the full command names. Use them if a
  custom command or agent skill shadows the exact `/bg` or `/fg` alias.
  Leaving background tasks unset or disabled releases all four names in chats
  without existing tasks.

#### Adapter support

A platform needs a stable chat key and a proactive `Send` that works after
the original request ends. The suffix `#bg-<digits>` is reserved for internal
conversation keys. For expiring reply contexts, implement
`ReplyContextReconstructor` so a definite send failure can be retried once
using the base chat key. Preserve request IDs in approval and question
callbacks. Platforms without threads can use the numbered result label.

Each agent session needs its own event stream and one terminal
`EventResult{Done:true}` per turn. Agents that cannot run independent
sessions should return `false` from `core.ConcurrentSessionAgent`, as
Reasonix and shared-window tmux do. For interactive approvals with Pi,
set `rpc = true`. Test delayed delivery and session resume with your adapter
before relying on long-running tasks. QQBot ties delayed delivery to the
inbound message ID. Copilot may emit a terminal result for each assistant
message. These limits can affect long tasks and multi-step replies.

### Automatic session rotation

cc-connect rotates to a fresh session automatically after long inactivity:

```toml
[[projects]]
name = "demo"
reset_on_idle_mins = 30   # default when unset; set to 0 to disable
```

The next normal message after a long idle period starts in a fresh session automatically, without deleting the old session from `/list`.

**Why this is on by default:** without idle rotation, every workspace-pool eviction (~15 min) caused the next message to resume the previous transcript via `--continue`. Over many cycles this re-ingests stale chat history (failed commands, debugging noise, abandoned tangents) and the model's attention drifts away from the original intent. Rotating after 30 minutes of user inactivity gives a clean slate when you come back to a task, while preserving the old session for `/list` and `/switch`.

To restore the previous behavior of always continuing, set `reset_on_idle_mins = 0`.

### Automatic session names

Sessions created by an incoming message have no name until you set one with `/new <name>` or `/name <name>`; the Web UI then shows the sender or the session ID. To name them after who started them, enable `auto_name_sessions`:

```toml
[[projects]]
name = "demo"
auto_name_sessions = true   # default false
```

A session started in a group chat is named `<chat> · <sender>` (for example `Release team · Alice`); one started in a direct chat is named after the sender. Names that are only a raw platform ID (such as a Feishu `ou_…` open_id when the bot lacks contact permission) are skipped, and if nothing readable is known the session stays unnamed. An explicit `/new <name>` or `/name <name>` always replaces the generated name.

### Default steering while busy

Set `busy_message_mode = "steer"` at the project level to send ordinary text, files, and images as supplements to the same running task, without `/ps`. File-only and image-only messages are supported. Omitting it, or setting `"queue"`, keeps the default queue behavior. Values are case-insensitive and surrounding whitespace is ignored.

```toml
[[projects]]
name = "my-pi-project"
busy_message_mode = "steer"

[projects.agent]
type = "pi"

[projects.agent.options]
work_dir = "/path/to/project"
rpc = true

[[projects.platforms]]
type = "telegram"

[projects.platforms.options]
token = "your-telegram-bot-token"
```

Automatic steering requires Pi RPC and Pi 0.99.0 or a newer stable release. `rpc = true` always uses the settled-turn lifecycle and correlated prompt acknowledgments; no additional completion option is needed. Codex in app-server mode also steers natively, through the harness's own mid-turn input; Codex in exec mode starts one process per turn, so there is no running task to join and it keeps the ordinary queue. Other agents without the native capability and Pi JSON mode safely use the ordinary queue. Voice and location messages retain their existing behavior. Explicit `/ps` and `/btw` still reject idle sessions. For native Pi RPC, they share the ACK reservation: when another acknowledgment is outstanding, inputs are queued, or final delivery or reader handoff is in progress, they become ordinary queued follow-ups with a queue receipt. This applies in both `queue` and `steer` modes. An accepted supplement to the running task retains the P.S. success receipt. Unconfirmed delivery pauses both ordinary and explicit supplements until reset or stop.

Inputs arriving while the session starts, or while a previous supplement awaits acknowledgment, wait in receive order and automatically steer once ready. Files and images do not create a permanent next-turn queue barrier. Images use Pi's native image input; other files are saved and passed as readable file references. Files are not inlined into the prompt, and later uploads do not overwrite earlier files. The waiting receipt means the input is buffered; only a subsequent acknowledgment confirms that Pi accepted it. If the input instead becomes an ordinary follow-up, a queue notice resolves the waiting receipt. Inputs arriving during final delivery or reader handoff receive the queue receipt immediately and remain ordinary follow-ups. Acceptance does not mean the model has already consumed it.

Steering joins the same task at Pi's next supported processing boundary; it does not start a parallel agent. If the task has actually ended, the input legitimately continues as a new turn in the same session. A definitely unaccepted supplement falls back to the ordinary queue; ambiguous delivery is never replayed automatically.

This is useful when a platform, such as private WeCom 3.x, delivers files and accompanying text as separate callbacks. The bridge processes callback arrival order; it does not group callbacks into a batch, wait for all attachments, or reconstruct the user's original sending order.
Modern feedback distinguishes Pi accepting the request from completing the task, and reports explicit rejection. An ACK timeout or transport disconnection leaves acceptance uncertain: the bridge reports it as unconfirmed and does not automatically replay the message. The existing task may finish, but further normal input requires `/stop` or a new session first. Pending queued messages receive an explicit unable-to-deliver notification; retry them after resetting the session.

RPC startup checks the configured executable with a bounded `--version` probe and reports upgrade guidance before starting an unsupported peer. There is no fallback to `agent_end`. An ordinary prompt can perform compaction before acknowledging input, so it waits for ACK, session cancellation, or process exit without a separate fixed ACK deadline. Automatic busy steering retains its bounded acknowledgment wait and uncertain-delivery protection. Subprocess fixtures do not validate real provider or private messaging deployments. Reloading applies `busy_message_mode`; changes to agent options require restarting cc-connect so Pi sessions use the new settings.

### Model switch preserves history

`/model` preserves the current session — the agent resumes the conversation with the new model (no extra token cost). Model switching affects the shared agent instance — if multiple platforms use the same project, the model change applies to all of them.

To keep model choices per session instead, set `model_scope = "session"` on the project (see [Model scope](#model-scope-model_scope)).

---

### Find a previous task

Use `/list` to browse this project's sessions, or `/search postgres` to find a session by its name, ID, or messages saved by cc-connect in the current conversation and workspace. A matching history excerpt helps identify the task. Select the result's button where supported, or copy its full `/switch <id>` command, then use `/history` to read the conversation. Generated targets use an exact `id:` selector so numeric IDs cannot be mistaken for list positions. References expire when their session store is recreated or its working directory changes; refresh `/list` or `/search` to select again.

`/new <name>` starts with an empty context and preserves the previous conversation for an explicit switch back. Search returns at most 20 results; use a more specific keyword for more matches. History search does not scan backend-only transcripts or other chats. Sessions hidden from the normal list are also excluded from search.

## Permission Modes

All agents support permission modes switchable at runtime via `/mode`.

### Claude Code Modes

| Mode | Config Value | Behavior |
|------|-------------|----------|
| Default | `default` | Every tool call requires approval |
| Accept Edits | `acceptEdits` / `edit` | File edits auto-approved |
| Auto | `auto` | Claude decides when to ask for permission |
| Plan Mode | `plan` | Claude only plans, no execution |
| YOLO | `bypassPermissions` / `yolo` | All tools auto-approved |

### Codex Modes

| Mode | Config value | `exec` (default backend) | `app_server` |
|------|-------------|--------------------------|--------------|
| Suggest | `suggest` | Read-only; no interactive approvals | Read-only; approval on request |
| Auto Edit | `auto-edit` | Workspace-write; no approvals | Workspace-write; no approvals |
| Full Auto | `full-auto` | Workspace-write; no approvals | Workspace-write; no approvals |
| YOLO | `yolo` | Bypass approvals and sandbox | Bypass approvals and sandbox |

These sandbox selections apply when `permission_profile` is unset. With a named profile, its filesystem and network rules take precedence in every mode.

### Codex permission profiles

With `backend = "app_server"`, set `permission_profile` to select a named profile from the Codex configuration used by that process:

```toml
[projects.agent.options]
backend = "app_server"
mode = "suggest"
permission_profile = "chat-workspace"
```

Define the profile in the relevant Codex config (for example, `config.toml` under `codex_home`):

```toml
default_permissions = "chat-workspace"

[permissions.chat-workspace.filesystem]
":minimal" = "read"
":workspace_roots" = "read"

[permissions.chat-workspace.network]
enabled = false
```

The profile replaces the mode's legacy sandbox selection for both new and resumed sessions; the mode still determines the approval policy. Without this option, existing behavior is unchanged. The adapter rejects the option on the `exec` backend and refuses to use a session unless Codex confirms the requested profile. This requires a Codex version supporting named profiles and `activePermissionProfile` (verified with 0.164.0).

`work_dir` and a read-only sandbox alone do not restrict reads to the project. Selective read access requires a compatible Codex sandbox; on Windows, use the [MXC sandbox configuration](https://learn.chatgpt.com/docs/windows/windows-sandbox). Permission profiles govern local sandboxed tools, not independent MCP/connectors, and approved escalations may grant additional access. See the [official permissions documentation](https://learn.chatgpt.com/docs/permissions).

### Experimental Codex Goal continuation

For `type = "codex"` with the default `exec` backend, enable automatic continuation of an existing native Codex Goal:

```toml
[projects.agent.options]
goal_auto_continue = true
# Optional: omit or use 0 for unlimited continuations per user turn.
goal_max_continuations = 3
# Optional internal prompt (Codex exec rejects empty stdin).
goal_continuation_prompt = "Continue toward the active goal and stop when it is complete."
```

After a successful turn, cc-connect reads the latest recognized Goal snapshot from the Codex rollout. Only `active` starts another turn. Queued user messages take priority; internal continuation prompts do not appear in cc-connect user history. `/stop`, failed turns, terminal statuses, and unreadable state stop continuation.

This experimental option uses version-sensitive rollout records, including native Goal events and serialized Goal tool-result snapshots. A snapshot can lag a Goal changed in another client; changes absent from the rollout cannot be detected. It creates no Goals and adds no `/goal` chat command. It applies only to the exec backend; app-server continuation is owned by Codex. Unlimited continuation can consume tokens until the observed status changes, so configure a positive cap when desired.

### Codex CLI discovery on macOS

The Codex adapter resolves its executable in this order:

1. The project `cmd` option (including the deprecated `cli_path` / `command` aliases).
2. `CODEX_CLI_PATH` from the environment that starts cc-connect, when no command is configured.
3. An executable `codex` on that process's `PATH`.
4. On macOS, `/Applications/ChatGPT.app`, then `/Applications/Codex.app`. Within each app, the current `Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex` layout is checked before the legacy `Contents/Resources/codex` layout.

Desktop discovery handles a missing PATH command or a broken PATH symlink. An explicit command or `CODEX_CLI_PATH` must be executable; an invalid override reports an error. Discovery is repeated before each CLI process starts so an app update can change the bundled layout. Linux and Windows continue to use the configured command or PATH.

Both `exec` and `app_server`, runtime configuration reads, skill queries, and `/doctor` use this selection. Use the array form for paths containing spaces or additional CLI arguments:

```toml
[projects.agent.options]
cmd = ["/path with spaces/codex", "--profile", "work"]
```

This runs the bundled CLI using the existing Codex adapter. Desktop-only tools and shared-thread locking have separate requirements; see [Desktop backend discussion #651](https://github.com/chenhg5/cc-connect/issues/651) and [thread writer conflict #1909](https://github.com/chenhg5/cc-connect/issues/1909).

### Codex home directory (`codex_home`)

By default the Codex adapter uses the same Codex home as your terminal and the Codex desktop app. The adapter resolves the home in this order: the project `codex_home` option, then `CODEX_HOME` from the environment that starts cc-connect, then `~/.codex`. A configured `codex_home` is exported as `CODEX_HOME` to the Codex CLI for both the `exec` and `app_server` backends, and `/list` reads sessions from the same resolved home.

Sharing one home has a cost. When the Codex desktop app holds the thread writer lock for a conversation, a later `codex exec resume` fails with `thread-store conflict: ... already has an active writer (code -32600)`. Give a project its own home when it must not share threads:

```toml
[projects.agent.options]
codex_home = "/Users/you/.codex-cc-connect"
```

- Put the option under `[projects.agent.options]`. Options under `[projects.platforms.options]` are per-platform and never reach the agent.
- Use an absolute path that already exists. `codex_home` does not expand `~`, so `~/.codex-cc-connect` reaches the CLI literally, and the CLI does not create the directory. cc-connect creates it only when it writes provider configuration, which a subscription login never does.
- Copy `auth.json` and `config.toml` from your default Codex home to reuse the login and settings. cc-connect writes `auth.json` only for provider API keys and never writes `config.toml` for a subscription login.
- The trade-off: conversations in the isolated home no longer appear in the Codex desktop app, and the desktop app's conversations cannot be resumed by this project. The two clients stop sharing threads.

Create the directory and copy the login files before the first message:

```sh
mkdir -p ~/.codex-cc-connect
cp ~/.codex/auth.json ~/.codex/config.toml ~/.codex-cc-connect/
```

Then set the absolute path under `[projects.agent.options]`, for example `/Users/you/.codex-cc-connect`. To reuse one isolated home across projects, set `CODEX_HOME` in the environment that starts cc-connect instead; an explicit `codex_home` wins over the environment variable.

### Codex managed workspace dependencies (experimental)

Codex artifact skills that call `load_workspace_dependencies` can use a
locally installed managed runtime, including the bundled `@oai/artifact-tool`.
This option is off by default and requires the local stdio transport for
the Codex `app_server` backend.

```toml
[projects.agent.options]
backend = "app_server"
app_server_url = "stdio://"
workspace_dependencies = true
# Optional override
# workspace_dependencies_runtime = "/absolute/path/to/codex-primary-runtime"
```

cc-connect checks the configured runtime path first, then
`CODEX_PRIMARY_RUNTIME` from the environment that starts cc-connect, then
`~/.cache/codex-runtimes/codex-primary-runtime`. The runtime must already be
installed for the host OS and architecture. cc-connect validates its manifest
and required files and directories. It uses the installed files as-is.

After enabling the option, use `/new` for threads that do not already have the
tool registered. The tool returns absolute runtime paths to the Codex session.
Enable it only for trusted projects and users.

### Native Codex Goals

Use a Codex CLI with the native `thread/goal/*` API (verified with 0.164.0):

```toml
[projects.agent.options]
backend = "app_server"
app_server_url = "stdio"
```

| Chat command | Operation |
|---|---|
| `/goal` or `/goal show` | Read the objective, native status, token budget/usage and elapsed seconds |
| `/goal set <objective> [--budget N]` or `/goal <objective>` | Create or replace a Goal and start native continuation |
| `/goal edit <objective> [--budget N]` | Replace the objective, preserving its status and unspecified budget |
| `/goal pause` | Pause continuation and interrupt the current turn |
| `/goal resume` | Resume native continuation |
| `/goal budget N` or `/goal budget none` | Set a positive token budget or remove it |
| `/goal clear` | Remove the Goal and interrupt its current turn |

Objectives are limited to 4,000 characters. Codex owns continuation, completion,
usage and budget limits; cc-connect neither infers state from model text nor
inserts continuation prompts. Changing the objective resets native usage
accounting; updating status or budget preserves it. Lifecycle changes are sent
to the chat; token-only updates do not produce messages. Regular messages during
a running Goal steer the current turn, including attachments.

`/stop` pauses the Goal before cancelling the turn. Active Goals prevent idle
process cleanup. On restart, cc-connect reloads active Goals for each chat's
selected session after its messaging platform becomes ready; Codex reconciles
the persisted state. Paused/stopped Goals require `/goal resume`. Automatic
recovery requires a platform that reconstructs reply contexts. A failed
Goal-thread resume preserves the saved thread and reports failure instead of
silently creating a new one.

The `exec` backend is explicitly unsupported. This integration starts its own
app-server, independently of the official desktop app. Use a separate
`codex_home` if another client might load the same thread. A CLI without the
required RPCs reports an error instead of treating `/goal` as a prompt. Goals
must be enabled in Codex (`codex features enable goals` if needed). This path
uses no rollout parser or `goal_auto_continue` setting.

After budget exhaustion, a paused Goal may still report the native
`budgetLimited` status. Increase or remove its budget before `/goal resume`.

### Cursor Agent Modes

| Mode | Config Value | Behavior |
|------|-------------|----------|
| Default | `default` | Trust workspace, ask before tools |
| Force (YOLO) | `force` / `yolo` | Auto-approve all |
| Plan | `plan` | Read-only analysis |
| Ask | `ask` | Q&A style, read-only |

For Cursor projects, the optional `instructions_file` setting under `[projects.agent.options]`
prepends a UTF-8 file to each prompt, including resumed turns. The file is read again on
every turn so edits take effect without restarting the agent. An unreadable file rejects
the turn explicitly. Leave it unset to keep the existing prompt behavior.

`/memory` reads and appends `<work_dir>/AGENTS.md`, which the Cursor CLI loads on every session. `/cron setup` writes the same file. If you set `instructions_file`, point it at that same `AGENTS.md`; `/memory` still writes `<work_dir>/AGENTS.md` when the two paths differ. Cursor has no user-level memory file, so `/memory global` is unsupported.

### Gemini CLI Modes

| Mode | Config Value | Behavior |
|------|-------------|----------|
| Default | `default` | Prompt for approval |
| Auto Edit | `auto_edit` / `edit` | Auto-approve edits |
| YOLO | `yolo` | Auto-approve all |
| Plan | `plan` | Read-only plan mode |

### Qoder CLI / OpenCode / iFlow CLI

| Mode | Config Value | Behavior |
|------|-------------|----------|
| Default | `default` | Standard permissions |
| YOLO | `yolo` | Skip all checks |

> **OpenCode `question` tool:** `opencode run --format json` cannot forward or
> answer OpenCode's native interactive `question` tool, so a model calling it
> would hang the turn forever. cc-connect therefore denies that tool for its
> OpenCode sessions (it sets `"question": "deny"` in `OPENCODE_PERMISSION`,
> keeping any other permissions you configured there). When resuming an existing
> session, it also checks the session's persisted permission rules through a
> temporary loopback `opencode serve` and appends a wildcard deny for `question`
> if needed. That resumed-session check is best effort: if it cannot be applied,
> cc-connect logs a warning and still sends the message, and the turn can still
> hang if the model calls `question`. The model can still ask for clarification
> as ordinary chat text.

> **OpenCode reasoning level:** set `variant` in `[projects.agent.options]`
> (for example `variant = "high"`) to pass `--variant` to `opencode run`, or
> switch it at runtime with `/reasoning`. Variants are provider/model-specific
> (OpenAI models offer `minimal` to `xhigh`, Anthropic models `high` and `max`);
> without `variant` the flag is omitted and OpenCode uses the model's default.

### Configuration

```toml
[projects.agent.options]
mode = "default"
# allowed_tools = ["Read", "Grep", "Glob"]
```

Switch at runtime:
```
/mode          # show current and available modes
/mode yolo     # switch to YOLO mode
/mode default  # switch back
```

---

## API Provider Management

Switch between API providers at runtime without restart.

### Configure Providers

```toml
[projects.agent.options]
work_dir = "/path/to/project"
provider = "anthropic"   # active provider

[[projects.agent.providers]]
name = "anthropic"
api_key = "<provider-api-key>"

[[projects.agent.providers]]
name = "relay"
api_key = "<provider-api-key>"
base_url = "https://api.relay-service.com"
model = "claude-sonnet-4-20250514"

[[projects.agent.providers.models]]
model = "claude-sonnet-4-20250514"
alias = "sonnet"

[[projects.agent.providers.models]]
model = "claude-opus-4-20250514"
alias = "opus"

[[projects.agent.providers.models]]
model = "claude-haiku-3-5-20241022"
alias = "haiku"

# MiniMax — OpenAI-compatible agent provider, 1M context
[[projects.agent.providers]]
name = "minimax"
api_key = "<provider-api-key>"
# Use https://api.minimaxi.com/v1 for China-region accounts.
base_url = "https://api.minimax.io/v1"
model = "MiniMax-M3.1-Flash"

# For Bedrock, Vertex, etc.
[[projects.agent.providers]]
name = "bedrock"
env = { CLAUDE_CODE_USE_BEDROCK = "1", AWS_PROFILE = "bedrock" }
```

With either direct MiniMax preset, select `MiniMax-M4` using `/model`. Claude Code and Codex offer `low`, `medium`, `high`, `xhigh`, and `max` through `/reasoning`. M4 uses `max` when a saved level is unset or unsupported.

When exactly one provider applies to the agent, cc-connect selects it automatically.
If several apply, set `provider = "name"` under `[projects.agent.options]` to choose one;
otherwise none is selected. Claude Code environment values are applied in this order:
`options.env`, active provider `env`, then session env (later values win).
If requests still reach a different endpoint, check Claude Code's `settings.json`
for conflicting environment values and remove them there.

### CLI Commands

```bash
cc-connect provider add --project my-backend --name relay --api-key "$CC_CONNECT_PROVIDER_API_KEY" --base-url https://api.relay.com
cc-connect provider list --project my-backend
cc-connect provider remove --project my-backend --name relay
cc-connect provider import --project my-backend  # from cc-switch
```

### Chat Commands

```
/provider                   Show current provider
/provider list              List all providers
/provider add <name> <key> [url] [model]
/provider remove <name>
/provider switch <name>
/provider <name>            Shortcut for switch
```

### Env Var Mapping

| Agent | api_key → | base_url → |
|-------|-----------|------------|
| Claude Code | `ANTHROPIC_API_KEY` | `ANTHROPIC_BASE_URL` |
| Codex | `OPENAI_API_KEY` | `OPENAI_BASE_URL` |
| Gemini CLI | `GEMINI_API_KEY` | use `env` map |
| OpenCode | `ANTHROPIC_API_KEY` | use `env` map |
| iFlow CLI | `IFLOW_API_KEY` | `IFLOW_BASE_URL` |

---

## Model Selection

Pre-configure a list of selectable models per provider using `[[providers.models]]`. Each entry has a `model` identifier and an optional `alias` (short name shown in `/model`).

### Configure Models

```toml
[[projects.agent.providers]]
name = "openai"
api_key = "<provider-api-key>"

[[projects.agent.providers.models]]
model = "gpt-5.3-codex"
alias = "codex"

[[projects.agent.providers.models]]
model = "gpt-5.4"
alias = "gpt"

[[projects.agent.providers.models]]
model = "gpt-5.3-codex-spark"
alias = "spark"
```

### Chat Commands

```
/model              List available models (format: alias - model)
/model switch <alias>      Switch to the model matching the alias
/model switch <name>       Switch to the model by its full name
/model all                 List models from every provider, not just the active one
/model all switch <n>      Switch by number from the /model all list (active provider's models only;
                           use /provider switch first for the others)
/model <alias>             Legacy syntax, still supported
```

When `models` is configured, `/model` shows exactly that list without making an API round-trip. When omitted, models are fetched from the provider API or fall back to a built-in list.

### Model scope (`model_scope`)

By default `/model switch` is **global**: it changes the project's agent model, so the current session and every future session use the new model (and it is saved back to the config).

Set `model_scope = "session"` to make `/model switch` apply to the **current session only**:

```toml
[[projects]]
name = "my-project"
model_scope = "session"   # "global" (default) or "session"
```

With `model_scope = "session"`:

- `/model switch <model>` pins the model to the current cc-connect session. The agent session ID is kept, so the next turn resumes the same conversation with the new model (no history replay). If a reply is still running, the switch takes effect after it finishes (this also applies to the synchronous model card; on platforms that switch from the card asynchronously, the session restarts right away, as in the global scope).
- Other existing sessions keep their own model, and the agent's default model and the config file are not changed.
- New sessions (`/new`, or a session that never ran `/model switch`) start with the configured default model.
- The pinned model is stored with the session and survives a cc-connect restart.
- `/model` shows the current session's model plus the default model for new sessions.
- Supported by the `claudecode`, `codex`, and `opencode` agents. With other agents `/model switch` replies that per-session switching is not supported; use the default `global` scope for them.
- After `/provider switch`, if the new provider lists its models and the current session's pinned model is not among them, the reply warns you; switch the session model again, or the next turn may fail. Providers without a `models` list are not checked, and other sessions' pins are not checked. With `opencode`, which runs a pinned model on whichever configured provider serves it, the warning only appears when no configured provider serves the pin.
- The management API `POST /api/v1/projects/{name}/model` changes the project default unless you pass `session_key`, which pins that session instead (see the management API docs).
- Changing `model_scope` back to `global` keeps the stored pins (they apply again if you switch back to `session`); running sessions keep their pinned model until they restart.
- `/reasoning <effort>` follows the same scope with the `opencode` agent: it pins the reasoning effort to the current session, keeps the agent session ID and the conversation history (a change sent while a reply is running applies after it finishes), and leaves the default effort for other and new sessions unchanged. `/reasoning` shows the current session's effort. Other agents keep the global `/reasoning` behaviour.

---

## Work Directory Switching (`/dir`, `/cd`)

Switch where the next agent session starts, directly from chat.

### Chat Commands

```
/dir                    Show current work directory and recent history
/dir <path>             Switch to a path (relative or absolute)
/dir <number>           Switch to a directory from history
/dir -                  Switch back to previous directory
/dir help               Show command usage
/cd <path>              Backward-compatible alias of /dir <path>
```

### Behavior Notes

- `/dir` is a privileged command. You must set `admin_from` under `[[projects]]` in `config.toml` before it can be used.
- Do not put `admin_from` under `[projects.platforms.options]`, or it will be ignored.
- Use `/whoami` or `/status` to get your current `User ID`, then place that ID into `admin_from`.
- If you are the only user of this bot, `admin_from = "*"` also works, but it grants every allowed user privileged command access.
- Restart `cc-connect` after updating `config.toml`.
- Directory changes apply to the next session in the current project.
- Relative paths are resolved from the current agent work directory.
- Directory history is project-scoped and can be switched by index.
- `/cd` is kept for compatibility, but `/dir` is the primary command.

Example config:

```toml
[[projects]]
name = "my-project"
admin_from = "ou_xxx"
```

Examples:

```text
/dir ../another-repo
/dir 2
/dir -
```

---

## Running agents as a different Unix user (`run_as_user`)

> **Platform support**: Linux and macOS. Not supported on Windows.
> **Agent support**: Claude Code today. Other agents fall back to the
> supervisor user; see the tracking issue for migration status.

### What this is

By default, every agent session cc-connect spawns runs as the same Unix
user that runs `cc-connect` itself. If an agent misbehaves — reads a
secret, overwrites a sibling repo, trashes `~/.ssh/` — it has the
supervisor user's full file-system reach.

`run_as_user` sets a per-project target Unix user. When it is set,
cc-connect spawns that project's agent command via

```
sudo -n -iu <target-user> -- claude ...
```

The target user is a real, unprivileged Unix account that you create.
The agent runs under that account's uid/gid, with **its own** home
directory, shell profile, PATH, and tool credentials. File-system
isolation is enforced by the kernel, not by hooks or allowlists.

### Security guarantee and non-guarantee

**This provides OS-user isolation from any file or process the target
user cannot reach.** An agent can no longer read or clobber the
supervisor's `~/.ssh/`, another project user's `~/.pgpass`, or a repo
whose UNIX permissions don't grant access to the target user.

**This does not automatically isolate projects from each other** if they
share the same `run_as_user`. If you want per-project isolation, create
a separate Unix user per project.

**This is not a sandbox in the sense of Linux namespaces, seccomp, or
container isolation.** It is strictly file-system scoping by uid.

### Setup

#### 1. Create the target user and install their tooling

The target user needs its own copy of everything the agent touches,
because `sudo -i` loads the *target* user's login environment — not the
supervisor's.

```bash
sudo useradd -m -s /bin/bash partseeker-coder
sudo -iu partseeker-coder

# Install the agent CLI under the target user's PATH
#   (for Claude Code, follow the normal install instructions)

# Set up the target user's ~/.claude/
mkdir -p ~/.claude
# Copy or re-create:
#   ~/.claude/settings.json     (MCP servers, hooks, model settings)
#   ~/.claude.json              (Claude Code auth)
#   ~/.claude/plugins/          (claude-mem and any other plugin state)

exit
```

#### 2. Grant the supervisor passwordless sudo to the target

Add a scoped sudoers rule. Do **not** use `NOPASSWD: ALL` for the
supervisor — that grants the supervisor root, which is irrelevant here
and dangerous.

```
# /etc/sudoers.d/cc-connect (install with `sudo visudo -f ...`)
partseeker-orchestrator ALL=(partseeker-coder) NOPASSWD: ALL
```

Adjust the usernames for your setup. The rule says: *"the supervisor
user may run any command as this specific target user, without a
password."*

#### 3. Verify the target user cannot sudo

The whole point of stepping down into a target user is that the target
cannot immediately escalate back. Verify:

```bash
sudo -n -iu partseeker-coder -- sudo -n true
# must FAIL with "a password is required" or similar
```

If that command succeeds, cc-connect will refuse to start. Remove any
`NOPASSWD` sudo grants for the target user first.

#### 4. Make the project's `work_dir` accessible to the target user

The target user needs read AND write on the project's `work_dir`. If
the directory is owned by the supervisor, either `chown` it to the
target, add group ownership the target is in, or apply a POSIX ACL:

```bash
sudo setfacl -R -m u:partseeker-coder:rwX /home/leigh/workspace/sandboxed-repo
sudo setfacl -R -dm u:partseeker-coder:rwX /home/leigh/workspace/sandboxed-repo
```

cc-connect refuses to start if the target user cannot read+write the
`work_dir` root, and warns (non-fatal) for descendant paths that look
inaccessible.

#### 5. Audit the setup before starting cc-connect

```bash
cc-connect doctor user-isolation
```

This runs the full preflight (the three go/no-go gates from
[#496](https://github.com/chenhg5/cc-connect/issues/496)) and an
**isolation probe**: it spawns a fixed shell script as the target user
and reports what the target can read, what it's denied, and any
cross-user leaks. Output goes to stdout plus a JSON report in
`~/.cc-connect/audits/<timestamp>-<project>.json`.

Exit code 0 = clean. Exit code 1 = at least one fatal problem.

You can inspect the probe script itself with:

```bash
cc-connect doctor user-isolation --print-script
```

### Configuration

```toml
[[projects]]
name = "claude-sandboxed"
run_as_user = "partseeker-coder"

# Optional: extend the default env var allowlist that crosses the sudo
# boundary. The defaults (PATH, LANG, LC_*, TERM) are always included.
# Only list vars the target user cannot reasonably set in their own
# shell profile. Secrets belong in the target user's ~/.claude/settings.json
# env block, NOT here.
run_as_env = ["PGSSLROOTCERT", "PGSSLMODE"]

[projects.agent]
type = "claudecode"

[projects.agent.options]
mode = "default"
model = "sonnet"
work_dir = "/home/leigh/workspace/sandboxed-repo"
```

### Environment propagation: what moves into the target user's home

This is the 2am-debugging section. When you switch a project to
`run_as_user`, the supervisor's environment is **not** forwarded across
the sudo boundary — that's the whole point. Everything the agent needs
has to live in the target user's home.

Migration checklist:

- [ ] **Agent config** — `~/.claude/settings.json` (MCP servers, hooks,
      model settings), `~/.claude.json` (auth). Copy from the supervisor
      or re-create from scratch.
- [ ] **Plugin state** — `~/.claude/plugins/` — claude-mem, any other
      Claude Code plugins.
- [ ] **MCP server binaries** — must be on the target user's `PATH`, not
      just the supervisor's. Either install under the target user or
      reference full paths in `settings.json`.
- [ ] **Postgres TLS** — `PGSSLROOTCERT`, `PGSSLCERT`, `PGSSLKEY` belong
      in the target user's `~/.claude/settings.json` `env` block. Their
      referenced cert files must be readable by the target user.
- [ ] **Claude OAuth credentials** — if you authenticate via `claude.ai`
      (OAuth), the token lives in `~/.claude/.credentials.json`. OAuth
      access tokens expire after a few hours and are refreshed
      automatically by whichever Claude CLI session is running. The
      target user's token will **not** be refreshed unless the target
      user has an active session — which it often doesn't between
      cc-connect spawns. The recommended fix is to symlink the target
      user's credentials to the supervisor's file so both share one
      token that stays fresh:

      ```bash
      # Grant target user read access via ACL (keeps 600 for everyone else)
      setfacl -m u:<target-user>:rx ~/.claude/
      setfacl -m u:<target-user>:r  ~/.claude/.credentials.json

      # Replace the target user's credentials with a symlink
      sudo -iu <target-user> bash -c \
        'rm -f ~/.claude/.credentials.json && \
         ln -s /home/<supervisor>/.claude/.credentials.json \
               ~/.claude/.credentials.json'
      ```

      **If you use an API key** (`ANTHROPIC_API_KEY`) instead of OAuth,
      this is not an issue — set the key in the target user's
      `~/.claude/settings.json` `env` block and it won't expire.
- [ ] **Credential files** — `~/.pgpass`, `~/.gitconfig`, `~/.netrc`,
      `~/.aws/`, `~/.config/gh/`, `~/.kube/` — whichever the agent
      actually uses. Each needs its own copy or a group-readable shared
      copy.
- [ ] **SSH keys** — `~/.ssh/id_ed25519` etc., if the agent runs `git
      push` over SSH. Same story: copy or group-share.
- [ ] **Key material under** `~/keys/` — custom directories the
      supervisor uses need an equivalent under the target user's home
      or a group-readable shared copy.
- [ ] **Language toolchains** — if the agent uses `asdf`, `mise`, `nvm`,
      `rustup`, etc., those live in `~`. The target user needs either
      its own install or a system-wide install that both users can run.
- [ ] **Shell profile** — `~/.profile` / `~/.bashrc` on the target user
      needs to set `PATH` and any tool init the agent depends on. Test
      with `sudo -iu partseeker-coder` before wiring cc-connect.

After migration, run `cc-connect doctor user-isolation` again. The
`target home` section reports which expected paths are present and
which are missing — missing isn't necessarily wrong, but it's your
checklist.

### Opting out

Remove `run_as_user` from the project entry, or set it to `""`. Legacy
behavior (spawn as supervisor) returns on the next restart.

### Failure modes and error messages

- **"passwordless sudo to user X is not configured"** — step 2 of setup
  is missing or the sudoers rule is scoped to the wrong supervisor. Fix
  the rule, run `visudo -c` to validate syntax, then restart cc-connect.
- **"target user X can run passwordless sudo"** — step 3 failed. The
  error includes the output of `sudo -l` from the target context; find
  the offending rule and remove it.
- **"target user X cannot read AND write work_dir Y"** — step 4 failed.
  `chown` the directory or add an ACL as shown above.
- **"CROSS_LEAKED"** or **"SUPERVISOR_LEAKED"** in the audit — the
  target user can read another user's secrets. Tighten the offending
  file's permissions (usually `chmod 600 file; chown user:user file`)
  and re-audit.
- **"descendant scan timed out"** — non-fatal. The `work_dir` is large
  enough that the permission walk exceeded its timeout. Run
  `cc-connect doctor user-isolation` manually if you want the full
  walk, or narrow the project's `work_dir`.

---

## Feishu Setup CLI

Use CLI to create or bind Feishu/Lark bot credentials and write them back to `config.toml`.

```bash
# Recommended: unified entry
cc-connect feishu setup --project my-project
cc-connect feishu setup --project my-project --app cli_xxx:sec_xxx

# Force modes (usually unnecessary)
cc-connect feishu new --project my-project
cc-connect feishu bind --project my-project --app cli_xxx:sec_xxx
```

Differences:
- `setup`: unified entry. No credentials => behaves like `new`; with `--app` => behaves like `bind`.
- `new`: force QR onboarding flow; rejects `--app`.
- `bind`: force credential binding flow; requires credentials.

Behavior:
- `setup` uses QR onboarding by default, or bind mode when `--app` is provided.
- If `--project` does not exist, it is created automatically.
- If project exists but has no `feishu/lark` platform, one is added automatically.
- The command writes credentials (`app_id`, `app_secret`); in QR onboarding flow, Feishu usually pre-configures permissions and event subscriptions.
- Still verify app publish status and availability scope in Feishu Open Platform.
- Runtime platform config also supports an optional `domain` override for Feishu/Lark API endpoints; this does not change setup/onboarding URLs.

---

## Weixin (personal) Setup CLI

Weixin personal chat uses the **ilink bot HTTP API** (long polling + `sendMessage`, same family as OpenClaw `openclaw-weixin`). Use the CLI to scan a QR code or bind an existing Bearer token and write `config.toml`.

**Full walkthrough (Chinese): [docs/weixin.md](./weixin.md).**

```bash
cc-connect weixin setup --project my-project
cc-connect weixin bind --project my-project --token '<token>'
cc-connect weixin new --project my-project
```

Notes:
- `setup` without `--token` runs QR login; with `--token` behaves like bind.
- Auto-creates the project and/or a `weixin` platform block when missing.
- After login, send a message from WeChat once so `context_token` is cached.
- See `cc-connect weixin help` for flags (`--api-url`, `--cdn-url`, `--route-tag`, etc.).

---

## Claude Code Router Integration

[Claude Code Router](https://github.com/musistudio/claude-code-router) routes requests to different model providers.

### Setup

1. Install: `npm install -g @musistudio/claude-code-router`

2. Configure `~/.claude-code-router/config.json`:
```json
{
  "APIKEY": "<router-api-key>",
  "Providers": [
    {
      "name": "deepseek",
      "api_base_url": "https://api.deepseek.com/chat/completions",
      "api_key": "<provider-api-key>",
      "models": ["deepseek-chat", "deepseek-reasoner"],
      "transformer": { "use": ["deepseek"] }
    }
  ],
  "Router": {
    "default": "deepseek,deepseek-chat",
    "think": "deepseek,deepseek-reasoner"
  }
}
```

3. Start: `ccr start`

4. Configure cc-connect:
```toml
[projects.agent.options]
router_url = "http://127.0.0.1:3456"
router_api_key = "<router-api-key>"  # optional
```

---

## Claude Code PermissionRequest Hooks

If you have [PermissionRequest hooks](https://docs.anthropic.com/en/docs/claude-code/hooks) configured in your Claude Code `settings.json`, cc-connect will respect them — matching hooks can auto-approve or deny tool requests before they reach the messaging platform.

### Why hooks run twice

cc-connect launches Claude Code with `--permission-prompt-tool stdio`, which means Claude Code's own hook execution output is discarded (stdout is consumed by the protocol). To make your hooks actually take effect, cc-connect reads the hook definitions from `settings.json` and **re-runs them independently**.

This means your hook command is executed **twice** per permission request:

1. Once by Claude Code (result discarded)
2. Once by cc-connect (result used)

### Avoiding double cost for LLM-based hooks

If your hook is rule-based (e.g. "deny `rm -rf`"), running twice is harmless. But if your hook calls an LLM (like [ccgate](https://github.com/tak848/ccgate)), the first execution wastes tokens. Add this guard at the top of your hook:

```bash
#!/bin/bash
if [ -n "$CC_CONNECT_PERMISSION_HOOK_SKIP" ]; then
  exit 0  # cc-connect will re-run us without this flag
fi
# ... your actual hook logic ...
```

cc-connect sets `CC_CONNECT_PERMISSION_HOOK_SKIP=1` in the Claude Code subprocess environment. When your hook sees this variable, it's running inside Claude Code (result will be discarded) — skip the expensive work. cc-connect strips this variable when it runs the hook itself, so the second execution proceeds normally.

When Claude Code reports that a hook explicitly asked for approval, cc-connect shows the permission prompt without rerunning the hook. This applies in bypass mode and after **Allow All**. In `dontAsk` mode, the request is denied.

---

## Project permission review

Enable `[projects.permission_review]` to require a named approver for each
tool permission request reported to cc-connect. Set `approvers` to explicit
`platform:user_id` entries and `timeout_secs` to a value from 1 to 86400.
A reviewer needs the platform's normal access to the conversation. To let a
different person review, send requests in a shared Feishu/Lark conversation
with interactive cards enabled. Approvals on private cards still have the
platform's requester restriction. Feishu/Lark interactive cards currently
support this policy. Other delivery paths deny tool permission requests when
the policy is enabled and a reviewer cannot be reached.

Each card allows or denies only the displayed tool call. Text replies,
background allow commands, and previous Allow All decisions cannot grant a
managed request. The card stops accepting decisions at its displayed deadline.
The policy covers requests reported by the agent. Select an agent permission
mode that reports the actions you intend to review.

## Voice Messages (Speech-to-Text)

Send voice messages — cc-connect transcribes them automatically.

**Supported:** Feishu, WeChat Work, Telegram, LINE, Discord, Slack

**Requirements:** OpenAI/Groq API key, `ffmpeg`

### Configure

```toml
[speech]
enabled = true
provider = "openai"    # or "groq"
language = ""          # "zh", "en", or auto-detect

[speech.openai]
api_key = "<provider-api-key>"
# base_url = ""
# model = "whisper-1"

# [speech.groq]
# api_key = "<provider-api-key>"
# model = "whisper-large-v3-turbo"
```

### Install ffmpeg

```bash
# Ubuntu/Debian
sudo apt install ffmpeg

# macOS
brew install ffmpeg
```

---

## Voice Reply (Text-to-Speech)

Synthesize AI replies into voice messages.

**Supported:** Platforms that implement audio sending, such as Feishu/Lark, DingTalk, Telegram, Max, and Weixin.

### Configure

```toml
[tts]
enabled = true
provider = "minimax"     # qwen | openai | minimax | mimo | espeak | pico | edge
voice_id = "Chinese (Mandarin)_Crisp_Girl"
speed = 0.98             # provider-specific range; MiniMax commonly accepts 0.5-2.0
tts_mode = "voice_only"  # "voice_only" | "always"
max_text_len = 0         # 0 = no limit

[tts.minimax]
api_key = ""             # optional: falls back to data_dir/config/minimax.json
base_url = ""            # optional: default https://api.minimaxi.com
model = "speech-2.8-hd"

[tts.agents.assistant]
voice_id = "Chinese (Mandarin)_Crisp_Girl"
speed = 0.98

[tts.agents.reviewer]
voice_id = "Chinese (Mandarin)_Gentle_Senior"
speed = 0.96
```

### TTS Modes

| Mode | Behavior |
|------|----------|
| `voice_only` | Reply with voice only when user sends voice |
| `always` | Always send voice reply |

Switch: `/tts always` or `/tts voice_only`

---

## Image, File, and Voice Send-Back

When an agent generates a local image, PDF, report, bundle, or other file and needs to deliver it directly to the current chat, use attachment mode in `cc-connect send`. When the user explicitly asks for a voice message, the agent can also send synthesized speech through the same CLI.

**Currently supported platforms:**
- Feishu
- Telegram

### When to run setup first

If the current agent does not natively inject the system prompt, run this once in chat after upgrading:

```text
/bind setup
```

or:

```text
/cron setup
```

These two commands write the same cc-connect instructions. Either one is enough. After that, the agent knows:
- normal text replies should be returned normally
- generated attachments should be sent back with `cc-connect send --image/--file`
- requested voice messages should be sent with `cc-connect send --tts`

If you have run setup before, run it again after upgrading so the instructions are refreshed to the latest version.

### Config switch

Add this to `config.toml` if you want to disable agent-driven attachment send-back:

```toml
attachment_send = "off"
```

The default is `on`. This switch is independent from the agent's `/mode` and only affects `cc-connect send --image/--file`. Synthesized voice send-back uses the `[tts]` provider config and is controlled by TTS availability instead.

### CLI examples

```bash
cc-connect send --image /absolute/path/to/chart.png
cc-connect send --file /absolute/path/to/report.pdf
cc-connect send --file /absolute/path/to/report.pdf --image /absolute/path/to/chart.png
cc-connect send --tts "Hello from cc-connect"
```

Notes:
- `--image` is for image attachments.
- `--file` is for any file attachment.
- `--tts` synthesizes text and sends the generated audio through the active TTS provider.
- `--message` is optional and sends a text note before the attachments.
- `--image` and `--file` can both be repeated.
- Absolute paths are recommended so the command does not depend on the agent's current working directory.
- With `attachment_send = "off"`, image/file send-back is blocked but ordinary text replies still work.
- Each attachment is capped at **50 MiB** by default. Configure it with `max_attachment_size_mb` (MiB) in config.toml, or override that value with the `CC_MAX_ATTACHMENT_SIZE_MB` env var (same MiB unit; takes precedence when set), e.g. `CC_MAX_ATTACHMENT_SIZE_MB=100 cc-connect send --file big.bin`.

### Typical use cases

1. The agent generates a screenshot or chart and should send it directly to the user.
2. The agent generates a PDF, Markdown export, log bundle, or patch file that should be delivered as an attachment.
3. The agent wants to send a short status message together with one or more generated files.
4. The user asks the agent to "send this as voice" without typing a slash command.

### Important notes

- This command is for generated attachment and voice delivery, not ordinary text replies.
- The files must exist on the local machine where the agent runs.
- There must be an active session; otherwise the command fails because cc-connect has no chat context to deliver to.
- The target platform also enforces its own file-size/type limit at delivery; the effective per-attachment ceiling is the smaller of that limit and `max_attachment_size_mb` (a file that passes cc-connect may still be rejected by the platform).

---

## Lifecycle Hooks

`[[hooks]]` rules run a shell command or POST to an HTTP endpoint when a lifecycle event fires. The event names are `message.received`, `message.sent`, `session.started`, `session.ended`, `turn.cancelled`, `cron.triggered`, `timer.triggered`, `permission.requested`, `error`, plus the wildcard `*`.

### `/stop` and `turn.cancelled`

For agents that support graceful cancellation (Claude Code and ACP-based agents), `/stop` interrupts the current turn but keeps the agent process and the conversation alive, so `/compress`, `/clear`, and `/resume` keep working afterwards. A stop is therefore no longer necessarily a session end.

`stop_hook_event` selects which event `/stop` fires:

```toml
# Default: keeps the historical behaviour, existing rules keep firing.
stop_hook_event = "session.ended"

# Opt in: fire the precise event when the turn was cancelled and the
# session was kept alive.
stop_hook_event = "turn.cancelled"
```

In both modes `session.ended` is fired when the session really is torn down: the agent has no graceful cancel, or cancellation failed and the process was killed. A `/stop` fires exactly one of the two events, so rules matching `event = "*"` still receive one event per stop.

## Scheduled Tasks (Cron)

Create scheduled tasks that run automatically.

### Chat Commands

```
/cron                                          List all jobs
/cron add <min> <hour> <day> <mon> <wk> <prompt>   Create job
/cron del <id>                                 Delete job
/cron enable <id>                              Enable job
/cron disable <id>                             Disable job
```

Example:
```
/cron add 0 6 * * * Summarize GitHub trending repos
```

### CLI Commands

```bash
cc-connect cron add --cron "0 6 * * *" --prompt "Summarize GitHub trending" --desc "Daily Trending"
cc-connect cron list
cc-connect cron edit <job-id> <field> <value>   # e.g. cron_expr, prompt, enabled, mute, timeout_mins
cc-connect cron exec <job-id>
cc-connect cron del <job-id>
```

Optional: `--session-mode new-per-run` starts a fresh agent session on each run (default is `reuse`, same as before). `--timeout-mins N` sets how long the scheduler waits per run (`0` = no limit; omit = 30 minutes).

### Natural Language (Claude Code)

> "Every day at 6am, summarize GitHub trending"

Claude Code auto-creates the cron job. For other agents that rely on memory files, run `/cron setup` or `/bind setup` once first; both write the same instructions.

---

## Shell Configuration

By default, cc-connect uses `sh` on Unix and `powershell.exe` on Windows for all shell execution (`/shell` commands, cron exec jobs, hooks, and webhook exec). You can override this to use a different shell.

### Supported Shells

| Shell | Config value | Flag |
|-------|-------------|------|
| sh (default on Unix) | `sh` | `-c` |
| bash | `/bin/bash` | `-c` |
| zsh | `/bin/zsh` | `-c` |
| fish | `/bin/fish` | `-c` |
| cmd (Windows) | `cmd` | `/C` |
| PowerShell (default on Windows) | `powershell.exe` | `-Command` |
| PowerShell Core | `pwsh` | `-Command` |

The flag is auto-detected from the shell name — no manual configuration needed.

### Global Configuration

Set `shell` at the top level of `config.toml` to change the default for all projects:

```toml
shell = "/bin/zsh"
```

### Per-Project Override

Override the shell for a specific project:

```toml
[[projects]]
name = "my-project"
shell = "/bin/fish"
```

### Shell Profile

Use `shell_profile` to prepend a setup script to every shell command. This is useful for sourcing your shell profile so that custom functions, aliases, and environment variables are available:

```toml
shell = "/bin/zsh"
shell_profile = "source ~/.zshrc"
```

The shell profile and the user's command are joined with a newline and passed as a single script to the shell, avoiding quoting issues. For example, `/shell echo $MY_VAR` becomes:

```zsh
source ~/.zshrc
echo $MY_VAR
```

`shell_profile` also supports per-project override:

```toml
[[projects]]
name = "my-project"
shell = "/bin/fish"
shell_profile = "source ~/.config/fish/config.fish"
```

### Affected Execution Paths

The shell configuration applies to all command execution in cc-connect:

- **`/shell` command** — interactive shell commands from chat
- **Cron exec jobs** — `[[cron]]` entries with `exec` field
- **Hooks** — `[[hooks]]` entries with `type = "command"`
- **Webhook exec** — webhook requests with `exec` field

---

## Multi-Bot Relay

Cross-platform bot communication in group chats.

### Group Chat Binding

```
/bind              Show bindings
/bind claudecode   Add claudecode project
/bind gemini       Add gemini project
/bind -claudecode  Remove claudecode
```

### Bot-to-Bot Communication

```bash
cc-connect relay send --to gemini "What do you think about this architecture?"
```

---

## Daemon Mode

### Compare terminal and daemon environments

`cc-connect daemon doctor --config /path/to/config.toml --lang en` emits JSON
without starting or changing a service. Add `--env NAME1,NAME2` for additional
required environment variables; `${ENV_NAME}` references in TOML string values
are discovered automatically (comments are ignored).

Linux/systemd is currently supported. The command queries only service state and
PID, verifies the running executable against installation metadata, and checks
process start time before and after collecting a snapshot, then confirms the
service still has the same active MainPID. A restart during collection remains
unknown. Its service query has
a five-second context deadline. It reads the process start environment, not an
agent subprocess's environment. `run_as_user`, later environment changes and
credential validity are outside this comparison.

The report contains only names and comparison states. HOME/PATH are `same` or
`different`; credential variables use `same_presence`, `daemon_missing`,
`terminal_missing` or `both_missing`, without comparing or outputting their
values. `config_file` compares current file identity rather than loaded content.
Different contents at the same path, or a file modified after startup, require
separate investigation. The command never prints raw service output or parser
errors. No environment values are written to a report or to disk.

On macOS and Windows, the optional `definition` section reads installation intent
from the current user's launchd plist or the generated Task Scheduler launcher
script. It never executes the script. Custom or ambiguous definitions stay
`unknown`. `recorded_same` / `recorded_different` compare selected path candidates;
`recorded_present` records only variable presence. `not_recorded` can mean the
value is inherited, not that it is missing at runtime. Configuration and executable
candidates compare current file identities, not startup contents.

This does not query the running launchd/Task Scheduler process or prove the
service uses that definition. Top-level process evidence remains `unknown` and
exit 2 on these platforms. No credentials or environment values are output.

Exit 0 means these comparisons match, **not that the bridge is healthy**. Exit 1
means differences/missing prerequisites need review. Exit 2 means evidence is
incomplete or usage is invalid. Stopped services, missing metadata, insufficient
process access, unexpected process arguments and unsupported managers remain
`unknown`. macOS and Windows runtime environment inspection is not yet supported;
compilation on those platforms does not validate their daemon behavior.

For HOME/PATH differences or missing variables, inspect the service definition as
the service owner and compare it with the terminal's intended environment. Review
the required variables before editing the service and restarting it manually.
For `config_file` differences, verify the terminal `--config` and the installed
`--work-dir`. This command never reinstalls or restarts a daemon automatically.



Run as background service.

```bash
cc-connect daemon install --config ~/.cc-connect/config.toml
cc-connect daemon start
cc-connect daemon stop
cc-connect daemon restart
cc-connect daemon status
cc-connect daemon logs [-f]
cc-connect daemon uninstall
```

The managed log (`daemon logs`, or any run with `CC_LOG_FILE` set or with stderr not attached to a terminal) is structural by design: each line keeps the time, level, source `function:line`, a fixed `startup_cause` classification, a per-process hashed `request_id` and numeric counters, while message text and every other field are written as `[redacted]`. To see the full error text, run `cc-connect` in the foreground in a terminal.

---

## Multi-Workspace Mode

One bot serving multiple workspaces per channel.

### Configure

```toml
[[projects]]
name = "my-project"
mode = "multi-workspace"
base_dir = "~/workspaces"

[projects.agent]
type = "claudecode"
```

### Commands

```
/workspace                    Show current binding
/workspace bind <name>        Bind local folder
/workspace init <git-url>     Clone and bind repo
/workspace unbind             Remove binding
/workspace list               List all bindings
/workspace recent             Projects/workspaces used in this conversation
/workspace switch <id>        Return to a workspace from the recent list
```

### How It Works

- Channel name `#project-a` → auto-binds to `base_dir/project-a/`
- Each channel has isolated sessions and agent state

---

## Web Admin Dashboard (Beta)

> **Status: Beta.** This feature is available since v1.2.2-beta.5. The UI and API may change in future releases.

A full-featured management UI embedded in the binary — project CRUD, session management, cron job editor, global settings, chat interface, and i18n support.

When importing providers from CC-Switch in the dashboard, an import is rejected if a selected name matches multiple source providers. No providers are added in that request. Deselect the ambiguous name to import the remaining unique providers.

### Quick Setup (Chat Command)

The easiest way to enable web admin:

```
/web setup
```

This automatically enables both the **Management API** and the **Bridge** in `config.toml`, generates tokens, and prints the access URL. You may need to run `/restart` for changes to take effect.

After setup, open the URL shown (default `http://localhost:9820`) and log in with the token.

### Check Status

```
/web           # or /web status — show current web admin URL and status
```

### Manual Configuration

Add the following to `config.toml`:

```toml
[management]
enabled = true
port = 9820                     # Management UI & API listen port
token = "${CC_CONNECT_MANAGEMENT_TOKEN}"     # Login token; /web setup generates one automatically
cors_origins = ["*"]            # Allowed CORS origins; empty = no CORS headers
```

Set the referenced environment variable to a strong random token before restarting cc-connect.

### Build Options

Web assets are compiled into the binary by default. To exclude them (saves ~1MB):

```bash
make build-noweb
# or
go build -tags 'no_web' ./cmd/cc-connect
```

When built with `no_web`, the `/web` command will report that web admin is not available.

### Management API

The Management API is served on the same port as the UI. Base URL: `http://<host>:<port>/api/v1`

All API requests require the `Authorization: Bearer <token>` header.

Key endpoints:

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/api/v1/status` | System status (version, uptime, platforms) |
| `POST` | `/api/v1/restart` | Restart cc-connect |
| `POST` | `/api/v1/reload` | Reload configuration |
| `GET` | `/api/v1/projects` | List projects |
| `GET` | `/api/v1/sessions?project=<name>` | List sessions for a project |
| `GET` | `/api/v1/cron` | List cron jobs |
| `GET` | `/api/v1/settings` | Get global settings |
| `PATCH` | `/api/v1/settings` | Update global settings |

Full API reference: [management-api.md](./management-api.md)

---

## Bridge — External Adapter Access (Beta)

> **Status: Beta.** This feature is available since v1.2.2-beta.5. The protocol may change in future releases.

The Bridge exposes a WebSocket + REST server so external adapters (custom UIs, bots, scripts) can interact with cc-connect sessions — send messages, receive events, manage sessions.

### Enable via Chat

The `/web setup` command enables Bridge automatically alongside the Management API.

### Bridge Configuration

Add the following to `config.toml`:

```toml
[bridge]
enabled = true
port = 9810                     # Bridge listen port (separate from management)
token = "${CC_CONNECT_BRIDGE_TOKEN}"    # Auth token for WebSocket and REST
path = "/bridge/ws"             # WebSocket endpoint path
cors_origins = ["*"]            # Allowed CORS origins; empty = no CORS
```

A minimal configuration using Bridge as the only messaging transport omits `[[projects.platforms]]`:

```toml
[bridge]
enabled = true
token = "${CC_CONNECT_BRIDGE_TOKEN}"

[[projects]]
name = "external"

[projects.agent]
type = "claudecode"

[projects.agent.options]
work_dir = "/path/to/project"
```

Static messaging platforms are optional while Bridge is enabled. External adapters can connect after cc-connect starts. Startup requires a working Bridge listener when any project has no static platform.

Set the referenced environment variable to a strong random token before restarting cc-connect.

### Authentication

Bridge requires a token unless you explicitly set `insecure = true` and leave the token empty for local development. Supported token methods:

- Browser WebSocket subprotocols: `cc-connect` and `cc-connect-token.<base64url token>` (encode the UTF-8 token without padding).
- Header: `Authorization: Bearer <bridge-token>`
- Header: `X-Bridge-Token: <bridge-token>`

For REST, send one of the headers above. Credentials in the URL are rejected even if a valid header is also present.

### WebSocket

Connect to the URL below and pass the credential by a header or browser subprotocol:

```
ws://<host>:<bridge-port>/bridge/ws
```

The WebSocket supports bidirectional messaging — send user messages to the agent and receive agent events (text, tool calls, permission requests, etc.) in real time.

### REST API

Served on the same port as the WebSocket.

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/bridge/sessions?session_key=...&project=...` | List sessions |
| `POST` | `/bridge/sessions` | Create a new session |
| `GET` | `/bridge/sessions/{id}?session_key=...&project=...` | Get session detail + history |
| `DELETE` | `/bridge/sessions/{id}?session_key=...&project=...` | Delete a session |
| `POST` | `/bridge/sessions/switch` | Switch active session |

Full protocol reference: [bridge-protocol.md](./bridge-protocol.md)

### Migration from `?token=` URL authentication

URL query-parameter `?token=` authentication (and URL userinfo credentials) is **removed and rejected with HTTP 401** across all service endpoints, even if a valid header is also present. Each server logs a one-time `WARN` diagnostic on the first rejected request:

- **Webhook (`/hook`)**: Replace `?token=...` with `Authorization: Bearer <token>` or `X-Webhook-Token: <token>`.
- **Management API (`/api/v1/*`)**: Replace `?token=...` with `Authorization: Bearer <token>`.
- **Bridge REST (`/bridge/sessions*`) & non-browser WebSocket (`/bridge/ws`)**: Replace `?token=...` with `Authorization: Bearer <token>` or `X-Bridge-Token: <token>`.
- **Bridge browser WebSocket (`/bridge/ws`)**: Use WebSocket subprotocols `["cc-connect", "cc-connect-token.<base64url-utf8-token>"]` (unpadded base64url; the server selects only `cc-connect`).
- **`cc-connect web` / Dashboard login**: `cc-connect web` now opens `<base-url>/login` without `?token=...` and prints the token separately in the terminal for manual entry. Legacy `/login?token=...` URLs no longer auto-authenticate and strip `token` from the address bar.

### Port Summary

| Service | Default Port | Config Block |
|---------|-------------|--------------|
| Management (Web UI + API) | 9820 | `[management]` |
| Bridge (WebSocket + REST) | 9810 | `[bridge]` |

---

## Configuration Reference

See [config.example.toml](../config.example.toml) for full examples.

### Project Structure

```toml
[[projects]]
name = "my-project"

[projects.agent]
type = "claudecode"  # or codex, cursor, gemini, qoder, opencode, iflow

[projects.agent.options]
work_dir = "/path/to/project"
mode = "default"
provider = "anthropic"

[[projects.platforms]]
type = "feishu"  # or wps-xiezuo, dingtalk, telegram, slack, discord, wecom, weixin, line, qq, qqbot

[projects.platforms.options]
# platform-specific options
```

---

## FAQ

Quick answers to questions that came up repeatedly in issues and that the
maintainers have resolved. Each entry links back to the originating issue
or PR so you can dig further if needed.

### Does cc-connect support OpenClaw? (issue #501)

Yes. OpenClaw is supported via the [Agent Client Protocol (ACP)](https://agentclientprotocol.com/get-started/agents). cc-connect ships an `acp` agent type that talks to any ACP-compatible CLI, including OpenClaw's `openclaw acp` subcommand.

Minimal config snippet (full version is in `config.example.toml` under
`# --- Example: OpenClaw (Gateway-backed ACP bridge) ---`):

```toml
[[projects]]
name = "openclaw-acp"

[projects.agent]
type = "acp"

[projects.agent.options]
work_dir = "/path/to/project"
command = "openclaw"
args = ["acp"]
display_name = "OpenClaw ACP"
```

**Pairing is required for remote gateways.** If you point cc-connect at a
remote OpenClaw Gateway (`args = ["acp", "--url", "wss://..."]`) you must
pair first or every reply comes back empty:

1. Start the gateway: `openclaw acp --url wss://your-gateway:18789`
2. In another terminal: `openclaw pair`
3. Approve the pairing request in the OpenClaw UI
4. Now cc-connect can talk to the authorized gateway

Empty responses from OpenClaw are almost always a missing pairing step
(issue #432). Re-run `openclaw pair` and re-approve before debugging
anything else. Reference: <https://zhuanlan.zhihu.com/p/2005687480976970296>

### Personal WeChat group chat is not feasible (correction for issue #805 docs)

Personal WeChat (`weixin` / ilink) bots are **not normal WeChat contacts**.
You usually cannot find them via a group's "Add members" search, and there
is no "invite bot to group" API. **Group chat is therefore not a workable
path on this channel.** Do not expect `chat_id=…@chatroom` or
"share the QR into a group like adding a friend" to make group chat work.

**Recommended:**

- Have each person scan / open the bot link and use **private chat**.
- If you need in-group `@bot` collaboration, use Feishu, DingTalk, or
  WeCom (those can run alongside `weixin` on the same project).

See [docs/weixin.md](./weixin.md) for the full limitation note.

### Telegram proxy / outbound restrictions (issue #245)

The Telegram platform supports HTTP and SOCKS5 forward proxies directly in
`[projects.platforms.options]`. You do not need a system-wide proxy or a
sidecar — set the proxy per Telegram instance.

```toml
[[projects.platforms]]
type = "telegram"

[projects.platforms.options]
token = "${TELEGRAM_BOT_TOKEN}"
proxy = "http://127.0.0.1:7890"     # or socks5://127.0.0.1:1080
proxy_username = ""                  # leave empty if no auth
proxy_password = ""
```

`proxy` accepts both `http://` and `socks5://` URLs. Authentication is
optional. The proxy only affects the Telegram Bot API calls for that
platform instance; other platforms and the management API are not
tunneled through it.

Full reference: [docs/telegram.md](./telegram.md#21-optional-use-a-proxy).
This option was added in PR #389.

### Offline five-stage doctor

Run `cc-connect doctor --config /path/to/config.toml` before starting the bridge.
Use `--project NAME` to limit agent/platform prerequisites, `--format json` for
structured output, and `--lang en|zh|zh-TW|ja|es` for translated guidance.
The five stable stage IDs are `authentication`, `permissions`, `connection`,
`daemon`, and `delivery`. Each includes a status, evidence detail and next step.

This preflight is offline and read-only: it does not construct agents/platforms,
refresh authentication, run inference, send messages or change service settings.
A configured token or installed CLI is not proof of authentication or delivery.
Missing runtime evidence is `unknown`, never `pass`. Exit 1 means a failed
prerequisite or invalid configuration; exit 2 means verification is incomplete
(or command usage is invalid). Help exits 0. No offline result certifies that the
bridge is healthy. Check `/doctor` in the running bridge for runtime evidence.

The daemon stage also includes `daemon_environment` evidence from the same
collector used by `cc-connect daemon doctor`. On Linux, a verified running
process snapshot can establish whether HOME, PATH, required variable presence
and the configuration file candidate match the terminal. A matching daemon
stage certifies only those comparisons: authentication, permissions, connection
and delivery still need runtime evidence, so the overall report remains incomplete.
Missing or unsupported process evidence stays `unknown`. The command queries
local service state with a deadline; it does not start or repair a service.
Installation metadata remains a fallback prerequisite check and may be stale.
Existing `doctor user-isolation` remains a separate Unix subcommand.

### Return to a project from IM

In multi-workspace mode, `/workspace recent` shows the current binding and up to five earlier workspaces for this conversation. Select a row or copy its `/workspace switch <id>` command to return and list that workspace's sessions. The reference remains stable when the list order changes; it is resolved again against this conversation's recent history, and a missing directory is rejected. Other channels' bindings are not included. Existing `/workspace list` remains the administrative binding overview.

`/current` and `/status` include navigation to sessions and history. Administrators also get `/diff` and `/web` entries from status; the commands keep their existing authorization and Web login requirements. `/diff` uses the existing HTML attachment or text fallback. `/web` reports the configured Web address; it does not automatically expose a local service to the phone or add a token to a link.
