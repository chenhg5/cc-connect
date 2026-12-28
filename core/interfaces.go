package core

import (
	"context"
	"errors"
	"time"
)

// i18nT is the free-function form of (*I18n).T used by AgentSystemPromptForLang.
// It looks up the message in the same messages bundle and applies the same
// fallback chain (zh-TW → zh → en) so behaviour stays consistent with the
// engine-driven path. Returning the key itself on total miss matches (*I18n).T.
//
// Keeping this here (rather than reusing (*I18n).T) lets AgentSystemPromptForLang
// stay a pure function that takes only a Language — callers like the Claude
// Code agent that don't already hold an *I18n can still get a localized
// prompt without constructing a throwaway I18n.
func i18nT(lang Language, key MsgKey) string {
	m, ok := messages[key]
	if !ok {
		return string(key)
	}
	if v, ok := m[lang]; ok && v != "" {
		return v
	}
	// Fallback chain: zh-TW → zh → en. Mirrors (*I18n).T.
	if lang == LangTraditionalChinese {
		if v, ok := m[LangChinese]; ok && v != "" {
			return v
		}
	}
	if v, ok := m[LangEnglish]; ok && v != "" {
		return v
	}
	return string(key)
}

// Platform abstracts a messaging platform (Feishu, DingTalk, Slack, etc.).
type Platform interface {
	Name() string
	Start(handler MessageHandler) error
	Reply(ctx context.Context, replyCtx any, content string) error
	Send(ctx context.Context, replyCtx any, content string) error
	Stop() error
}

// StrictInboundAdmissionPlatform marks an adapter instance whose ordinary
// MessageHandler deliveries must use the committed inbound continuation.
// The adapter must choose this mode before Start; it cannot mix legacy and
// strict deliveries on the same instance. The legacy handler fails closed
// when this capability is true, except for explicitly marked, genuinely
// timestamp-free original messages. A misconfigured Engine always rejects.
type StrictInboundAdmissionPlatform interface {
	RequiresStrictInboundAdmission() bool
}

// StrictInboundAdmissionBinder is called before Start, after Core has opened
// the durable strict ledger. It is an optional adapter capability.
type StrictInboundAdmissionBinder interface {
	BindStrictInboundEngine(*Engine)
}

// StrictInboundStageResetter clears adapter-local staged members when an
// authorized committed /new actually executes. Core calls it while holding
// the admission gate; implementations may only take a short local stage lock.
type StrictInboundStageResetter interface {
	ClearStrictInboundStage(sessionKey, actorID string)
}

// CommentaryFlushPlatform opts a platform into receiving completed commentary
// parts as independent messages during the current agent turn.
type CommentaryFlushPlatform interface {
	SupportsCommentaryFlush() bool
}

// ErrNotSupported indicates a platform doesn't support a particular operation.
var ErrNotSupported = errors.New("operation not supported by this platform")

// ErrMaybeDelivered marks a send error where the platform reported a failure
// but the message may in fact have reached the chat. A caller must NOT blindly
// re-send on such an error, or it will post a second copy of the same reply.
// Platforms wrap this sentinel (e.g. fmt.Errorf("...: %w", core.ErrMaybeDelivered))
// for transient failures like Feishu's code=2200 "internal error" that are
// returned after the message was actually delivered.
var ErrMaybeDelivered = errors.New("message may have been delivered")

// ErrAgentTurnReleaseReset means a completed backend turn never released its
// process writer. The backend invalidated its session; the user must resend.
var ErrAgentTurnReleaseReset = errors.New("agent turn writer stalled; session reset")

// ErrNoRetryableMessage, ErrRetryTurnHasTools, ErrRetryTurnMismatch and
// ErrRetryTurnTooLong are returned by SessionLatestTurnReverter
// implementations when /retry cannot revert the latest turn.
var (
	ErrNoRetryableMessage = errors.New("no previous user message to retry")
	ErrRetryTurnHasTools  = errors.New("latest turn used tools")
	ErrRetryTurnMismatch  = errors.New("agent's latest user message does not match local history")
	// ErrRetryTurnTooLong means the latest turn has more messages than the
	// reverter looks at, so its user message is out of reach.
	ErrRetryTurnTooLong = errors.New("latest turn is too long to retry")
	// ErrRetryTurnHasAttachments means the latest user message carried
	// attachments, which a resend cannot replay yet.
	ErrRetryTurnHasAttachments = errors.New("latest turn has attachments")
)

// ReplyContextReconstructor is an optional interface for platforms that can
// recreate a reply context from a session key. This is needed for cron jobs
// to send messages to users without an incoming message.
type ReplyContextReconstructor interface {
	ReconstructReplyCtx(sessionKey string) (any, error)
}

// QuotedQuestionReplyPolicy lets a platform require an explicit quoted question
// for text answers in contexts where unrelated messages share a conversation.
type QuotedQuestionReplyPolicy interface {
	RequiresQuotedQuestionReply(replyCtx any) bool
}

// RelayGroupVisibilityTarget is an optional interface for platforms that
// want to customise the session key used when echoing relay request /
// response messages into the group chat for visibility.  Platforms that
// understand the concept of a thread, topic, or sub-conversation can
// return a thread-scoped session key so the visibility echoes land in
// the same conversation that triggered the relay; platforms without
// such a concept simply don't implement this interface and core falls
// back to the legacy "<platform>:<chatID>:relay" target.
//
// Returning (key, true) → core uses key verbatim as the group session
// key for visibility echoes.
// Returning ("", false) → core falls back to the legacy default.
type RelayGroupVisibilityTarget interface {
	RelayGroupVisibilityKey(callerSessionKey string) (groupSessionKey string, ok bool)
}

// ChannelScopedSessionKey is an optional interface for platforms whose session
// keys encode a per-thread channel scope, such as a Feishu topic or a Discord
// thread. Such platforms can bind one workspace per thread, and the binding key
// must carry that scope.
//
// Core cannot parse platform-private session-key layouts, so platforms convert
// their own format via this interface. Implementations return the channel scope
// WITHOUT the platform name — core prepends it. Returning ("", false) makes
// core fall back to its generic parsing, which keeps the chat-level key and is
// correct for platforms without per-thread scoping.
type ChannelScopedSessionKey interface {
	ChannelKeyFromSessionKey(sessionKey string) (channelKey string, ok bool)
}

// MessageRecallDetector is an optional interface for platforms that can check
// whether the message targeted by a reply context was recalled/deleted.
type MessageRecallDetector interface {
	IsMessageRecalled(ctx context.Context, replyCtx any) (bool, error)
}

// CronReplyTargetResolver is an optional interface for platforms that need to
// map a logical cron session key to the actual reply target used at execution
// time. This is useful for platforms where proactive replies may need to create
// or switch to a thread before the cron run starts.
//
// Implementations that do not need special handling should return
// ErrNotSupported so callers can fall back to ReconstructReplyCtx(sessionKey).
type CronReplyTargetResolver interface {
	ResolveCronReplyTarget(sessionKey string, title string) (resolvedSessionKey string, replyCtx any, err error)
}

// SessionEnvInjector is an optional interface for agents that accept
// per-session environment variables (e.g. CC_PROJECT, CC_SESSION_KEY).
type SessionEnvInjector interface {
	SetSessionEnv(env []string)
}

// SessionEnvStarter is an optional interface for agents that accept
// per-session environment variables atomically per StartSession call instead
// of relying on mutable agent-level state from SetSessionEnv.
type SessionEnvStarter interface {
	StartSessionWithEnv(ctx context.Context, sessionID string, env []string) (AgentSession, error)
}

// SessionModelEnvStarter is an optional interface for agents that support both
// a per-session model override (model_scope = "session") and explicit
// per-session environment overrides without mutating shared agent state.
type SessionModelEnvStarter interface {
	StartSessionWithModelAndEnv(ctx context.Context, sessionID, model string, env []string) (AgentSession, error)
}

// SessionReasoningEffortEnvStarter is an optional interface for agents that
// support per-session model, reasoning effort, and environment overrides
// without mutating shared agent state.
type SessionReasoningEffortEnvStarter interface {
	StartSessionWithReasoningEffortAndEnv(ctx context.Context, sessionID, model, effort string, env []string) (AgentSession, error)
}

// SessionEnvValidator is an optional interface for agents that validate a
// persisted session ID using the session's effective environment (for example
// a per-session CLAUDE_CONFIG_DIR).
type SessionEnvValidator interface {
	ValidateSessionIDWithEnv(ctx context.Context, sessionID, cwd string, env []string) bool
}

// SessionEnvSkillProvider is an optional interface for agents that resolve
// skill directories using a session's effective environment overrides.
type SessionEnvSkillProvider interface {
	SkillDirsWithEnv(env []string) []string
}

// SessionEnvSkillCatalogProvider is an optional interface for agents that
// return an authoritative enabled skill catalog using a session's effective
// environment overrides.
type SessionEnvSkillCatalogProvider interface {
	ListSkillsWithEnv(ctx context.Context, env []string) ([]*Skill, error)
}

// SessionEnvCommandDirProvider is an optional interface for agents that
// resolve custom command directories using a session's effective environment
// overrides.
type SessionEnvCommandDirProvider interface {
	CommandDirsWithEnv(env []string) []string
}

// SessionEnvSessionLister is an optional interface for agents that list
// backend sessions using a session's effective environment overrides.
type SessionEnvSessionLister interface {
	ListSessionsWithEnv(ctx context.Context, env []string) ([]AgentSessionInfo, error)
}

// SessionEnvSessionDeleter is an optional interface for agents that delete a
// backend session using a session's effective environment overrides.
type SessionEnvSessionDeleter interface {
	DeleteSessionWithEnv(ctx context.Context, sessionID string, env []string) error
}

// SessionEnvHistoryProvider is an optional interface for agents that read
// backend session history using a session's effective environment overrides.
type SessionEnvHistoryProvider interface {
	GetSessionHistoryWithEnv(ctx context.Context, sessionID string, limit int, env []string) ([]HistoryEntry, error)
}

// SessionEnvModelProvider is an optional interface for agents that list
// available models using a session's effective environment overrides.
type SessionEnvModelProvider interface {
	AvailableModelsWithEnv(ctx context.Context, env []string) []ModelOption
}

// FormattingInstructionProvider is an optional interface for platforms that
// provide platform-specific formatting instructions for the agent system prompt
// (e.g., Slack mrkdwn vs standard Markdown).
type FormattingInstructionProvider interface {
	FormattingInstructions() string
}

// PlatformPromptInjector is an optional interface for agents that can receive
// platform-specific prompt fragments (e.g., formatting instructions).
// The engine calls this before StartSession when the platform provides formatting.
type PlatformPromptInjector interface {
	SetPlatformPrompt(prompt string)
}

// AgentSystemPrompt returns the system prompt fragment that informs agents about
// cc-connect capabilities (cron scheduling, etc.).
// The prompt is designed to be appended to the agent's existing system prompt.
//
// This is a back-compat wrapper that always returns English; the underlying
// source of truth is AgentSystemPromptForLang, which the engine and the
// Claude Code agent call when they know the operator's configured language
// (Issue #1655: zh + en are the first two localized tool sections).
func AgentSystemPrompt() string {
	return AgentSystemPromptForLang(LangEnglish)
}

// agentSystemPromptHeader is the static English preamble that introduces the
// cc-connect bridge and the ## Available tools heading. It is not localized:
// the preamble is infrastructure wording ("You are running inside cc-connect…")
// rather than tool documentation, and keeping it stable across languages
// preserves the meaning of the marker the engine searches for when refreshing
// the prompt file across upgrades.
const agentSystemPromptHeader = `You are running inside cc-connect, a bridge that connects you to messaging platforms.
Your normal text responses are automatically delivered to the user — just reply normally, do NOT use cc-connect send for ordinary text replies.

## Available tools
`

// agentSystemPromptFooter is the static English closing section (silent reply
// / NO_REPLY semantics). Like the header, it is shared infrastructure rather
// than per-tool documentation, so it stays in English. The agent's behaviour
// here depends on the marker being exactly ` + "`NO_REPLY`" + `; translating
// the token would break detection.
const agentSystemPromptFooter = `
### Silent reply (suppress delivery)
If the current turn warrants no user-visible response — e.g. a scheduled trigger
found nothing worth reporting, the incoming message was an acknowledgement that
needs no reaction, or it was clearly directed at another participant — end your
reply with the token ` + "`NO_REPLY`" + ` on its own line (case-insensitive). cc-connect strips
the trailing marker before delivery:
- If the whole reply is just ` + "`NO_REPLY`" + ` (or the text becomes empty after the
  marker is stripped), nothing is delivered — no preview, no done reaction, no
  TTS. Prefer this for group-chat gate decisions where silence is the whole point.
- If you wrote reasoning before the marker, the stripped reasoning is still
  delivered as a normal reply (the marker only suppresses itself, not the
  surrounding text).
Use this sparingly; when in doubt, send a brief reply instead.
`

// AgentSystemPromptForLang returns the cc-connect system prompt with the
// four user-facing tool sections (send / cron / timer / relay) rendered in
// the given language. The header, the "## Available tools" heading, and the
// silent-reply footer stay in English on purpose — see the comments on
// agentSystemPromptHeader / agentSystemPromptFooter.
//
// If a language key is missing for one of the four tool sections (e.g. an
// unsupported language code, or a future PR that adds a new language
// without translating every tool yet), that section silently falls back to
// the English version via messages[key][LangEnglish]. This matches the
// fallback behaviour of (*I18n).T so cc-connect never refuses to start
// because of an incomplete translation (per the owner decision in
// doc-20260823-ws0eux).
//
// Pass LangEnglish for the historical English-only behaviour, which
// AgentSystemPrompt() is a thin wrapper around.
//
// See Issue #1655 for the original feature request and the owner-approved
// scope: zh + en translations on these four tools; other languages come
// later as follow-up PRs.
func AgentSystemPromptForLang(lang Language) string {
	return agentSystemPromptHeader +
		i18nT(lang, MsgAgentSendToolPrompt) +
		"\n\n" + i18nT(lang, MsgAgentCronToolPrompt) +
		"\n\n" + i18nT(lang, MsgAgentTimerToolPrompt) +
		"\n\n" + i18nT(lang, MsgAgentRelayToolPrompt) +
		agentSystemPromptFooter
}

// SystemPromptSupporter is an optional marker interface for agents that
// natively inject AgentSystemPrompt() (e.g., via --append-system-prompt).
// Agents that do NOT implement this need the instructions written to their
// memory/instruction file for relay and cron to work.
type SystemPromptSupporter interface {
	HasSystemPromptSupport() bool
}

// SessionIDValidator is an optional interface for agents that can validate
// whether a stored session ID actually belongs to the current project's
// session store. The engine uses this to prevent cross-project session
// context leakage (issue #599): a stale ID from another project's workspace
// would otherwise resume the wrong conversation history.
//
// Implementations should return false when:
//   - the session ID is empty
//   - the session file does not exist under the agent's per-project store
//   - the agent cannot determine the current project directory
//
// The engine treats a false return as "clear the stored ID and start fresh".
//
// cwd is the working directory previously reported for this session (empty when
// none was captured, e.g. a record predating cwd capture). Validators use it to
// locate the transcript, falling back to their configured work_dir when empty.
type SessionIDValidator interface {
	ValidateSessionID(ctx context.Context, sessionID, cwd string) bool
}

// TypingIndicator is an optional interface for platforms that can show a
// "processing" indicator (typing bubble, emoji reaction, etc.) while the
// agent is working. StartTyping is called when processing begins and returns
// a stop function that the caller must invoke when processing ends.
type TypingIndicator interface {
	StartTyping(ctx context.Context, replyCtx any) (stop func())
}

// TypingIndicatorDone is an optional interface for platforms that can show a
// "done" reaction after processing completes. The engine calls AddDoneReaction
// when the agent finishes a multi-round turn in quiet mode, so the user gets
// a push notification (e.g. Feishu card edits don't trigger pushes).
type TypingIndicatorDone interface {
	AddDoneReaction(replyCtx any)
}

// AtMentionSender is an optional interface for platforms that support @mention in
// reply messages (e.g. DingTalk). Platforms that implement this interface can
// include @user notifications when replying in group chats.
type AtMentionSender interface {
	ReplyWithAt(ctx context.Context, replyCtx any, content string, atUsers []string, atAll bool) error
}

// ImageBatchSender extends ImageSender to optionally group images into one
// platform message while preserving the input order and reply context.
// ImageBatchSize <= 1 disables grouping. Single-image requests use ImageSender;
// the final group of a multi-image request may still contain one image.
// SendImageBatch must upload the complete group before publishing it, reuse one
// delivery ID across internal retries, and return nil only after confirmation.
// An error can leave delivery uncertain: callers must stop, not replay confirmed
// groups or fall back to individual images. A new call is a new delivery.
type ImageBatchSender interface {
	ImageBatchSize() int
	SendImageBatch(ctx context.Context, replyCtx any, images []ImageAttachment) error
}

// ImageSender is an optional interface for platforms that support sending images.
type ImageSender interface {
	SendImage(ctx context.Context, replyCtx any, img ImageAttachment) error
}

// FileSender is an optional interface for platforms that support sending files.
type FileSender interface {
	SendFile(ctx context.Context, replyCtx any, file FileAttachment) error
}

// MessageUpdater is an optional interface for platforms that support updating messages.
type MessageUpdater interface {
	UpdateMessage(ctx context.Context, replyCtx any, content string) error
}

// StatusFooterSender is an optional Platform extension for sending a reply
// with a structured per-turn status footer rendered using platform-specific
// dim/small styling (e.g. Lark `text_size: "notation"`). Platforms that do
// not implement it fall back to receiving the footer appended inline to the
// content via Send/SendWithButtons/...
type StatusFooterSender interface {
	SendWithStatusFooter(ctx context.Context, replyCtx any, content, footer string) error
}

// StatusFooterUpdater is the streaming-preview counterpart of
// StatusFooterSender: it patches an existing preview message with a final
// content + structured status footer block.
type StatusFooterUpdater interface {
	UpdateMessageWithStatusFooter(ctx context.Context, replyCtx any, content, footer string) error
}

// ProgressStyleProvider is an optional interface for platforms that expose
// a preferred style for intermediate progress rendering.
// Typical values: "legacy", "compact", "card".
type ProgressStyleProvider interface {
	ProgressStyle() string
}

// ProgressCardPayloadSupport is an optional interface for platforms that can
// parse and render structured progress-card payloads.
type ProgressCardPayloadSupport interface {
	SupportsProgressCardPayload() bool
}

// ProgressUpdateThrottler is an optional interface for platforms that need
// rate-limited progress edits (e.g. Discord's ~5 edits / 5s per channel).
type ProgressUpdateThrottler interface {
	ProgressUpdateInterval() time.Duration
}

// ButtonOption represents a clickable inline button.
type ButtonOption struct {
	Text string // display text on the button
	Data string // callback data returned when clicked (≤64 bytes for Telegram)
}

// InlineButtonSender is an optional interface for platforms that support
// sending messages with clickable inline buttons (e.g. Telegram Inline Keyboard).
// Buttons is a 2D slice: each inner slice is one row of buttons.
type InlineButtonSender interface {
	SendWithButtons(ctx context.Context, replyCtx any, content string, buttons [][]ButtonOption) error
}

// ScopedPermissionButtons identifies adapters that return the request ID in
// inline permission callbacks. Older adapters only recognize perm:<action>.
type ScopedPermissionButtons interface {
	SupportsScopedPermissionButtons() bool
}

// CardSender is an optional interface for platforms that support sending
// structured rich cards (e.g. Feishu Interactive Card). Platforms that do not
// implement this interface will receive a plain-text fallback via Card.RenderText().
type CardSender interface {
	SendCard(ctx context.Context, replyCtx any, card *Card) error
	ReplyCard(ctx context.Context, replyCtx any, card *Card) error
}

// CardNavigationHandler is called by platforms to render a card for in-place
// card updates (e.g. Feishu card.action.trigger callback). The action string
// uses prefixes like "nav:/model" or "act:/model 3". This legacy API does not
// carry authenticated identity: privileged commands, and with user roles
// configured every action except read-only views such as nav:/help and
// nav:/status, require UserAwareCardNavigable and are refused without it.
type CardNavigationHandler func(action string, sessionKey string) *Card

// UserAwareCardNavigationHandler receives the authenticated clicker separately
// from the session key, which may be shared by several users.
type UserAwareCardNavigationHandler func(action, sessionKey, userID string) *Card

// UserAwareCardNavigable is preferred over CardNavigable when available, so
// role policies follow the clicker rather than a user inferred from the session.
// CardNavigable remains supported for adapters using the original callback API.
type UserAwareCardNavigable interface {
	SetUserAwareCardNavigationHandler(h UserAwareCardNavigationHandler)
}

// CardNavigable is an optional interface for platforms that support in-place
// card navigation (updating the existing card instead of sending a new message).
type CardNavigable interface {
	SetCardNavigationHandler(h CardNavigationHandler)
}

// Localizer returns the user-facing text for key in the engine's current
// language.
type Localizer func(key MsgKey) string

// LocalizerAware is an optional interface for platforms that show
// user-facing text of their own (toasts, inline notices). The engine hands
// them its localizer so that text follows the configured language.
type LocalizerAware interface {
	SetLocalizer(l Localizer)
}

// AskQuestionLiveCheck reports whether an AskUserQuestion option click
// (action "askq:...") for sessionKey would still answer a waiting question.
type AskQuestionLiveCheck func(sessionKey, action string) bool

// AskQuestionStateAware is an optional interface for platforms that render
// the answered state of an AskUserQuestion card themselves when an option
// is clicked. Checking first lets them leave a stale card alone instead of
// showing an answer the agent never received.
type AskQuestionStateAware interface {
	SetAskQuestionLiveCheck(c AskQuestionLiveCheck)
}

// CardRefresher is an optional interface for platforms that can update a
// previously rendered card in-place after the original callback has returned.
// This is used when async operations (e.g. delete-mode deletion) need to
// refresh a "loading" card with the final result. Platforms that implement
// this interface should track the message ID from card action callbacks and
// use it to patch the card content.
type CardRefresher interface {
	RefreshCard(ctx context.Context, sessionKey string, card *Card) error
}

// PlatformLifecycleHandler receives readiness state transitions from async
// recoverable platforms.
type PlatformLifecycleHandler interface {
	OnPlatformReady(p Platform)
	OnPlatformUnavailable(p Platform, err error)
}

// AsyncRecoverablePlatform is an optional interface for platforms that start
// a background recovery loop and later report readiness or unavailability.
//
// Platforms implementing this interface may return from Start() before they are
// actually ready to receive traffic. Callers must treat OnPlatformReady as the
// signal that deferred platform capabilities may be initialized and the
// platform is usable. A nil Start() return therefore means the recovery loop
// was launched successfully, not necessarily that an initial connection was
// established.
type AsyncRecoverablePlatform interface {
	Platform
	SetLifecycleHandler(h PlatformLifecycleHandler)
}

// MessageHandler is called by platforms when a new message arrives.
type MessageHandler func(p Platform, msg *Message)

// Agent abstracts an AI coding assistant (Claude Code, Cursor, Gemini CLI, etc.).
// All agents must support persistent bidirectional sessions via StartSession.
type Agent interface {
	Name() string
	// StartSession creates or resumes an interactive session with a persistent process.
	StartSession(ctx context.Context, sessionID string) (AgentSession, error)
	// ListSessions returns sessions known to the agent backend.
	ListSessions(ctx context.Context) ([]AgentSessionInfo, error)
	Stop() error
}

type UserFacingError interface {
	error
	UserMessage() string
}

// ConcurrentSessionAgent is an optional capability interface for agents that
// can maintain multiple independent AgentSessions at once. Background lanes
// (/bg) start a second session while the first keeps running, so an agent that
// multiplexes all sessions through one server, pane or global turn must return
// false. Agents that do not implement this interface are assumed to support
// concurrent sessions (backward compatible).
type ConcurrentSessionAgent interface {
	SupportsConcurrentSessions() bool
}

// AgentSession represents a running interactive agent session with a persistent process.
type AgentSession interface {
	// Send sends a user message (with optional images and files) to the running
	// agent process. messageID is the platform message ID; agents thread it
	// into SaveFilesToDisk so attachments from different messages land in
	// distinct per-message subdirectories (issue #1552). It may be empty for
	// synthesized messages, in which case SaveFilesToDisk falls back to a
	// best-effort atomic-write path that refuses to overwrite.
	Send(prompt string, messageID string, images []ImageAttachment, files []FileAttachment) error
	// RespondPermission sends a permission decision back to the agent process.
	RespondPermission(requestID string, result PermissionResult) error
	// Events returns the channel that emits agent events (kept open across turns).
	Events() <-chan Event
	// CurrentSessionID returns the current agent-side session ID.
	CurrentSessionID() string
	// Alive returns true if the underlying process is still running.
	Alive() bool
	// Close terminates the session and its underlying process.
	Close() error
}

// SessionLatestTurnReverter removes the latest user turn from the agent-side
// session so a replacement can be submitted without duplicating context.
//
// expectedText is the exact prompt cc-connect last sent to the agent.
// Implementations must return ErrRetryTurnMismatch instead of reverting unless
// the agent's latest user message text equals it (ignoring surrounding
// whitespace), for example when the last send failed before the agent stored
// it, so an earlier, successful turn is never reverted by mistake.
type SessionLatestTurnReverter interface {
	RevertLatestUserMessage(expectedText string) error
}

// PermissionResult represents the user's decision on a permission request.
type PermissionResult struct {
	Behavior     string         `json:"behavior"`               // "allow" or "deny"
	UpdatedInput map[string]any `json:"updatedInput,omitempty"` // echoed back for allow
	Message      string         `json:"message,omitempty"`      // reason for deny
}

// UserInputSteerer delivers an answer to a non-blocking question while the agent
// continues working. False means there is no active turn; use normal Send instead.
type UserInputSteerer interface {
	SteerUserInput(prompt string) (bool, error)
}

// PerTurnProcessSession is an optional interface for agent sessions whose
// Send starts a new CLI process for every turn. A Send while a turn is still
// running would start a second process on the same agent conversation; the
// two processes then overwrite each other's steps in the conversation store
// (losing one side from the agent's memory), and before the conversation ID
// is known the second one opens a separate conversation. /ps therefore queues
// the text as the next turn for these sessions instead of sending it.
type PerTurnProcessSession interface {
	SpawnsProcessPerTurn() bool
}

// SteerDisposition is what the harness actually agreed to do with a steered
// input, derived from its prompt acknowledgement. It is NOT inferred from the
// transport write succeeding — a successful write only proves the bytes left
// cc-connect, not that the running turn will see them.
type SteerDisposition string

const (
	// SteerQueued means the harness accepted the input into the in-flight
	// turn's native queue. This is the outcome the user expects from steer.
	SteerQueued SteerDisposition = "queued"
	// SteerStarted means the harness had already finished the previous turn
	// and started a new run for this input. Nothing is lost, but the input is
	// NOT a supplement to the task the user thought was still running.
	SteerStarted SteerDisposition = "started"
	// SteerHandled means an extension or input handler consumed the prompt
	// without a model run.
	SteerHandled SteerDisposition = "handled"
	// SteerUnconfirmed means the input was written to the transport but the
	// adapter has no acknowledgement contract to prove acceptance.
	SteerUnconfirmed SteerDisposition = "unconfirmed"
)

// SteerResult reports the outcome of a busy-steer delivery attempt.
type SteerResult struct {
	Disposition SteerDisposition
	// ContinuesTurn means a native "started" run remains part of the current
	// bridge turn: its adapter coalesces completion and will emit only one
	// terminal event. False means an old terminal precedes the new run's events.
	ContinuesTurn bool
	// RequestID is the adapter-side correlation id for the prompt request,
	// when the transport supports one (Pi RPC). Empty otherwise.
	RequestID string
}

// BusySteerSender is the native, ACK-aware mid-turn capability. Agents that can
// report {"queued"|"started"|"handled"} should implement it so the engine can
// tell the user what actually happened instead of assuming success.
//
// Automatic steering requires both a true capability check and this cancellable
// sender. Explicit supplements may use a legacy native sender; generic Send is
// never assumed to support mid-turn input. Unknown delivery is not replayed.
type BusySteerSender interface {
	SupportsBusySteer() bool
	SendBusySteer(ctx context.Context, text, messageID string, images []ImageAttachment, files []FileAttachment) (SteerResult, error)
}

// SteerNotAcceptedError certifies that the input did not reach the running task.
// Only this error permits automatic queue fallback; unknown delivery is never replayed.
type SteerNotAcceptedError struct{ Err error }

func (e *SteerNotAcceptedError) Error() string { return e.Err.Error() }
func (e *SteerNotAcceptedError) Unwrap() error { return e.Err }

// ToolAuthorizer is an optional interface for agents that support dynamic tool authorization.
type ToolAuthorizer interface {
	AddAllowedTools(tools ...string) error
	GetAllowedTools() []string
}

// HistoryProvider is an optional interface for agents that can retrieve
// conversation history from their backend session files.
type HistoryProvider interface {
	GetSessionHistory(ctx context.Context, sessionID string, limit int) ([]HistoryEntry, error)
}

// ProviderConfig holds API provider settings for an agent.
type ProviderConfig struct {
	Name     string
	APIKey   string
	BaseURL  string
	Model    string
	Models   []ModelOption     // pre-configured list of available models for this provider
	Thinking string            // override thinking type sent to this provider ("disabled", "enabled", or "" for no rewrite)
	Env      map[string]string // arbitrary extra env vars (e.g. CLAUDE_CODE_USE_BEDROCK=1)
	// Codex-specific provider config (maps to Codex model_providers.<name>)
	CodexWireAPI     string            // wire API format (e.g. "responses")
	CodexHTTPHeaders map[string]string // custom HTTP headers
}

// ProviderSwitcher is an optional interface for agents that support multiple API providers.
type ProviderSwitcher interface {
	SetProviders(providers []ProviderConfig)
	SetActiveProvider(name string) bool
	GetActiveProvider() *ProviderConfig
	ListProviders() []ProviderConfig
}

// MemoryFileProvider is an optional interface for agents that support
// persistent instruction files (CLAUDE.md, AGENTS.md, GEMINI.md, etc.).
// The engine uses these paths for the /memory command.
type MemoryFileProvider interface {
	ProjectMemoryFile() string // project-level instruction file (e.g., <work_dir>/CLAUDE.md)
	GlobalMemoryFile() string  // user-level instruction file (e.g., ~/.claude/CLAUDE.md)
}

// ModelSwitcher is an optional interface for agents that support runtime model switching.
// Model changes take effect on the next session (existing sessions keep their model).
type ModelSwitcher interface {
	SetModel(model string)
	GetModel() string
	// AvailableModels tries to fetch models from the provider API.
	// Falls back to a built-in list on failure.
	AvailableModels(ctx context.Context) []ModelOption
}

// ModelListTimeoutProvider is an optional interface for agents whose model
// lookup needs more time than the engine's default.
type ModelListTimeoutProvider interface {
	ModelListTimeout() time.Duration
}

// SessionModelStarter is an optional interface for agents that can start or
// resume a session with a model override without mutating the agent's default
// model. It is required for model_scope = "session".
type SessionModelStarter interface {
	StartSessionWithModel(ctx context.Context, sessionID, model string) (AgentSession, error)
}

// SessionReasoningEffortStarter is an optional interface for agents that can
// start or resume a session with a per-session model and reasoning effort
// without mutating the agent's defaults. It lets /reasoning pin an effort to
// one session under model_scope = "session". An empty model or effort means
// the agent default.
type SessionReasoningEffortStarter interface {
	StartSessionWithReasoningEffort(ctx context.Context, sessionID, model, effort string) (AgentSession, error)
}

// PinnedModelProviderResolver is an optional interface for SessionModelStarter
// agents that start a pinned model on whichever configured provider serves it,
// not only on the active provider. For them a provider switch only warns about
// a pin that no configured provider serves.
type PinnedModelProviderResolver interface {
	ResolvesPinnedModelProvider() bool
}

// ReasoningEffortSwitcher is an optional interface for agents that support
// runtime switching of reasoning effort.
type ReasoningEffortSwitcher interface {
	SetReasoningEffort(effort string)
	GetReasoningEffort() string
	AvailableReasoningEfforts() []string
}

// ModelOption describes a selectable model.
type ModelOption struct {
	Name             string // model identifier passed to CLI
	Desc             string // short description (display_name or empty)
	Alias            string // optional short alias for the /model command (e.g. "codex" for "gpt-5.3-codex")
	CurrentVariantID string // saved model ID represented by this option, if collapsed
}

// UsageReporter is an optional interface for agents that can report account or
// model quota usage from their backing provider.
type UsageReporter interface {
	GetUsage(ctx context.Context) (*UsageReport, error)
}

// ReplyFooterUsageOptOut lets an agent with a slow quota probe skip automatic
// reply-footer lookups. The explicit /usage command still calls UsageReporter.
type ReplyFooterUsageOptOut interface {
	SkipReplyFooterUsage() bool
}

// UsageReport is a provider-neutral quota snapshot returned by UsageReporter.
type UsageReport struct {
	Provider  string
	AccountID string
	UserID    string
	Email     string
	Plan      string
	Buckets   []UsageBucket
	Credits   *UsageCredits

	ShowAllBuckets bool // Show independent quota groups in the full usage report.
}

// UsageBucket groups one logical quota, such as standard requests or code review.
type UsageBucket struct {
	Name         string
	Allowed      bool
	LimitReached bool
	Windows      []UsageWindow
}

// UsageWindow describes a single quota window.
type UsageWindow struct {
	Name              string
	UsedPercent       int
	WindowSeconds     int
	ResetAfterSeconds int
	ResetAtUnix       int64
}

// UsageCredits contains optional credit/balance metadata.
type UsageCredits struct {
	HasCredits bool
	Unlimited  bool
	Balance    string
}

// ContextUsageReporter is an optional interface for running agent sessions that
// can report real runtime context usage for the active conversation.
type ContextUsageReporter interface {
	GetContextUsage() *ContextUsage
}

// UsageSourceReporter is an optional refinement of ContextUsageReporter: it
// reports where the current usage value came from. Used by auto-compress to
// distinguish a live API-reported number ("event") from one recovered out of
// the on-disk transcript ("transcript-recovered") in logs and diagnostics.
type UsageSourceReporter interface {
	GetUsageSource() string
}

// GoalContinuationProvider is an optional capability for sessions that can
// observe a persisted goal and request an internal continuation.
// Unknown status must be reported as known=false. A zero limit is unlimited.
type GoalContinuationProvider interface {
	GoalContinuationEnabled() bool
	GoalStatus() (status string, known bool)
	GoalContinuationPrompt() string
	GoalContinuationLimit() int
}

// ContextUsage describes runtime context consumption for the active session.
type ContextUsage struct {
	// UsedTokens is the current token load to compare against ContextWindow when
	// computing remaining context capacity for the next turn.
	UsedTokens int
	// BaselineTokens is the portion of the context window always occupied by
	// fixed runtime/system instructions and therefore excluded from user-visible
	// "left" calculations when the agent provides it.
	BaselineTokens           int
	TotalTokens              int
	InputTokens              int
	CachedInputTokens        int // cache-read tokens (prior context retrieved from cache)
	CacheCreationInputTokens int // cache-write tokens (new content written to cache)
	OutputTokens             int
	ReasoningOutputTokens    int
	ContextWindow            int
}

// ContextCompressor is an optional interface for agents that support
// compressing/compacting the conversation context within a running session.
// CompressCommand returns the native slash command (e.g. "/compact", "/compress")
// that will be forwarded to the agent process. Return "" if not supported.
type ContextCompressor interface {
	CompressCommand() string
}

// AgentSessionCanceller is an optional interface for agent sessions that support
// cancelling the current turn without terminating the session or its underlying
// process. When implemented, the engine calls CancelTurn instead of Close() for
// /stop, allowing the session to remain alive for the next user message.
type AgentSessionCanceller interface {
	CancelTurn() error
}

// CommandProvider is an optional interface for agents that expose custom slash
// commands via local files (e.g. .claude/commands/*.md). The engine scans the
// returned directories for *.md files and registers them as slash commands.
type CommandProvider interface {
	CommandDirs() []string
}

// SkillProvider is an optional interface for agents that expose skills via
// local directories (e.g. .claude/skills/<name>/SKILL.md). Only the depth-1
// layout is recognised: each immediate subdirectory of the returned dirs
// that contains a SKILL.md is registered as a skill. Nested SKILL.md files
// (e.g. inside `<name>/references/...`) are treated as skill assets and
// ignored — they match the Claude Code CLI convention (issue #1304) and
// prevent phantom slash commands from leaking into platform command menus.
// Skills are project-level and agent-specific — they are NOT shared across
// different agent types.
type SkillProvider interface {
	SkillDirs() []string
}

// SkillCatalogProvider supplies the agent's authoritative enabled skills for
// its current workspace. It takes precedence over directory discovery; errors
// must not fall back to scanning directories that can contain disabled skills.
type SkillCatalogProvider interface {
	ListSkills(ctx context.Context) ([]*Skill, error)
}

// ErrSessionDeletionUncertain means an adapter could not confirm whether a
// timed-out deletion stopped or committed. The ID must remain quarantined;
// callers must not treat this as a safe rollback and reactivate it. Only a
// later deletion attempt that succeeds lifts the quarantine.
var ErrSessionDeletionUncertain = errors.New("session deletion outcome is uncertain; retry the deletion to confirm it, or verify the agent process and session before restarting")

// ErrSessionDeletionNotSupported means the agent cannot delete sessions (for
// example, its CLI does not implement the delete RPC). Callers show the
// localized "not supported" message instead of the adapter error.
var ErrSessionDeletionNotSupported = errors.New("agent does not support session deletion")

// SessionDeleter is an optional interface for agents that support deleting sessions.
// For a nonempty ID, a nil error confirms deletion. Unsupported operations and
// failures must return an error so callers do not discard state for a session
// that still exists.
type SessionDeleter interface {
	DeleteSession(ctx context.Context, sessionID string) error
}

// SessionResumeCommandProvider supplies a terminal command for a native session.
// It returns an empty string when the session cannot be resumed by command.
type SessionResumeCommandProvider interface {
	SessionResumeCommand(sessionID string) string
}

type SessionTitleProvider interface {
	GetSessionTitle(sessionID string) string
}

// WorkDirSwitcher is an optional interface for agents that support runtime
// work directory switching. The change takes effect on the next session start;
// the current running session is terminated automatically by the engine.
type WorkDirSwitcher interface {
	SetWorkDir(dir string)
	GetWorkDir() string
}

// AgentOptsProvider is an optional interface for agents that need to carry
// their full configuration options when the engine clones a per-workspace
// agent instance in multi-workspace mode. The engine merges the returned map
// into the workspace opts before calling the agent factory, giving workspace
// agents access to agent-specific options (e.g. "session" for the tmux agent)
// that are not covered by the standard GetModel / GetMode accessors.
// work_dir is always overridden by the engine and must not be returned here.
type AgentOptsProvider interface {
	BaseOpts() map[string]any
}

// ModeSwitcher is an optional interface for agents that support runtime permission mode switching.
type ModeSwitcher interface {
	SetMode(mode string)
	GetMode() string
	PermissionModes() []PermissionModeInfo
}

// WorkspaceAgentOptionSnapshotter is an optional interface for agents that can
// export reusable constructor options needed to recreate an equivalent agent in
// a different workspace. Snapshot values should omit work_dir; the caller is
// responsible for setting the target workspace explicitly. Provider wiring and
// run_as propagation may still be handled separately by the engine.
type WorkspaceAgentOptionSnapshotter interface {
	WorkspaceAgentOptions() map[string]any
}

// LiveModeSwitcher is an optional interface for running agent sessions that can
// apply a mode change immediately without restarting the process.
type LiveModeSwitcher interface {
	SetLiveMode(mode string) bool
}

// StartupWarner is an optional interface for agent sessions that need to surface
// a one-time warning to the IM user at session start (e.g. when a requested
// permission mode was silently downgraded due to OS constraints). The engine
// sends the returned message to the IM platform immediately after starting the
// session. Returns empty string when no warning is needed.
type StartupWarner interface {
	StartupWarning() string
}

// PermissionModeInfo describes a permission mode for display.
type PermissionModeInfo struct {
	Key    string
	Name   string
	NameZh string
	Desc   string
	DescZh string
}

// BotCommandInfo represents a command for bot menu registration (e.g. Telegram setMyCommands).
type BotCommandInfo struct {
	Command     string // command name without leading "/"
	Description string // short description for the menu
	IsSkill     bool   // whether this entry comes from a skill
}

// CommandRegistrar is an optional interface for platforms that support
// registering commands to the platform's native menu (e.g. Telegram's setMyCommands).
type CommandRegistrar interface {
	RegisterCommands(commands []BotCommandInfo) error
}

// ChannelNameResolver is an optional interface for platforms that can resolve
// channel IDs to human-readable names.
type ChannelNameResolver interface {
	ResolveChannelName(channelID string) (string, error)
}

// StreamingCard represents an active streaming card that aggregates
// an entire agent turn (tool calls, thinking, text) into a single
// updatable message.
type StreamingCard interface {
	// Update replaces the card content with the given markdown.
	// Implementations should throttle calls internally.
	Update(ctx context.Context, content string) error
	// Finalize sends the final content and marks the card as complete.
	Finalize(ctx context.Context, content string) error
	// Failed returns true if the card has entered a failed state.
	Failed() bool
}

// StreamingCardPlatform is an optional interface for platforms that support
// aggregating an entire agent turn into a single updatable card message
// (e.g. DingTalk AI Card). When the engine detects this interface, it
// creates a streaming card at the start of each turn and routes all
// events through it instead of sending individual messages.
type StreamingCardPlatform interface {
	CreateStreamingCard(ctx context.Context, replyCtx any) (StreamingCard, error)
}

// CardPreviewPlatform opts into transient answer snapshots from agents that
// can stream an answer before they know its final text.
type CardPreviewPlatform interface {
	StreamingCardPlatform
	WantsCardPreviews() bool
}

type cardPreviewKey struct{}

// CardPreviewsEnabled reports whether the current interactive session can
// display EventCardPreview snapshots. Other sessions keep their normal stream.
func CardPreviewsEnabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(cardPreviewKey{}).(bool)
	return enabled
}

// CardStatus represents the visual status of a card header.
type CardStatus string

const (
	CardStatusThinking CardStatus = "thinking" // grey
	CardStatusWorking  CardStatus = "working"  // blue
	CardStatusDone     CardStatus = "done"     // green
	CardStatusError    CardStatus = "error"    // red
)

// PreviewStatusUpdater is an optional interface for platforms that support
// updating the visual status of a preview card header.
type PreviewStatusUpdater interface {
	SetPreviewStatus(previewHandle any, status CardStatus)
}

// WarmStandbyStats summarizes an agent's per-agent warm-standby process pool.
type WarmStandbyStats struct {
	Enabled          bool
	PoolKey          string
	StandbyProcesses int
	StandbyPID       int
	Hits             uint64
	Misses           uint64
}

// WarmStandbyProvider is optionally implemented by Agents that maintain a
// bounded pre-warmed standby process pool (e.g. Antigravity ACP).
type WarmStandbyProvider interface {
	WarmStandbyStats() WarmStandbyStats
	DrainWarmStandby()
}
