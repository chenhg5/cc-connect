package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkevent "github.com/larksuite/oapi-sdk-go/v3/event"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkapplication "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	larkcontact "github.com/larksuite/oapi-sdk-go/v3/service/contact/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

// sanitizingLogger masks sensitive URL parameters and respects the application log level.
// The WebSocket SDK does not apply WithLogLevel to a custom logger.
type sanitizingLogger struct {
	inner larkcore.Logger
}

func (l *sanitizingLogger) maskURL(args ...interface{}) []interface{} {
	masked := make([]interface{}, len(args))
	for i, arg := range args {
		if s, ok := arg.(string); ok {
			masked[i] = l.sanitize(s)
		} else {
			masked[i] = arg
		}
	}
	return masked
}

func (l *sanitizingLogger) sanitize(s string) string {
	// Mask sensitive query parameters in URLs
	sensitiveParams := []string{
		"device_id=", "access_key=", "ticket=", "conn_id=",
		"secret=", "token=", "password=", "key=",
	}
	for _, param := range sensitiveParams {
		if idx := strings.Index(s, param); idx != -1 {
			// Find the end of the value (either & or end of string)
			end := idx + len(param)
			for end < len(s) && s[end] != '&' && s[end] != ' ' {
				end++
			}
			s = s[:idx+len(param)] + "***" + s[end:]
		}
	}
	return s
}

// Debug forwards sanitized SDK messages only when the application enables this level.
func (l *sanitizingLogger) Debug(ctx context.Context, args ...interface{}) {
	if !slog.Default().Enabled(ctx, slog.LevelDebug) {
		return
	}
	for _, arg := range args {
		s, ok := arg.(string)
		if !ok {
			continue
		}
		msg := strings.ToLower(s)
		if strings.Contains(msg, "ping success") || strings.Contains(msg, "receive pong") {
			return
		}
	}
	l.inner.Debug(ctx, l.maskURL(args...)...)
}

// Info forwards sanitized SDK messages only when the application enables this level.
func (l *sanitizingLogger) Info(ctx context.Context, args ...interface{}) {
	if !slog.Default().Enabled(ctx, slog.LevelInfo) {
		return
	}
	l.inner.Info(ctx, l.maskURL(args...)...)
}

// Warn forwards sanitized SDK messages only when the application enables this level.
func (l *sanitizingLogger) Warn(ctx context.Context, args ...interface{}) {
	if !slog.Default().Enabled(ctx, slog.LevelWarn) {
		return
	}
	l.inner.Warn(ctx, l.maskURL(args...)...)
}

// Error forwards sanitized SDK messages only when the application enables this level.
func (l *sanitizingLogger) Error(ctx context.Context, args ...interface{}) {
	if !slog.Default().Enabled(ctx, slog.LevelError) {
		return
	}
	l.inner.Error(ctx, l.maskURL(args...)...)
}

func init() {
	core.RegisterPlatform("feishu", func(opts map[string]any) (core.Platform, error) {
		return newPlatform("feishu", lark.FeishuBaseUrl, opts)
	})
	core.RegisterPlatform("lark", func(opts map[string]any) (core.Platform, error) {
		return newPlatform("lark", lark.LarkBaseUrl, opts)
	})
}

type replyContext struct {
	messageID           string
	chatID              string
	sessionKey          string
	bootstrapThread     bool
	admittedBeforeAsync bool // original create_time passed ingress ordering before media download
	strictTokens        []*core.InboundAdmission
	strictStage         *strictStageLease
	receiptEmoji        string // persistent reaction owned by the accepted-message callback
	receiptMessageID    string
	// receiveIDType selects which Feishu ID space chatID belongs to:
	// "" or "chat_id" (default), "open_id", "union_id".
	receiveIDType string
	// backfillThreadID is the Feishu thread whose earlier attachments from
	// the sender are forwarded with this explicit @bot message when
	// attachment_wait = "mention" is active; see thread_files.go.
	backfillThreadID string
}

type Platform struct {
	strictInbound              bool
	strictEngine               *core.Engine // bound by Engine before Start; immutable while running
	welcomeCtx                 context.Context
	welcomeCancel              context.CancelFunc
	welcomeWorkers             atomic.Int32
	mu                         sync.RWMutex
	localizer                  atomic.Pointer[core.Localizer]
	chatWelcome                atomic.Pointer[core.ChatWelcomeProvider]
	welcomeDisabled            bool
	welcomeMessage             string
	askqLiveCheck              atomic.Pointer[core.AskQuestionLiveCheck]
	platformName               string
	domain                     string
	appID                      string
	appSecret                  string
	progressStyle              string
	useInteractiveCard         bool
	streamingConfig            map[string]any
	enableImageGallery         bool
	self                       core.Platform
	reactionEmoji              string
	ackEmoji                   string
	doneEmoji                  string
	allowFrom                  string
	groupAllowFrom             map[string]string
	allowChat                  string
	groupOnly                  bool
	groupReplyAll              bool
	skipWhenMentionOthers      bool
	groupReplyAllChats         map[string]struct{}
	respondToAtEveryoneAndHere bool
	shareSessionInChannel      bool
	threadIsolation            bool
	groupChatHistoryShare      bool
	// soloChatReplyAll admits group messages without @bot when the chat has
	// exactly one human member and one bot (this one): there is nobody else
	// the message could be meant for.
	soloChatReplyAll bool
	// noReplyToTrigger: when true, send via Create instead of Im.Message.Reply (no quote to the user's message).
	noReplyToTrigger        bool
	resolveMentions         bool
	client                  *lark.Client
	replayClient            *lark.Client
	replayClientMu          sync.Mutex
	handler                 core.MessageHandler
	cardNavHandler          core.CardNavigationHandler
	userAwareCardNavHandler core.UserAwareCardNavigationHandler
	cancel                  context.CancelFunc
	dedup                   *core.MessageDedup
	botOpenID               string
	// groupFilterDegraded is true when bot open_id discovery failed at startup
	// (e.g. transient network/DNS/proxy outage). When true, group chat mention
	// filtering fails closed (silently drops group messages without @bot) instead
	// of failing open (accepting every group message). DM traffic is unaffected.
	// Issue #1618: previous behavior treated botOpenID=="" as "filter off", which
	// silently turned the bot into a loud responder for the rest of the process
	// lifetime when the bot-info API failed.
	groupFilterDegraded    bool
	groupFilterDegradedAt  time.Time
	groupFilterDegradedErr string
	groupFilterRetryCancel context.CancelFunc
	groupFilterRetryStop   chan struct{}
	peerBots               map[string]string                                          // app_id -> friendly alias, for quoted-reply attribution
	mentionMap             map[string]string                                          // agent name -> open_id (for outbound @ resolution)
	userNameCache          sync.Map                                                   // open_id -> display name
	chatNameCache          sync.Map                                                   // chat_id -> chat name
	chatMemberCache        sync.Map                                                   // chatID -> *chatMemberEntry
	soloChatCache          sync.Map                                                   // chatID -> soloChatEntry
	soloChatInFlight       sync.Map                                                   // chatID -> struct{}; concurrent lookups fail closed
	soloChatFetch          func(context.Context, string) (*larkim.GetChatResp, error) // optional test seam
	recalledMu             sync.Mutex
	recalledMsgIDs         map[string]time.Time // message_id -> recall time, short TTL race guard
	// Webhook mode fields (for Lark international version)
	server            *http.Server
	port              string
	callbackPath      string
	encryptKey        string
	eventHandler      *dispatcher.EventDispatcher
	sharedGroup       *sharedWSGroup // non-nil when sharing WebSocket with other platforms
	isWSPrimary       bool           // true if this platform owns the shared WebSocket connection
	lifecycleHandler  core.PlatformLifecycleHandler
	lifecycleReady    bool
	lifecycleStopping bool
	// cardActionMessageIDs tracks the most recent card-action messageID per
	// session key, enabling async card refreshes via the Patch API.
	cardActionMsgMu  sync.Mutex
	cardActionMsgIDs map[string]string // sessionKey → messageID

	// askq mints one-time tokens binding ask-question cards to the exact
	// session they were asked in; see askqRegistry.
	askq *askqRegistry
	// activeThreadSessions tracks thread sessionKeys that have already been
	// accepted by the bot. In group chats with thread_isolation, once a thread
	// has been engaged (the first @bot message), subsequent attachment-only
	// messages (image/file/audio) inside the same thread are passed through
	// without requiring another @bot mention. Value is the last @bot time; with
	// attachment_wait = "mention" it doubles as the activity TTL.
	activeThreadSessions sync.Map // sessionKey -> time.Time
	// threadBackfillDenied remembers threads already told that listing them
	// is denied, so a missing scope reaches the agent once per TTL, not every
	// turn. Bounded; see deniedThreads.
	threadBackfillDenied deniedThreads

	// attachment_wait (issue #2186). In "mention" mode, unmentioned
	// attachment-only messages in an active thread are staged per
	// (thread, sender) and released with that sender's next @bot message;
	// attachmentWaitTTL is also the activity TTL for the thread itself.
	// See attachment_wait.go.
	attachmentWait         string
	attachmentWaitTTL      time.Duration
	attachmentStageMu      sync.Mutex
	attachmentStages       map[string]*attachmentStage
	attachmentStageEpochs  map[string]*stageClearEpoch
	attachmentStageStopped bool
	attachmentStageWG      sync.WaitGroup
	// Serialize ingress admission with attachment stage mutations. Otherwise
	// a newer attachment can enter the stage between an older instruction's
	// admission check and take (or /new clear).
	attachmentIngressMu sync.Mutex
	// Preserve the highest creation time observed at the synchronous ingress
	// boundary. Async attachment downloads may clear a time hint only when the
	// delivery was not already older than an observed message.
	inboundOrderMu sync.Mutex
	inboundOrder   map[string]int64

	// pendingGroupHistory keeps text/post messages that were observed in an
	// allowed group chat without an explicit bot trigger. It is deliberately
	// platform-local and in-memory: the next accepted agent turn consumes the
	// snapshot, while slash commands that are handled by core leave it intact.
	groupHistoryMu      sync.Mutex
	pendingGroupHistory map[string][]groupHistoryEntry
	nextGroupHistoryID  uint64

	richCardImageMu         sync.Mutex
	richCardImageResolved   map[string]string
	richCardImagePending    map[string]*richCardImageUpload
	richCardImageFailed     map[string]struct{}
	richCardImageUploadFunc func(context.Context, string) (string, error)

	// imageBatch coalesces consecutive image messages from the same session
	// arriving within imageBatchWindow. Without this, sending N images in rapid
	// succession from the Feishu mobile client (which posts each as a separate
	// message) caused the first (oldest create_time) image to be dropped by
	// core/engine's create_time watermark (PR #1168), so only N-1 images were
	// ever delivered to the agent (issue #1395).
	imageBatchMu           sync.Mutex
	imageBatch             map[string]*imageBatchEntry
	imageBatchWindow       time.Duration // quiet period before flushing a batch; 0 means use defaultImageBatchWindow
	inboundCoalesceWindow  time.Duration
	inboundDispatchMu      sync.Mutex // serialize timer delivery with immediate commands
	inboundCoalesceMu      sync.Mutex
	inboundCoalesce        map[string]*inboundBatch
	inboundCoalesceStopped bool

	// resourceDownloadHTTP is the bare HTTP client used to download message
	// resources directly from Feishu with HTTP Range requests. The larkim SDK's
	// GetMessageResource does not expose a Range header (#1741), so for files
	// larger than ~2MB the SDK issues a plain GET and Feishu rejects the
	// response with code=234037. Bypassing the SDK with our own client and
	// Range header is the supported workaround.
	resourceDownloadHTTP *http.Client
	// resourceChunkSize is the byte size of each Range request issued during
	// chunked downloads. 8 MiB matches Feishu's documented guidance and keeps
	// memory bounded. Operators can override via resource_chunk_size_bytes in
	// config; values are clamped to [1 MiB, 64 MiB].
	resourceChunkSize int64
	// resourceMaxBytes caps the total bytes a single resource download may
	// consume, guarding against adversarial servers that report an
	// unboundedly large Content-Length. 512 MiB matches cc-connect's own
	// inbound attachment cap and is large enough for any plausible bot user
	// attachment on Feishu/Lark today.
	resourceMaxBytes int64
	// fetchResourceToken returns the bearer token used for resource downloads.
	// When nil, defaults to fetchFreshTenantAccessToken. Indirected so unit
	// tests can inject a stub without spinning up the full lark SDK.
	fetchResourceToken func(ctx context.Context) (string, error)
}

// defaultImageBatchWindow is the quiet period after the last image in a
// session before the buffered batch is dispatched as a single multi-image
// message. 500ms covers real-world mobile sending intervals (we've observed
// ~330ms between consecutive sends from the Feishu mobile client when a user
// taps "send" repeatedly) while remaining responsive for sequential single
// image sends. Operators that need a longer or shorter window can override
// it via the platform option `image_batch_window_ms`.
const defaultImageBatchWindow = 500 * time.Millisecond

// defaultResourceMaxBytes caps the total bytes a single Feishu resource
// download may consume. Feishu's message-resource endpoint does not validate
// caller-side size limits beyond the per-app upload cap (typically 1 GiB for
// files; 60 MiB for images), and a misconfigured server can advertise a
// Content-Length orders of magnitude larger than the actual resource. 512 MiB
// matches the inbound attachment cap cc-connect applies everywhere else and is
// large enough to cover any realistic bot user attachment on Feishu/Lark.
// Operators that need to download larger files can raise this via
// resource_max_bytes; the value is clamped to a sane minimum of 1 MiB.
const defaultResourceMaxBytes int64 = 512 * 1024 * 1024

// batchWindow returns the effective image-batch coalesce window for this
// Platform. Tests and zero-initialised Platforms fall back to the default so
// they never schedule a zero-duration timer (which would fire immediately and
// defeat batching).
func (p *Platform) batchWindow() time.Duration {
	if p.imageBatchWindow > 0 {
		return p.imageBatchWindow
	}
	return defaultImageBatchWindow
}

// coerceMilliseconds normalises numeric TOML values (which decode as int64 or
// float64) into an integer millisecond count.
func coerceMilliseconds(v any) (int64, error) {
	switch x := v.(type) {
	case int:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case int64:
		return x, nil
	case uint:
		return int64(x), nil
	case uint32:
		return int64(x), nil
	case uint64:
		return int64(x), nil
	case float32:
		return int64(x), nil
	case float64:
		return int64(x), nil
	default:
		return 0, fmt.Errorf("expected number, got %T", v)
	}
}

// imageBatchEntry holds image data accumulated for one session while we wait
// to see if more images are coming. timer is stopped and replaced on every
// new image to coalesce the window; the pointer is captured by the timer
// callback so an in-flight (or stale) timer can detect that its entry has
// been superseded and exit without dispatching.
type imageBatchEntry struct {
	sessionKey   string
	userID       string
	userName     string
	chatName     string
	rctx         replyContext
	quoted       quotedMessage
	onAccepted   func()
	images       []core.ImageAttachment
	messageIDs   []string
	messageTimes []int64
	createTimeMs int64
	admitted     bool
	strictTokens []*core.InboundAdmission
	parentID     string
	timer        *time.Timer
}

// compile-time interface assertions
var _ core.RelayGroupVisibilityTarget = (*Platform)(nil)

type interactivePlatform struct {
	*Platform
}

type richCardImageUpload struct {
	done chan struct{}
}

type feishuRequestFunc func(client *lark.Client, options ...larkcore.RequestOptionFunc) error

func (p *Platform) SetCardNavigationHandler(h core.CardNavigationHandler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cardNavHandler = h
	p.userAwareCardNavHandler = nil
}

func (p *Platform) SetUserAwareCardNavigationHandler(h core.UserAwareCardNavigationHandler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.userAwareCardNavHandler = h
	p.cardNavHandler = nil
}

func New(opts map[string]any) (core.Platform, error) {
	return newPlatform("feishu", lark.FeishuBaseUrl, opts)
}

// parseGroupReplyAllChats parses the optional comma-separated chat allowlist
// used to bypass the Feishu @mention gate for selected group chats. TOML
// arrays are accepted as well so callers can use either a compact string or
// an explicit list.
func parseGroupReplyAllChats(raw any) (map[string]struct{}, error) {
	if raw == nil {
		return nil, nil
	}

	var values []string
	switch typed := raw.(type) {
	case string:
		values = strings.Split(typed, ",")
	case []string:
		values = typed
	case []any:
		values = make([]string, 0, len(typed))
		for i, value := range typed {
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("entry %d must be a string, got %T", i, value)
			}
			values = append(values, text)
		}
	default:
		return nil, fmt.Errorf("must be a comma-separated string or string array, got %T", raw)
	}

	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		chatID := strings.TrimSpace(value)
		if chatID == "" {
			continue
		}
		result[chatID] = struct{}{}
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

func parseGroupAllowFrom(raw any) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}

	parseEntry := func(chatID string, val any) (string, error) {
		switch typed := val.(type) {
		case string:
			return strings.TrimSpace(typed), nil
		case []string:
			parts := make([]string, 0, len(typed))
			for _, item := range typed {
				if trimmed := strings.TrimSpace(item); trimmed != "" {
					parts = append(parts, trimmed)
				}
			}
			return strings.Join(parts, ","), nil
		case []any:
			parts := make([]string, 0, len(typed))
			for i, item := range typed {
				text, ok := item.(string)
				if !ok {
					return "", fmt.Errorf("chat %q entry %d must be a string, got %T", chatID, i, item)
				}
				if trimmed := strings.TrimSpace(text); trimmed != "" {
					parts = append(parts, trimmed)
				}
			}
			return strings.Join(parts, ","), nil
		default:
			return "", fmt.Errorf("chat %q must be a comma-separated string or string array, got %T", chatID, val)
		}
	}

	result := make(map[string]string)
	switch typed := raw.(type) {
	case map[string]string:
		for k, v := range typed {
			chatID := strings.TrimSpace(k)
			if chatID == "" {
				continue
			}
			if rule := strings.TrimSpace(v); rule != "" {
				result[chatID] = rule
			}
		}
	case map[string]any:
		for k, v := range typed {
			chatID := strings.TrimSpace(k)
			if chatID == "" {
				continue
			}
			rule, err := parseEntry(chatID, v)
			if err != nil {
				return nil, err
			}
			if rule != "" {
				result[chatID] = rule
			}
		}
	default:
		return nil, fmt.Errorf("must be a map of chat_id to allow_from list, got %T", raw)
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

func newPlatform(name, domain string, opts map[string]any) (core.Platform, error) {
	appID, _ := opts["app_id"].(string)
	appSecret, _ := opts["app_secret"].(string)
	if appID == "" || appSecret == "" {
		return nil, fmt.Errorf("%s: app_id and app_secret are required", name)
	}
	if v, ok := opts["domain"].(string); ok {
		v = strings.TrimSpace(v)
		if v != "" {
			if _, err := url.ParseRequestURI(v); err != nil {
				return nil, fmt.Errorf("%s: invalid domain %q: %w", name, v, err)
			}
			domain = v
		}
	}
	reactionEmoji, _ := opts["reaction_emoji"].(string)
	if reactionEmoji == "" {
		reactionEmoji = "OnIt"
	}
	if v, ok := opts["reaction_emoji"].(string); ok && v == "none" {
		reactionEmoji = ""
	}
	ackEmoji := "Get"
	if configured, ok := opts["ack_emoji"].(string); ok {
		ackEmoji = strings.TrimSpace(configured)
	}
	if strings.EqualFold(ackEmoji, "none") {
		ackEmoji = ""
	}
	doneEmoji := "Done"
	if configured, ok := opts["done_emoji"].(string); ok {
		doneEmoji = strings.TrimSpace(configured)
	}
	if strings.EqualFold(doneEmoji, "none") {
		doneEmoji = ""
	}
	welcomeEnabled, hasWelcomeSetting := opts["welcome_enabled"].(bool)
	welcomeMessage, _ := opts["welcome_message"].(string)
	allowFrom, _ := opts["allow_from"].(string)
	core.CheckAllowFrom(name, allowFrom)
	groupAllowFrom, err := parseGroupAllowFrom(opts["group_allow_from"])
	if err != nil {
		return nil, fmt.Errorf("%s: invalid group_allow_from: %w", name, err)
	}
	allowChat, _ := opts["allow_chat"].(string)
	groupOnly, _ := opts["group_only"].(bool)
	groupReplyAll, _ := opts["group_reply_all"].(bool)
	skipWhenMentionOthers, _ := opts["skip_when_mention_others"].(bool)
	groupReplyAllChats, err := parseGroupReplyAllChats(opts["group_reply_all_chats"])
	if err != nil {
		return nil, fmt.Errorf("%s: invalid group_reply_all_chats: %w", name, err)
	}
	// require_mention = false is equivalent to group_reply_all = true:
	// both mean "respond to all group messages without needing an @mention".
	if v, ok := opts["require_mention"].(bool); ok && !v {
		groupReplyAll = true
	}
	respondToAtEveryoneAndHere, _ := opts["respond_to_at_everyone_and_here"].(bool)
	shareSessionInChannel, _ := opts["share_session_in_channel"].(bool)
	threadIsolation, _ := opts["thread_isolation"].(bool)
	groupChatHistoryShare, _ := opts["group_chat_history_share"].(bool)
	soloChatReplyAll, _ := opts["solo_chat_reply_all"].(bool)
	resolveMentionsOpt, _ := opts["resolve_mentions"].(bool)
	noReplyToTrigger := false
	if v, ok := opts["reply_to_trigger"].(bool); ok && !v {
		noReplyToTrigger = true
	}

	peerBots := map[string]string{}
	if raw, ok := opts["peer_bots"].(map[string]any); ok {
		for k, v := range raw {
			if s, ok := v.(string); ok && s != "" {
				peerBots[k] = s
			}
		}
	}

	// Parse mention_map for outbound bot-to-bot @ resolution.
	// Maps agent-friendly names (e.g. "Collector-B") to Feishu open_ids,
	// so that when an agent writes @Collector-B in its reply, cc-connect
	// converts it to a native Feishu <at> tag that triggers a notification.
	var mentionMap map[string]string
	if mentionMapRaw, ok := opts["mention_map"]; ok {
		if mm, ok := mentionMapRaw.(map[string]any); ok {
			mentionMap = make(map[string]string, len(mm))
			for name, id := range mm {
				if idStr, ok := id.(string); ok && idStr != "" {
					mentionMap[name] = idStr
				}
			}
		}
	}

	progressStyle := "legacy"
	if v, ok := opts["progress_style"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "", "legacy":
			progressStyle = "legacy"
		case "compact", "card":
			progressStyle = strings.ToLower(strings.TrimSpace(v))
		default:
			return nil, fmt.Errorf("%s: invalid progress_style %q (want legacy, compact, or card)", name, v)
		}
	}
	useInteractiveCard := true
	if v, ok := opts["enable_feishu_card"].(bool); ok {
		useInteractiveCard = v
	}
	enableImageGallery := false
	if raw, exists := opts["enable_image_gallery"]; exists {
		var ok bool
		enableImageGallery, ok = raw.(bool)
		if !ok {
			return nil, fmt.Errorf("%s: enable_image_gallery must be a boolean", name)
		}
	}

	streamingConfig := map[string]any{}
	for _, field := range []struct {
		name     string
		min, max int64
	}{{"print_frequency_ms", 20, 1000}, {"print_step", 1, 1000}} {
		if raw, exists := opts[field.name]; exists {
			var value int64
			switch v := raw.(type) {
			case int:
				value = int64(v)
			case int64:
				value = v
			default:
				return nil, fmt.Errorf("%s: %s must be an integer", name, field.name)
			}
			if value < field.min || value > field.max {
				return nil, fmt.Errorf("%s: %s must be between %d and %d", name, field.name, field.min, field.max)
			}
			streamingConfig[field.name] = map[string]any{"default": value}
		}
	}
	if raw, exists := opts["print_strategy"]; exists {
		value, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("%s: print_strategy must be a string", name)
		}
		value = strings.ToLower(strings.TrimSpace(value))
		if value != "fast" && value != "delay" {
			return nil, fmt.Errorf("%s: print_strategy must be 'fast' or 'delay' (case-insensitive)", name)
		}
		streamingConfig["print_strategy"] = value
	}

	imageBatchWindow := defaultImageBatchWindow
	if raw, ok := opts["image_batch_window_ms"]; ok {
		ms, err := coerceMilliseconds(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid image_batch_window_ms: %w", name, err)
		}
		if ms < 0 {
			return nil, fmt.Errorf("%s: image_batch_window_ms must be >= 0, got %d", name, ms)
		}
		imageBatchWindow = time.Duration(ms) * time.Millisecond
	}

	attachmentWait, attachmentWaitTTL, err := parseAttachmentWaitOptions(name, opts)
	if err != nil {
		return nil, err
	}
	if attachmentWait == attachmentWaitMention && !threadIsolation {
		slog.Warn(name + ": attachment_wait only applies with thread_isolation = true; ignoring")
	}
	strictInbound, _ := opts["strict_inbound_admission"].(bool)
	if strictInbound && groupChatHistoryShare {
		return nil, fmt.Errorf("%s: strict_inbound_admission cannot be combined with group_chat_history_share", name)
	}
	if _, ok := opts["strict_inbound_admission"]; ok {
		if _, valid := opts["strict_inbound_admission"].(bool); !valid {
			return nil, fmt.Errorf("%s: strict_inbound_admission must be a boolean", name)
		}
	}

	inboundCoalesceWindow := time.Duration(0)
	if raw, ok := opts["inbound_coalesce_window_ms"]; ok {
		ms, err := coerceMilliseconds(raw)
		if err != nil || ms < 0 || ms > 60000 {
			return nil, fmt.Errorf("%s: inbound_coalesce_window_ms must be an integer from 0 to 60000", name)
		}
		inboundCoalesceWindow = time.Duration(ms) * time.Millisecond
	}

	// resource_chunk_size_bytes: byte size for each Range request when chunked-
	// downloading Feishu message resources (issue #1741). The larkim SDK does
	// not expose Range headers, so for resources above ~2 MiB a plain GET
	// returns code=234037. Default 8 MiB; clamped to [1 MiB, 64 MiB].
	resourceChunkSize := int64(8 * 1024 * 1024)
	if raw, ok := opts["resource_chunk_size_bytes"]; ok {
		n, err := coerceMilliseconds(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid resource_chunk_size_bytes: %w", name, err)
		}
		if n > 0 {
			resourceChunkSize = n
		}
	}
	if resourceChunkSize < 1*1024*1024 {
		resourceChunkSize = 1 * 1024 * 1024
	}
	if resourceChunkSize > 64*1024*1024 {
		resourceChunkSize = 64 * 1024 * 1024
	}

	// Webhook mode configuration (for Lark international version)
	port, _ := opts["port"].(string)
	if port == "" {
		port = "8080"
	}
	callbackPath, _ := opts["callback_path"].(string)
	if callbackPath == "" {
		callbackPath = "/feishu/webhook"
	}
	encryptKey, _ := opts["encrypt_key"].(string)

	clientOpts := feishuClientOptions(domain)

	welcomeCtx, welcomeCancel := context.WithCancel(context.Background())
	base := &Platform{
		strictInbound:              strictInbound,
		welcomeCtx:                 welcomeCtx,
		welcomeCancel:              welcomeCancel,
		welcomeDisabled:            hasWelcomeSetting && !welcomeEnabled,
		welcomeMessage:             welcomeMessage,
		platformName:               name,
		domain:                     domain,
		appID:                      appID,
		appSecret:                  appSecret,
		progressStyle:              progressStyle,
		useInteractiveCard:         useInteractiveCard,
		streamingConfig:            streamingConfig,
		enableImageGallery:         enableImageGallery,
		reactionEmoji:              reactionEmoji,
		ackEmoji:                   ackEmoji,
		doneEmoji:                  doneEmoji,
		allowFrom:                  allowFrom,
		groupAllowFrom:             groupAllowFrom,
		allowChat:                  allowChat,
		groupOnly:                  groupOnly,
		groupReplyAll:              groupReplyAll,
		skipWhenMentionOthers:      skipWhenMentionOthers,
		groupReplyAllChats:         groupReplyAllChats,
		respondToAtEveryoneAndHere: respondToAtEveryoneAndHere,
		shareSessionInChannel:      shareSessionInChannel,
		threadIsolation:            threadIsolation,
		groupChatHistoryShare:      groupChatHistoryShare,
		soloChatReplyAll:           soloChatReplyAll,
		resolveMentions:            resolveMentionsOpt,
		noReplyToTrigger:           noReplyToTrigger,
		askq:                       newAskqRegistry(),
		client:                     lark.NewClient(appID, appSecret, clientOpts...),
		replayClient:               newFeishuReplayClient(appID, appSecret, domain),
		dedup:                      &core.MessageDedup{},
		port:                       port,
		callbackPath:               callbackPath,
		encryptKey:                 encryptKey,
		peerBots:                   peerBots,
		mentionMap:                 mentionMap,
		imageBatch:                 make(map[string]*imageBatchEntry),
		imageBatchWindow:           imageBatchWindow,
		inboundCoalesceWindow:      inboundCoalesceWindow,
		attachmentWait:             attachmentWait,
		attachmentWaitTTL:          attachmentWaitTTL,
		resourceDownloadHTTP:       &http.Client{Timeout: 60 * time.Second},
		resourceChunkSize:          resourceChunkSize,
		resourceMaxBytes:           defaultResourceMaxBytes,
	}
	if !useInteractiveCard {
		base.self = base
		return base, nil
	}
	wrapped := &interactivePlatform{Platform: base}
	base.self = wrapped
	return wrapped, nil
}

func (p *Platform) Name() string { return p.platformName }

func (p *Platform) RequiresStrictInboundAdmission() bool { return p.strictInbound }

func (p *Platform) BindStrictInboundEngine(e *core.Engine) { p.strictEngine = e }

func (p *Platform) ClearStrictInboundStage(sessionKey, actorID string) {
	p.clearStagedAttachmentsState(sessionKey, actorID)
}

func (p *Platform) ProgressStyle() string { return p.progressStyle }

func (p *Platform) SupportsProgressCardPayload() bool { return true }

// ProgressUpdateInterval limits card edits so a burst of tool events does not
// exhaust Feishu PATCH capacity or turn a transient timeout into fallback spam.
func (p *Platform) ProgressUpdateInterval() time.Duration { return 1500 * time.Millisecond }

// groupReplyAllForChat reports whether an unmentioned message from chatID
// should bypass the local @mention gate. A non-empty per-chat list takes
// precedence over the legacy platform-wide group_reply_all switch.
func (p *Platform) groupReplyAllForChat(chatID string) bool {
	if len(p.groupReplyAllChats) > 0 {
		_, ok := p.groupReplyAllChats[strings.TrimSpace(chatID)]
		return ok
	}
	return p.groupReplyAll
}

// allowFromForChat returns the effective per-user allowlist for chatID.
// If group_allow_from defines a rule for chatID, it overrides the platform-wide
// allow_from list for that chat; otherwise allow_from applies.
func (p *Platform) allowFromForChat(chatID string) string {
	if len(p.groupAllowFrom) > 0 {
		if rule, ok := p.groupAllowFrom[strings.TrimSpace(chatID)]; ok {
			return rule
		}
	}
	return p.allowFrom
}

func (p *Platform) tag() string { return p.platformName }

func (p *Platform) dispatchPlatform() core.Platform {
	if p.self != nil {
		return p.self
	}
	return p
}

func (p *Platform) getHandler() core.MessageHandler {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.handler
}

func (p *Platform) getCancel() context.CancelFunc {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cancel
}

func (p *Platform) getServer() *http.Server {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.server
}

func (p *Platform) getBotOpenID() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.botOpenID
}

func (p *Platform) KeepPreviewOnFinish() bool {
	return p.useInteractiveCard
}

// ShouldKeepPreviewOnFinish implements core.PreviewFinishDecider. Interactive
// preview cards are normally finalized in place, except when the final reply
// resolves to a native Feishu <at> mention: Feishu only fires mention events
// for MsgTypeText (not patched cards), so the preview card must be deleted and
// replaced with a fresh MsgTypeText delivery.
func (p *Platform) ShouldKeepPreviewOnFinish(ctx context.Context, rctx any, finalText string) bool {
	if !p.useInteractiveCard {
		return false
	}
	if finalText == "" || isCardJSON(finalText) {
		return true
	}
	if hasResolvedMentionTag(finalText) {
		return false
	}
	if !p.resolveMentions || !strings.Contains(finalText, "@") {
		return true
	}
	rc, ok := rctx.(replyContext)
	if !ok || rc.chatID == "" {
		return true
	}
	return !hasResolvedMentionTag(p.resolveMentionsInContent(ctx, rc.chatID, finalText))
}

func (p *Platform) SetLifecycleHandler(h core.PlatformLifecycleHandler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lifecycleHandler = h
}

func (p *Platform) notifyUnavailable(err error) {
	p.mu.Lock()
	if p.lifecycleStopping || !p.lifecycleReady {
		p.mu.Unlock()
		return
	}
	p.lifecycleReady = false
	handler := p.lifecycleHandler
	p.mu.Unlock()
	if handler != nil {
		handler.OnPlatformUnavailable(p, err)
	}
}

func (p *Platform) notifyReady() {
	p.mu.Lock()
	if p.lifecycleStopping || p.lifecycleReady {
		p.mu.Unlock()
		return
	}
	p.lifecycleReady = true
	handler := p.lifecycleHandler
	p.mu.Unlock()
	if handler != nil {
		handler.OnPlatformReady(p)
	}
}

func (p *Platform) Start(handler core.MessageHandler) error {
	p.inboundCoalesceMu.Lock()
	p.inboundCoalesceStopped = false
	p.inboundCoalesceMu.Unlock()
	p.mu.Lock()
	p.handler = handler
	if p.welcomeCtx == nil || p.welcomeCtx.Err() != nil {
		p.welcomeCtx, p.welcomeCancel = context.WithCancel(context.Background())
	}
	p.lifecycleStopping = false
	p.lifecycleReady = false
	p.mu.Unlock()

	// In webhook mode (private/self-hosted Feishu/Lark), startup must not depend
	// on a successful bot-info API call. Older private deployments may not support
	// the same auth/bootstrap flow as the public SDK path, but the webhook server
	// can still receive events and operate correctly. We therefore only attempt
	// bot open_id discovery eagerly for WebSocket mode.
	if !p.shouldUseWebhookMode() {
		openID, err := p.fetchBotOpenIDWithRetry(p.bgCtxForStartup())
		if err != nil {
			// Issue #1618: previous code failed open here — when bot open_id
			// discovery failed, the group mention filter read botOpenID=="" as
			// "filter off", which made the bot reply to every group message for
			// the rest of the process lifetime. Now we fail closed: mark the
			// filter as degraded (group chats silently drop messages without
			// @bot; DM traffic is unaffected), upgrade the log to ERROR, and
			// start a background supervisor that retries every 5 minutes so
			// transient proxy/DNS/VPN issues self-heal without a process restart.
			p.markGroupFilterDegraded(err)
			slog.Error(p.platformName+": failed to get bot open_id; group chat filtering is degraded (group messages without @bot will be silently dropped) — a background supervisor will keep retrying",
				"error", err,
				"supervision_interval", groupFilterRetryInterval,
			)
			p.startGroupFilterSupervisor()
		} else {
			p.mu.Lock()
			p.botOpenID = openID
			p.mu.Unlock()
			slog.Info(p.platformName+": bot identified", "open_id", openID)
		}
	}

	// Register for shared WebSocket: multiple projects using the same app_id
	// share a single WebSocket connection to avoid Feishu's server-side
	// load-balancing which randomly routes messages across connections.
	group, isPrimary := registerSharedWS(p)
	p.sharedGroup = group
	p.isWSPrimary = isPrimary

	// Secondary platforms skip connection creation — the primary's connection
	// fans out events to all platforms in the shared group.
	if !isPrimary {
		group.syncLifecycle(p)
		return nil
	}

	p.eventHandler = dispatcher.NewEventDispatcher("", p.encryptKey).
		OnP2MessageReceiveV1(func(ctx context.Context, event *larkim.P2MessageReceiveV1) error {
			// Fan out to all platforms sharing this WebSocket connection.
			// Each platform's onMessage applies its own allow_chat filter.
			for _, sibling := range p.sharedGroup.allPlatforms() {
				if err := sibling.onMessage(ctx, event); err != nil {
					slog.Error("shared ws: onMessage error", "err", err)
				}
			}
			return nil
		}).
		OnP2MessageRecalledV1(func(ctx context.Context, event *larkim.P2MessageRecalledV1) error {
			for _, sibling := range p.sharedGroup.allPlatforms() {
				if err := sibling.onMessageRecalled(ctx, event); err != nil {
					slog.Error("shared ws: onMessageRecalled error", "err", err)
				}
			}
			return nil
		}).
		OnP2MessageReadV1(func(ctx context.Context, event *larkim.P2MessageReadV1) error {
			return nil // ignore read receipts
		}).
		OnP2ChatAccessEventBotP2pChatEnteredV1(func(ctx context.Context, event *larkim.P2ChatAccessEventBotP2pChatEnteredV1) error {
			for _, sibling := range p.sharedGroup.allPlatforms() {
				sibling.queueChatEntered(event)
			}
			return nil
		}).
		OnP1P2PChatCreatedV1(func(ctx context.Context, event *larkim.P1P2PChatCreatedV1) error {
			slog.Debug(p.platformName+": p2p chat created", "app_id", p.appID)
			return nil
		}).
		OnP2MessageReactionCreatedV1(func(ctx context.Context, event *larkim.P2MessageReactionCreatedV1) error {
			return nil // ignore reaction events (triggered by our own addReaction)
		}).
		OnP2MessageReactionDeletedV1(func(ctx context.Context, event *larkim.P2MessageReactionDeletedV1) error {
			return nil // ignore reaction removal events (triggered by our own removeReaction)
		}).
		OnP2CardActionTrigger(func(ctx context.Context, event *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
			// Fan out card actions: try each platform, return first non-nil response.
			// Each platform's onCardAction checks allow_chat before processing.
			for _, sibling := range p.sharedGroup.allPlatforms() {
				resp, err := sibling.onCardAction(event)
				if err != nil {
					return nil, err
				}
				if resp != nil {
					return resp, nil
				}
			}
			return nil, nil
		}).
		OnP2BotMenuV6(func(ctx context.Context, event *larkapplication.P2BotMenuV6) error {
			for _, sibling := range p.sharedGroup.allPlatforms() {
				if err := sibling.onBotMenu(event); err != nil {
					slog.Error("shared ws: onBotMenu error", "err", err)
				}
			}
			return nil
		})

	if p.useInteractiveCard {
		slog.Info(p.platformName + ": interactive card mode enabled, ensure card.action.trigger event is subscribed in Feishu console")
	}

	if p.shouldUseWebhookMode() {
		if err := p.startWebhookMode(); err != nil {
			unregisterSharedWS(p)
			p.stopGroupFilterSupervisor()
			return err
		}
		return nil
	}

	return p.startWebSocketMode()
}

func (p *Platform) shouldUseWebhookMode() bool {
	return strings.TrimSpace(p.encryptKey) != ""
}

// startWebSocketMode starts the WebSocket long connection mode.
func (p *Platform) startWebSocketMode() error {
	wsOpts := []larkws.ClientOption{
		larkws.WithEventHandler(p.eventHandler),
		larkws.WithLogLevel(larkcore.LogLevelInfo),
		larkws.WithLogger(&sanitizingLogger{inner: larkcore.NewEventLogger()}),
		// Use SDK-provided lifecycle callbacks to track connection state.
		// These fire on actual WebSocket state transitions, solving the
		// silent-disconnect problem where the SDK reconnects internally
		// but the engine has no visibility into the state change.
		larkws.WithOnReady(func() {
			slog.Info(p.tag() + ": websocket connected, platform ready")
			p.sharedGroup.setLifecycle(true, nil)
		}),
		larkws.WithOnDisconnected(func() {
			slog.Warn(p.tag() + ": websocket disconnected")
			p.sharedGroup.setLifecycle(false, fmt.Errorf("feishu: websocket disconnected"))
		}),
		larkws.WithOnReconnecting(func() {
			slog.Warn(p.tag() + ": websocket reconnecting")
			p.sharedGroup.setLifecycle(false, fmt.Errorf("feishu: websocket reconnecting"))
		}),
		larkws.WithOnReconnected(func() {
			slog.Info(p.tag() + ": websocket reconnected, platform ready")
			p.sharedGroup.setLifecycle(true, nil)
		}),
		larkws.WithOnError(func(err error) {
			slog.Error(p.tag()+": websocket error", "error", err)
			p.sharedGroup.setLifecycle(false, err)
		}),
	}
	if p.domain != lark.FeishuBaseUrl {
		wsOpts = append(wsOpts, larkws.WithDomain(p.domain))
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.cancel = cancel
	p.mu.Unlock()

	go p.runWebSocket(ctx, wsOpts)

	return nil
}

// runWebSocket owns SDK clients across terminal reconnect failures. The SDK
// handles ordinary reconnects, but a finite server-provided retry budget can
// end Start after a temporary outage. A connected SDK client cannot be reused
// once Start returns, so each recovery attempt needs a fresh client.
func (p *Platform) runWebSocket(ctx context.Context, opts []larkws.ClientOption) {
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	for ctx.Err() == nil {
		started := time.Now()
		client := larkws.NewClient(p.appID, p.appSecret, opts...)
		err := client.Start(ctx)
		if ctx.Err() != nil || err == nil {
			return
		}
		p.sharedGroup.setLifecycle(false, err)
		var clientErr *larkws.ClientError
		if errors.As(err, &clientErr) {
			// Invalid credentials/configuration still require operator action.
			slog.Error(p.tag()+": websocket fatal error, platform unavailable", "error", err)
			return
		}
		if time.Since(started) >= maxBackoff {
			backoff = time.Second
		}
		slog.Warn(p.tag()+": websocket client stopped, restarting", "error", err, "backoff", backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// startWebhookMode starts the HTTP webhook server mode (for Lark international version)
func (p *Platform) startWebhookMode() error {
	mux := http.NewServeMux()
	mux.HandleFunc(p.callbackPath, p.webhookHandler)

	p.mu.Lock()
	p.server = &http.Server{
		Addr:    ":" + p.port,
		Handler: mux,
	}

	_, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.mu.Unlock()

	listener, err := net.Listen("tcp", p.server.Addr)
	if err != nil {
		return fmt.Errorf("feishu: webhook listen: %w", err)
	}
	p.sharedGroup.setLifecycle(true, nil)
	go func() {
		slog.Info(p.tag()+": webhook server listening", "port", p.port, "path", p.callbackPath)
		if err := p.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			slog.Error(p.tag()+": webhook server error", "error", err)
			p.sharedGroup.setLifecycle(false, err)
		}
	}()
	return nil
}

// webhookHandler handles HTTP webhook requests from Lark international version
func (p *Platform) webhookHandler(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Error(p.tag()+": read webhook body failed", "error", err)
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}

	// Build EventReq from HTTP request
	req := &larkevent.EventReq{
		Header:     r.Header,
		Body:       body,
		RequestURI: r.RequestURI,
	}

	// Use the SDK's event dispatcher to handle the request
	resp := p.eventHandler.Handle(r.Context(), req)

	// Write response
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(resp.Body)
}

// onCardAction handles card.action.trigger callbacks via the official SDK event dispatcher.
// Three prefixes are supported:
//   - nav:/xxx   — render a card page and update the original card in-place
//   - act:/xxx   — execute an action, then render and update the card in-place
//   - cmd:/xxx   — legacy: dispatch as a user command (sends a new message)
func (p *Platform) onCardAction(event *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	if event.Event == nil || event.Event.Action == nil {
		return nil, nil
	}
	var eventHeader *larkevent.EventHeader
	if event.EventV2Base != nil {
		eventHeader = event.EventV2Base.Header
	}

	// Check allow_chat filter: skip card actions from chats this platform doesn't own.
	if event.Event.Context != nil && event.Event.Context.OpenChatID != "" {
		if !core.AllowList(p.allowChat, event.Event.Context.OpenChatID) {
			return nil, nil
		}
	}

	actionVal, _ := event.Event.Action.Value["action"].(string)

	// select_static callbacks put the chosen value in event.Event.Action.Option
	if actionVal == "" && event.Event.Action.Option != "" {
		actionVal = event.Event.Action.Option
	}
	if actionVal == "" {
		switch event.Event.Action.Name {
		case "delete_mode_submit":
			actionVal = "act:/delete-mode form-submit"
		case "delete_mode_cancel":
			actionVal = "act:/delete-mode cancel"
		}
	}
	if actionVal == "act:/delete-mode form-submit" {
		ids := collectDeleteModeSelectedFromFormValue(event.Event.Action.FormValue)
		if len(ids) > 0 {
			actionVal += " " + strings.Join(ids, ",")
		}
	}

	// askq_text — the ask-question card's form_submit ("submit") button. The
	// typed text arrives in FormValue["answer"]; identity and one-time token
	// arrive in the button's callback value. Handled in the askq_text branch
	// below.

	userID := ""
	if event.Event.Operator != nil {
		userID = event.Event.Operator.OpenID
	}

	chatID := ""
	messageID := ""
	if event.Event.Context != nil {
		chatID = event.Event.Context.OpenChatID
		messageID = event.Event.Context.OpenMessageID
	}

	// Check allow_from filter (with per-chat group_allow_from override): skip
	// card actions from users not authorized to command the agent. This mirrors
	// the plain-text message handler's check so that clicking a card button
	// (cmd:/perm:/nav:/act:/askq:) cannot bypass the per-user allowlist when
	// the chat-level allow_chat filter admits the chat (Issue #1852).
	if userID == "" || !core.AllowList(p.allowFromForChat(chatID), userID) {
		slog.Debug(p.tag()+": card action from unauthorized user", "user", userID, "chat_id", chatID)
		return nil, nil
	}

	if chatID == "" {
		chatID = userID
	}
	sessionKey := p.sessionKeyFromCardAction(chatID, userID, event.Event.Action.Value)
	if !sessionKeyInChat(sessionKey, p.Name(), chatID) || !p.SessionActorAllowed(sessionKey, userID) {
		return &callback.CardActionTriggerResponse{Toast: &callback.Toast{
			Type: "info", Content: p.localize(core.MsgCardRequesterOnly, requesterOnlyFallback),
		}}, nil
	}

	// nav: / act: — synchronous card update
	if strings.HasPrefix(actionVal, "nav:") || strings.HasPrefix(actionVal, "act:") {
		if messageID != "" {
			p.cardActionMsgMu.Lock()
			if p.cardActionMsgIDs == nil {
				p.cardActionMsgIDs = make(map[string]string)
			}
			p.cardActionMsgIDs[sessionKey] = messageID
			p.cardActionMsgMu.Unlock()
		}
		// Feishu uses native form checker for delete-mode toggle,
		// so return a toast without calling cardNavHandler to avoid a full card refresh.
		if strings.HasPrefix(actionVal, "act:/delete-mode toggle ") {
			return &callback.CardActionTriggerResponse{
				Toast: &callback.Toast{
					Type:    "info",
					Content: "已记录选择（Selection recorded）",
				},
			}, nil
		}
		p.mu.RLock()
		nav, userAwareNav := p.cardNavHandler, p.userAwareCardNavHandler
		p.mu.RUnlock()
		if h := userAwareNav; h != nil {
			nav = func(action, key string) *core.Card { return h(action, key, userID) }
		}
		if nav != nil {
			done := make(chan *core.Card, 1)
			go func() {
				done <- nav(actionVal, sessionKey)
			}()

			select {
			case card := <-done:
				if card != nil {
					return &callback.CardActionTriggerResponse{
						Card: &callback.Card{
							Type: "raw",
							Data: renderCardMap(card, sessionKey),
						},
					}, nil
				}
			case <-time.After(cardNavTimeout):
				go func() {
					card := <-done
					if card == nil {
						return
					}
					if refresher, ok := p.self.(core.CardRefresher); ok {
						if err := refresher.RefreshCard(context.Background(), sessionKey, card); err != nil {
							slog.Warn(p.tag()+": async card refresh failed", "action", actionVal, "err", err)
						}
					}
				}()
				return &callback.CardActionTriggerResponse{
					Toast: &callback.Toast{
						Type:    "info",
						Content: "⏳ Loading... / 加载中...",
					},
				}, nil
			}
		}
		if strings.HasPrefix(actionVal, "act:") {
			slog.Debug(p.tag()+": card action produced no card update", "action", actionVal)
			return nil, nil
		}
		slog.Warn(p.tag()+": card nav returned nil, ignoring", "action", actionVal)
		return nil, nil
	}

	// askq:/perm: — answering a question or a permission prompt is the
	// requester's own decision. Button values carry the requester's session
	// key (renderCardMap), so without this gate any group member's click
	// dispatches into the requester's session and is consumed as their
	// answer/approval.
	if strings.HasPrefix(actionVal, "askq:") || strings.HasPrefix(actionVal, "perm:") {
		if rejected := rejectNonRequester(sessionKey, userID, p.localize(core.MsgCardRequesterOnly, requesterOnlyFallback)); rejected != nil {
			return rejected, nil
		}
	}

	// Permission decisions are bound to the prompt that produced the button.
	// The engine confirms successful submission; a callback alone is not approval.
	if strings.HasPrefix(actionVal, "perm:") {
		switch actionVal {
		case "perm:allow", "perm:deny", "perm:allow_all":
		default:
			return nil, nil
		}
		requestID, _ := event.Event.Action.Value["perm_request_id"].(string)
		if requestID == "" || strings.Contains(requestID, ":") {
			return nil, nil
		}

		rctx := replyContext{messageID: messageID, chatID: chatID, sessionKey: sessionKey}
		rctx, eventID, eventTime, admitted := p.admitControlEvent(eventHeader, chatID, sessionKey, userID, rctx)
		if !admitted {
			return nil, nil
		}
		p.dispatchCardActionMessage(chatID, &core.Message{
			SessionKey:           sessionKey,
			Platform:             p.platformName,
			MessageID:            eventID,
			ChatID:               chatID,
			UserMessageTimeMs:    eventTime,
			UserID:               userID,
			Content:              "perm:" + requestID + ":" + strings.TrimPrefix(actionVal, "perm:"),
			ReplyCtx:             rctx,
			IsPermissionResponse: true,
		})

		return nil, nil
	}

	// askq: — AskUserQuestion option selected, forward as user message
	// askqAskCardClaim validates the callback's one-time token against the
	// ask-question card registry. A missing, consumed, expired or superseded
	// token means an old card (or a replay of a used one) is trying to answer
	// whatever happens to be pending now — reject it explicitly instead of
	// dispatching, so a stale card can never answer the wrong question.
	askqClaimCard := func(notice string) *callback.CardActionTriggerResponse {
		return &callback.CardActionTriggerResponse{
			Card: &callback.Card{
				Type: "raw",
				Data: simpleCard2("⏳", notice, "grey"),
			},
		}
	}

	if strings.HasPrefix(actionVal, "askq:") || actionVal == "askq_text" {
		token, _ := event.Event.Action.Value["askq_token"].(string)
		// A callback carrying no token is a card rendered before tokens
		// existed: the generic fallback card now carries the engine-issued
		// token too. It answers the question pending in this session; without
		// one it is stale like any other.
		if token == "" {
			if t, ok := p.askq.pendingToken(sessionKey); ok {
				token = t
			}
		}
		// The claim's notices, for the rejections below: the card's own when
		// the registry still knows the token, else the last one minted, so a
		// callback from a card this process never issued is still answered in
		// the user's language.
		claimNotice := func(field func(*askqClaim) string) string {
			if c, ok := p.askq.peek(token); ok && c != nil {
				if n := field(c); n != "" {
					return n
				}
			}
			if n := p.askq.lastExpired(); n != "" {
				return n
			}
			return "This question has already been answered or is no longer active"
		}

		// askq_text is validated before its claim is consumed, so a rejected
		// answer leaves the card answerable: the over-long notice tells the
		// user to shorten it and submit again, and a blank submit (an
		// accidental tap on Send) must not spend the claim either (#1778
		// review).
		var answer string
		if actionVal == "askq_text" {
			a, isStr := event.Event.Action.FormValue["answer"].(string)
			answer = strings.TrimSpace(a)
			// Type and emptiness: an absent, non-string or blank field is not
			// an answer — ignore silently (echoed receipts, double submits of
			// an empty form). Length: max_length is advisory on the client, so
			// the server enforces it before anything is dispatched or shown.
			if !isStr || answer == "" {
				return nil, nil
			}
			if len([]rune(answer)) > askqMaxAnswerRunes {
				return &callback.CardActionTriggerResponse{
					Card: &callback.Card{
						Type: "raw",
						Data: simpleCard2("⚠️", claimNotice(func(c *askqClaim) string { return c.tooLongNotice }), "orange"),
					},
				}, nil
			}
		}

		claim, ok := p.askq.claim(token)
		if !ok {
			slog.Debug(p.tag()+": dropping stale ask-question callback",
				"action", actionVal, "user", userID, "chat", chatID)
			return askqClaimCard(claimNotice(func(c *askqClaim) string { return c.expiredNotice })), nil
		}

		// Route by the session the question was actually asked in, not by
		// whoever clicked: under thread_isolation the originating session is a
		// thread-scoped key, which sessionKeyFromCardAction cannot recover
		// from the callback's chat/user alone.
		sessionKey = claim.sessionKey
		chatID = claim.chatID

		// A click on a question that was already answered (e.g. by text) is
		// dropped by the engine; do not render it as the chosen answer (#2302).
		// The check runs on the claim's session so thread_isolation keeps
		// pointing at the thread the question was asked in.
		if strings.HasPrefix(actionVal, "askq:") {
			if c := p.askqLiveCheck.Load(); c != nil && *c != nil && !(*c)(sessionKey, actionVal) {
				slog.Info(p.tag()+": stale ask-question click, card left unchanged", "session", sessionKey, "action", actionVal)
				return &callback.CardActionTriggerResponse{
					Toast: &callback.Toast{
						Type:    "info",
						Content: p.localize(core.MsgAskQuestionStale, askqStaleFallback),
					},
				}, nil
			}
		}
		rctx := replyContext{messageID: messageID, chatID: chatID, sessionKey: sessionKey}
		rctx, eventID, eventTime, admitted := p.admitControlEvent(eventHeader, chatID, sessionKey, userID, rctx)
		if !admitted {
			return nil, nil
		}
		// askq_text — free-form answer from the card schema 2.0 input box.
		// The engine's resolveAskQuestionAnswer returns non-numeric text
		// as-is, so forwarding the raw text answers the pending question.
		if actionVal == "askq_text" {
			p.dispatchCardActionMessage(chatID, &core.Message{
				SessionKey:        sessionKey,
				Platform:          p.platformName,
				MessageID:         eventID,
				ChatID:            chatID,
				UserMessageTimeMs: eventTime,
				UserID:            userID,
				Content:           answer,
				ReplyCtx:          rctx,
			})

			title := answer
			// Truncate by runes, not bytes: free-form answers are exactly where
			// CJK text shows up, and a byte cut would slice a multi-byte character
			// in half and show roughly a third of the intended length.
			if rs := []rune(title); len(rs) > 50 {
				title = string(rs[:50]) + "…"
			}
			md := ""
			if claim.question != "" {
				md = claim.question + "\n"
			}
			md += "**→ " + answer + "**"
			return &callback.CardActionTriggerResponse{
				Card: &callback.Card{
					Type: "raw",
					Data: simpleCard2("✅ "+title, md, "green"),
				},
			}, nil
		}

		// askq:<qIdx>:<optIdx> — option button.
		p.dispatchCardActionMessage(chatID, &core.Message{
			SessionKey:        sessionKey,
			Platform:          p.platformName,
			MessageID:         eventID,
			ChatID:            chatID,
			UserMessageTimeMs: eventTime,
			UserID:            userID,
			Content:           actionVal,
			ReplyCtx:          rctx,
			// The callback response below replaces this card with the
			// rendered answer, so the engine must not echo it as text.
			CardAnswerRendered: true,
		})

		answerLabel, _ := event.Event.Action.Value["askq_label"].(string)
		if answerLabel == "" {
			answerLabel = actionVal
		}
		md := ""
		if claim.question != "" {
			md = claim.question + "\n"
		}
		md += "**→ " + answerLabel + "**"
		return &callback.CardActionTriggerResponse{
			Card: &callback.Card{
				Type: "raw",
				Data: simpleCard2("✅ "+answerLabel, md, "green"),
			},
		}, nil
	}

	// cmd: — async command dispatch, with optional in-place card replacement
	if strings.HasPrefix(actionVal, "cmd:") {
		cmdText := strings.TrimPrefix(actionVal, "cmd:")
		rctx := replyContext{messageID: messageID, chatID: chatID, sessionKey: sessionKey}
		rctx, eventID, eventTime, admitted := p.admitControlEvent(eventHeader, chatID, sessionKey, userID, rctx)
		if !admitted {
			return nil, nil
		}

		slog.Info(p.tag()+": card action dispatched as command", "cmd", cmdText, "user", userID)

		p.dispatchCardActionMessage(chatID, &core.Message{
			SessionKey:        sessionKey,
			Platform:          p.platformName,
			MessageID:         eventID,
			ChatID:            chatID,
			UserMessageTimeMs: eventTime,
			UserID:            userID,
			Content:           cmdText,
			ReplyCtx:          rctx,
		})

		if ac, ok := event.Event.Action.Value["after_click"].(map[string]any); ok {
			if title, _ := ac["title"].(string); title != "" {
				color, _ := ac["color"].(string)
				if color == "" {
					color = "green"
				}
				cb := core.NewCard().Title(title, color)
				if md, _ := ac["markdown"].(string); md != "" {
					cb.Markdown(md)
				}
				if linkText, _ := ac["link_text"].(string); linkText != "" {
					if linkURL, _ := ac["link_url"].(string); linkURL != "" {
						cb.Divider().Markdown("[" + linkText + "](" + linkURL + ")")
					}
				}
				return &callback.CardActionTriggerResponse{
					Card: &callback.Card{
						Type: "raw",
						Data: renderCardMap(cb.Build(), sessionKey),
					},
				}, nil
			}
		}
	}

	return nil, nil
}

func (p *Platform) addReaction(messageID string) string {
	return p.addReactionWithEmoji(messageID, p.reactionEmoji)
}

func (p *Platform) addReactionWithEmoji(messageID, emojiType string) string {
	return p.addReactionWithEmojiContext(context.Background(), messageID, emojiType)
}

func (p *Platform) addReactionWithEmojiContext(ctx context.Context, messageID, emojiType string) string {
	if emojiType == "" {
		return ""
	}
	resp, err := p.client.Im.MessageReaction.Create(ctx,
		larkim.NewCreateMessageReactionReqBuilder().
			MessageId(messageID).
			Body(larkim.NewCreateMessageReactionReqBodyBuilder().
				ReactionType(&larkim.Emoji{EmojiType: &emojiType}).
				Build()).
			Build())
	if err != nil {
		slog.Debug(p.tag()+": add reaction failed", "error", err)
		return ""
	}
	if !resp.Success() {
		slog.Debug(p.tag()+": add reaction failed", "code", resp.Code, "msg", resp.Msg)
		return ""
	}
	if resp.Data != nil && resp.Data.ReactionId != nil {
		return *resp.Data.ReactionId
	}
	return ""
}

func (p *Platform) removeReaction(messageID, reactionID string) {
	if reactionID == "" || messageID == "" {
		return
	}
	resp, err := p.client.Im.MessageReaction.Delete(context.Background(),
		larkim.NewDeleteMessageReactionReqBuilder().
			MessageId(messageID).
			ReactionId(reactionID).
			Build())
	if err != nil {
		slog.Debug(p.tag()+": remove reaction failed", "error", err)
		return
	}
	if !resp.Success() {
		slog.Debug(p.tag()+": remove reaction failed", "code", resp.Code, "msg", resp.Msg)
	}
}

// StartTyping adds an emoji reaction to the user's message and returns a stop
// function that removes the reaction when processing is complete.
func (p *Platform) StartTyping(ctx context.Context, rctx any) (stop func()) {
	rc, ok := rctx.(replyContext)
	if !ok || rc.messageID == "" {
		return func() {}
	}
	// Feishu identifies a bot's reaction by message and emoji. If receipt and
	// processing use the same emoji, the persistent receipt owns it: creating
	// and later deleting a typing reaction would remove the receipt as well.
	if rc.receiptMessageID == rc.messageID && rc.receiptEmoji != "" && rc.receiptEmoji == p.reactionEmoji {
		return func() {}
	}
	// Bound the reaction round-trip: StartTyping is called synchronously on the
	// turn's goroutine, so a hung reaction API would stall the whole turn. The
	// stop function keeps using the platform's own context because it only
	// fires later, after the turn is over.
	reactionCtx, cancel := context.WithTimeout(ctx, typingReactionTimeout)
	reactionID := p.addReactionWithEmojiContext(reactionCtx, rc.messageID, p.reactionEmoji)
	cancel()
	return func() {
		go p.removeReaction(rc.messageID, reactionID)
	}
}

// AddDoneReaction adds a "done" emoji reaction so the user gets a push
// notification when the agent finishes a multi-round turn in quiet mode.
func (p *Platform) AddDoneReaction(rctx any) {
	if p.doneEmoji == "" {
		return
	}
	rc, ok := rctx.(replyContext)
	if !ok || rc.messageID == "" {
		return
	}
	go p.addReactionWithEmoji(rc.messageID, p.doneEmoji)
}

// typingReactionTimeout bounds the synchronous reaction that StartTyping adds,
// so an unresponsive reaction API cannot hold the turn's goroutine.
const typingReactionTimeout = 5 * time.Second

const recalledMessageTTL = 10 * time.Minute

const cardNavTimeout = 2500 * time.Millisecond

func (p *Platform) markMessageRecalled(messageID string) {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return
	}

	now := time.Now()
	p.recalledMu.Lock()
	defer p.recalledMu.Unlock()

	if p.recalledMsgIDs == nil {
		p.recalledMsgIDs = make(map[string]time.Time)
	}
	for id, markedAt := range p.recalledMsgIDs {
		if now.Sub(markedAt) > recalledMessageTTL {
			delete(p.recalledMsgIDs, id)
		}
	}
	p.recalledMsgIDs[messageID] = now
}

func (p *Platform) isMessageRecalled(messageID string) bool {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false
	}

	now := time.Now()
	p.recalledMu.Lock()
	defer p.recalledMu.Unlock()

	markedAt, ok := p.recalledMsgIDs[messageID]
	if !ok {
		return false
	}
	if now.Sub(markedAt) > recalledMessageTTL {
		delete(p.recalledMsgIDs, messageID)
		return false
	}
	return true
}

func isMessageWithdrawnCode(code int, msg string) bool {
	msg = strings.ToLower(strings.TrimSpace(msg))
	if code == 230011 {
		return true
	}
	for _, needle := range []string{"withdrawn", "recalled", "recall", "deleted", "not found", "not exist", "撤回"} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func (p *Platform) IsMessageRecalled(ctx context.Context, rctx any) (bool, error) {
	rc, ok := rctx.(replyContext)
	if !ok || strings.TrimSpace(rc.messageID) == "" {
		return false, nil
	}
	messageID := strings.TrimSpace(rc.messageID)
	if p.isMessageRecalled(messageID) {
		return true, nil
	}
	if p.client == nil {
		return false, fmt.Errorf("%s: client not initialized", p.tag())
	}

	req := larkim.NewGetMessageReqBuilder().
		MessageId(messageID).
		UserIdType(larkim.UserIdTypeOpenId).
		Build()

	var resp *larkim.GetMessageResp
	if err := p.withTransientRetry(ctx, "get message", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "get message", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			var err error
			resp, err = client.Im.Message.Get(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: get message api call: %w", p.tag(), err)
			}
			if !resp.Success() {
				return fmt.Errorf("%s: get message failed code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
			}
			return nil
		})
	}); err != nil {
		if resp != nil && isMessageWithdrawnCode(resp.Code, resp.Msg) {
			p.markMessageRecalled(messageID)
			return true, nil
		}
		if isMessageWithdrawnError(err) {
			p.markMessageRecalled(messageID)
			return true, nil
		}
		return false, err
	}

	if resp == nil || resp.Data == nil || len(resp.Data.Items) == 0 {
		p.markMessageRecalled(messageID)
		return true, nil
	}
	for _, item := range resp.Data.Items {
		if item != nil && item.Deleted != nil && *item.Deleted {
			p.markMessageRecalled(messageID)
			return true, nil
		}
	}
	return false, nil
}

func isMessageWithdrawnError(err error) bool {
	if err == nil {
		return false
	}
	return isMessageWithdrawnCode(0, err.Error())
}

// dispatchCardActionMessage forwards a card button action to the engine. The
// name lookups are network calls, so they run inside the goroutine: as
// arguments of a go statement they would be evaluated synchronously and hold
// the card callback past Feishu's response window.
//
// Like the message path (dispatchMessageWithHistory), the goroutine has no
// recover. The callback has already been answered when it runs, so Feishu will
// not redeliver the action.
//
// Card callbacks bypass inbound coalescing (see dispatchControlMessage): core
// matches them by exact content, so they must reach it unmodified.
func (p *Platform) dispatchCardActionMessage(chatID string, msg *core.Message) {
	go func() {
		msg.UserName = p.resolveUserName(msg.UserID)
		msg.ChatName = p.resolveChatName(chatID)
		p.dispatchControlMessage(msg)
	}()
}

// admitControlEvent treats a card or menu callback as its own provider event.
// These events have an event-header ID and creation time, even though they do
// not carry an im.message.message_received body. Missing header data fails
// closed in strict mode; a card's message ID is not a callback delivery ID.
func (p *Platform) admitControlEvent(header *larkevent.EventHeader, chatID, sessionKey, userID string, rc replyContext) (replyContext, string, int64, bool) {
	if !p.strictInbound {
		return rc, "", 0, true
	}
	if header == nil || header.EventID == "" || chatID == "" || sessionKey == "" || userID == "" || p.strictEngine == nil {
		return rc, "", 0, false
	}
	ms, err := strconv.ParseInt(header.CreateTime, 10, 64)
	if err != nil || ms <= 0 {
		return rc, "", 0, false
	}
	token, err := p.strictEngine.AdmitInbound(core.InboundAdmissionRequest{
		Platform: p.dispatchPlatform(), Namespace: chatID, SessionKey: sessionKey,
		ActorID: userID, MessageID: header.EventID, CreateTimeMs: ms, TTL: 25 * time.Hour,
	})
	if err != nil {
		slog.Info(p.tag()+": strict control event rejected", "event_id", header.EventID, "error", err)
		return rc, "", 0, false
	}
	rc.strictTokens = []*core.InboundAdmission{token}
	return rc, header.EventID, ms, true
}

func (p *Platform) dispatchCoreMessage(msg *core.Message) {
	if p.strictInbound && msg != nil {
		if rc, ok := msg.ReplyCtx.(replyContext); ok && rc.strictStage != nil {
			p.populateWorkspaceChannelKeys(msg)
			p.flushInboundSession(msg.SessionKey)
			p.deliverCoreMessage(msg)
			return
		}
	}
	if p.inboundCoalesceWindow > 0 && msg != nil {
		p.inboundDispatchMu.Lock()
		defer p.inboundDispatchMu.Unlock()
		p.populateWorkspaceChannelKeys(msg)
		p.coalesceInboundMessage(msg)
		return
	}
	p.deliverCoreMessage(msg)
}

func (p *Platform) deliverCoreMessage(msg *core.Message) {
	h := p.getHandler()
	if msg == nil || h == nil {
		return
	}
	p.populateWorkspaceChannelKeys(msg)
	if p.isMessageRecalled(msg.MessageID) {
		slog.Debug(p.tag()+": recalled message dispatch dropped", "message_id", msg.MessageID)
		if rc, ok := msg.ReplyCtx.(replyContext); ok && rc.strictStage != nil {
			rc.strictStage.finish(false)
		}
		return
	}
	p.prepareReceiptAcknowledgement(msg)
	if p.strictInbound && !msg.Recalled {
		rc, ok := msg.ReplyCtx.(replyContext)
		if !ok {
			return
		}
		if len(rc.strictTokens) > 0 {
			if p.strictEngine == nil {
				return
			}
			var err error
			if msg.Audio != nil {
				if len(rc.strictTokens) != 1 {
					return
				}
				err = p.strictEngine.ReceiveAdmittedVoice(p.dispatchPlatform(), msg, rc.strictTokens[0])
			} else {
				err = p.strictEngine.ReceiveAdmittedMessage(p.dispatchPlatform(), msg, rc.strictTokens)
			}
			if rc.strictStage != nil {
				rc.strictStage.finish(err == nil || errors.Is(err, core.ErrReplayIndeterminate))
			}
			if err != nil {
				slog.Warn(p.tag()+": strict inbound claim rejected", "message_id", msg.MessageID, "error", err)
			}
			return
		}
		if !msg.ProviderTimestampAbsent || msg.MessageID == "" {
			slog.Error(p.tag()+": strict inbound message lacks committed provider admission", "message_id", msg.MessageID)
			return
		}
	}
	h(p.dispatchPlatform(), msg)
}

// prepareReceiptAcknowledgement waits for the engine's admission decision.
// OnAccepted runs before agent startup or after successful queue insertion;
// rejected messages and local commands never invoke it. Preserve the existing
// callback (for example group-history consumption) and keep network IO out of
// the admission path, which may hold the session queue lock.
func (p *Platform) prepareReceiptAcknowledgement(msg *core.Message) {
	rc, ok := msg.ReplyCtx.(replyContext)
	if p.ackEmoji == "" || !ok || rc.messageID == "" || msg.MessageID == "" || msg.Recalled {
		return
	}
	if rc.receiptEmoji != "" {
		return // the message already carries this callback
	}
	rc.receiptEmoji = p.ackEmoji
	// Image batches retain the first image's reply context but are admitted
	// under the newest canonical message ID. Acknowledge that accepted message.
	rc.receiptMessageID = msg.MessageID
	msg.ReplyCtx = rc
	previous := msg.OnAccepted
	var once sync.Once
	msg.OnAccepted = func() {
		once.Do(func() {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if p.isMessageRecalled(rc.receiptMessageID) {
					return
				}
				if p.addReactionWithEmojiContext(ctx, rc.receiptMessageID, rc.receiptEmoji) == "" {
					slog.Warn(p.tag()+": receipt acknowledgement failed", "message_id", rc.receiptMessageID)
				}
			}()
			if previous != nil {
				previous()
			}
		})
	}
}

// populateWorkspaceChannelKeys keeps workspace binding scope aligned with the
// session scope. In Feishu topic mode the session key contains the root message
// ID, while the legacy chat-level binding remains the default for new topics.
func (p *Platform) populateWorkspaceChannelKeys(msg *core.Message) {
	if msg == nil || msg.ChannelKey != "" {
		return
	}
	rctx, ok := msg.ReplyCtx.(replyContext)
	if !ok || rctx.chatID == "" {
		return
	}
	msg.ChannelKey = rctx.chatID
	if !p.threadIsolation {
		return
	}
	parts := strings.SplitN(rctx.sessionKey, ":", 3)
	if len(parts) != 3 || parts[0] != p.platformName || parts[1] != rctx.chatID {
		return
	}
	rootID, ok := parseThreadRootID(parts[2])
	if !ok {
		return
	}
	msg.ChannelKey = rctx.chatID + ":topic:" + rootID
	msg.LegacyChannelKey = rctx.chatID
}

// bufferImage adds a freshly-downloaded image to the per-session batch buffer.
// Consecutive image-only messages from the same session (same chatID + userID
// + parentID) coalesce into a single multi-image dispatch after imageBatchWindow
// of quiet time. A context mismatch (different parentID or userID) flushes the
// existing batch immediately before the new one starts.
//
// The timer callback captures the entry pointer; flushImageBatchByRef verifies
// the entry hasn't been superseded before dispatching, so a stale timer firing
// after a replace or Stop will be a safe no-op.
func (p *Platform) bufferImage(sessionKey string, entry *imageBatchEntry) {
	p.imageBatchMu.Lock()
	if p.imageBatch == nil {
		// Lazy-init so tests that construct &Platform{} directly can still
		// exercise the image path without remembering to allocate the map.
		p.imageBatch = make(map[string]*imageBatchEntry)
	}

	// If a batch for this session exists with different context (parentID or
	// userID), flush it first so we never mix unrelated batches.
	var toFlush *imageBatchEntry
	if existing, ok := p.imageBatch[sessionKey]; ok {
		if existing.parentID != entry.parentID || existing.userID != entry.userID ||
			(p.strictInbound && len(existing.strictTokens) >= 64) {
			if existing.timer != nil {
				existing.timer.Stop()
			}
			delete(p.imageBatch, sessionKey)
			toFlush = existing
		}
	}

	if existing, ok := p.imageBatch[sessionKey]; ok {
		// Append into the existing batch and reset its timer.
		if existing.timer != nil {
			existing.timer.Stop()
		}
		existing.images = append(existing.images, entry.images...)
		existing.messageIDs = append(existing.messageIDs, entry.messageIDs...)
		existing.messageTimes = append(existing.messageTimes, entry.messageTimes...)
		existing.strictTokens = append(existing.strictTokens, entry.strictTokens...)
		if entry.createTimeMs > existing.createTimeMs {
			existing.createTimeMs = entry.createTimeMs
		}
		ref := existing
		existing.timer = time.AfterFunc(p.batchWindow(), func() {
			p.flushImageBatchByRef(sessionKey, ref)
		})
	} else {
		// Start a fresh batch with its own timer.
		ref := entry
		entry.timer = time.AfterFunc(p.batchWindow(), func() {
			p.flushImageBatchByRef(sessionKey, ref)
		})
		p.imageBatch[sessionKey] = entry
	}

	p.imageBatchMu.Unlock()

	if toFlush != nil {
		p.dispatchImageBatchEntry(toFlush)
	}
}

// flushImageBatchByRef dispatches the batch iff the map still points at the
// same entry pointer (i.e. the timer wasn't superseded). Called by the
// AfterFunc timer callback.
func (p *Platform) flushImageBatchByRef(sessionKey string, ref *imageBatchEntry) {
	p.imageBatchMu.Lock()
	current, ok := p.imageBatch[sessionKey]
	if !ok || current != ref {
		p.imageBatchMu.Unlock()
		return
	}
	if current.timer != nil {
		current.timer.Stop()
	}
	delete(p.imageBatch, sessionKey)
	p.imageBatchMu.Unlock()

	p.dispatchImageBatchEntry(current)
}

// flushImageBatchForSession synchronously dispatches the pending image batch
// (if any) for the given session key, then returns. Called from non-image
// dispatchMessage branches (text/audio/file/post/media/...) so an image
// already buffered for this session is sent to the engine before the new
// message advances the user-message watermark. Without this flush, the
// batch timer can fire AFTER the text message has set the watermark, causing
// core/engine.go to drop the image as stale (see #1686 P1-B and #1395).
//
// Safe to call when no batch is buffered for this session — it is a no-op.
func (p *Platform) flushImageBatchForSession(sessionKey string) {
	if sessionKey == "" {
		return
	}
	p.imageBatchMu.Lock()
	entry, ok := p.imageBatch[sessionKey]
	if !ok {
		p.imageBatchMu.Unlock()
		return
	}
	if entry.timer != nil {
		entry.timer.Stop()
	}
	delete(p.imageBatch, sessionKey)
	p.imageBatchMu.Unlock()

	p.dispatchImageBatchEntry(entry)
}

// flushImageBatches synchronously dispatches any pending image batches.
// Intended to be called from Stop() so buffered images aren't lost when
// cc-connect shuts down.
func (p *Platform) flushImageBatches() {
	p.imageBatchMu.Lock()
	pending := p.imageBatch
	p.imageBatch = make(map[string]*imageBatchEntry)
	p.imageBatchMu.Unlock()

	for _, entry := range pending {
		if entry.timer != nil {
			entry.timer.Stop()
		}
		p.dispatchImageBatchEntry(entry)
	}
}

// dispatchImageBatchEntry emits a single core.Message carrying all images
// that were buffered into this batch entry. Downloads may complete after a
// newer text has reached the engine, so the original create_time is not a
// valid dispatch-order hint. The last image's message ID is canonical.
func (p *Platform) dispatchImageBatchEntry(entry *imageBatchEntry) {
	if len(entry.images) == 0 {
		return
	}
	lastIdx := len(entry.messageIDs) - 1
	if p.strictInbound {
		var ids []string
		var times []int64
		var images []core.ImageAttachment
		var tokens []*core.InboundAdmission
		for i, id := range entry.messageIDs {
			if p.isMessageRecalled(id) {
				if i < len(entry.strictTokens) && p.strictEngine != nil {
					_ = p.strictEngine.CancelInbound(entry.strictTokens[i])
				}
				continue
			}
			ids = append(ids, id)
			if i < len(entry.messageTimes) {
				times = append(times, entry.messageTimes[i])
			}
			if i < len(entry.images) {
				images = append(images, entry.images[i])
			}
			if i < len(entry.strictTokens) {
				tokens = append(tokens, entry.strictTokens[i])
			}
		}
		if len(ids) == 0 {
			return
		}
		entry.messageIDs, entry.messageTimes, entry.images, entry.strictTokens = ids, times, images, tokens
		lastIdx = len(ids) - 1
	}
	canonicalID := entry.messageIDs[lastIdx]
	for _, mid := range entry.messageIDs {
		if p.isMessageRecalled(mid) {
			slog.Debug(p.tag()+": recalled image batch member dropped",
				"message_id", mid, "batch_size", len(entry.images))
		}
	}
	slog.Info(p.tag()+": dispatched image batch",
		"session_key", entry.sessionKey,
		"image_count", len(entry.images),
		"message_ids", entry.messageIDs,
	)
	orderingTimeMs := entry.createTimeMs
	if p.strictInbound && len(entry.messageTimes) > lastIdx {
		orderingTimeMs = entry.messageTimes[lastIdx]
	} else if entry.admitted {
		orderingTimeMs = 0
	}
	p.dispatchCoreMessage(&core.Message{
		SessionKey: entry.sessionKey, Platform: p.platformName,
		MessageID: canonicalID,
		ReplayIDs: append([]string(nil), entry.messageIDs...),
		ChatID:    entry.rctx.chatID,
		UserID:    entry.userID, UserName: entry.userName, ChatName: entry.chatName,
		Content:           "",
		ExtraContent:      entry.quoted.text,
		OnAccepted:        entry.onAccepted,
		Images:            append(entry.quoted.images, entry.images...),
		ReplyCtx:          func() replyContext { rc := entry.rctx; rc.strictTokens = entry.strictTokens; return rc }(),
		UserMessageTimeMs: orderingTimeMs,
	})
}

func (p *Platform) onMessageRecalled(_ context.Context, event *larkim.P2MessageRecalledV1) error {
	if event == nil || event.Event == nil {
		return nil
	}

	messageID := stringValue(event.Event.MessageId)
	chatID := stringValue(event.Event.ChatId)
	if messageID == "" {
		slog.Debug(p.tag()+": recall event without message id", "chat_id", chatID)
		return nil
	}
	if chatID != "" && !core.AllowList(p.allowChat, chatID) {
		slog.Debug(p.tag()+": recall event from unauthorized chat", "chat_id", chatID, "message_id", messageID)
		return nil
	}

	p.markMessageRecalled(messageID)
	p.removeGroupHistory(messageID)
	slog.Info(p.tag()+": message recalled",
		"message_id", messageID,
		"chat_id", chatID,
		"recall_type", stringValue(event.Event.RecallType),
	)

	h := p.getHandler()
	if h == nil {
		return nil
	}
	h(p.dispatchPlatform(), &core.Message{
		Platform:  p.platformName,
		MessageID: messageID,
		Recalled:  true,
		ReplyCtx:  replyContext{messageID: messageID, chatID: chatID},
	})
	return nil
}

func isGroupHistoryMessageType(msgType string) bool {
	return msgType == "text" || msgType == "post"
}

// groupHistoryScope deliberately differs from makeSessionKey. With
// thread_isolation enabled, a main-channel mention creates a root-scoped
// agent session, but later main-channel messages must remain in the chat-level
// history rather than being attached to that forked session.
func (p *Platform) groupHistoryScope(msg *larkim.EventMessage, chatID string) string {
	if chatID == "" {
		return ""
	}
	if p.threadIsolation && msg != nil && stringValue(msg.ChatType) == "group" {
		if rootID := threadRootID(msg); rootID != "" {
			return "thread:" + chatID + ":" + rootID
		}
	}
	return "chat:" + chatID
}

func (p *Platform) historyText(msgType, content string, mentions []*larkim.MentionEvent) string {
	if content == "" {
		return ""
	}
	switch msgType {
	case "text":
		var textBody struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(content), &textBody); err != nil {
			return ""
		}
		return stripMentions(textBody.Text, mentions, p.getBotOpenID())
	case "post":
		return strings.TrimSpace(extractPostPlainText(content))
	default:
		return ""
	}
}

func (p *Platform) rememberGroupHistory(scope, messageID, msgType, content string, mentions []*larkim.MentionEvent, senderID, senderType string) {
	if !p.groupChatHistoryShare || scope == "" || !isGroupHistoryMessageType(msgType) {
		return
	}
	text := p.historyText(msgType, content, mentions)
	if text == "" {
		return
	}

	p.groupHistoryMu.Lock()
	defer p.groupHistoryMu.Unlock()
	p.nextGroupHistoryID++
	entry := groupHistoryEntry{
		id:         p.nextGroupHistoryID,
		messageID:  messageID,
		senderID:   senderID,
		senderType: senderType,
		text:       text,
	}
	history := append(p.pendingGroupHistory[scope], entry)
	if len(history) > maxPendingGroupHistoryEntries {
		history = history[len(history)-maxPendingGroupHistoryEntries:]
	}
	if p.pendingGroupHistory == nil {
		p.pendingGroupHistory = make(map[string][]groupHistoryEntry)
	}
	p.pendingGroupHistory[scope] = history
}

func (p *Platform) removeGroupHistory(messageID string) {
	if messageID == "" {
		return
	}
	p.groupHistoryMu.Lock()
	defer p.groupHistoryMu.Unlock()
	for scope, history := range p.pendingGroupHistory {
		kept := history[:0]
		for _, entry := range history {
			if entry.messageID != messageID {
				kept = append(kept, entry)
			}
		}
		if len(kept) == 0 {
			delete(p.pendingGroupHistory, scope)
		} else {
			p.pendingGroupHistory[scope] = kept
		}
	}
}

func (p *Platform) snapshotGroupHistory(scope string) groupHistoryContext {
	if !p.groupChatHistoryShare || scope == "" {
		return groupHistoryContext{}
	}

	p.groupHistoryMu.Lock()
	history := append([]groupHistoryEntry(nil), p.pendingGroupHistory[scope]...)
	p.groupHistoryMu.Unlock()
	if len(history) == 0 {
		return groupHistoryContext{}
	}

	maxID := history[len(history)-1].id
	var once sync.Once
	return groupHistoryContext{
		entries: history,
		onAccepted: func() {
			once.Do(func() { p.consumeGroupHistory(scope, maxID) })
		},
	}
}

func (p *Platform) consumeGroupHistory(scope string, maxID uint64) {
	p.groupHistoryMu.Lock()
	defer p.groupHistoryMu.Unlock()
	history := p.pendingGroupHistory[scope]
	kept := history[:0]
	for _, entry := range history {
		if entry.id > maxID {
			kept = append(kept, entry)
		}
	}
	if len(kept) == 0 {
		delete(p.pendingGroupHistory, scope)
		return
	}
	p.pendingGroupHistory[scope] = kept
}

func (p *Platform) resetGroupHistory(scope string) {
	if scope == "" {
		return
	}
	p.groupHistoryMu.Lock()
	delete(p.pendingGroupHistory, scope)
	p.groupHistoryMu.Unlock()
}

func (p *Platform) historySenderName(entry groupHistoryEntry) string {
	if strings.EqualFold(entry.senderType, "app") {
		return p.resolveBotSenderName(entry.senderID)
	}
	if entry.senderID == "" {
		return "User"
	}
	if cached, ok := p.userNameCache.Load(entry.senderID); ok {
		if name, ok := cached.(string); ok && name != "" {
			return name
		}
	}
	if p.client != nil {
		if name := p.resolveUserName(entry.senderID); name != "" && name != entry.senderID {
			return name
		}
	}
	return entry.senderID
}

func (p *Platform) formatGroupHistory(ctx groupHistoryContext) string {
	if len(ctx.entries) == 0 {
		return ""
	}
	var b strings.Builder
	formatted := 0
	for _, entry := range ctx.entries {
		if entry.messageID != "" && p.isMessageRecalled(entry.messageID) {
			continue
		}
		if formatted == 0 {
			b.WriteString("--- Recent Feishu group messages (context only) ---\n")
		}
		name := strings.NewReplacer("\n", " ", "\r", "").Replace(p.historySenderName(entry))
		fmt.Fprintf(&b, "%s:\n%s\n\n", name, entry.text)
		formatted++
	}
	if formatted == 0 {
		return ""
	}
	b.WriteString("---\n\n")
	return b.String()
}

func joinFeishuExtraContent(parts ...string) string {
	var nonEmpty []string
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			nonEmpty = append(nonEmpty, strings.TrimSpace(part))
		}
	}
	return strings.Join(nonEmpty, "\n\n")
}

func (p *Platform) isGroupHistoryNewCommand(msgType, content string, mentions []*larkim.MentionEvent) bool {
	if msgType != "text" {
		return false
	}
	var textBody struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(content), &textBody) != nil {
		return false
	}
	text := strings.TrimSpace(stripMentions(textBody.Text, mentions, p.getBotOpenID()))
	fields := strings.Fields(text)
	return len(fields) > 0 && strings.EqualFold(fields[0], "/new")
}

func (p *Platform) onMessage(ctx context.Context, event *larkim.P2MessageReceiveV1) error {
	msg := event.Event.Message
	sender := event.Event.Sender

	msgType := ""
	if msg.MessageType != nil {
		msgType = *msg.MessageType
	}

	chatID := ""
	if msg.ChatId != nil {
		chatID = *msg.ChatId
	}
	userID := userIDFromEvent(sender.SenderId)
	senderType := ""
	if sender.SenderType != nil {
		senderType = *sender.SenderType
	}
	// userName and chatName are resolved in dispatchMessage to avoid blocking
	// the SDK dispatcher goroutine with synchronous HTTP calls.

	messageID := ""
	if msg.MessageId != nil {
		messageID = *msg.MessageId
	}

	if p.isMessageRecalled(messageID) {
		slog.Debug(p.tag()+": recalled message ignored before dispatch", "message_id", messageID)
		return nil
	}

	if p.dedup.IsDuplicate(messageID) {
		slog.Debug(p.tag()+": duplicate message ignored", "message_id", messageID)
		return nil
	}

	var createTimeMs int64
	if msg.CreateTime != nil {
		if ms, err := strconv.ParseInt(*msg.CreateTime, 10, 64); err == nil {
			msgTime := time.Unix(ms/1000, (ms%1000)*int64(time.Millisecond))
			if !p.strictInbound && core.IsOldMessage(msgTime) {
				slog.Debug(p.tag()+": ignoring old message after restart", "create_time", *msg.CreateTime)
				return nil
			}
			createTimeMs = ms
		}
	}

	chatType := ""
	if msg.ChatType != nil {
		chatType = *msg.ChatType
	}
	groupReplyAllForChat := p.groupReplyAllForChat(chatID)
	mentionCount := len(msg.Mentions)
	slog.Debug(p.tag()+": inbound message",
		"message_id", messageID,
		"chat_id", chatID,
		"chat_type", chatType,
		"root_id", stringValue(msg.RootId),
		"thread_id", stringValue(msg.ThreadId),
		"parent_id", stringValue(msg.ParentId),
		"mentions", mentionCount,
		"skip_when_mention_others", p.skipWhenMentionOthers,
		"group_reply_all", groupReplyAllForChat,
		"group_reply_all_chats", len(p.groupReplyAllChats),
		"thread_isolation", p.threadIsolation,
	)

	// Pre-compute sessionKey so the @bot filter below can consult the active
	// thread set; sessionKey is also used downstream for dispatch.
	sessionKey := p.makeSessionKey(msg, chatID, userID)
	botOpenID := p.getBotOpenID()
	filterActive := botOpenID != "" || p.IsGroupFilterDegraded()
	botMentioned := botOpenID != "" && isBotMentioned(msg.Mentions, botOpenID)
	if msgType == "interactive" && (chatType != "group" || !botMentioned) {
		return nil
	}
	atEveryone := p.respondToAtEveryoneAndHere && msg.Content != nil && strings.Contains(*msg.Content, "@_all")
	holdScoped := p.threadIsolation && isThreadSessionKey(sessionKey) && p.attachmentWaitMentionEnabled()
	legacyThreadAttachment := chatType == "group" && !groupReplyAllForChat && filterActive &&
		!botMentioned && !atEveryone && p.threadIsolation && isAttachmentMsgType(msgType) &&
		p.isActiveThreadSession(sessionKey)
	// In a chat of one person and this bot every message is addressed to the
	// bot, so it needs no @ -- unless it @-mentions somebody else, which says
	// it is meant for them. Only asked when the mention filter would
	// otherwise drop the message, and never while the filter is degraded.
	soloChat := chatType == "group" && p.soloChatReplyAll && !groupReplyAllForChat && botOpenID != "" &&
		!botMentioned && !atEveryone && len(msg.Mentions) == 0 && !legacyThreadAttachment &&
		(!holdScoped || !canStageAttachment(msgType)) &&
		core.AllowList(p.allowFromForChat(chatID), userID) && core.AllowList(p.allowChat, chatID) && p.isSoloChat(chatID)
	triggered := botMentioned || atEveryone || soloChat

	// When group_reply_all is enabled, optionally let another bot own messages
	// that explicitly mention someone else. An empty botOpenID is deliberately
	// fail-closed here: enabling this option while bot discovery is unavailable
	// drops all mentioned group messages rather than letting this bot compete.
	if shouldSkipMentionedOthers(chatType, groupReplyAllForChat, p.skipWhenMentionOthers, len(msg.Mentions), botMentioned) {
		slog.Debug(p.tag()+": skipping group message that mentions others only",
			"chat_id", chatID, "message_id", messageID)
		return nil
	}
	// A plain follow-up in an active topic is addressed to the bot only when
	// this same sender already staged attachments. Do not take them until the
	// follow-up has passed the ingress ordering check: an old replay must not
	// consume a valid staged batch.
	var staged []stagedAttachment
	var strictStage *strictStageLease
	nextContent := p.attachmentWaitNextEnabled() && userID != "" && p.nextContentMessage(msgType, stringValue(msg.Content), msg.Mentions)
	stagedCandidate := false
	if nextContent && chatType == "group" && !botMentioned && !atEveryone && len(msg.Mentions) == 0 &&
		core.AllowList(p.allowChat, chatID) && core.AllowList(p.allowFromForChat(chatID), userID) {
		stagedCandidate = p.hasStagedAttachments(sessionKey, userID)
		if stagedCandidate {
			triggered = true
		}
	}

	// With history sharing enabled, observe ordinary text/post messages only
	// after the chat-level allow list has admitted the chat. Do this before the
	// existing mention filter and before allow_from: the chat controls whether
	// cc-connect may observe the conversation, while allow_from controls who may
	// trigger an agent turn.
	if p.groupChatHistoryShare && chatType == "group" && !groupReplyAllForChat && botOpenID != "" &&
		!triggered && isGroupHistoryMessageType(msgType) {
		if !core.AllowList(p.allowChat, chatID) {
			slog.Debug(p.tag()+": group history ignored for unauthorized chat", "chat_id", chatID)
			return nil
		}
		p.rememberGroupHistory(
			p.groupHistoryScope(msg, chatID), messageID, msgType, stringValue(msg.Content), msg.Mentions,
			userID, senderType,
		)
		return nil
	}

	// Issue #1618: the mention filter used to gate on `botOpenID != ""`,
	// which silently *disabled* filtering when bot discovery had failed
	// at startup — the bot would answer every group message for the
	// rest of the process lifetime. We now consult both flags: when
	// the filter is degraded we fail closed (drop the message) and
	// emit a periodic warning, instead of failing open.
	stageAttachmentOnly := false
	if chatType == "group" && !groupReplyAllForChat && filterActive {
		if !botMentioned {
			switch {
			// Feishu @all sends {"text":"@_all"} with 0 mentions.
			case atEveryone:
				slog.Debug(p.tag()+": responding to @all message", "chat_id", chatID)
			case stagedCandidate:
				slog.Debug(p.tag()+": releasing staged attachments with same sender's text", "session_key", sessionKey)
			// Once a thread has been engaged via @bot, allow follow-up
			// attachment-only messages (image/file/audio) in the same thread
			// through without re-mentioning the bot. Plain text and rich-text
			// posts still require an explicit @bot to avoid pulling in
			// unrelated chatter.
			//
			// With attachment_wait = "mention" (#2186) the attachment is
			// staged instead, and handed over with the sender's next @bot
			// message in this thread.
			case legacyThreadAttachment:
				stageAttachmentOnly = p.attachmentWaitMentionEnabled() && canStageAttachment(msgType)
				slog.Debug(p.tag()+": passing attachment through active thread without mention",
					"chat_id", chatID, "session_key", sessionKey, "msg_type", msgType, "message_id", messageID,
					"staged", stageAttachmentOnly)
			case soloChat:
				slog.Debug(p.tag()+": admitting message without mention in a one-person chat", "chat_id", chatID)
			default:
				if p.IsGroupFilterDegraded() && botOpenID == "" {
					// Fail closed: drop the message. Use WARN (not
					// ERROR) here per-message to avoid log floods;
					// the supervisor already emits a periodic ERROR
					// with the underlying cause.
					slog.Warn(p.tag()+": group filter degraded; dropping non-mention group message (use /status to inspect)",
						"chat_id", chatID,
						"message_id", messageID,
					)
				} else {
					slog.Debug(p.tag()+": ignoring group message without bot mention", "chat_id", chatID)
				}
				return nil
			}
		}
	}

	// Check the chat scope (allow_chat / group_only) before allow_from.
	// Several platform entries can share one Feishu app and all receive the
	// same event. An entry must stay silent for chats it does not own;
	// replying "unauthorized" there would duplicate the answer of the entry
	// that does own the chat.
	if chatType == "group" && !core.AllowList(p.allowChat, chatID) {
		slog.Debug(p.tag()+": message from unauthorized chat", "chat_id", chatID)
		return nil
	}
	if chatType != "group" && p.groupOnly {
		slog.Debug(p.tag()+": p2p message skipped (group_only=true)", "chat_type", chatType)
		return nil
	}

	effectiveAllowFrom := p.allowFrom
	if chatType == "group" {
		effectiveAllowFrom = p.allowFromForChat(chatID)
	}
	if !core.AllowList(effectiveAllowFrom, userID) {
		slog.Debug(p.tag()+": message from unauthorized user", "user", userID, "chat_id", chatID)
		// Announce the rejection only when the sender deliberately addressed
		// the bot (p2p chat or explicit @mention). Group messages merely
		// overheard via group_reply_all are dropped silently — replying to
		// every unauthorized group member would flood the chat, and the
		// unauthorized-chat branch above is silent for the same reason.
		if chatType != "group" || isBotMentioned(msg.Mentions, p.getBotOpenID()) {
			p.replyUnauthorizedAccess(ctx, replyContext{messageID: messageID, chatID: chatID, sessionKey: sessionKey})
		}
		return nil
	}

	if msg.Content == nil && msgType != "merge_forward" && msgType != "interactive" {
		slog.Debug(p.tag()+": message content is nil", "message_id", messageID, "type", msgType)
		return nil
	}
	if p.attachmentWait != attachmentWaitOff {
		p.attachmentIngressMu.Lock()
		defer p.attachmentIngressMu.Unlock()
	}
	var strictToken *core.InboundAdmission
	admittedBeforeDownload := false
	if p.strictInbound {
		if p.strictEngine == nil || createTimeMs <= 0 || messageID == "" || chatID == "" || userID == "" {
			slog.Warn(p.tag()+": strict inbound dropped incomplete provider delivery", "message_id", messageID)
			return nil
		}
		var err error
		strictToken, err = p.strictEngine.AdmitInbound(core.InboundAdmissionRequest{
			Platform: p.dispatchPlatform(), Namespace: chatID, SessionKey: sessionKey,
			ActorID: userID, MessageID: messageID, CreateTimeMs: createTimeMs,
			TTL: 25 * time.Hour,
		})
		if err != nil {
			slog.Info(p.tag()+": strict inbound delivery rejected", "message_id", messageID, "error", err)
			return nil
		}
		admittedBeforeDownload = true
	} else {
		admittedBeforeDownload = p.admitInboundCreateTime(sessionKey, createTimeMs)
	}

	// Capture content before going async — the SDK may reuse the event object.
	content := ""
	if msg.Content != nil {
		content = *msg.Content
	}
	mentions := msg.Mentions
	parentID := stringValue(msg.ParentId)
	if !p.strictInbound && p.attachmentWaitNextEnabled() && admittedBeforeDownload && p.mentionedCommand(msgType, content, mentions) == "/new" {
		p.clearStagedAttachments(sessionKey, userID)
	}
	if p.attachmentWaitNextEnabled() && admittedBeforeDownload && userID != "" && canStageAttachment(msgType) && parentID == "" {
		stageAttachmentOnly = true
	}
	if !admittedBeforeDownload {
		stageAttachmentOnly = false
	}

	if stageAttachmentOnly {
		bootstrap := false
		if p.attachmentWaitNextEnabled() {
			bootstrap = p.markThreadSessionActive(sessionKey)
		}
		p.stageAttachment(sessionKey, userID, stagedAttachment{
			messageID: messageID, msgType: msgType, content: content,
			createTimeMs: createTimeMs,
			sessionKey:   sessionKey, userID: userID, chatID: chatID,
			replyCtx:    replyContext{messageID: messageID, chatID: chatID, sessionKey: sessionKey, bootstrapThread: bootstrap},
			strictToken: strictToken,
			parentID:    stringValue(msg.RootId),
		})
		return nil
	}
	if nextContent && admittedBeforeDownload {
		if p.strictInbound {
			strictStage = p.reserveStrictStage(sessionKey, userID)
			if strictStage != nil {
				staged = strictStage.items
			}
		} else {
			staged = p.takeStagedAttachments(sessionKey, userID)
		}
		if stagedCandidate && len(staged) == 0 && chatType == "group" &&
			!botMentioned && !atEveryone && !soloChat && !groupReplyAllForChat {
			// The stage expired after the group filter observed it. The
			// unmentioned text is no longer an addressed instruction.
			return nil
		}
	}
	if p.attachmentWaitMentionEnabled() && chatType == "group" && botMentioned &&
		p.threadIsolation && isThreadSessionKey(sessionKey) {
		switch cmd := p.mentionedCommand(msgType, content, mentions); {
		case !p.strictInbound && admittedBeforeDownload && cmd == "/new":
			p.clearStagedAttachments(sessionKey, userID)
		case admittedBeforeDownload && cmd == "" && (msgType == "text" || msgType == "post"):
			if p.strictInbound {
				strictStage = p.reserveStrictStage(sessionKey, userID)
				if strictStage != nil {
					staged = strictStage.items
				}
			} else {
				staged = p.takeStagedAttachments(sessionKey, userID)
			}
		}
	}

	rctx := replyContext{messageID: messageID, chatID: chatID, sessionKey: sessionKey, admittedBeforeAsync: admittedBeforeDownload}
	if strictToken != nil {
		rctx.strictTokens = []*core.InboundAdmission{strictToken}
	}
	rctx.strictStage = strictStage
	for _, item := range staged {
		if item.replyCtx.bootstrapThread {
			rctx.bootstrapThread = true
			if parentID == "" {
				parentID = item.parentID
			}
			break
		}
	}
	var groupHistoryCtx groupHistoryContext
	if p.groupChatHistoryShare && chatType == "group" && !groupReplyAllForChat && botOpenID != "" && triggered {
		scope := p.groupHistoryScope(msg, chatID)
		if p.isGroupHistoryNewCommand(msgType, content, mentions) {
			p.resetGroupHistory(scope)
		} else {
			groupHistoryCtx = p.snapshotGroupHistory(scope)
		}
	}
	slog.Debug(p.tag()+": routed inbound message",
		"message_id", messageID,
		"session_key", sessionKey,
		"reply_in_thread", p.shouldReplyInThread(rctx),
	)

	// Mark this thread as bot-engaged so subsequent attachment-only messages
	// in the same thread can pass through without re-mentioning the bot. When
	// this is the first accepted message in an existing thread, remember that
	// dispatch must bootstrap the agent context from the parent/root message.
	if soloChat && holdScoped {
		rctx.bootstrapThread = p.claimThreadQuoteBootstrap(sessionKey) || rctx.bootstrapThread
	} else {
		rctx.bootstrapThread = p.markThreadSessionActive(sessionKey) || rctx.bootstrapThread
	}
	// With attachment_wait = "mention" (#2186), also backfill earlier thread
	// attachments from the same sender via the thread message list so files
	// uploaded before bot engagement or before a process restart are recovered
	// alongside in-memory staged attachments.
	if p.attachmentWaitMentionEnabled() && p.threadIsolation && chatType == "group" && botMentioned && !groupReplyAllForChat && isThreadSessionKey(sessionKey) {
		rctx.backfillThreadID = stringValue(msg.ThreadId)
	}
	if rctx.bootstrapThread && parentID == "" {
		parentID = stringValue(msg.RootId)
	}

	// Dispatch message handling asynchronously so the SDK event loop is not
	// blocked by IO-heavy operations (image/audio download, handler HTTP calls).
	// The dedup and old-message checks above remain synchronous to guarantee
	// correctness before spawning the goroutine.
	// Keep the original createTimeMs so thread attachment backfill can exclude
	// messages newer than this trigger even when staged attachments are present;
	// orderingTimeMs in dispatchMessageWithHistory drops the stale watermark
	// once async staging or backfill has run for a non-strict admitted message.
	go p.dispatchMessageWithHistory(ctx, msgType, content, mentions, messageID, sessionKey, userID, chatID, rctx, parentID, createTimeMs, groupHistoryCtx, staged)

	return nil
}

func shouldSkipMentionedOthers(chatType string, groupReplyAll, skipWhenMentionOthers bool, mentionCount int, botMentioned bool) bool {
	return chatType == "group" && groupReplyAll && skipWhenMentionOthers && mentionCount > 0 && !botMentioned
}

func (p *Platform) replyUnauthorizedAccess(ctx context.Context, rctx replyContext) {
	if rctx.messageID == "" && rctx.chatID == "" {
		return
	}
	if err := p.Reply(ctx, rctx, core.UnauthorizedAccessMessage); err != nil {
		slog.Warn(p.tag()+": unauthorized reply failed", "error", err)
	}
}

// dispatchMessage handles the message content parsing, media download, and
// handler invocation. It runs in its own goroutine so that onMessage returns
// quickly and does not block the SDK event loop.
func (p *Platform) dispatchMessage(ctx context.Context, msgType, content string, mentions []*larkim.MentionEvent, messageID, sessionKey, userID, chatID string, rctx replyContext, parentID string, createTimeMs int64) {
	p.dispatchMessageWithHistory(ctx, msgType, content, mentions, messageID, sessionKey, userID, chatID, rctx, parentID, createTimeMs, groupHistoryContext{}, nil)
}

// admitInboundCreateTime records ordering before any attachment download.
// The core watermark remains the final stale check; this only decides whether
// a delayed dispatch may omit its original timestamp without hiding a replay.
func (p *Platform) admitInboundCreateTime(sessionKey string, createTimeMs int64) bool {
	if sessionKey == "" || createTimeMs <= 0 {
		return false
	}
	p.inboundOrderMu.Lock()
	defer p.inboundOrderMu.Unlock()
	if p.inboundOrder == nil {
		p.inboundOrder = make(map[string]int64)
	}
	if createTimeMs < p.inboundOrder[sessionKey] {
		return false
	}
	p.inboundOrder[sessionKey] = createTimeMs
	return true
}

func (p *Platform) dispatchMessageWithHistory(ctx context.Context, msgType, content string, mentions []*larkim.MentionEvent, messageID, sessionKey, userID, chatID string, rctx replyContext, parentID string, createTimeMs int64, groupHistoryCtx groupHistoryContext, staged []stagedAttachment) {
	if rctx.strictStage != nil {
		defer rctx.strictStage.finish(false)
	}
	if p.isMessageRecalled(messageID) {
		slog.Debug(p.tag()+": recalled message ignored in async dispatch", "message_id", messageID)
		return
	}

	// Resolve user and chat names asynchronously so SDK dispatcher is not blocked.
	userName := ""
	if userID != "" {
		userName = p.resolveUserName(userID)
	}
	chatName := p.resolveChatName(chatID)

	// If this message is a reply to another message, fetch the quoted content
	// and prepend it so the agent has full context.
	// Skip quote injection when thread_isolation is enabled and the message is
	// inside an already-engaged thread — the thread provides conversational
	// context, and long quoted prefixes can drown out the user's actual text
	// (issue #764). The first accepted message in a pre-existing thread is the
	// exception: earlier unmentioned messages were never dispatched to the
	// agent, so bootstrap its context from the parent/root reply chain once.
	var quoted quotedMessage
	if parentID != "" && (!p.threadIsolation || !isThreadSessionKey(sessionKey) || rctx.bootstrapThread) {
		quoted = p.fetchQuotedMessage(ctx, parentID)
	}
	historyText := p.formatGroupHistory(groupHistoryCtx)
	// Attachments staged by attachment_wait = "mention" (#2186), released by
	// this @bot message. Only text and post messages ever carry them.
	if p.strictInbound && len(staged) > 0 {
		live := staged[:0]
		for _, item := range staged {
			if p.isMessageRecalled(item.messageID) {
				if item.strictToken != nil && p.strictEngine != nil {
					_ = p.strictEngine.CancelInbound(item.strictToken)
				}
				continue
			}
			live = append(live, item)
		}
		staged = live
	}
	stagedImages, stagedFiles, stagedNotes := p.downloadStagedAttachments(ctx, staged)
	if len(staged) > 0 {
		slog.Info(p.tag()+": releasing staged attachments with @bot message",
			"session_key", sessionKey, "message_id", messageID,
			"images", len(stagedImages), "files", len(stagedFiles))
	}
	quotedExtra := quoted.text
	if len(stagedNotes) > 0 {
		quotedExtra = joinFeishuExtraContent(quotedExtra, strings.Join(stagedNotes, "\n"))
	}
	dispatchCore := func(msg *core.Message) {
		msg.ChatID = chatID
		if p.strictInbound {
			rc, ok := msg.ReplyCtx.(replyContext)
			if !ok {
				return
			}
			for _, item := range staged {
				if item.strictToken == nil {
					return
				}
				rc.strictTokens = append(rc.strictTokens, item.strictToken)
			}
			msg.ReplyCtx = rc
		}
		for _, item := range staged {
			if item.messageID != "" {
				msg.ReplayIDs = append(msg.ReplayIDs, item.messageID)
			}
		}
		if historyText != "" {
			msg.ExtraContent = joinFeishuExtraContent(historyText, msg.ExtraContent)
			msg.OnAccepted = groupHistoryCtx.onAccepted
		}
		p.dispatchCoreMessage(msg)
	}
	// Only an ingress-admitted delivery may omit its original timestamp after
	// asynchronous download. Fresh-ID replays with an older create_time keep
	// the timestamp so the core watermark can still reject them.
	mediaTimeMs := createTimeMs
	if rctx.admittedBeforeAsync && !p.strictInbound {
		mediaTimeMs = 0
	}
	orderingTimeMs := createTimeMs
	if len(staged) > 0 && rctx.admittedBeforeAsync && !p.strictInbound {
		// Fetching staged media may finish after a later text was accepted.
		orderingTimeMs = 0
	}
	textOrderingTimeMs := func(text string) int64 {
		if p.strictInbound || !rctx.admittedBeforeAsync {
			return orderingTimeMs
		}
		if len(staged) > 0 || (rctx.backfillThreadID != "" && userID != "" && !isEngineCommandText(text)) {
			return 0
		}
		return orderingTimeMs
	}

	switch msgType {
	case "text":
		var textBody struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(content), &textBody); err != nil {
			slog.Error(p.tag()+": failed to parse text content", "error", err)
			return
		}
		text := stripMentions(textBody.Text, mentions, p.getBotOpenID())
		// On-demand quoted-file retrieval (issue #1560): the filter
		// decides whether ANY of the quoted file candidates are eligible
		// (gates: @bot mention AND same IM user as the trigger). Only
		// then do we actually fetch the bytes — never eagerly. Quote
		// without mention, or an ordinary un-quoted message, results in
		// zero file-resource API calls.
		approvedFileMetas := p.filterQuotedFilesForUser(quoted.files, mentions, userID)
		quotedFiles := p.downloadQuotedFiles(ctx, approvedFileMetas)
		backfill := p.backfillThreadAttachments(ctx, rctx, messageID, userID, text, createTimeMs, forwardedAttachmentIDs(parentID, quoted, approvedFileMetas, staged))
		allFiles := append(append(quotedFiles, backfill.files...), stagedFiles...)
		allImages := append(append(quoted.images, backfill.images...), stagedImages...)
		extraContent := joinFeishuExtraContent(append([]string{quotedExtra}, backfill.notices...)...)
		if text == "" && historyText == "" && extraContent == "" && len(allImages) == 0 && len(allFiles) == 0 {
			slog.Debug(p.tag()+": dropping empty text after mention stripping",
				"message_id", messageID,
				"raw_text_len", len(textBody.Text),
				"mentions", len(mentions),
			)
			return
		}
		// Flush any image batch buffered earlier in this session so the image
		// reaches the engine before the text message advances the user-message
		// watermark (#1686 P1-B, related #1395).
		p.flushImageBatchForSession(sessionKey)
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Content: text, ExtraContent: extraContent,
			Images: allImages, Files: allFiles, ReplyCtx: rctx,
			UserMessageTimeMs: textOrderingTimeMs(text),
		})

	case "image":
		var imgBody struct {
			ImageKey string `json:"image_key"`
		}
		if err := json.Unmarshal([]byte(content), &imgBody); err != nil {
			slog.Error(p.tag()+": failed to parse image content", "error", err)
			return
		}
		imgData, mimeType, err := p.downloadImage(messageID, imgBody.ImageKey)
		if err != nil {
			slog.Error(p.tag()+": download image failed", "error", err)
			if sendErr := p.Send(ctx, rctx, "⚠️ Image download failed (network error). Please resend."); sendErr != nil {
				slog.Error(p.tag()+": failed to notify user about image download failure", "error", sendErr)
			}
			return
		}
		// Batch consecutive image-only messages from the same session into a
		// single multi-image dispatch. Feishu mobile sends N batch-selected
		// images as N separate events with very close create_time values;
		// dispatching each immediately causes core/engine's create_time
		// watermark (PR #1168) to drop the oldest image (issue #1395).
		// We only coalesce plain image messages (no quoted context) because
		// quoted images are usually a single image replying to a prior text.
		if parentID == "" {
			entry := &imageBatchEntry{
				sessionKey:   sessionKey,
				userID:       userID,
				userName:     userName,
				chatName:     chatName,
				rctx:         rctx,
				quoted:       quotedMessage{text: historyText, images: quoted.images},
				onAccepted:   groupHistoryCtx.onAccepted,
				images:       []core.ImageAttachment{{MimeType: mimeType, Data: imgData}},
				messageIDs:   []string{messageID},
				messageTimes: []int64{createTimeMs},
				createTimeMs: createTimeMs,
				admitted:     rctx.admittedBeforeAsync,
				strictTokens: append([]*core.InboundAdmission(nil), rctx.strictTokens...),
				parentID:     parentID,
			}
			if !entry.admitted {
				// Keep each unadmitted image separate. Otherwise a batch's
				// admitted flag or maximum timestamp can let an older replay
				// borrow a valid image's ordering decision.
				p.flushImageBatchForSession(sessionKey)
				p.dispatchImageBatchEntry(entry)
				return
			}
			p.bufferImage(sessionKey, entry)
			return
		}
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Content:           "",
			ExtraContent:      quoted.text,
			Images:            append(quoted.images, core.ImageAttachment{MimeType: mimeType, Data: imgData}),
			ReplyCtx:          rctx,
			UserMessageTimeMs: mediaTimeMs,
		})

	case "audio":
		var audioBody struct {
			FileKey  string `json:"file_key"`
			Duration int    `json:"duration"` // milliseconds
		}
		if err := json.Unmarshal([]byte(content), &audioBody); err != nil {
			slog.Error(p.tag()+": failed to parse audio content", "error", err)
			return
		}
		slog.Debug(p.tag()+": audio received", "user", userID, "file_key", audioBody.FileKey)
		audioData, err := p.downloadResource(messageID, audioBody.FileKey, "file")
		if err != nil {
			slog.Error(p.tag()+": download audio failed", "error", err)
			if sendErr := p.Send(ctx, rctx, "⚠️ Voice message download failed (network error). Please resend."); sendErr != nil {
				slog.Error(p.tag()+": failed to notify user about audio download failure", "error", sendErr)
			}
			return
		}
		// Flush any image batch buffered earlier in this session so the image
		// reaches the engine before this audio message advances the user-message
		// watermark (#1686 P1-B).
		p.flushImageBatchForSession(sessionKey)
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Audio: &core.AudioAttachment{
				MimeType: "audio/opus",
				Data:     audioData,
				Format:   "ogg",
				Duration: audioBody.Duration / 1000,
			},
			ReplyCtx:          rctx,
			UserMessageTimeMs: mediaTimeMs,
		})

	case "post":
		post := p.parsePostBody(content)
		if post == nil {
			post = &postLang{}
		}
		textParts, images := p.extractPostParts(messageID, post, mentions...)
		files, notices := p.downloadPostFiles(messageID, post.Files, strings.Join(textParts, "\n"))
		textParts = append(textParts, notices...)
		approvedFileMetas := p.filterQuotedFilesForUser(quoted.files, mentions, userID)
		files = append(files, p.downloadQuotedFiles(ctx, approvedFileMetas)...)
		text := stripMentions(strings.Join(textParts, "\n"), mentions, p.getBotOpenID())
		backfill := p.backfillThreadAttachments(ctx, rctx, messageID, userID, text, createTimeMs, forwardedAttachmentIDs(parentID, quoted, approvedFileMetas, staged))
		images = append(append(images, backfill.images...), stagedImages...)
		files = append(append(files, backfill.files...), stagedFiles...)
		extraContent := joinFeishuExtraContent(append([]string{quotedExtra}, backfill.notices...)...)
		if text == "" && historyText == "" && len(images) == 0 && len(files) == 0 && extraContent == "" && len(quoted.images) == 0 {
			return
		}
		// Flush any image batch buffered earlier in this session (#1686 P1-B).
		p.flushImageBatchForSession(sessionKey)
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Content: text, ExtraContent: extraContent, Images: append(quoted.images, images...), Files: files,
			ReplyCtx:          rctx,
			UserMessageTimeMs: textOrderingTimeMs(text),
		})

	case "file":
		var fileBody struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if err := json.Unmarshal([]byte(content), &fileBody); err != nil {
			slog.Error(p.tag()+": failed to parse file content", "error", err)
			return
		}
		slog.Info(p.tag()+": file received", "user", userID, "file_key", fileBody.FileKey, "file_name", fileBody.FileName)
		fileData, err := p.downloadResource(messageID, fileBody.FileKey, "file")
		if err != nil {
			slog.Error(p.tag()+": download file failed", "error", err)
			if sendErr := p.Send(ctx, rctx, "⚠️ File download failed (network error). Please resend."); sendErr != nil {
				slog.Error(p.tag()+": failed to notify user about file download failure", "error", sendErr)
			}
			return
		}
		slog.Debug(p.tag()+": file downloaded", "file_name", fileBody.FileName, "size", len(fileData))
		mimeType := http.DetectContentType(fileData)
		// Flush any image batch buffered earlier in this session (#1686 P1-B).
		p.flushImageBatchForSession(sessionKey)
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Files: []core.FileAttachment{{
				MimeType: mimeType,
				Data:     fileData,
				FileName: fileBody.FileName,
			}},
			ReplyCtx: rctx,
			// An ingress-admitted file stays valid if a newer text reaches
			// the engine while the download runs. A fresh-ID replay retains
			// its original time for the core stale check.
			UserMessageTimeMs: mediaTimeMs,
		})

	case "merge_forward":
		text, images, files := p.parseMergeForward(messageID)
		if text == "" && len(images) == 0 && len(files) == 0 {
			slog.Warn(p.tag()+": merge_forward produced no content", "message_id", messageID)
			return
		}
		// Flush any image batch buffered earlier in this session (#1686 P1-B).
		p.flushImageBatchForSession(sessionKey)
		coreMsg := &core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Content:           text,
			Images:            images,
			Files:             files,
			ReplyCtx:          rctx,
			UserMessageTimeMs: createTimeMs,
		}
		dispatchCore(coreMsg)

	case "sticker":
		var stickerBody struct {
			FileKey string `json:"file_key"`
		}
		if err := json.Unmarshal([]byte(content), &stickerBody); err != nil {
			slog.Error(p.tag()+": failed to parse sticker content", "error", err)
			return
		}
		slog.Info(p.tag()+": sticker received", "user", userID, "file_key", stickerBody.FileKey)
		imgData, mimeType, err := p.downloadImage(messageID, stickerBody.FileKey)
		if err != nil {
			slog.Warn(p.tag()+": download sticker failed, falling back to placeholder", "error", err)
			// Flush any image batch buffered earlier in this session (#1686 P1-B).
			p.flushImageBatchForSession(sessionKey)
			dispatchCore(&core.Message{
				SessionKey: sessionKey, Platform: p.platformName,
				MessageID: messageID,
				UserID:    userID, UserName: userName, ChatName: chatName,
				Content: "[sticker]", ExtraContent: quoted.text, ReplyCtx: rctx,
				UserMessageTimeMs: mediaTimeMs,
			})
			return
		}
		// Flush any image batch buffered earlier in this session (#1686 P1-B).
		p.flushImageBatchForSession(sessionKey)
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Images:            []core.ImageAttachment{{MimeType: mimeType, Data: imgData}},
			ReplyCtx:          rctx,
			UserMessageTimeMs: mediaTimeMs,
		})

	case "media":
		var mediaBody struct {
			FileKey  string `json:"file_key"`
			ImageKey string `json:"image_key"`
			FileName string `json:"file_name"`
			Duration int    `json:"duration"`
		}
		if err := json.Unmarshal([]byte(content), &mediaBody); err != nil {
			slog.Error(p.tag()+": failed to parse media content", "error", err)
			return
		}
		slog.Info(p.tag()+": media received", "user", userID, "file_key", mediaBody.FileKey, "file_name", mediaBody.FileName)
		text := "[video"
		if mediaBody.FileName != "" {
			text += ": " + mediaBody.FileName
		}
		if mediaBody.Duration > 0 {
			text += fmt.Sprintf(", %ds", mediaBody.Duration/1000)
		}
		text += "]"
		var images []core.ImageAttachment
		if mediaBody.ImageKey != "" {
			if thumbData, thumbMime, err := p.downloadImage(messageID, mediaBody.ImageKey); err == nil {
				images = append(images, core.ImageAttachment{MimeType: thumbMime, Data: thumbData})
			} else {
				slog.Warn(p.tag()+": download media thumbnail failed", "error", err)
			}
		}
		// Also fetch the video itself (file_key, type=file) so the agent can
		// inspect it, e.g. extract frames with ffmpeg. The cover thumbnail is
		// kept as an image so models without tool access still see something.
		// If the download fails the message is still dispatched with the
		// thumbnail and a note, instead of being dropped.
		var files []core.FileAttachment
		if mediaBody.FileKey != "" {
			if videoData, err := p.downloadResource(messageID, mediaBody.FileKey, "file"); err == nil {
				name := mediaBody.FileName
				if name == "" {
					name = "video.mp4"
				}
				files = append(files, core.FileAttachment{MimeType: "video/mp4", Data: videoData, FileName: name})
			} else {
				slog.Warn(p.tag()+": download media video failed", "error", err)
				text += " (video download failed; only the cover image is attached)"
			}
		}
		// Flush any image batch buffered earlier in this session (#1686 P1-B).
		p.flushImageBatchForSession(sessionKey)
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Content: text, ExtraContent: quoted.text, Images: images, Files: files, ReplyCtx: rctx,
			UserMessageTimeMs: mediaTimeMs,
		})

	case "interactive":
		const upgradeNotice = "请升级至最新版本客户端，以查看内容"
		text := extractInteractiveCardText(content)
		if text == "[interactive card]" || strings.Contains(text, upgradeNotice) {
			cardCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			card := p.fetchSingleMessage(cardCtx, messageID)
			cancel()
			if card != nil && card.text != "[interactive card]" {
				text = card.text
			}
		}
		text = strings.TrimSpace(strings.ReplaceAll(text, upgradeNotice, ""))
		if text == "" || text == "[interactive card]" {
			slog.Debug(p.tag()+": interactive card has no readable text", "message_id", messageID)
			return
		}
		p.flushImageBatchForSession(sessionKey)
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Content: "[interactive card]\n" + text, ExtraContent: quoted.text, Images: quoted.images, ReplyCtx: rctx,
			UserMessageTimeMs: createTimeMs,
		})

	case "system":
		// system messages are generated by Feishu (member joined, …), not
		// written by the user, so they must not start an agent turn.
		slog.Debug(p.tag()+": ignoring unsupported message type", "type", msgType)

	default:
		// video_chat, share_chat, share_user, location, calendar shares,
		// todo, vote, and types added later: the user still expects an
		// answer, so pass on a one-line description instead of dropping
		// the message.
		slog.Debug(p.tag()+": no dedicated handling for message type, forwarding a placeholder", "type", msgType)
		// Flush any image batch buffered earlier in this session (#1686 P1-B).
		p.flushImageBatchForSession(sessionKey)
		dispatchCore(&core.Message{
			SessionKey: sessionKey, Platform: p.platformName,
			MessageID: messageID,
			UserID:    userID, UserName: userName, ChatName: chatName,
			Content: describeFeishuMessage(msgType, content), ExtraContent: quoted.text, Images: quoted.images, ReplyCtx: rctx,
			UserMessageTimeMs: createTimeMs,
		})
	}
}

// nameLookupTimeout bounds the display-name lookups that run before an inbound
// message reaches the engine. The SDK client has no request timeout, so without
// it a request on a dead keep-alive connection blocks the message forever.
var nameLookupTimeout = 5 * time.Second

// resolveUserName fetches a user's display name via the Contact API, with caching.
func (p *Platform) resolveUserName(openID string) string {
	if !isValidFeishuLookupID(openID) {
		return openID
	}
	if cached, ok := p.userNameCache.Load(openID); ok {
		return cached.(string)
	}
	ctx, cancel := context.WithTimeout(context.Background(), nameLookupTimeout)
	defer cancel()
	resp, err := p.client.Contact.User.Get(ctx,
		larkcontact.NewGetUserReqBuilder().
			UserId(openID).
			UserIdType("open_id").
			Build())
	if err != nil {
		slog.Warn(p.tag()+": resolve user name failed", "open_id", openID, "error", err)
		return openID
	}
	if !resp.Success() || resp.Data == nil || resp.Data.User == nil || resp.Data.User.Name == nil {
		slog.Debug(p.tag()+": resolve user name: no data", "open_id", openID, "code", resp.Code)
		return openID
	}
	name := *resp.Data.User.Name
	p.userNameCache.Store(openID, name)
	return name
}

func userIDFromEvent(id *larkim.UserId) string {
	if id == nil {
		return ""
	}
	if id.OpenId != nil && *id.OpenId != "" {
		return *id.OpenId
	}
	if id.UserId != nil && *id.UserId != "" {
		return *id.UserId
	}
	if id.UnionId != nil && *id.UnionId != "" {
		return *id.UnionId
	}
	return ""
}

func isValidFeishuLookupID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '_' || r == '-':
		default:
			return false
		}
	}
	return true
}

// resolveUserNames batch-resolves open_ids to display names.
func (p *Platform) resolveUserNames(openIDs []string) map[string]string {
	names := make(map[string]string, len(openIDs))
	for _, id := range openIDs {
		if _, ok := names[id]; !ok {
			names[id] = p.resolveUserName(id)
		}
	}
	return names
}

// resolveChatName fetches a chat/group name via the IM API, with caching.
func (p *Platform) resolveChatName(chatID string) string {
	if chatID == "" {
		return ""
	}
	if cached, ok := p.chatNameCache.Load(chatID); ok {
		return cached.(string)
	}
	ctx, cancel := context.WithTimeout(context.Background(), nameLookupTimeout)
	defer cancel()
	resp, err := p.client.Im.Chat.Get(ctx,
		larkim.NewGetChatReqBuilder().ChatId(chatID).Build())
	if err != nil {
		slog.Warn(p.tag()+": resolve chat name failed", "chat_id", chatID, "error", err)
		return chatID
	}
	if !resp.Success() || resp.Data == nil {
		slog.Debug(p.tag()+": resolve chat name: no data", "chat_id", chatID, "code", resp.Code)
		return chatID
	}
	// p2p chats have no name. That answer is final, so cache the fallback too;
	// otherwise every DM repeats this request before it can be dispatched.
	name := chatID
	if resp.Data.Name != nil && *resp.Data.Name != "" {
		name = *resp.Data.Name
	}
	p.chatNameCache.Store(chatID, name)
	return name
}

// soloChatCacheTTL bounds how long a membership change goes unnoticed: once
// membership changes in either direction, the cached decision can stay stale
// for this window (including joins, departures, or a second bot).
const soloChatCacheTTL = 30 * time.Second

// Keep failures fail-closed without retrying on every incoming message.
const soloChatFailureTTL = 5 * time.Second

type soloChatEntry struct {
	failed    bool
	solo      bool
	fetchedAt time.Time
}

// isSoloChat reports whether the chat's members are exactly one person and
// one bot. Failed and concurrent lookups answer false. A short failure
// cooldown avoids repeated API calls during outages. Cache misses still run
// synchronously (up to 5s); preserving event/history order avoids a broad
// dispatcher refactor. Successful membership results retain the 30s TTL.
func (p *Platform) isSoloChat(chatID string) bool {
	if chatID == "" || (p.client == nil && p.soloChatFetch == nil) {
		return false
	}
	cachedResult := func() (bool, bool) {
		if cached, ok := p.soloChatCache.Load(chatID); ok {
			entry := cached.(soloChatEntry)
			ttl := soloChatCacheTTL
			if entry.failed {
				ttl = soloChatFailureTTL
			}
			if time.Since(entry.fetchedAt) < ttl {
				return entry.solo, true
			}
		}
		return false, false
	}
	if solo, fresh := cachedResult(); fresh {
		return solo
	}
	// Only one lookup per chat may run at once; other cache misses keep
	// requiring a mention rather than waiting behind the same request.
	if _, loaded := p.soloChatInFlight.LoadOrStore(chatID, struct{}{}); loaded {
		return false
	}
	defer p.soloChatInFlight.Delete(chatID)
	// Another request may have populated the cache before we acquired the slot.
	if solo, fresh := cachedResult(); fresh {
		return solo
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fetch := p.soloChatFetch
	if fetch == nil {
		fetch = p.fetchSoloChatInfo
	}
	resp, err := fetch(ctx, chatID)
	if err != nil || resp == nil {
		p.soloChatCache.Store(chatID, soloChatEntry{failed: true, fetchedAt: time.Now()})
		slog.Warn(p.tag()+": read chat members failed; mention still required", "chat_id", chatID, "error", err)
		return false
	}
	if !resp.Success() || resp.Data == nil {
		p.soloChatCache.Store(chatID, soloChatEntry{failed: true, fetchedAt: time.Now()})
		slog.Warn(p.tag()+": read chat members failed; mention still required",
			"chat_id", chatID, "code", resp.Code, "msg", resp.Msg)
		return false
	}
	solo := stringValue(resp.Data.UserCount) == "1" && stringValue(resp.Data.BotCount) == "1"
	p.soloChatCache.Store(chatID, soloChatEntry{solo: solo, fetchedAt: time.Now()})
	// Dispatch resolves the chat name next; this response already has it.
	if name := stringValue(resp.Data.Name); name != "" {
		p.chatNameCache.Store(chatID, name)
	}
	slog.Debug(p.tag()+": chat membership read", "chat_id", chatID,
		"user_count", stringValue(resp.Data.UserCount), "bot_count", stringValue(resp.Data.BotCount), "solo", solo)
	return solo
}

func (p *Platform) fetchSoloChatInfo(ctx context.Context, chatID string) (*larkim.GetChatResp, error) {
	return p.client.Im.Chat.Get(ctx, larkim.NewGetChatReqBuilder().ChatId(chatID).Build())
}

// --- Mention resolution ---

const chatMemberCacheTTL = 1 * time.Hour

type chatMemberEntry struct {
	members   map[string]string // displayName -> openID
	fetchedAt time.Time
}

// fetchChatMembers retrieves all members of a chat and returns a name->openID map.
func (p *Platform) fetchChatMembers(ctx context.Context, chatID string) (map[string]string, error) {
	if p.client == nil {
		return nil, fmt.Errorf("%s: client not initialized", p.tag())
	}
	members := make(map[string]string)
	req := larkim.NewGetChatMembersReqBuilder().
		ChatId(chatID).
		MemberIdType("open_id").
		PageSize(100).
		Build()
	timeoutCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	token, err := p.fetchFreshTenantAccessToken(timeoutCtx)
	if err != nil {
		return nil, fmt.Errorf("%s: fetch tenant token for chat members: %w", p.tag(), err)
	}
	// Page manually instead of using GetByIterator: the SDK iterator ignores
	// has_more and keeps refetching page 1 when Feishu returns an empty (not
	// absent) page_token on the last page, which loops until the timeout.
	pageToken := ""
	for page := 0; page < 50; page++ {
		if pageToken != "" {
			req = larkim.NewGetChatMembersReqBuilder().
				ChatId(chatID).
				MemberIdType("open_id").
				PageSize(100).
				PageToken(pageToken).
				Build()
		}
		resp, err := p.client.Im.ChatMembers.Get(timeoutCtx, req, larkcore.WithTenantAccessToken(token))
		if err != nil {
			return nil, fmt.Errorf("%s: list chat members: %w", p.tag(), err)
		}
		if !resp.Success() {
			return nil, fmt.Errorf("%s: list chat members code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
		}
		if resp.Data == nil {
			break
		}
		for _, member := range resp.Data.Items {
			if member == nil || member.Name == nil || member.MemberId == nil {
				continue
			}
			name := *member.Name
			if _, exists := members[name]; !exists {
				members[name] = *member.MemberId
			} else {
				members[name] = ""
			}
		}
		if resp.Data.HasMore == nil || !*resp.Data.HasMore || resp.Data.PageToken == nil || *resp.Data.PageToken == "" {
			break
		}
		pageToken = *resp.Data.PageToken
	}
	return members, nil
}

// getChatMembers returns the cached name->openID map for a chat, fetching if needed.
func (p *Platform) getChatMembers(ctx context.Context, chatID string) map[string]string {
	if v, ok := p.chatMemberCache.Load(chatID); ok {
		entry := v.(*chatMemberEntry)
		if time.Since(entry.fetchedAt) < chatMemberCacheTTL {
			return entry.members
		}
	}
	members, err := p.fetchChatMembers(ctx, chatID)
	if err != nil {
		slog.Debug(p.tag()+": fetch chat members failed", "chat_id", chatID, "error", err)
		return nil
	}
	p.chatMemberCache.Store(chatID, &chatMemberEntry{members: members, fetchedAt: time.Now()})
	return members
}

// resolveMentionsInContent replaces @name with Feishu at tags in raw content
// (before JSON serialization). Reverse-matches against the chat member list,
// longest name first. Always emits the MsgTypeText at syntax
// (<at user_id="...">name</at>) because Feishu only fires mention events for
// <at> inside MsgTypeText — not inside cards or post messages.
func (p *Platform) resolveMentionsInContent(ctx context.Context, chatID, content string) string {
	if !p.resolveMentions || chatID == "" || !strings.Contains(content, "@") {
		return content
	}
	// Build merged name -> open_id map.
	// Layer 1: group member display names (existing behavior, lower priority).
	// Layer 2: mentionMap entries (explicit config, higher priority).
	merged := make(map[string]string)

	members := p.getChatMembers(ctx, chatID)
	for name, openID := range members {
		if openID != "" {
			merged[name] = openID
		}
	}

	p.mu.RLock()
	for name, openID := range p.mentionMap {
		if openID != "" {
			merged[name] = openID
		}
	}
	p.mu.RUnlock()

	if len(merged) == 0 {
		return content
	}

	// Sort names longest-first to avoid partial matches.
	names := make([]string, 0, len(merged))
	for name := range merged {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return len(names[i]) > len(names[j]) })

	result := content
	for _, name := range names {
		pattern := "@" + name
		if !strings.Contains(result, pattern) {
			continue
		}
		openID := merged[name]
		if openID == "" {
			continue // ambiguous member, skip
		}
		// Always use the MsgTypeText at syntax so Feishu fires a mention
		// event. The card variant (<at id=...></at>) renders the name but
		// does NOT notify the target, which defeats bot-to-bot mentions.
		escapedName := html.EscapeString(name)
		atTag := fmt.Sprintf(`<at user_id="%s">%s</at>`, openID, escapedName)
		result = strings.ReplaceAll(result, pattern, atTag)
	}
	return result
}

// chainMessage holds extracted data from one message in a reply chain.
type chainMessage struct {
	senderName string
	senderType string // "user" or "app"
	senderID   string // Feishu open_id (or app_id for bots) — used by the caller
	// to enforce same-user privacy when forwarding quoted files.
	text     string
	images   []core.ImageAttachment
	files    []quotedFileMeta
	parentID string
}

// quotedFileMeta records one downloaded-file candidate from a quoted parent
// message. We deliberately keep this as metadata only (no Data bytes) so
// the file-resource API call can be deferred until the dispatcher is sure
// the trigger actually requires it — issue #1560 acceptance rule:
// "quote without mention → no fetch" and "ordinary message → no fetch".
// The Feishu sender id travels with each meta so the dispatcher can drop
// entries whose sender differs from the user who triggered the @bot
// mention (the privacy rule).
type quotedFileMeta struct {
	fileKey   string
	fileName  string
	messageID string
	senderID  string
}

type quotedMessage struct {
	text   string
	images []core.ImageAttachment
	files  []quotedFileMeta
}

// maxPendingGroupHistoryEntries bounds the per-scope in-memory buffer. The
// feature is intentionally a small recent-context window rather than a chat
// history store.
const maxPendingGroupHistoryEntries = 50

type groupHistoryEntry struct {
	id         uint64
	messageID  string
	senderID   string
	senderType string
	text       string
}

// groupHistoryContext is captured synchronously when a triggering event is
// received, before its asynchronous dispatch can race with later events.
// onAccepted consumes only that captured prefix once the core accepts a real
// agent turn. Recognized slash commands return before OnAccepted is called.
type groupHistoryContext struct {
	entries    []groupHistoryEntry
	onAccepted func()
}

// maxReplyChainDepth is the maximum number of parent messages to traverse
// when building a reply chain. This limits API calls per inbound reply.
const maxReplyChainDepth = 5

// fetchQuotedMessage retrieves the content of a parent message that the user
// is replying to, and returns formatted context plus downloaded attachments.
// For multi-level reply chains, it traces parent_id links up to maxReplyChainDepth
// levels and returns the full conversation chain.
// Files in the chain are downloaded on-demand; the per-file sender_id is
// kept so the dispatcher can enforce same-user privacy (issue #1560).
// Returns empty content on any failure (graceful degradation — the user's own
// message is still delivered without the quote).
func (p *Platform) fetchQuotedMessage(ctx context.Context, parentID string) quotedMessage {
	chain := p.fetchReplyChain(ctx, parentID, maxReplyChainDepth)
	if len(chain) == 0 {
		return quotedMessage{}
	}
	return quotedMessage{
		text:   formatReplyChain(chain),
		images: collectReplyChainImages(chain),
		files:  collectReplyChainFiles(chain),
	}
}

// resolveBotSenderName returns a display name for a bot sender in a quoted
// reply chain. Feishu sets sender.id to the bot's app_id (globally stable,
// not an open_id). We consult the peer_bots config to map app_id → alias;
// if the app is unknown, we surface the app_id so operators can add it to
// the config rather than seeing an ambiguous "Bot".
func (p *Platform) resolveBotSenderName(appID string) string {
	if appID == "" {
		return "Bot"
	}
	if alias := p.peerBots[appID]; alias != "" {
		return alias
	}
	return "Bot[" + appID + "]"
}

// fetchSingleMessage retrieves one message by ID from the Feishu API and
// returns its extracted content as a chainMessage. Returns nil on any failure.
func (p *Platform) fetchSingleMessage(ctx context.Context, messageID string) *chainMessage {
	if p.client == nil {
		return nil
	}
	apiPath := fmt.Sprintf("/open-apis/im/v1/messages/%s?card_msg_content_type=raw_card_content", messageID)
	apiResp, err := p.client.Get(ctx, apiPath, nil, larkcore.AccessTokenTypeTenant)
	if err != nil {
		slog.Debug(p.tag()+": fetch single message failed", "message_id", messageID, "error", err)
		return nil
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Items []struct {
				MessageID string `json:"message_id"`
				MsgType   string `json:"msg_type"`
				ParentID  string `json:"parent_id"`
				Sender    struct {
					ID         string `json:"id"`
					SenderType string `json:"sender_type"`
				} `json:"sender"`
				Body struct {
					Content string `json:"content"`
				} `json:"body"`
				Mentions []*larkim.Mention `json:"mentions"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(apiResp.RawBody, &resp); err != nil || resp.Code != 0 || len(resp.Data.Items) == 0 {
		slog.Debug(p.tag()+": fetch single message: parse failed or no data", "message_id", messageID)
		return nil
	}

	// Prefer the item matching the requested message ID. Get-message for a
	// merge_forward root returns the root plus all sub-messages; Items[0] may
	// be a child, which would make the quote look like a random sub-message.
	item := resp.Data.Items[0]
	for _, candidate := range resp.Data.Items {
		if candidate.MessageID == messageID {
			item = candidate
			break
		}
	}

	content := item.Body.Content
	// merge_forward body is a fixed placeholder ("Merged and Forwarded Message");
	// real content lives in sub-messages and must be fetched separately.
	if content == "" && item.MsgType != "merge_forward" {
		return nil
	}

	// Extract plain text based on message type.
	var text string
	var images []core.ImageAttachment
	var files []quotedFileMeta
	switch item.MsgType {
	case "text":
		var textBody struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(content), &textBody); err == nil {
			text = replaceMentions(textBody.Text, item.Mentions)
		}
	case "post":
		post := p.parsePostBody(content)
		if post == nil {
			post = &postLang{}
		}
		textParts, postImages := p.extractPostParts(messageID, post)
		text = replaceMentions(strings.Join(textParts, "\n"), item.Mentions)
		images = postImages
		// Keep post files lazy, with the same mention/sender privacy gates as standalone quoted files.
		for _, file := range post.Files {
			if file.FileKey != "" && !file.IsFolder {
				files = append(files, quotedFileMeta{fileKey: file.FileKey, fileName: file.FileName, messageID: messageID, senderID: item.Sender.ID})
			}
		}
		if text == "" && len(files) > 0 {
			text = "[file]"
		}
		if text == "" && len(images) > 0 {
			text = "[image]"
		}
	case "image":
		text = "[image]"
		var imgBody struct {
			ImageKey string `json:"image_key"`
		}
		if err := json.Unmarshal([]byte(content), &imgBody); err == nil && imgBody.ImageKey != "" {
			imgData, mimeType, err := p.downloadImage(messageID, imgBody.ImageKey)
			if err != nil {
				slog.Error(p.tag()+": download quoted image failed", "error", err, "message_id", messageID, "key", imgBody.ImageKey)
			} else {
				images = append(images, core.ImageAttachment{MimeType: mimeType, Data: imgData})
			}
		}
	case "file":
		// Quoted file attachment (issue #1560). We do NOT download the file
		// body here — that would defeat the "fetch only when bot is
		// mentioned + same user" gate. Instead we capture only the
		// metadata (file_key, file_name, message_id, sender_id); the
		// dispatcher downloads the bytes later if and only if the trigger
		// conditions hold.
		text = "[file]"
		var fileBody struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if err := json.Unmarshal([]byte(content), &fileBody); err == nil && fileBody.FileKey != "" {
			files = append(files, quotedFileMeta{
				fileKey:   fileBody.FileKey,
				fileName:  fileBody.FileName,
				messageID: messageID,
				senderID:  item.Sender.ID,
			})
		}
	case "media":
		// Quoted video/audio — same lazy-download treatment as "file": we
		// keep only the metadata so the dispatcher can decide whether to
		// pull the bytes based on the @bot + same-user gates.
		text = "[media]"
		var mediaBody struct {
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if err := json.Unmarshal([]byte(content), &mediaBody); err == nil && mediaBody.FileKey != "" {
			files = append(files, quotedFileMeta{
				fileKey:   mediaBody.FileKey,
				fileName:  mediaBody.FileName,
				messageID: messageID,
				senderID:  item.Sender.ID,
			})
		}
	case "interactive":
		text = extractInteractiveCardText(content)
	case "merge_forward":
		// Expanding the forward is required when the user replies to a
		// merge_forward: the reply arrives with a newer create_time and can
		// set the engine watermark before the async merge_forward dispatch
		// finishes, causing the standalone forward event to be dropped as
		// stale. Without this expansion the agent only sees "[merge_forward]".
		// Quoted-forward files are not delivered here. Do not download and
		// discard their bytes before the quoted-file authorization gates.
		text, images, _ = p.parseMergeForwardContent(messageID, false)
		if text == "" {
			text = "[merge_forward]"
		}
	default:
		if describesFeishuMessageType(item.MsgType) {
			text = describeFeishuMessage(item.MsgType, content)
		} else {
			text = fmt.Sprintf("[%s]", item.MsgType)
		}
	}
	// Empty quoted payloads (no text, no images, no files) are dropped here:
	// keeping a chainMessage with an empty text would otherwise produce an
	// empty reply prefix and an empty files slice in the dispatch layer.
	if text == "" && len(images) == 0 && len(files) == 0 {
		return nil
	}
	if text == "" {
		return nil
	}

	// Resolve sender name.
	senderName := ""
	if item.Sender.SenderType == "app" {
		senderName = p.resolveBotSenderName(item.Sender.ID)
	} else if item.Sender.ID != "" {
		resolved := p.resolveUserName(item.Sender.ID)
		if resolved != item.Sender.ID {
			senderName = resolved
		} else {
			senderName = "User"
		}
	}
	if senderName == "" {
		senderName = "unknown"
	}

	return &chainMessage{
		senderName: senderName,
		senderType: item.Sender.SenderType,
		senderID:   item.Sender.ID,
		text:       text,
		images:     images,
		files:      files,
		parentID:   item.ParentID,
	}
}

func collectReplyChainImages(chain []chainMessage) []core.ImageAttachment {
	var images []core.ImageAttachment
	for _, msg := range chain {
		images = append(images, msg.images...)
	}
	return images
}

// collectReplyChainFiles flattens file metadata from every chainMessage.
// Only the metadata is returned — actual download of file bytes is the
// dispatcher's job (gated on @bot mention + same-user privacy). Including
// the sender_id per entry is essential: without it the dispatcher cannot
// tell whose file is whose when the chain spans multiple IM users.
func collectReplyChainFiles(chain []chainMessage) []quotedFileMeta {
	var metas []quotedFileMeta
	for _, msg := range chain {
		metas = append(metas, msg.files...)
	}
	return metas
}

// fetchReplyChain iteratively traverses parent_id links to build a reply chain.
// Returns messages in chronological order (oldest first). Stops on any failure,
// circular reference, or when maxDepth is reached.
func (p *Platform) fetchReplyChain(ctx context.Context, parentID string, maxDepth int) []chainMessage {
	var chain []chainMessage
	visited := make(map[string]struct{})
	currentID := parentID

	for currentID != "" && len(chain) < maxDepth {
		if _, seen := visited[currentID]; seen {
			slog.Debug(p.tag()+": reply chain: circular reference detected", "message_id", currentID)
			break
		}
		visited[currentID] = struct{}{}

		msg := p.fetchSingleMessage(ctx, currentID)
		if msg == nil {
			break
		}
		chain = append(chain, *msg)
		currentID = msg.parentID
	}

	// Reverse to chronological order (oldest first).
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
}

// formatReplyChain formats a slice of chain messages into a readable string.
// Single-message chains use the legacy format for backward compatibility.
// Multi-message chains use a numbered format with role labels.
func formatReplyChain(chain []chainMessage) string {
	if len(chain) == 0 {
		return ""
	}

	// Single message: backward-compatible format.
	if len(chain) == 1 {
		return fmt.Sprintf("[Quoted message from %s]:\n%s\n\n", chain[0].senderName, chain[0].text)
	}

	// Multi-message: numbered chain format.
	var b strings.Builder
	fmt.Fprintf(&b, "--- Reply chain (%d messages) ---\n", len(chain))
	for i, msg := range chain {
		role := "user"
		if msg.senderType == "app" {
			role = "assistant"
		}
		fmt.Fprintf(&b, "[%d] %s (%s):\n%s\n\n", i+1, msg.senderName, role, msg.text)
	}
	b.WriteString("---\n\n")
	return b.String()
}

// extractPostPlainText extracts plain text from a Lark post (rich text) JSON content.
func extractPostPlainText(content string) string {
	var post struct {
		Content [][]struct {
			Tag      string `json:"tag"`
			Text     string `json:"text"`
			Href     string `json:"href,omitempty"`
			Language string `json:"language,omitempty"`
			UserId   string `json:"user_id,omitempty"`
			UserName string `json:"user_name,omitempty"`
		} `json:"content"`
		Title string `json:"title"`
	}
	// Post content may be wrapped in a locale key like {"zh_cn": {...}}.
	// Try direct parse first, then try extracting from locale wrapper.
	if err := json.Unmarshal([]byte(content), &post); err != nil || len(post.Content) == 0 {
		var localeWrapper map[string]json.RawMessage
		if err2 := json.Unmarshal([]byte(content), &localeWrapper); err2 == nil {
			keys := make([]string, 0, len(localeWrapper))
			for k := range localeWrapper {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if err3 := json.Unmarshal(localeWrapper[k], &post); err3 == nil && len(post.Content) > 0 {
					break
				}
			}
		}
	}
	if len(post.Content) == 0 {
		return ""
	}
	var parts []string
	if post.Title != "" {
		parts = append(parts, post.Title)
	}
	for _, para := range post.Content {
		var line []string
		for _, elem := range para {
			switch elem.Tag {
			case "text":
				if elem.Text != "" {
					line = append(line, elem.Text)
				}
			case "a":
				if elem.Text != "" && elem.Href != "" {
					line = append(line, fmt.Sprintf("[%s](%s)", elem.Text, elem.Href))
				} else if elem.Text != "" {
					line = append(line, elem.Text)
				}
			case "markdown":
				if elem.Text != "" {
					line = append(line, elem.Text)
				}
			case "at":
				switch {
				case elem.UserId == "all":
					line = append(line, "@all")
				case elem.UserName != "":
					line = append(line, "@"+elem.UserName)
				case elem.UserId != "":
					line = append(line, "@user")
				}
			case "img":
				line = append(line, "[image]")
			case "code_block":
				if elem.Text != "" {
					lang := elem.Language
					line = append(line, "```"+lang+"\n"+elem.Text+"\n```")
				}
			case "hr":
				// Lark posts render an `hr` element as a horizontal rule;
				// map it to a standalone markdown separator on its own line
				// so the agent (and downstream markdown renderers) can
				// recognize the boundary. We flush any pending line text
				// first so the rule is not glued to surrounding text
				// (issue #508; related #470/#472).
				if len(line) > 0 {
					parts = append(parts, strings.Join(line, ""))
					line = line[:0]
				}
				parts = append(parts, "---")
			}
		}
		if len(line) > 0 {
			parts = append(parts, strings.Join(line, ""))
		}
	}
	return strings.Join(parts, "\n")
}

// extractInteractiveCardText extracts readable text from a Feishu interactive card JSON.
// With raw_card_content, the response wraps the card in {"json_card": "...", ...}.
// Supports schema 2.0 (body.property.elements with recursive nesting) and
// legacy format (top-level title + elements).
func extractInteractiveCardText(content string) string {
	// Try raw_card_content format: {"json_card": "<escaped JSON>", ...}
	var wrapper struct {
		JsonCard string `json:"json_card"`
	}
	cardJSON := content
	if json.Unmarshal([]byte(content), &wrapper) == nil && wrapper.JsonCard != "" {
		cardJSON = wrapper.JsonCard
	}

	var card map[string]json.RawMessage
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil {
		return "[interactive card]"
	}

	var header struct {
		Title struct {
			Content string `json:"content"`
		} `json:"title"`
	}
	_ = json.Unmarshal(card["header"], &header)
	title := header.Title.Content
	if title == "" {
		_ = json.Unmarshal(card["title"], &title)
	}

	var parts []string

	// Schema 2.0: body may use property.elements (standard) or direct elements (simplified).
	if raw, ok := card["body"]; ok {
		var body struct {
			Elements []json.RawMessage `json:"elements"`
			Property struct {
				Elements []json.RawMessage `json:"elements"`
			} `json:"property"`
		}
		if json.Unmarshal(raw, &body) == nil {
			if len(body.Property.Elements) > 0 {
				extractCardElements(body.Property.Elements, &parts)
			} else if len(body.Elements) > 0 {
				extractCardElements(body.Elements, &parts)
			}
		}
	}

	// Legacy: flat/nested elements at the top level.
	if len(parts) == 0 {
		var elements []json.RawMessage
		if raw, ok := card["elements"]; ok {
			var nested [][]json.RawMessage
			if json.Unmarshal(raw, &nested) == nil && len(nested) > 0 {
				for _, row := range nested {
					elements = append(elements, row...)
				}
			} else {
				_ = json.Unmarshal(raw, &elements)
			}
		}
		extractCardElements(elements, &parts)
	}

	if title != "" {
		parts = append([]string{title}, parts...)
	}
	if len(parts) == 0 {
		return "[interactive card]"
	}
	return strings.Join(parts, "\n")
}

// extractCardElements recursively extracts text from schema 2.0 card elements.
// Handles: property.content, property.text (nested element), property.elements (recursive),
// code_span, code_block (with tokenized contents), text_tag, hr, button (with open_url), etc.
func extractCardElements(elements []json.RawMessage, parts *[]string) {
	for _, raw := range elements {
		var elem struct {
			Tag       string            `json:"tag"`
			Content   string            `json:"content"`
			Text      json.RawMessage   `json:"text"`
			Elements  []json.RawMessage `json:"elements"`
			Href      string            `json:"href"`
			URL       string            `json:"url"`
			Behaviors json.RawMessage   `json:"behaviors"`
			MultiURL  *struct {
				URL        string `json:"url"`
				PCURL      string `json:"pc_url"`
				AndroidURL string `json:"android_url"`
				IOSURL     string `json:"ios_url"`
			} `json:"multi_url"`
			Property struct {
				Content   string            `json:"content"`
				URL       cardLinkURL       `json:"url"`
				Contents  json.RawMessage   `json:"contents"`
				Language  string            `json:"language"`
				Elements  []json.RawMessage `json:"elements"`
				Text      json.RawMessage   `json:"text"`
				Items     json.RawMessage   `json:"items"`
				Columns   json.RawMessage   `json:"columns"`
				Rows      json.RawMessage   `json:"rows"`
				Behaviors json.RawMessage   `json:"behaviors"`
				Actions   json.RawMessage   `json:"actions"`
			} `json:"property"`
		}
		if json.Unmarshal(raw, &elem) != nil {
			continue
		}
		if len(elem.Property.Text) == 0 {
			elem.Property.Text = elem.Text
		}
		if len(elem.Property.Behaviors) == 0 {
			elem.Property.Behaviors = elem.Behaviors
		}
		if elem.Property.Content == "" {
			elem.Property.Content = elem.Content
		}
		switch elem.Tag {
		case "a", "link":
			label := elem.Property.Content
			if label == "" {
				label = cardTextContent(elem.Property.Text)
			}
			if label == "" {
				label = cardTextContent(elem.Text)
			}
			url := string(elem.Property.URL)
			if url == "" {
				url = elem.Href
			}
			if url == "" {
				url = elem.URL
			}
			if url == "" && elem.MultiURL != nil {
				url = elem.MultiURL.URL
				if url == "" {
					url = elem.MultiURL.PCURL
				}
				if url == "" {
					url = elem.MultiURL.AndroidURL
				}
				if url == "" {
					url = elem.MultiURL.IOSURL
				}
			}
			switch {
			case label != "" && url != "":
				// Avoid double-wrapping labels that are already markdown links.
				if strings.HasPrefix(label, "[") && strings.Contains(label, "](") {
					*parts = append(*parts, label)
				} else {
					*parts = append(*parts, cardMarkdownLink(label, url))
				}
			case label != "":
				*parts = append(*parts, label)
			case url != "":
				*parts = append(*parts, url)
			}
		case "button":
			// Extract button label text and open_url from behaviors.
			label := elem.Property.Content
			if label == "" {
				label = cardTextContent(elem.Property.Text)
			}
			if len(elem.Property.Behaviors) == 0 {
				elem.Property.Behaviors = elem.Property.Actions
			}
			var openURL string
			if len(elem.Property.Behaviors) > 0 {
				var behaviors []struct {
					Type       string `json:"type"`
					URL        string `json:"url"`
					DefaultURL string `json:"default_url"`
					Action     struct {
						URL string `json:"url"`
					} `json:"action"`
				}
				if json.Unmarshal(elem.Property.Behaviors, &behaviors) == nil {
					for _, b := range behaviors {
						if b.Type == "open_url" || b.Type == "openUrl" {
							openURL = b.URL
							if openURL == "" {
								openURL = b.DefaultURL
							}
							if openURL == "" {
								openURL = b.Action.URL
							}
							if openURL == "" {
								continue
							}
							break
						}
					}
				}
			}
			if label != "" && openURL != "" {
				*parts = append(*parts, fmt.Sprintf("[%s](%s)", label, openURL))
			} else if label != "" {
				*parts = append(*parts, label)
			}
		case "code_block":
			var lines []struct {
				Contents []struct {
					Content string `json:"content"`
				} `json:"contents"`
			}
			if json.Unmarshal(elem.Property.Contents, &lines) == nil {
				var codeLines []string
				for _, line := range lines {
					var lineText string
					for _, tok := range line.Contents {
						lineText += tok.Content
					}
					codeLines = append(codeLines, lineText)
				}
				code := strings.Join(codeLines, "")
				if strings.TrimSpace(code) != "" {
					lang := elem.Property.Language
					if lang != "" {
						*parts = append(*parts, fmt.Sprintf("```%s\n%s```", lang, code))
					} else {
						*parts = append(*parts, fmt.Sprintf("```\n%s```", code))
					}
				}
			}
		case "code_span":
			if elem.Property.Content != "" {
				*parts = append(*parts, "`"+elem.Property.Content+"`")
			}
		case "hr":
			*parts = append(*parts, "---")
		case "table":
			extractCardTable(elem.Property.Columns, elem.Property.Rows, parts)
		case "list":
			extractCardListItems(elem.Property.Items, parts)
		default:
			content := elem.Property.Content
			if content == "" {
				content = elem.Content
			}
			if content != "" {
				*parts = append(*parts, content)
			}
			if c := cardTextContent(elem.Property.Text); strings.TrimSpace(c) != "" {
				*parts = append(*parts, c)
			}
		}
		if len(elem.Property.Elements) > 0 {
			extractCardElements(elem.Property.Elements, parts)
		} else if len(elem.Elements) > 0 {
			extractCardElements(elem.Elements, parts)
		}
	}
}

// extractCardTable extracts text from a Feishu card table element.
// Table structure: property.columns defines column names/headers,
// property.rows is an array of row objects where each key is the column name
// and the value has a "data" field containing a markdown/plain_text element.
func extractCardTable(columnsRaw, rowsRaw json.RawMessage, parts *[]string) {
	var columns []struct {
		DisplayName string `json:"displayName"`
		Name        string `json:"name"`
	}
	if err := json.Unmarshal(columnsRaw, &columns); err != nil || len(columns) == 0 {
		return
	}
	var rows []map[string]struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rowsRaw, &rows); err != nil {
		return
	}

	// Build markdown table.
	header := make([]string, len(columns))
	for i, col := range columns {
		header[i] = col.DisplayName
	}
	*parts = append(*parts, "| "+strings.Join(header, " | ")+" |")
	sep := make([]string, len(columns))
	for i := range sep {
		sep[i] = "---"
	}
	*parts = append(*parts, "| "+strings.Join(sep, " | ")+" |")

	for _, row := range rows {
		cells := make([]string, len(columns))
		for i, col := range columns {
			cell := row[col.Name]
			var cellParts []string
			extractCardElements([]json.RawMessage{cell.Data}, &cellParts)
			cells[i] = strings.Join(cellParts, " ")
		}
		*parts = append(*parts, "| "+strings.Join(cells, " | ")+" |")
	}
}

// extractCardListItems extracts text from a Feishu card list element.
// List structure: property.items is an array of items, each with an "elements" array.
func extractCardListItems(itemsRaw json.RawMessage, parts *[]string) {
	var items []struct {
		Elements []json.RawMessage `json:"elements"`
	}
	if err := json.Unmarshal(itemsRaw, &items); err != nil {
		return
	}
	for _, item := range items {
		var itemParts []string
		extractCardElements(item.Elements, &itemParts)
		if len(itemParts) > 0 {
			*parts = append(*parts, "- "+strings.Join(itemParts, " "))
		}
	}
}

// parseMergeForward fetches sub-messages of a merge_forward message via the
// GET /open-apis/im/v1/messages/{message_id} API, then formats them into
// readable text. Returns combined text, images, and files from the sub-messages.
func (p *Platform) parseMergeForward(rootMessageID string) (string, []core.ImageAttachment, []core.FileAttachment) {
	return p.parseMergeForwardContent(rootMessageID, true)
}

func (p *Platform) parseMergeForwardContent(rootMessageID string, includeFiles bool) (string, []core.ImageAttachment, []core.FileAttachment) {
	resp, err := p.client.Im.Message.Get(context.Background(),
		larkim.NewGetMessageReqBuilder().
			MessageId(rootMessageID).
			Build())
	if err != nil {
		slog.Error(p.tag()+": fetch merge_forward sub-messages failed", "error", err)
		return "", nil, nil
	}
	if !resp.Success() {
		slog.Error(p.tag()+": fetch merge_forward sub-messages failed", "code", resp.Code, "msg", resp.Msg)
		return "", nil, nil
	}
	if resp.Data == nil || len(resp.Data.Items) == 0 {
		slog.Warn(p.tag()+": merge_forward has no sub-messages", "message_id", rootMessageID)
		return "", nil, nil
	}

	items := resp.Data.Items
	slog.Info(p.tag()+": merge_forward sub-messages fetched", "message_id", rootMessageID, "count", len(items))

	// Build tree: group children by upper_message_id, collect sender IDs
	childrenMap := make(map[string][]*larkim.Message)
	senderIDs := make(map[string]struct{})
	for _, item := range items {
		if item.MessageId != nil && *item.MessageId == rootMessageID {
			continue // skip root container
		}
		parentID := ""
		if item.UpperMessageId != nil {
			parentID = *item.UpperMessageId
		}
		if parentID == "" || parentID == rootMessageID {
			parentID = rootMessageID
		}
		childrenMap[parentID] = append(childrenMap[parentID], item)
		if item.Sender != nil && item.Sender.Id != nil {
			senderIDs[*item.Sender.Id] = struct{}{}
		}
	}

	// Resolve sender IDs to display names
	uniqueIDs := make([]string, 0, len(senderIDs))
	for id := range senderIDs {
		uniqueIDs = append(uniqueIDs, id)
	}
	nameMap := p.resolveUserNames(uniqueIDs)

	var allImages []core.ImageAttachment
	var allFiles []core.FileAttachment
	var files *[]core.FileAttachment
	if includeFiles {
		files = &allFiles
	}
	var sb strings.Builder
	sb.WriteString("<forwarded_messages>\n")
	p.formatMergeForwardTree(rootMessageID, rootMessageID, childrenMap, nameMap, &sb, &allImages, files, 0)
	sb.WriteString("</forwarded_messages>")

	return sb.String(), allImages, allFiles
}

// replaceMentions replaces @_user_N placeholders with real names from the Mentions list.
func replaceMentions(text string, mentions []*larkim.Mention) string {
	for _, m := range mentions {
		if m.Key != nil && m.Name != nil {
			text = strings.ReplaceAll(text, *m.Key, "@"+*m.Name)
		}
	}
	return text
}

// formatMergeForwardTree recursively formats the sub-message tree.
// Resource downloads use the outer container ID, even for nested forwards.
// A nil files collector keeps file names in the text without downloading files.
func (p *Platform) formatMergeForwardTree(parentID, resourceMessageID string, childrenMap map[string][]*larkim.Message, nameMap map[string]string, sb *strings.Builder, images *[]core.ImageAttachment, files *[]core.FileAttachment, depth int) {
	if depth > 10 {
		sb.WriteString(strings.Repeat("    ", depth) + "[nested forwarding truncated]\n")
		return
	}
	children := childrenMap[parentID]
	indent := strings.Repeat("    ", depth)

	for _, item := range children {
		msgID := ""
		if item.MessageId != nil {
			msgID = *item.MessageId
		}
		msgType := ""
		if item.MsgType != nil {
			msgType = *item.MsgType
		}
		senderID := ""
		if item.Sender != nil && item.Sender.Id != nil {
			senderID = *item.Sender.Id
		}
		senderName := senderID
		if name, ok := nameMap[senderID]; ok {
			senderName = name
		}

		// Format timestamp
		ts := ""
		if item.CreateTime != nil {
			if ms, err := strconv.ParseInt(*item.CreateTime, 10, 64); err == nil {
				ts = time.Unix(ms/1000, 0).Format("2006-01-02 15:04:05")
			}
		}

		content := ""
		if item.Body != nil && item.Body.Content != nil {
			content = *item.Body.Content
		}

		switch msgType {
		case "text":
			var textBody struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal([]byte(content), &textBody); err == nil && textBody.Text != "" {
				msgText := replaceMentions(textBody.Text, item.Mentions)
				sb.WriteString(fmt.Sprintf("%s[%s] %s:\n", indent, ts, senderName))
				for _, line := range strings.Split(msgText, "\n") {
					sb.WriteString(fmt.Sprintf("%s    %s\n", indent, line))
				}
			}

		case "post":
			post := p.parsePostBody(content)
			if post == nil {
				post = &postLang{}
			}
			textParts, postImages := p.extractPostParts(resourceMessageID, post)
			if files != nil {
				postAttachments, notices := p.downloadPostFiles(resourceMessageID, post.Files, strings.Join(textParts, "\n"))
				*files = append(*files, postAttachments...)
				textParts = append(textParts, notices...)
			} else {
				for _, file := range post.Files {
					textParts = append(textParts, fmt.Sprintf("[file: %s]", file.FileName))
				}
			}
			*images = append(*images, postImages...)
			text := replaceMentions(strings.Join(textParts, "\n"), item.Mentions)
			if text != "" {
				sb.WriteString(fmt.Sprintf("%s[%s] %s:\n", indent, ts, senderName))
				for _, line := range strings.Split(text, "\n") {
					sb.WriteString(fmt.Sprintf("%s    %s\n", indent, line))
				}
			}

		case "image":
			var imgBody struct {
				ImageKey string `json:"image_key"`
			}
			if err := json.Unmarshal([]byte(content), &imgBody); err == nil && imgBody.ImageKey != "" {
				imgData, mimeType, err := p.downloadImage(resourceMessageID, imgBody.ImageKey)
				if err != nil {
					slog.Error(p.tag()+": download merge_forward image failed", "error", err)
					sb.WriteString(fmt.Sprintf("%s[%s] %s: [image - download failed]\n", indent, ts, senderName))
				} else {
					*images = append(*images, core.ImageAttachment{MimeType: mimeType, Data: imgData})
					sb.WriteString(fmt.Sprintf("%s[%s] %s: [image]\n", indent, ts, senderName))
				}
			}

		case "file":
			var fileBody struct {
				FileKey  string `json:"file_key"`
				FileName string `json:"file_name"`
			}
			if err := json.Unmarshal([]byte(content), &fileBody); err == nil && fileBody.FileKey != "" {
				if files == nil {
					fmt.Fprintf(sb, "%s[%s] %s: [file: %s]\n", indent, ts, senderName, fileBody.FileName)
					continue
				}
				// Forwarded file resources belong to the outer container, including
				// files reached through nested merge_forward messages.
				fileData, err := p.downloadResource(resourceMessageID, fileBody.FileKey, "file")
				if err != nil {
					slog.Error(p.tag()+": download merge_forward file failed", "error", err)
					sb.WriteString(fmt.Sprintf("%s[%s] %s: [file: %s - download failed]\n", indent, ts, senderName, fileBody.FileName))
				} else {
					mt := http.DetectContentType(fileData)
					*files = append(*files, core.FileAttachment{MimeType: mt, Data: fileData, FileName: fileBody.FileName})
					sb.WriteString(fmt.Sprintf("%s[%s] %s: [file: %s]\n", indent, ts, senderName, fileBody.FileName))
				}
			}

		case "merge_forward":
			sb.WriteString(fmt.Sprintf("%s[%s] %s: [forwarded messages]\n", indent, ts, senderName))
			p.formatMergeForwardTree(msgID, resourceMessageID, childrenMap, nameMap, sb, images, files, depth+1)

		default:
			if describesFeishuMessageType(msgType) {
				fmt.Fprintf(sb, "%s[%s] %s: %s\n", indent, ts, senderName, describeFeishuMessage(msgType, content))
			} else {
				fmt.Fprintf(sb, "%s[%s] %s: [%s message]\n", indent, ts, senderName, msgType)
			}
		}
	}
}

func (p *Platform) Reply(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: invalid reply context type %T", p.tag(), rctx)
	}

	msgType, msgBody := p.buildReplyContent(ctx, rc.chatID, content)

	if !p.shouldUseThreadOrReplyAPI(rc) {
		return p.sendNewMessageToChat(ctx, rc, msgType, msgBody)
	}
	return p.replyMessage(ctx, rc, msgType, msgBody)
}

// Send sends a message. When the original message ID is available, the message
// is sent as a reply (quoting the original) so the conversation stays threaded.
// Falls back to creating a standalone message when no message ID exists.
func (p *Platform) Send(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: invalid reply context type %T", p.tag(), rctx)
	}

	if p.shouldUseThreadOrReplyAPI(rc) {
		return p.Reply(ctx, rctx, content)
	}

	msgType, msgBody := p.buildReplyContent(ctx, rc.chatID, content)
	return p.sendNewMessageToChat(ctx, rc, msgType, msgBody)
}

// SendWithStatusFooter implements core.StatusFooterSender: send a reply with
// the body content followed by a small/dim status-footer block. Always uses
// the interactive card path so the footer can render with text_size:
// "notation". Falls back to plain Send when the footer is empty or the content
// contains a resolved @mention (Feishu only fires mention events for <at> tags
// inside MsgTypeText, not inside cards).
func (p *Platform) SendWithStatusFooter(ctx context.Context, rctx any, content, footer string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: invalid reply context type %T", p.tag(), rctx)
	}
	if cardJSON, ok := normalizeCardJSON(content); ok && p.useInteractiveCard {
		if p.shouldUseThreadOrReplyAPI(rc) {
			return p.replyMessage(ctx, rc, larkim.MsgTypeInteractive, cardJSON)
		}
		return p.sendNewMessageToChat(ctx, rc, larkim.MsgTypeInteractive, cardJSON)
	}
	// Resolve mentions first so we can detect whether a real @mention is
	content = p.resolveMentionsInContent(ctx, rc.chatID, content)
	if strings.TrimSpace(footer) == "" || hasResolvedMentionTag(content) {
		if strings.TrimSpace(footer) != "" {
			content += "\n\n" + footer
		}
		return p.Send(ctx, rctx, content)
	}
	processedBody := sanitizeMarkdownURLs(preprocessFeishuMarkdown(content))
	processedFooter := sanitizeMarkdownURLs(preprocessFeishuMarkdown(footer))
	cardJSON := buildCardJSONWithStatusFooter(processedBody, processedFooter)
	if p.shouldUseThreadOrReplyAPI(rc) {
		return p.replyMessage(ctx, rc, larkim.MsgTypeInteractive, cardJSON)
	}
	return p.sendNewMessageToChat(ctx, rc, larkim.MsgTypeInteractive, cardJSON)
}

func (p *Platform) SendImage(ctx context.Context, rctx any, img core.ImageAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: SendImage: invalid reply context type %T", p.tag(), rctx)
	}

	imageKey, err := p.uploadImageKey(ctx, img.Data)
	if err != nil {
		return err
	}
	imageContent, err := (&larkim.MessageImage{ImageKey: imageKey}).String()
	if err != nil {
		return fmt.Errorf("%s: build image message: %w", p.tag(), err)
	}

	return p.sendMediaMessage(ctx, rc, larkim.MsgTypeImage, imageContent)
}

func (p *Platform) uploadImageKey(ctx context.Context, data []byte) (string, error) {
	var uploadResp *larkim.CreateImageResp
	if err := p.withTransientRetry(ctx, "upload image", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "upload image", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			req := larkim.NewCreateImageReqBuilder().
				Body(larkim.NewCreateImageReqBodyBuilder().
					ImageType("message").
					Image(bytes.NewReader(data)).
					Build()).
				Build()
			var err error
			uploadResp, err = client.Im.Image.Create(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: upload image: %w", p.tag(), err)
			}
			if !uploadResp.Success() {
				return fmt.Errorf("%s: upload image code=%d msg=%s", p.tag(), uploadResp.Code, uploadResp.Msg)
			}
			return nil
		})
	}); err != nil {
		return "", err
	}
	if uploadResp.Data == nil || uploadResp.Data.ImageKey == nil {
		return "", fmt.Errorf("%s: upload image: no image_key returned", p.tag())
	}

	return *uploadResp.Data.ImageKey, nil
}

func (p *Platform) SendFile(ctx context.Context, rctx any, file core.FileAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: SendFile: invalid reply context type %T", p.tag(), rctx)
	}

	fileName := file.FileName
	if fileName == "" {
		fileName = "attachment"
	}
	fileType := detectFeishuFileType(file.MimeType, fileName)
	var uploadResp *larkim.CreateFileResp
	if err := p.withTransientRetry(ctx, "upload file", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "upload file", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			req := larkim.NewCreateFileReqBuilder().
				Body(larkim.NewCreateFileReqBodyBuilder().
					FileType(fileType).
					FileName(fileName).
					File(bytes.NewReader(file.Data)).
					Build()).
				Build()
			var err error
			uploadResp, err = client.Im.File.Create(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: upload file: %w", p.tag(), err)
			}
			if !uploadResp.Success() {
				return fmt.Errorf("%s: upload file code=%d msg=%s", p.tag(), uploadResp.Code, uploadResp.Msg)
			}
			return nil
		})
	}); err != nil {
		return err
	}
	if uploadResp.Data == nil || uploadResp.Data.FileKey == nil {
		return fmt.Errorf("%s: upload file: no file_key returned", p.tag())
	}

	msgType := detectFeishuFileMessageType(fileType)
	fileContent, err := buildFeishuFileMessageContent(msgType, *uploadResp.Data.FileKey)
	if err != nil {
		return fmt.Errorf("%s: build file message: %w", p.tag(), err)
	}

	return p.sendMediaMessage(ctx, rc, msgType, fileContent)
}

func (p *Platform) sendMediaMessage(ctx context.Context, rc replyContext, msgType, content string) error {
	if p.shouldUseThreadOrReplyAPI(rc) {
		return p.replyMessage(ctx, rc, msgType, content)
	}
	return p.createMessage(ctx, rc.chatID, rc.receiveIDType, msgType, content, "send media message")
}

func detectFeishuFileType(mimeType, fileName string) string {
	name := strings.ToLower(fileName)
	switch {
	case mimeType == "application/pdf" || strings.HasSuffix(name, ".pdf"):
		return larkim.CreateFileFileTypePdf
	case strings.HasSuffix(name, ".doc") || strings.HasSuffix(name, ".docx"):
		return larkim.CreateFileFileTypeDoc
	case strings.HasSuffix(name, ".xls") || strings.HasSuffix(name, ".xlsx") || strings.HasSuffix(name, ".csv"):
		return larkim.CreateFileFileTypeXls
	case strings.HasSuffix(name, ".ppt") || strings.HasSuffix(name, ".pptx"):
		return larkim.CreateFileFileTypePpt
	// Feishu's file API only has "mp4" as the video type. We map all common
	// video MIME types and extensions to FileTypeMp4 so the message renders
	// as a native video player bubble rather than a generic file download.
	// Actual playback compatibility (e.g. webm/mkv) depends on the Feishu
	// client platform; mp4 H.264 has the broadest support.
	case strings.HasPrefix(mimeType, "video/") ||
		strings.HasSuffix(name, ".mp4") || strings.HasSuffix(name, ".mov") ||
		strings.HasSuffix(name, ".avi") || strings.HasSuffix(name, ".m4v") ||
		strings.HasSuffix(name, ".mkv") || strings.HasSuffix(name, ".webm"):
		return larkim.CreateFileFileTypeMp4
	case mimeType == "audio/ogg" || mimeType == "audio/opus" || mimeType == "application/ogg" || strings.HasSuffix(name, ".ogg") || strings.HasSuffix(name, ".opus"):
		return larkim.CreateFileFileTypeOpus
	default:
		return larkim.CreateFileFileTypeStream
	}
}

func detectFeishuFileMessageType(fileType string) string {
	switch fileType {
	case larkim.CreateFileFileTypeOpus:
		return larkim.MsgTypeAudio
	case larkim.CreateFileFileTypeMp4:
		return larkim.MsgTypeMedia
	default:
		return larkim.MsgTypeFile
	}
}

func buildFeishuFileMessageContent(msgType, fileKey string) (string, error) {
	switch msgType {
	case larkim.MsgTypeAudio:
		return (&larkim.MessageAudio{FileKey: fileKey}).String()
	case larkim.MsgTypeMedia:
		return (&larkim.MessageMedia{FileKey: fileKey}).String()
	default:
		return (&larkim.MessageFile{FileKey: fileKey}).String()
	}
}

func (p *Platform) downloadImage(messageID, imageKey string) ([]byte, string, error) {
	// Issue #1741: large image bodies suffer the same code=234037 truncation
	// as files when fetched through the larkim SDK (which cannot set Range
	// headers). Route image downloads through the same chunked helper used
	// for files so a 20-MiB screenshot lands whole instead of being capped
	// at the SDK's ~2 MiB streaming ceiling.
	data, err := p.downloadResourceChunked(context.Background(), messageID, imageKey, "image")
	if err != nil {
		return nil, "", fmt.Errorf("%s: image download: %w", p.tag(), err)
	}

	mimeType := detectMimeType(data)
	slog.Debug(p.tag()+": downloaded image", "key", imageKey, "size", len(data), "mime", mimeType)
	return data, mimeType, nil
}

func (p *Platform) downloadResource(messageID, fileKey, resType string) ([]byte, error) {
	// Issue #1741: the larkim SDK issues a plain GET that Feishu truncates
	// with code=234037 for resources above ~2 MiB. downloadResourceChunked
	// bypasses the SDK, sends Range headers, and reassembles the bytes
	// client-side. All four existing call sites (audio body, file body,
	// merge_forward file, #1588 quoted file) flow through here unchanged.
	data, err := p.downloadResourceChunked(context.Background(), messageID, fileKey, resType)
	if err != nil {
		return nil, err
	}
	slog.Debug(p.tag()+": downloaded resource", "key", fileKey, "type", resType, "size", len(data))
	return data, nil
}

func detectMimeType(data []byte) string {
	if len(data) >= 8 {
		if data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' {
			return "image/png"
		}
		if data[0] == 0xFF && data[1] == 0xD8 {
			return "image/jpeg"
		}
		if string(data[:4]) == "GIF8" {
			return "image/gif"
		}
		if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
			return "image/webp"
		}
	}
	return "image/png"
}

func hasResolvedMentionTag(content string) bool {
	return strings.Contains(content, `<at user_id=`) || strings.Contains(content, `<at id=`)
}

func buildReplyContent(content string) (msgType string, body string) {
	// Feishu does not generate mention events for <at> tags in card/post
	// messages sent by bots. Force MsgTypeText when a real mention is present
	// (resolved to an <at user_id="..."> or <at id=...> tag) so Feishu
	// recognizes it and notifies the target bot. Checking the resolved tag
	// instead of a bare "@" avoids false positives on email addresses, URLs,
	// and escaped characters.
	hasMention := hasResolvedMentionTag(content)
	if !containsMarkdown(content) || hasMention {
		b, _ := json.Marshal(map[string]string{"text": content})
		return larkim.MsgTypeText, string(b)
	}
	// Card 2.0 lays out ordinary Markdown tables as rows or native table
	// components. Post md does not render overflow tables reliably.
	return larkim.MsgTypeInteractive, buildCardJSON(sanitizeMarkdownURLs(preprocessFeishuMarkdown(content)))
}

func (p *Platform) buildReplyContent(ctx context.Context, chatID, content string) (msgType string, body string) {
	if cardJSON, ok := normalizeCardJSON(content); ok && p.useInteractiveCard {
		return larkim.MsgTypeInteractive, cardJSON
	}
	return buildReplyContent(p.resolveMentionsInContent(ctx, chatID, content))
}

// hasComplexMarkdown detects code blocks or tables that require card rendering.
func hasComplexMarkdown(s string) bool {
	if strings.Contains(s, "```") {
		return true
	}
	// Table: line starting and ending with |
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) > 1 && trimmed[0] == '|' && trimmed[len(trimmed)-1] == '|' {
			return true
		}
	}
	return false
}

// maxCardTables is the Feishu interactive card limit for native table components.
// Row-based tables do not consume these slots.
const maxCardTables = 5

// preprocessFeishuMarkdown ensures code fences have a newline before them,
// which prevents rendering issues in Feishu card markdown.
// Tables, headings, blockquotes, etc. are rendered natively by the card markdown element.
func preprocessFeishuMarkdown(md string) string {
	// Ensure ``` has a newline before it (unless at start of text)
	var b strings.Builder
	b.Grow(len(md) + 32)
	for i := 0; i < len(md); i++ {
		if i > 0 && md[i] == '`' && i+2 < len(md) && md[i+1] == '`' && md[i+2] == '`' && md[i-1] != '\n' {
			b.WriteByte('\n')
		}
		b.WriteByte(md[i])
	}
	return b.String()
}

var markdownIndicators = []string{
	"```", "**", "~~", "`", "\n- ", "\n* ", "\n1. ", "\n# ", "---",
}

func containsMarkdown(s string) bool {
	for _, ind := range markdownIndicators {
		if strings.Contains(s, ind) {
			return true
		}
	}
	return false
}

// buildPostJSON converts markdown content to Feishu post (rich text) format.
func buildPostJSON(content string) string {
	lines := strings.Split(content, "\n")
	var postLines [][]map[string]any
	inCodeBlock := false
	var codeLines []string
	codeLang := ""

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)

		if strings.HasPrefix(trimmed, "```") {
			if !inCodeBlock {
				inCodeBlock = true
				codeLang = strings.TrimPrefix(trimmed, "```")
				codeLines = nil
			} else {
				inCodeBlock = false
				postLines = append(postLines, []map[string]any{{
					"tag":      "code_block",
					"language": codeLang,
					"text":     strings.Join(codeLines, "\n"),
				}})
			}
			continue
		}

		if inCodeBlock {
			codeLines = append(codeLines, line)
			continue
		}

		// Convert # headers to bold
		headerLine := line
		for level := 6; level >= 1; level-- {
			prefix := strings.Repeat("#", level) + " "
			if strings.HasPrefix(line, prefix) {
				headerLine = "**" + strings.TrimPrefix(line, prefix) + "**"
				break
			}
		}

		elements := parseInlineMarkdown(headerLine)
		if len(elements) > 0 {
			postLines = append(postLines, elements)
		} else {
			postLines = append(postLines, []map[string]any{{"tag": "text", "text": ""}})
		}
	}

	// Handle unclosed code block
	if inCodeBlock && len(codeLines) > 0 {
		postLines = append(postLines, []map[string]any{{
			"tag":      "code_block",
			"language": codeLang,
			"text":     strings.Join(codeLines, "\n"),
		}})
	}

	post := map[string]any{
		"zh_cn": map[string]any{
			"content": postLines,
		},
	}
	b, _ := json.Marshal(post)
	return string(b)
}

// isValidFeishuHref checks whether a URL is acceptable as a Feishu post href.
// Feishu rejects non-HTTP(S) URLs with "invalid href" (code 230001).
func isValidFeishuHref(u string) bool {
	return strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")
}

var mdLinkRe = regexp.MustCompile(`\[([^\]]*)\]\(([^)]+)\)`)

// sanitizeMarkdownURLs rewrites markdown links with non-HTTP(S) schemes
// to plain text, preventing Feishu API rejection (code 230001).
func sanitizeMarkdownURLs(md string) string {
	var b strings.Builder
	last := 0
	for _, loc := range mdLinkRe.FindAllStringSubmatchIndex(md, -1) {
		if len(loc) < 6 {
			continue
		}
		start, end := loc[0], loc[1]
		// `![alt](img_xxx)` is Feishu's native card-image syntax. The link
		// regex also matches the `[alt](...)` suffix, so image references must
		// be left alone for the card markdown sanitizer to handle.
		if start > 0 && md[start-1] == '!' {
			continue
		}
		b.WriteString(md[last:start])
		text := md[loc[2]:loc[3]]
		href := md[loc[4]:loc[5]]
		match := md[start:end]
		if isValidFeishuHref(href) {
			b.WriteString(match)
		} else {
			// Convert invalid-scheme link to "text (url)" plain text.
			b.WriteString(text + " (" + href + ")")
		}
		last = end
	}
	if last == 0 {
		return md
	}
	b.WriteString(md[last:])
	return b.String()
}

// parseInlineMarkdown parses a single line of markdown into Feishu post elements.
// Supports **bold** and `code` inline formatting.
func parseInlineMarkdown(line string) []map[string]any {
	type markerDef struct {
		pattern string
		tag     string
		style   string // for text elements with style
	}
	markers := []markerDef{
		{pattern: "**", tag: "text", style: "bold"},
		{pattern: "~~", tag: "text", style: "lineThrough"},
		{pattern: "`", tag: "text", style: "code"},
		{pattern: "*", tag: "text", style: "italic"},
	}

	var elements []map[string]any
	remaining := line

	for len(remaining) > 0 {
		// Check for link [text](url)
		linkIdx := strings.Index(remaining, "[")
		if linkIdx >= 0 {
			parenClose := -1
			bracketClose := strings.Index(remaining[linkIdx:], "](")
			if bracketClose >= 0 {
				bracketClose += linkIdx
				parenClose = strings.Index(remaining[bracketClose+2:], ")")
				if parenClose >= 0 {
					parenClose += bracketClose + 2
				}
			}
			if parenClose >= 0 {
				// Check if any marker comes before this link
				foundEarlierMarker := false
				for _, m := range markers {
					idx := strings.Index(remaining, m.pattern)
					if idx >= 0 && idx < linkIdx {
						foundEarlierMarker = true
						break
					}
				}
				if !foundEarlierMarker {
					linkText := remaining[linkIdx+1 : bracketClose]
					linkURL := remaining[bracketClose+2 : parenClose]
					if isValidFeishuHref(linkURL) {
						if linkIdx > 0 {
							elements = append(elements, map[string]any{"tag": "text", "text": remaining[:linkIdx]})
						}
						elements = append(elements, map[string]any{
							"tag":  "a",
							"text": linkText,
							"href": linkURL,
						})
						remaining = remaining[parenClose+1:]
						continue
					}
				}
			}
		}

		// Find the earliest formatting marker
		bestIdx := -1
		var bestMarker markerDef
		for _, m := range markers {
			idx := strings.Index(remaining, m.pattern)
			if idx < 0 {
				continue
			}
			// For single * marker, skip if it's actually ** (bold)
			if m.pattern == "*" && idx+1 < len(remaining) && remaining[idx+1] == '*' {
				idx = findSingleAsterisk(remaining)
				if idx < 0 {
					continue
				}
			}
			if bestIdx < 0 || idx < bestIdx {
				bestIdx = idx
				bestMarker = m
			}
		}

		if bestIdx < 0 {
			if remaining != "" {
				elements = append(elements, map[string]any{"tag": "text", "text": remaining})
			}
			break
		}

		if bestIdx > 0 {
			elements = append(elements, map[string]any{"tag": "text", "text": remaining[:bestIdx]})
		}
		remaining = remaining[bestIdx+len(bestMarker.pattern):]

		closeIdx := strings.Index(remaining, bestMarker.pattern)
		// For single *, make sure we don't match ** as close
		if bestMarker.pattern == "*" {
			closeIdx = findSingleAsterisk(remaining)
		}
		if closeIdx < 0 {
			elements = append(elements, map[string]any{"tag": "text", "text": bestMarker.pattern + remaining})
			remaining = ""
			break
		}

		inner := remaining[:closeIdx]
		remaining = remaining[closeIdx+len(bestMarker.pattern):]

		elements = append(elements, map[string]any{
			"tag":   bestMarker.tag,
			"text":  inner,
			"style": []string{bestMarker.style},
		})
	}

	return elements
}

// findSingleAsterisk finds the index of a single '*' not part of '**' in s.
func findSingleAsterisk(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '*' {
			if i+1 < len(s) && s[i+1] == '*' {
				i++ // skip **
				continue
			}
			return i
		}
	}
	return -1
}

// fetchBotOpenID retrieves the bot's open_id via the Feishu bot info API.
func (p *Platform) fetchBotOpenID() (string, error) {
	resp, err := p.client.Get(context.Background(),
		"/open-apis/bot/v3/info", nil, larkcore.AccessTokenTypeTenant)
	if err != nil {
		return "", fmt.Errorf("api call: %w", err)
	}
	var result struct {
		Code int `json:"code"`
		Bot  struct {
			OpenID string `json:"open_id"`
		} `json:"bot"`
	}
	if err := json.Unmarshal(resp.RawBody, &result); err != nil {
		return "", fmt.Errorf("parse response: %w", err)
	}
	if result.Code != 0 {
		return "", fmt.Errorf("api code=%d", result.Code)
	}
	return result.Bot.OpenID, nil
}

func isBotMentioned(mentions []*larkim.MentionEvent, botOpenID string) bool {
	for _, m := range mentions {
		if m.Id != nil && m.Id.OpenId != nil && *m.Id.OpenId == botOpenID {
			return true
		}
	}
	return false
}

// filterQuotedFilesForUser applies the two gating rules for issue #1560
// without downloading anything yet:
//  1. The triggering message must explicitly @-mention the bot. We never
//     pull quoted files for messages that quote a file but do not address
//     the bot — avoids silent background work on every chatter message
//     and bounds Feishu's high-frequency read path on the file-resource
//     API.
//  2. Each quoted file's Feishu sender must match the user who triggered
//     the current message. This is the privacy guard: even though the
//     reporter said "user A uploaded and user A re-quotes", the
//     implementation must refuse to forward a file uploaded by a different
//     group member. Sender ids come from Feishu's open_id (user) or
//     app_id (bot) — both are stable, comparable strings.
//
// Returns metadata for the surviving entries. The caller is then expected
// to call downloadQuotedFiles once to actually fetch the bytes, so that
// downloads happen strictly *after* both gates have been satisfied.
func (p *Platform) filterQuotedFilesForUser(metas []quotedFileMeta, mentions []*larkim.MentionEvent, userID string) []quotedFileMeta {
	if len(metas) == 0 || userID == "" {
		return nil
	}
	if !isBotMentioned(mentions, p.getBotOpenID()) {
		return nil
	}
	var kept []quotedFileMeta
	for _, m := range metas {
		if m.senderID == "" || m.senderID != userID {
			// Either the upstream sender is unknown (defensive — should not
			// happen for messages we successfully fetched) or it differs
			// from the current user. Either way we drop the file: same-user
			// is the explicit privacy default per the reporter's choice (a).
			slog.Debug(p.tag()+": dropping quoted file: same-user mismatch",
				"file_name", m.fileName,
				"file_sender", m.senderID,
				"current_user", userID,
			)
			continue
		}
		kept = append(kept, m)
	}
	return kept
}

// downloadQuotedFiles performs the actual on-demand downloads for each
// surviving quotedFileMeta entry. Each call hits Feishu's
// /open-apis/im/v1/messages/:message_id/resources/:file_key endpoint.
// We make one call per entry so a single failure cannot break the rest.
// Per the issue #1560 acceptance rules this function MUST be reached only
// after filterQuotedFilesForUser has approved each entry — otherwise the
// on-demand fetch guarantee is violated.
func (p *Platform) downloadQuotedFiles(ctx context.Context, metas []quotedFileMeta) []core.FileAttachment {
	if len(metas) == 0 {
		return nil
	}
	var out []core.FileAttachment
	for _, m := range metas {
		if m.fileKey == "" || m.messageID == "" {
			continue
		}
		data, err := p.downloadResource(m.messageID, m.fileKey, "file")
		if err != nil {
			slog.Warn(p.tag()+": download quoted file failed; skipping this entry",
				"error", err,
				"message_id", m.messageID,
				"file_key", m.fileKey,
				"file_name", m.fileName,
			)
			continue
		}
		out = append(out, core.FileAttachment{
			MimeType: http.DetectContentType(data),
			Data:     data,
			FileName: m.fileName,
		})
	}
	if len(out) > 0 {
		slog.Info(p.tag()+": downloaded quoted file(s) for same-user quote",
			"count", len(out),
			"requested", len(metas),
		)
	}
	return out
}

// isAttachmentMsgType reports whether a Feishu message type carries only an
// attachment payload (no free-form text the user could use to address another
// human). These are the message types we are willing to admit into an
// already-engaged thread without an explicit @bot mention.
func isAttachmentMsgType(msgType string) bool {
	switch msgType {
	case "image", "file", "audio", "media":
		return true
	}
	return false
}

// markThreadSessionActive records that a thread sessionKey has been engaged
// by an @bot message, enabling attachment-only follow-ups inside the thread.
// It reports whether this call activated the thread for the first time. It is
// a no-op when thread isolation is disabled or sessionKey is not a thread key.
func (p *Platform) markThreadSessionActive(sessionKey string) bool {
	if !p.threadIsolation || !isThreadSessionKey(sessionKey) {
		return false
	}
	_, loaded := p.activeThreadSessions.LoadOrStore(sessionKey, time.Now())
	if loaded {
		p.activeThreadSessions.Store(sessionKey, time.Now())
	}
	return !loaded
}

// claimThreadQuoteBootstrap records that the first quote bootstrap was claimed
// without granting attachment admission. The zero time is replaced by an actual
// engagement timestamp when a legacy-accepted message reaches the thread.
func (p *Platform) claimThreadQuoteBootstrap(sessionKey string) bool {
	_, loaded := p.activeThreadSessions.LoadOrStore(sessionKey, time.Time{})
	return !loaded
}

// isActiveThreadSession reports whether the given sessionKey corresponds to a
// thread that has previously been engaged by an @bot message. With
// attachment_wait = "mention" the engagement expires after attachment_wait_secs
// without an @bot message; otherwise it lasts for the process lifetime.
func (p *Platform) isActiveThreadSession(sessionKey string) bool {
	if !p.threadIsolation || !isThreadSessionKey(sessionKey) {
		return false
	}
	v, ok := p.activeThreadSessions.Load(sessionKey)
	if !ok {
		return false
	}
	if last, isTime := v.(time.Time); isTime {
		if last.IsZero() || (p.attachmentWaitMentionEnabled() && time.Since(last) > p.attachmentWaitWindow()) {
			return false
		}
	}
	return true
}

// stripMentions processes @mention placeholders (e.g. @_user_1) in text.
// The bot's own mention is removed; other user mentions are replaced with
// their display name so the agent can see who was referenced.
func stripMentions(text string, mentions []*larkim.MentionEvent, botOpenID string) string {
	if len(mentions) == 0 {
		return text
	}
	for _, m := range mentions {
		if m.Key == nil {
			continue
		}
		if botOpenID != "" && m.Id != nil && m.Id.OpenId != nil && *m.Id.OpenId == botOpenID {
			text = strings.ReplaceAll(text, *m.Key, "")
		} else if m.Name != nil && *m.Name != "" {
			text = strings.ReplaceAll(text, *m.Key, "@"+*m.Name)
		} else {
			text = strings.ReplaceAll(text, *m.Key, "")
		}
	}
	return strings.TrimSpace(text)
}

// threadRootID is the root of the thread msg is in, or "" outside threads.
// root_id names a thread only alongside thread_id: a plain reply in the main
// channel carries the root of the chain it quotes, yet the bot answers it in
// a new thread on the reply itself, and every later message there carries
// the reply's id as root_id. Taking the quoted root would put the first turn
// and the rest of that thread in two sessions.
func threadRootID(msg *larkim.EventMessage) string {
	if stringValue(msg.ThreadId) == "" {
		return ""
	}
	return stringValue(msg.RootId)
}

// TODO: Session-key derivation and reply-thread behavior are split across multiple code paths here.
// Should revisit thread/root handling without changing thread_isolation=false behavior.
func (p *Platform) makeSessionKey(msg *larkim.EventMessage, chatID, userID string) string {
	if p.threadIsolation && msg != nil && stringValue(msg.ChatType) == "group" {
		// A plain reply in the main channel is answered in a new thread
		// on the reply itself (reply_in_thread): it roots its own session.
		rootID := threadRootID(msg)
		if rootID == "" {
			rootID = stringValue(msg.MessageId)
		}
		if rootID != "" {
			return fmt.Sprintf("%s:%s:root:%s", p.tag(), chatID, rootID)
		}
	}
	if p.shareSessionInChannel {
		return fmt.Sprintf("%s:%s", p.tag(), chatID)
	}
	return fmt.Sprintf("%s:%s:%s", p.tag(), chatID, userID)
}

func (p *Platform) sessionKeyFromCardAction(chatID, userID string, value map[string]any) string {
	if value != nil {
		if sessionKey, _ := value["session_key"].(string); sessionKey != "" {
			return sessionKey
		}
	}
	if p.shareSessionInChannel {
		return fmt.Sprintf("%s:%s", p.tag(), chatID)
	}
	return fmt.Sprintf("%s:%s:%s", p.tag(), chatID, userID)
}

// requesterFromSessionKey extracts the requester identity segment from a
// per-user session key ({platform}:{chatID}:{openID}, makeSessionKey).
// Button values carry the requester's session key, so a click by anyone else
// must not dispatch into that session (a stranger's tap would otherwise answer
// the requester's AskUserQuestion or approve their permission prompt).
// Thread-root and shared-channel keys address a session with no single
// requester, so they report ok=false and stay ungated.
func requesterFromSessionKey(sessionKey string) (string, bool) {
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) != 3 {
		return "", false
	}
	id := parts[2]
	if i := strings.Index(id, ":"); i >= 0 {
		switch id[:i] {
		case "root", "thread":
			return "", false
		}
	}
	// Only open_id (ou_) and union_id (on_) segments are treated as an
	// identifiable requester. Any other shape (e.g. a tenant user_id) is left
	// ungated so a mixed ID space cannot reject the real requester.
	if !strings.HasPrefix(id, "ou_") && !strings.HasPrefix(id, "on_") {
		return "", false
	}
	return id, true
}

// rejectNonRequester returns a toast response when sessionKey belongs to a
// single requester who is not the current clicker, and nil when the click is
// allowed through (requester's own click, or a shared session).
func rejectNonRequester(sessionKey, clickerOpenID, toast string) *callback.CardActionTriggerResponse {
	owner, ok := requesterFromSessionKey(sessionKey)
	if !ok || owner == clickerOpenID {
		return nil
	}
	slog.Debug("feishu: card action by non-requester ignored", "clicker", clickerOpenID, "owner", owner)
	return &callback.CardActionTriggerResponse{
		Toast: &callback.Toast{
			Type:    "info",
			Content: toast,
		},
	}
}

// requesterOnlyFallback is used until the engine has provided a localizer.
const requesterOnlyFallback = "此卡片仅提问者本人可操作 / Only the requester can operate this card"

// askqStaleFallback is used until the engine has provided a localizer.
const askqStaleFallback = "这个问题已经回答过了或已失效 / That question was already answered or is no longer active"

// SetAskQuestionLiveCheck implements core.AskQuestionStateAware.
func (p *Platform) SetAskQuestionLiveCheck(c core.AskQuestionLiveCheck) {
	p.askqLiveCheck.Store(&c)
}

// SetLocalizer implements core.LocalizerAware.
func (p *Platform) SetLocalizer(l core.Localizer) {
	p.localizer.Store(&l)
}

// localize returns key in the engine's language, or fallback when no
// localizer has been set.
func (p *Platform) localize(key core.MsgKey, fallback string) string {
	if l := p.localizer.Load(); l != nil && *l != nil {
		if text := (*l)(key); text != "" {
			return text
		}
	}
	return fallback
}

func (p *Platform) shouldReplyInThread(rc replyContext) bool {
	if rc.messageID == "" {
		return false
	}
	return p.threadIsolation && isThreadSessionKey(rc.sessionKey)
}

// shouldUseThreadOrReplyAPI is true when we should call Im.Message.Reply (optionally with ReplyInThread).
func (p *Platform) shouldUseThreadOrReplyAPI(rc replyContext) bool {
	if rc.messageID == "" {
		return false
	}
	return !p.noReplyToTrigger
}

func (p *Platform) sendNewMessageToChat(ctx context.Context, rc replyContext, msgType, content string) error {
	if rc.chatID == "" {
		return fmt.Errorf("%s: chatID is empty, cannot send new message", p.tag())
	}
	return p.createMessage(ctx, rc.chatID, rc.receiveIDType, msgType, content, "send")
}

func (p *Platform) buildReplyMessageReqBody(rc replyContext, msgType, content string) *larkim.ReplyMessageReqBody {
	return p.buildReplyMessageReqBodyWithUUID(rc, msgType, content, "")
}

// buildReplyMessageReqBodyWithUUID builds a reply body carrying a Feishu
// idempotency key when idempotencyKey is non-empty. Feishu accepts the same
// Uuid at most once per hour, so a transport-level retry after a response we
// could not read does not post a second message when the first attempt already
// reached the chat.
func (p *Platform) buildReplyMessageReqBodyWithUUID(rc replyContext, msgType, content, idempotencyKey string) *larkim.ReplyMessageReqBody {
	body := larkim.NewReplyMessageReqBodyBuilder().
		MsgType(msgType).
		Content(content)
	if idempotencyKey != "" {
		body.Uuid(idempotencyKey)
	}
	if p.shouldReplyInThread(rc) {
		body.ReplyInThread(true)
	}
	return body.Build()
}

func (p *Platform) replyMessage(ctx context.Context, rc replyContext, msgType, content string) error {
	return p.replyMessageWithUUID(ctx, rc, msgType, content, "")
}

func (p *Platform) replyMessageWithUUID(ctx context.Context, rc replyContext, msgType, content, idempotencyKey string) error {
	requireConfirmation := idempotencyKey != ""
	// One idempotency key for every attempt of this send. Feishu dedupes on
	// Uuid, so a transient retry (or a caller re-send that reuses the same
	// logical send) does not post a duplicate when an earlier attempt already
	// delivered despite returning code=2200 "internal error".
	if !requireConfirmation {
		idempotencyKey = uuid.NewString()
	}
	req := larkim.NewReplyMessageReqBuilder().
		MessageId(rc.messageID).
		Body(p.buildReplyMessageReqBodyWithUUID(rc, msgType, content, idempotencyKey)).
		Build()
	return p.withTransientRetry(ctx, "reply", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "reply", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			resp, err := client.Im.Message.Reply(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: reply api call: %w", p.tag(), err)
			}
			if !resp.Success() {
				// Code 2200 is Feishu's "internal error" and may be returned
				// after the message was already delivered. Mark it so callers
				// do not treat the reply as safely un-sent and re-post it.
				if resp.Code == 2200 {
					return fmt.Errorf("%s: reply failed code=%d msg=%s: %w", p.tag(), resp.Code, resp.Msg, core.ErrMaybeDelivered)
				}
				return fmt.Errorf("%s: reply failed code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
			}
			if requireConfirmation && (resp.Data == nil || strings.TrimSpace(stringValue(resp.Data.MessageId)) == "") {
				return fmt.Errorf("%s: reply confirmation missing message_id", p.tag())
			}
			return nil
		})
	})
}

// createMessageReceiveIDType maps the reply context's receive ID type onto the
// Feishu CreateMessage ReceiveIdType enum. An empty or unknown value falls back
// to chat_id, which is what every non-bot-menu path uses.
func createMessageReceiveIDType(receiveIDType string) string {
	switch receiveIDType {
	case "open_id":
		return larkim.CreateMessageV1ReceiveIDTypeOpenId
	case "union_id":
		return larkim.CreateMessageV1ReceiveIDTypeUnionId
	default:
		return larkim.CreateMessageV1ReceiveIDTypeChatId
	}
}

func (p *Platform) createMessage(ctx context.Context, chatID, receiveIDType, msgType, content, op string) error {
	return p.createMessageWithUUID(ctx, chatID, receiveIDType, msgType, content, op, "")
}

func (p *Platform) createMessageWithUUID(ctx context.Context, chatID, receiveIDType, msgType, content, op, uuid string) error {
	body := larkim.NewCreateMessageReqBodyBuilder().ReceiveId(chatID).MsgType(msgType).Content(content)
	if uuid != "" {
		body.Uuid(uuid)
	}
	req := larkim.NewCreateMessageReqBuilder().
		ReceiveIdType(createMessageReceiveIDType(receiveIDType)).
		Body(body.Build()).
		Build()
	return p.withTransientRetry(ctx, op, func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, op, func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			resp, err := client.Im.Message.Create(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: %s api call: %w", p.tag(), op, err)
			}
			if !resp.Success() {
				return fmt.Errorf("%s: %s failed code=%d msg=%s", p.tag(), op, resp.Code, resp.Msg)
			}
			if uuid != "" && (resp.Data == nil || strings.TrimSpace(stringValue(resp.Data.MessageId)) == "") {
				return fmt.Errorf("%s: %s confirmation missing message_id", p.tag(), op)
			}
			return nil
		})
	})
}

func (p *Platform) withFreshTenantAccessTokenRetry(ctx context.Context, operation string, fn feishuRequestFunc) error {
	err := fn(p.client)
	if !isTenantAccessTokenInvalid(err) {
		return err
	}

	freshToken, refreshErr := p.fetchFreshTenantAccessToken(ctx)
	if refreshErr != nil {
		return fmt.Errorf("%s: %s failed after token refresh attempt: %w (original error: %v)", p.tag(), operation, refreshErr, err)
	}

	slog.Warn(p.tag()+": retrying request with fresh tenant access token", "operation", operation)
	return fn(p.replayAPIClient(), larkcore.WithTenantAccessToken(freshToken))
}

func (p *Platform) fetchFreshTenantAccessToken(ctx context.Context) (string, error) {
	resp, err := p.replayAPIClient().GetTenantAccessTokenBySelfBuiltApp(ctx, &larkcore.SelfBuiltTenantAccessTokenReq{
		AppID:     p.appID,
		AppSecret: p.appSecret,
	})
	if err != nil {
		return "", fmt.Errorf("%s: fetch tenant access token: %w", p.tag(), err)
	}
	if !resp.Success() {
		return "", fmt.Errorf("%s: fetch tenant access token code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
	}
	if strings.TrimSpace(resp.TenantAccessToken) == "" {
		return "", fmt.Errorf("%s: fetch tenant access token returned empty token", p.tag())
	}
	return resp.TenantAccessToken, nil
}

func (p *Platform) replayAPIClient() *lark.Client {
	p.replayClientMu.Lock()
	defer p.replayClientMu.Unlock()
	if p.replayClient == nil {
		p.replayClient = newFeishuReplayClient(p.appID, p.appSecret, p.domain)
	}
	return p.replayClient
}

// feishuRequestTimeout bounds every Feishu SDK HTTP request. Without it the
// SDK falls back to http.DefaultClient, whose zero timeout lets a stalled call
// block indefinitely.
const feishuRequestTimeout = 30 * time.Second

func feishuClientOptions(domain string) []lark.ClientOptionFunc {
	opts := []lark.ClientOptionFunc{lark.WithReqTimeout(feishuRequestTimeout)}
	if domain != "" && domain != lark.FeishuBaseUrl {
		opts = append(opts, lark.WithOpenBaseUrl(domain))
	}
	return opts
}

func newFeishuReplayClientOptions(domain string) []lark.ClientOptionFunc {
	return append([]lark.ClientOptionFunc{lark.WithEnableTokenCache(false)}, feishuClientOptions(domain)...)
}

func newFeishuReplayClient(appID, appSecret, domain string) *lark.Client {
	return lark.NewClient(appID, appSecret, newFeishuReplayClientOptions(domain)...)
}

func isTenantAccessTokenInvalid(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "99991663") || strings.Contains(msg, "invalid access token")
}

// Transient retry settings for network-level failures. Declared as var (not
// const) so tests can shrink the retry window; production callers never
// touch them after init.
var (
	maxTransientRetries    = 3
	transientRetryInitial  = 500 * time.Millisecond
	transientRetryMaxDelay = 5 * time.Second
)

// isTransientError returns true for retryable network failures and internal
// errors from idempotent card updates.
func isTransientError(err error) bool {
	if err == nil {
		return false
	}
	var cardErr *feishuCardAPIError
	if errors.As(err, &cardErr) && cardErr.Code == 2200 {
		return true
	}
	// Typed syscall checks — more robust than string matching.
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	// net.Error covers timeouts and temporary errors from the stdlib.
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// EOF usually means the server closed the connection mid-response.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// Unwrapped string checks for common transient symptoms that may
	// appear in wrapped Feishu SDK errors.
	msg := err.Error()
	for _, substr := range []string{
		"connection reset by peer",
		"broken pipe",
		"i/o timeout",
		"TLS handshake timeout",
		"server misbehaving",
		"connection refused",
	} {
		if strings.Contains(msg, substr) {
			return true
		}
	}
	return false
}

// withTransientRetry wraps an operation with exponential-backoff retry on
// transient network errors. Non-transient errors are returned immediately.
// Jitter (up to +25% of delay) is added to prevent thundering-herd retries.
func (p *Platform) withTransientRetry(ctx context.Context, operation string, fn func() error) error {
	var lastErr error
	delay := transientRetryInitial
	for attempt := 0; attempt <= maxTransientRetries; attempt++ {
		lastErr = fn()
		if lastErr == nil {
			if attempt > 0 {
				slog.Info(p.tag()+": transient retry succeeded",
					"operation", operation,
					"attempt", attempt+1,
				)
			}
			return nil
		}
		if !isTransientError(lastErr) {
			return lastErr
		}
		if attempt == maxTransientRetries {
			break
		}
		// Add jitter: up to +25% of delay to spread out concurrent retries.
		jitter := time.Duration(rand.Int64N(int64(delay / 4)))
		actualDelay := delay + jitter
		slog.Warn(p.tag()+": transient error, retrying",
			"operation", operation,
			"attempt", attempt+1,
			"max_retries", maxTransientRetries,
			"delay", actualDelay,
			"error", lastErr,
		)
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %s retry cancelled: %w (last error: %v)", p.tag(), operation, ctx.Err(), lastErr)
		case <-time.After(actualDelay):
		}
		delay = min(delay*2, transientRetryMaxDelay)
	}
	return fmt.Errorf("%s failed after %d retries: %w", operation, maxTransientRetries, lastErr)
}

// ── Issue #1618: fail-closed + supervised retry for bot open_id ──
//
// When the Feishu/Lark bot-info API call fails at startup (transient
// proxy/VPN/DNS outage, server hiccup, etc.), the bot's open_id stays
// unknown. The previous behaviour read this as "group mention filter
// off", so the bot would reply to every group message for the rest of
// the process lifetime — a 3h10m window in the user's incident where
// the bot suddenly became a loud responder with no way for operators
// to notice. The functions below:
//
//   - wrap the initial fetch in transient retry so most startup
//     failures self-heal before we degrade,
//   - mark the filter as "degraded" (rather than "off") when the
//     retry budget is exhausted, with timestamp + last error captured
//     for /status surface,
//   - start a background supervisor that retries every
//     groupFilterRetryInterval until success or process shutdown so
//     transient outages self-heal without a restart,
//   - and keep group-message handling fail-closed (drop, do not
//     answer) while degraded.

const groupFilterRetryInterval = 5 * time.Minute

// bgCtxForStartup returns a fresh background context for the initial
// bot-open_id retry burst. We deliberately do not tie it to p.cancel:
// the cancel is only set later in startWebSocketMode / startWebhookMode,
// and we want the retry to start even before that wiring is in place.
func (p *Platform) bgCtxForStartup() context.Context {
	return context.Background()
}

// fetchBotOpenIDWithRetry wraps the bot-info API call with the
// platform's standard transient retry loop. Returns the open_id on
// success, or the final error if every retry failed.
func (p *Platform) fetchBotOpenIDWithRetry(ctx context.Context) (string, error) {
	var openID string
	err := p.withTransientRetry(ctx, "fetchBotOpenID", func() error {
		id, err := p.fetchBotOpenID()
		if err != nil {
			return err
		}
		openID = id
		return nil
	})
	return openID, err
}

// markGroupFilterDegraded records that bot open_id discovery failed
// and the group mention filter must fail closed. Caller must hold p.mu
// OR be the only writer to these fields; in practice Start() is the
// sole caller at startup and the supervisor is the sole caller later.
func (p *Platform) markGroupFilterDegraded(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.groupFilterDegraded = true
	p.groupFilterDegradedAt = time.Now()
	p.groupFilterDegradedErr = err.Error()
}

// clearGroupFilterDegraded records a successful recovery.
func (p *Platform) clearGroupFilterDegraded() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.groupFilterDegraded = false
	p.groupFilterDegradedErr = ""
}

// groupFilterStatus is a read-only snapshot of the degraded state,
// safe to expose to /status and the management API without holding
// p.mu for long.
type groupFilterStatus struct {
	Degraded    bool      `json:"degraded"`
	Since       time.Time `json:"since,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	RecoveredAt time.Time `json:"recovered_at,omitempty"`
}

// snapshotGroupFilter returns a copy of the current degraded state.
func (p *Platform) snapshotGroupFilter() groupFilterStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st := groupFilterStatus{Degraded: p.groupFilterDegraded}
	if p.groupFilterDegraded {
		st.Since = p.groupFilterDegradedAt
		st.LastError = p.groupFilterDegradedErr
	}
	return st
}

// startGroupFilterSupervisor launches a background goroutine that
// retries the bot-info API every groupFilterRetryInterval until the
// open_id resolves (or the process stops). On success, it populates
// p.botOpenID and clears the degraded flag so the group mention filter
// resumes normal operation without a restart.
func (p *Platform) startGroupFilterSupervisor() {
	p.mu.Lock()
	if p.groupFilterRetryStop != nil {
		// already running; do not double-start.
		p.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	p.groupFilterRetryStop = stop
	p.groupFilterRetryCancel = cancel
	p.mu.Unlock()

	go func() {
		ticker := time.NewTicker(groupFilterRetryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				id, err := p.fetchBotOpenIDWithRetry(ctx)
				if err != nil {
					p.mu.RLock()
					stale := p.groupFilterDegraded
					p.mu.RUnlock()
					if stale {
						slog.Error(p.platformName+": bot open_id still unresolved; group filter remains degraded",
							"error", err,
							"interval", groupFilterRetryInterval,
						)
					}
					continue
				}
				p.mu.Lock()
				p.botOpenID = id
				p.groupFilterDegraded = false
				p.groupFilterDegradedErr = ""
				p.mu.Unlock()
				slog.Info(p.platformName+": bot open_id recovered via supervisor; group filter restored",
					"open_id", id,
				)
				// We only need one successful recovery before idling;
				// the next Stop() will tear us down. If a *future*
				// regression invalidates botOpenID (it can't in the
				// current model since the value is immutable), this
				// goroutine simply keeps running and re-checking.
				return
			}
		}
	}()
}

// stopGroupFilterSupervisor signals the background supervisor to exit.
// Safe to call even if it was never started.
func (p *Platform) stopGroupFilterSupervisor() {
	p.mu.Lock()
	cancel := p.groupFilterRetryCancel
	stop := p.groupFilterRetryStop
	p.groupFilterRetryCancel = nil
	p.groupFilterRetryStop = nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if stop != nil {
		close(stop)
	}
}

// PlatformHealth implements the optional core.PlatformHealth
// interface so /status, cc-connect doctor, and the management API can
// surface degraded state to operators. Issue #1618.
func (p *Platform) PlatformHealth() core.PlatformHealthInfo {
	st := p.snapshotGroupFilter()
	info := core.PlatformHealthInfo{
		Name:      p.Name(),
		Connected: true,
	}
	if st.Degraded {
		info.Connected = false
		info.Degraded = true
		info.DegradedReason = fmt.Sprintf("bot open_id unknown: %s", st.LastError)
		info.DegradedSince = st.Since
	}
	return info
}

// IsGroupFilterDegraded reports whether the group mention filter is
// currently in the fail-closed "degraded" state. Exposed for tests and
// downstream tooling that needs the raw flag without copying the
// PlatformHealthInfo plumbing.
func (p *Platform) IsGroupFilterDegraded() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.groupFilterDegraded
}

func stringValue(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (p *Platform) ReconstructReplyCtx(sessionKey string) (any, error) {
	// {platformName}:{chatID}:{userID}
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) < 2 || parts[0] != p.platformName {
		return nil, fmt.Errorf("%s: invalid session key %q", p.tag(), sessionKey)
	}
	rc := replyContext{chatID: parts[1], sessionKey: sessionKey}
	if strings.HasPrefix(parts[1], "ou_") {
		rc.receiveIDType = "open_id"
	} else if strings.HasPrefix(parts[1], "on_") {
		rc.receiveIDType = "union_id"
	}
	if len(parts) == 3 {
		if rootID, ok := parseThreadRootID(parts[2]); ok {
			rc.messageID = rootID
		}
	}
	return rc, nil
}

// RelayGroupVisibilityKey implements core.RelayGroupVisibilityTarget for
// feishu.  When the caller session key targets a feishu thread (its
// third colon-separated segment carries a non-empty "root:" or
// "thread:" prefix produced by makeSessionKey), the visibility echo
// gets routed back into that thread; otherwise the platform returns
// ("", false) so core falls back to the channel-level ":relay" default.
func (p *Platform) RelayGroupVisibilityKey(callerSessionKey string) (string, bool) {
	parts := strings.SplitN(callerSessionKey, ":", 3)
	if len(parts) < 3 || parts[0] != "feishu" {
		return "", false
	}
	chatID := parts[1]
	third := parts[2]
	for _, pfx := range []string{"root:", "thread:"} {
		if after, ok := strings.CutPrefix(third, pfx); ok && after != "" {
			return "feishu:" + chatID + ":" + third, true
		}
	}
	return "", false
}

func parseThreadRootID(sessionTail string) (string, bool) {
	for _, prefix := range []string{"root:", "thread:"} {
		if strings.HasPrefix(sessionTail, prefix) {
			rootID := strings.TrimPrefix(sessionTail, prefix)
			if rootID != "" {
				return rootID, true
			}
			return "", false
		}
	}
	return "", false
}

func isThreadSessionKey(sessionKey string) bool {
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) != 3 {
		return false
	}
	_, ok := parseThreadRootID(parts[2])
	return ok
}

// ChannelKeyFromSessionKey implements core.ChannelScopedSessionKey.
//
// With thread_isolation enabled, makeSessionKey (feishu.go:4099) encodes an
// isolated thread — a topic, or a group-chat thread — as
// "feishu:<chatID>:root:<rootID>", while workspace bindings are keyed
// "feishu:<chatID>:topic:<rootID>" (populateWorkspaceChannelKeys,
// feishu.go:1270). Core's generic parse keeps only the chat ID, which would
// collapse every thread in a chat onto one binding, so the layout is declared
// here instead of being hardcoded in core.
//
// The returned value omits the platform name; core prepends it.
func (p *Platform) ChannelKeyFromSessionKey(sessionKey string) (string, bool) {
	if !p.threadIsolation {
		return "", false
	}
	// Four segments: <platform>:<chatID>:root|thread:<rootID>.
	parts := strings.SplitN(sessionKey, ":", 4)
	if len(parts) != 4 || parts[0] != p.platformName || parts[1] == "" {
		return "", false
	}
	rootID, ok := parseThreadRootID(parts[2] + ":" + parts[3])
	if !ok {
		return "", false
	}
	return parts[1] + ":topic:" + rootID, true
}

// feishuPreviewHandle stores the message ID for an editable preview message.
// Card 2.0 path needs mu/status/lastContent to let SetPreviewStatus patch
// the header color without re-rendering the whole card.
//
// Card 2.0 + cardkit-v1 streaming text path additionally needs cardID and a
// monotonically increasing sequence counter. cardID is empty when the
// preview was created via the legacy inline-card-JSON path (Create Card
// Entity failed → fallback), in which case streamRichCardText must NOT be
// called and the engine falls back to full-card Patch via UpdateMessage.
type feishuPreviewHandle struct {
	mu          sync.Mutex
	messageID   string
	chatID      string
	cardID      string // cardkit-v1 entity id (empty = no streaming text path)
	sequence    int    // cardkit-v1 streaming text monotonic counter (++ before use; first call = 1)
	status      core.CardStatus
	lastContent string
	// progress is what a progress card sent as a card entity shows, so a
	// refresh updates it in place (progress_card_entity.go); nil otherwise.
	progressMu sync.Mutex
	progress   *progressCardModel
}

// buildCardJSON builds a Feishu interactive card JSON string with a markdown element.
// Uses schema 2.0 which supports code blocks, tables, and inline formatting.
// Card font is inherently smaller than Post/Text — this is a Feishu platform limitation.
func buildCardJSON(content string) string {
	content = prepareCardMarkdown(content)
	return marshalReplyCard(buildCardBodyElements(content), func(body []map[string]any) []map[string]any {
		return body
	}, content)
}

// marshalReplyCard builds a full-width reply card from the body elements and
// what follows them. If drawing the tables as rows makes the card too large,
// the body falls back to one markdown element with native tables.
func marshalReplyCard(body []map[string]any, withTail func([]map[string]any) []map[string]any, content string) string {
	marshal := func(body []map[string]any) []byte {
		b, _ := json.Marshal(map[string]any{
			"schema": "2.0",
			"config": map[string]any{"width_mode": "fill"},
			"body":   map[string]any{"elements": withTail(body)},
		})
		return b
	}
	b := marshal(body)
	transformed := len(body) != 1 || body[0]["tag"] != "markdown"
	if len(b) > maxRichCardJSONBytes && transformed {
		b = marshal([]map[string]any{{"tag": "markdown", "content": sanitizeCardMarkdownForCard(content)}})
	}
	return string(b)
}

// buildCardJSONWithStatusFooter builds an interactive card with a body
// markdown element followed by a small/dim status-footer markdown element
// (Lark `text_size: "notation"`). Empty footer falls through to buildCardJSON.
func buildCardJSONWithStatusFooter(content, footer string) string {
	if strings.TrimSpace(footer) == "" {
		return buildCardJSON(content)
	}
	content = prepareCardMarkdown(content)
	footer = sanitizeCardMarkdownForCard(footer)
	return marshalReplyCard(buildCardBodyElements(content), func(body []map[string]any) []map[string]any {
		return append(body,
			map[string]any{"tag": "hr"},
			map[string]any{
				"tag":       "markdown",
				"content":   footer,
				"text_size": "notation",
			})
	}, content)
}

func isZhLikeProgressLang(lang string) bool {
	l := strings.ToLower(strings.TrimSpace(lang))
	return strings.HasPrefix(l, "zh")
}

func progressAgentLabel(agent string) string {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return "Agent"
	}
	return agent
}

func progressStateMeta(state core.ProgressCardState, lang string, agent string) (title string, template string, footer string) {
	zh := isZhLikeProgressLang(lang)
	switch state {
	case core.ProgressCardStateCompleted:
		if zh {
			return fmt.Sprintf("%s · 已完成", agent), "green", "本过程卡片已停止更新，完整答复见下一条消息。"
		}
		return fmt.Sprintf("%s · Completed", agent), "green", "This progress card is no longer updating. Full response is in the next message."
	case core.ProgressCardStateFailed:
		if zh {
			return fmt.Sprintf("%s · 失败", agent), "red", "本过程卡片已停止更新（失败），完整错误说明见下一条消息。"
		}
		return fmt.Sprintf("%s · Failed", agent), "red", "This progress card has stopped (failed). See the next message for details."
	default:
		if zh {
			return fmt.Sprintf("%s · 进行中", agent), "blue", ""
		}
		return fmt.Sprintf("%s · Running", agent), "blue", ""
	}
}

func progressKindLabel(kind core.ProgressCardEntryKind, lang string) string {
	zh := isZhLikeProgressLang(lang)
	switch kind {
	case core.ProgressEntryThinking:
		if zh {
			return "思考"
		}
		return "Thinking"
	case core.ProgressEntryToolUse:
		if zh {
			return "工具调用"
		}
		return "Tool"
	case core.ProgressEntryToolResult:
		if zh {
			return "工具结果"
		}
		return "Result"
	case core.ProgressEntryError:
		if zh {
			return "错误"
		}
		return "Error"
	default:
		if zh {
			return "更新"
		}
		return "Update"
	}
}

func normalizeProgressItems(payload *core.ProgressCardPayload) []core.ProgressCardEntry {
	if payload == nil {
		return nil
	}
	if len(payload.Items) > 0 {
		return payload.Items
	}
	out := make([]core.ProgressCardEntry, 0, len(payload.Entries))
	for _, entry := range payload.Entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kind := core.ProgressEntryInfo
		switch {
		case strings.HasPrefix(entry, "💭"):
			kind = core.ProgressEntryThinking
		case strings.HasPrefix(entry, "🔧"), strings.Contains(entry, "**Tool #"):
			kind = core.ProgressEntryToolUse
		case strings.HasPrefix(entry, "🧾"):
			kind = core.ProgressEntryToolResult
		case strings.HasPrefix(entry, "❌"):
			kind = core.ProgressEntryError
		}
		out = append(out, core.ProgressCardEntry{Kind: kind, Text: entry})
	}
	return out
}

func inlineCodeText(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "`", "'")
}

func isBashToolName(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "bash", "shell", "run_shell_command":
		return true
	default:
		return false
	}
}

func isTodoWriteToolName(toolName string) bool {
	return strings.EqualFold(strings.TrimSpace(toolName), "todowrite")
}

// todoItem represents a single todo item from TodoWrite tool input.
type todoItem struct {
	ActiveForm string `json:"activeForm"`
	Content    string `json:"content"`
	Status     string `json:"status"`
}

// todoWriteInput represents the TodoWrite tool input structure.
type todoWriteInput struct {
	Todos []todoItem `json:"todos"`
}

// formatTodoWriteInput formats TodoWrite JSON input into a readable markdown list.
// Returns empty string if parsing fails or input is invalid.
func formatTodoWriteInput(text string, lang string) string {
	var input todoWriteInput
	if err := json.Unmarshal([]byte(text), &input); err != nil {
		return "" // Fall back to default formatting
	}
	if len(input.Todos) == 0 {
		return ""
	}

	var sb strings.Builder
	for _, todo := range input.Todos {
		var icon string
		switch strings.ToLower(strings.TrimSpace(todo.Status)) {
		case "completed":
			icon = "✅"
		case "in_progress":
			icon = "🔄"
		case "pending":
			icon = "⏳"
		default:
			icon = "•"
		}

		content := strings.TrimSpace(todo.Content)
		if content == "" {
			continue
		}

		// Escape markdown special characters
		content = strings.ReplaceAll(content, "`", "'")

		sb.WriteString(icon)
		sb.WriteString(" ")
		sb.WriteString(content)

		activeForm := strings.TrimSpace(todo.ActiveForm)
		if activeForm != "" && activeForm != content {
			sb.WriteString(" _(")
			sb.WriteString(strings.ReplaceAll(activeForm, "`", "'"))
			sb.WriteString(")_")
		}
		sb.WriteString("\n")
	}

	return strings.TrimSuffix(sb.String(), "\n")
}

func formatProgressToolInput(toolName, text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}

	// Special handling for TodoWrite tool - format JSON as readable list
	if isTodoWriteToolName(toolName) {
		if formatted := formatTodoWriteInput(text, ""); formatted != "" {
			return formatted
		}
		// JSON parsing failed or empty todos - show raw input as text block
		return fmt.Sprintf("```text\n%s\n```", text)
	}

	text = preprocessFeishuMarkdown(sanitizeMarkdownURLs(text))
	if strings.Contains(text, "```") {
		return text
	}
	if isBashToolName(toolName) {
		return fmt.Sprintf("```bash\n%s\n```", text)
	}
	if strings.Contains(text, "\n") || len(text) > 180 {
		return fmt.Sprintf("```text\n%s\n```", text)
	}
	return fmt.Sprintf("`%s`", inlineCodeText(text))
}

func formatProgressToolResult(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	text = preprocessFeishuMarkdown(sanitizeMarkdownURLs(text))
	if strings.Contains(text, "```") {
		return text
	}
	if strings.Contains(text, "\n") || len(text) > 220 {
		return fmt.Sprintf("```\n%s\n```", text)
	}
	return text
}

func progressNoOutputText(lang string) string {
	if isZhLikeProgressLang(lang) {
		return "无输出"
	}
	return "No output"
}

func progressResultDot(item core.ProgressCardEntry) string {
	if item.Success != nil {
		if *item.Success {
			return "🟢"
		}
		return "🔴"
	}
	if item.ExitCode != nil {
		if *item.ExitCode == 0 {
			return "🟢"
		}
		return "🔴"
	}
	if strings.EqualFold(strings.TrimSpace(item.Status), "completed") || strings.EqualFold(strings.TrimSpace(item.Status), "success") || strings.EqualFold(strings.TrimSpace(item.Status), "succeeded") || strings.EqualFold(strings.TrimSpace(item.Status), "ok") {
		return "🟢"
	}
	if strings.EqualFold(strings.TrimSpace(item.Status), "failed") || strings.EqualFold(strings.TrimSpace(item.Status), "error") {
		return "🔴"
	}
	return "⚪"
}

func progressToolElement(iconToken string, content string) map[string]any {
	elem := map[string]any{
		"tag": "div",
		"text": map[string]any{
			"tag":     "lark_md",
			"content": content,
		},
	}
	if iconToken != "" {
		elem["icon"] = map[string]any{"tag": "standard_icon", "token": iconToken}
	}
	return elem
}

func renderProgressEntryElement(item core.ProgressCardEntry, lang string) map[string]any {
	text := strings.TrimSpace(item.Text)
	if text == "" {
		text = " "
	}
	switch item.Kind {
	case core.ProgressEntryThinking:
		return map[string]any{
			"tag":  "div",
			"icon": map[string]any{"tag": "standard_icon", "token": reasoningToolIcon},
			"text": map[string]any{
				"tag":        "plain_text",
				"content":    "💭 " + inlineCodeText(text),
				"text_size":  "notation",
				"text_color": "grey",
			},
		}
	case core.ProgressEntryToolUse:
		toolName := strings.TrimSpace(item.Tool)
		if toolName == "" {
			toolName = "Tool"
		}
		display := buildToolDisplay(toolName, text)
		content := fmt.Sprintf("<text_tag color='blue'>%s</text_tag> **%s**", progressKindLabel(item.Kind, lang), inlineCodeText(display.Title))
		if body := formatProgressToolInput(toolName, display.Detail); body != "" {
			content += "\n" + body
		}
		return progressToolElement(display.IconToken, content)
	case core.ProgressEntryToolResult:
		toolName := strings.TrimSpace(item.Tool)
		display := buildToolDisplay(toolName, "")
		content := fmt.Sprintf("<text_tag color='turquoise'>%s</text_tag> **%s**", progressKindLabel(item.Kind, lang), inlineCodeText(display.Title))
		dot := progressResultDot(item)
		meta := dot
		if item.ExitCode != nil {
			meta += fmt.Sprintf(" exit code: `%d`", *item.ExitCode)
		}
		content += "\n" + meta
		if body := formatProgressToolResult(sanitizeToolDetail(toolSanitizerGeneric, item.Text)); body != "" {
			content += "\n" + body
		} else {
			content += "\n_" + progressNoOutputText(lang) + "_"
		}
		return progressToolElement(display.IconToken, content)
	case core.ProgressEntryError:
		content := fmt.Sprintf("<text_tag color='red'>%s</text_tag>\n%s", progressKindLabel(item.Kind, lang), sanitizeCardMarkdownForCard(text))
		return map[string]any{
			"tag":     "markdown",
			"content": content,
		}
	default:
		return map[string]any{
			"tag":     "markdown",
			"content": sanitizeCardMarkdownForCard(text),
		}
	}
}

func splitProgressItemsByLane(items []core.ProgressCardEntry) (reasoning []core.ProgressCardEntry, tools []core.ProgressCardEntry, others []core.ProgressCardEntry) {
	for _, item := range items {
		switch item.Kind {
		case core.ProgressEntryThinking:
			reasoning = append(reasoning, item)
		case core.ProgressEntryToolUse, core.ProgressEntryToolResult:
			tools = append(tools, item)
		default:
			others = append(others, item)
		}
	}
	return reasoning, tools, others
}

func progressPanelTitle(label string, count int, lang string) string {
	if isZhLikeProgressLang(lang) {
		switch label {
		case "Reasoning":
			label = "思考"
		case "Tools":
			label = "工具"
		case "Updates":
			label = "更新"
		}
	}
	if count > 0 {
		return fmt.Sprintf("%s (%d)", label, count)
	}
	return label
}

func buildProgressPanelElements(items []core.ProgressCardEntry, lang string) []map[string]any {
	elements := make([]map[string]any, 0, len(items))
	for _, item := range items {
		elements = append(elements, renderProgressEntryElement(item, lang))
	}
	return elements
}

func buildProgressCardJSONFromPayload(payload *core.ProgressCardPayload) string {
	if len(normalizeProgressItems(payload)) == 0 {
		return buildCardJSON(" ")
	}
	_, cardJSON := newProgressCard(payload)
	return cardJSON
}

func buildPreviewCardJSON(content string) string {
	if payload, ok := core.ParseProgressCardPayload(content); ok {
		return buildProgressCardJSONFromPayload(payload)
	}
	if isIncompleteJSONObject(content) {
		return buildCardJSON(" ")
	}
	return buildCardJSON(sanitizeMarkdownURLs(content))
}

// SendPreviewStart sends a new card message and returns a handle for subsequent edits.
// Using card (interactive) type for both preview and final message so updates
// are in-place without needing to delete and resend.
//
// Card 2.0 + cardkit-v1 path (when content is a rich card JSON): runs a
// two-step flow that captures a card_id usable for streaming text updates:
//
//  1. POST /open-apis/cardkit/v1/cards with {type:"card_json", data:<cardJSON>}
//     → returns card_id (numeric string, 14-day TTL).
//  2. Im.Message.Create with content {"type":"card","data":{"card_id":"..."}}
//     → returns message_id; both ids are stored on feishuPreviewHandle.
//
// If step (1) fails, we fall back to the inline-card-JSON path. The handle's
// cardID stays empty in that case and the engine routes EventText through the
// full-card Patch path (= original #657 behavior, no typewriter).
func (p *Platform) SendPreviewStart(ctx context.Context, rctx any, content string) (any, error) {
	if !p.useInteractiveCard {
		return nil, core.ErrNotSupported
	}

	rc, ok := rctx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("%s: invalid reply context type %T", p.tag(), rctx)
	}

	chatID := rc.chatID
	if chatID == "" {
		return nil, fmt.Errorf("%s: chatID is empty", p.tag())
	}

	// Card 2.0 path: engine passes a pre-built rich card JSON; pass it through.
	var cardJSON string
	var sendContent string // what goes into the Im.Message.Create / Reply content field
	var cardID string      // cardkit-v1 entity id (empty = no streaming text path)
	var progress *progressCardModel
	if normalized, ok := normalizeCardJSON(content); ok {
		cardJSON = normalized
		// Try cardkit-v1 two-step flow regardless of Reply vs Create. Both
		// Im.Message.Reply and Im.Message.Create accept the {type:card,data:{card_id}}
		// content schema (verified by direct API call); skipping Reply mode would
		// disable cardkit-v1 streaming on every @-mention turn (the dominant case).
		if id, err := p.createCardEntity(ctx, cardJSON); err == nil {
			cardID = id
			sendContent = fmt.Sprintf(`{"type":"card","data":{"card_id":"%s"}}`, id)
		} else {
			slog.Info(p.tag()+": create card entity failed, falling back to inline card JSON",
				"error", err)
			sendContent = cardJSON
		}
	} else if payload, ok := core.ParseProgressCardPayload(content); ok && len(normalizeProgressItems(payload)) > 0 {
		// Sent as a card entity so refreshes update it in place and keep the
		// panels the reader opened (progress_card_entity.go).
		progress, cardJSON = newProgressCard(payload)
		if id, err := p.createCardEntity(ctx, cardJSON); err == nil {
			cardID = id
			sendContent = fmt.Sprintf(`{"type":"card","data":{"card_id":"%s"}}`, id)
		} else {
			slog.Info(p.tag()+": create progress card entity failed, falling back to inline card JSON",
				"error", err)
			progress = nil
			sendContent = cardJSON
		}
	} else {
		cardJSON = buildPreviewCardJSON(content)
		sendContent = cardJSON
	}

	var msgID string
	if p.shouldUseThreadOrReplyAPI(rc) {
		req := larkim.NewReplyMessageReqBuilder().
			MessageId(rc.messageID).
			Body(p.buildReplyMessageReqBody(rc, larkim.MsgTypeInteractive, sendContent)).
			Build()
		var resp *larkim.ReplyMessageResp
		if err := p.withTransientRetry(ctx, "send preview", func() error {
			return p.withFreshTenantAccessTokenRetry(ctx, "send preview", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
				var err error
				resp, err = client.Im.Message.Reply(ctx, req, options...)
				if err != nil {
					return fmt.Errorf("%s: send preview (reply): %w", p.tag(), err)
				}
				if !resp.Success() {
					return fmt.Errorf("%s: send preview (reply) code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
				}
				return nil
			})
		}); err != nil {
			return nil, err
		}
		if resp.Data != nil && resp.Data.MessageId != nil {
			msgID = *resp.Data.MessageId
		}
	} else {
		req := larkim.NewCreateMessageReqBuilder().
			ReceiveIdType(createMessageReceiveIDType(rc.receiveIDType)).
			Body(larkim.NewCreateMessageReqBodyBuilder().
				ReceiveId(chatID).
				MsgType(larkim.MsgTypeInteractive).
				Content(sendContent).
				Build()).
			Build()
		var resp *larkim.CreateMessageResp
		if err := p.withTransientRetry(ctx, "send preview", func() error {
			return p.withFreshTenantAccessTokenRetry(ctx, "send preview", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
				var err error
				resp, err = client.Im.Message.Create(ctx, req, options...)
				if err != nil {
					return fmt.Errorf("%s: send preview: %w", p.tag(), err)
				}
				if !resp.Success() {
					return fmt.Errorf("%s: send preview code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
				}
				return nil
			})
		}); err != nil {
			return nil, err
		}
		if resp.Data != nil && resp.Data.MessageId != nil {
			msgID = *resp.Data.MessageId
		}
	}

	if msgID == "" {
		return nil, fmt.Errorf("%s: send preview: no message ID returned", p.tag())
	}

	return &feishuPreviewHandle{messageID: msgID, chatID: chatID, cardID: cardID, progress: progress}, nil
}

// createCardEntity calls the cardkit-v1 Create Card Entity API
// (POST /open-apis/cardkit/v1/cards) and returns the card_id.
//
// The card_id is required to drive the streaming text update path
// (PUT /open-apis/cardkit/v1/cards/{card_id}/elements/{element_id}/content).
// If this call fails the caller should fall back to inline card JSON via the
// regular Im.Message.Create path; the rich card will still render but without
// native typewriter streaming.
func (p *Platform) createCardEntity(ctx context.Context, cardJSON string) (string, error) {
	body := map[string]any{
		"type": "card_json",
		"data": cardJSON,
	}
	var apiResp *larkcore.ApiResp
	if err := p.withFreshTenantAccessTokenRetry(ctx, "create card entity", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
		var err error
		apiResp, err = client.Post(ctx, "/open-apis/cardkit/v1/cards", body, larkcore.AccessTokenTypeTenant, options...)
		return err
	}); err != nil {
		return "", fmt.Errorf("%s: create card entity: %w", p.tag(), err)
	}
	if apiResp == nil || apiResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: create card entity: HTTP status %d", p.tag(), apiResp.StatusCode)
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			CardID string `json:"card_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(apiResp.RawBody, &resp); err != nil {
		return "", fmt.Errorf("%s: create card entity: parse response: %w", p.tag(), err)
	}
	if resp.Code != 0 {
		return "", fmt.Errorf("%s: %w", p.tag(), classifyFeishuCardAPIError("create card entity", resp.Code, resp.Msg))
	}
	if resp.Data.CardID == "" {
		return "", fmt.Errorf("%s: create card entity: empty card_id in response", p.tag())
	}
	return resp.Data.CardID, nil
}

// StreamRichCardText implements core.RichCardTextStreamer. Pushes the latest
// fullText to the rich card's main_text element via cardkit-v1 streaming text
// update API. The Lark client renders the increment between consecutive PUTs
// with a typewriter animation (controlled by the card's streaming_config).
//
// Returns ErrNotSupported when the handle has no cardID (preview was created
// via the inline-card-JSON fallback path; engine should fall back to full-card
// Patch).
func (p *Platform) StreamRichCardText(ctx context.Context, previewHandle any, fullText string) error {
	h, ok := previewHandle.(*feishuPreviewHandle)
	if !ok {
		return fmt.Errorf("%s: StreamRichCardText: invalid preview handle type %T", p.tag(), previewHandle)
	}

	// Serialize all PUTs for one card so the monotonic sequence counter is
	// preserved across concurrent EventText calls; rate-limit headroom is
	// huge (Lark allows 50 QPS per element).
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.cardID == "" {
		return core.ErrNotSupported
	}
	if isCardJSON(fullText) {
		// A complete Card 2.0 payload must replace the whole entity; putting it
		// into the streaming markdown element would display the JSON as text.
		return core.ErrNotSupported
	}
	if isIncompleteJSONObject(fullText) {
		// Agent output may arrive in chunks. Keep the existing card unchanged
		// until the complete Card 2.0 object can be applied atomically.
		return nil
	}

	h.sequence++
	apiPath := fmt.Sprintf("/open-apis/cardkit/v1/cards/%s/elements/%s/content",
		h.cardID, richCardMainTextElementID)
	body := map[string]any{
		"content":  fullText,
		"sequence": h.sequence,
	}

	var apiResp *larkcore.ApiResp
	if err := p.withFreshTenantAccessTokenRetry(ctx, "stream rich card text", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
		var err error
		apiResp, err = client.Put(ctx, apiPath, body, larkcore.AccessTokenTypeTenant, options...)
		return err
	}); err != nil {
		return fmt.Errorf("%s: stream rich card text: %w", p.tag(), err)
	}
	if apiResp == nil || apiResp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: stream rich card text: HTTP status %d", p.tag(), apiResp.StatusCode)
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(apiResp.RawBody, &resp); err != nil {
		return fmt.Errorf("%s: stream rich card text: parse response: %w", p.tag(), err)
	}
	if resp.Code != 0 {
		err := classifyFeishuCardAPIError("stream rich card text", resp.Code, resp.Msg)
		if errors.Is(err, errFeishuCardRateLimited) {
			slog.Debug(p.tag()+": stream rich card text rate limited; skipping frame", "code", resp.Code)
			return nil
		}
		return fmt.Errorf("%s: %w", p.tag(), err)
	}
	return nil
}

// UpdateMessage edits an existing card message identified by previewHandle.
// Uses the Patch API (HTTP PATCH) which is required for interactive card messages.
func (p *Platform) UpdateMessage(ctx context.Context, previewHandle any, content string) error {
	if !p.useInteractiveCard {
		return core.ErrNotSupported
	}

	h, ok := previewHandle.(*feishuPreviewHandle)
	if !ok {
		return fmt.Errorf("%s: invalid preview handle type %T", p.tag(), previewHandle)
	}

	normalized, isCard := normalizeCardJSON(content)
	if !isCard && isIncompleteJSONObject(content) {
		return nil
	}
	payload, isProgress := core.ParseProgressCardPayload(content)
	if isProgress && !isCard {
		if handled, err := p.updateProgressCardEntity(ctx, h, payload); handled {
			return err
		}
	} else {
		// Anything else replaces the whole card, so it is no longer the
		// progress card the in-place updates know.
		h.progressMu.Lock()
		h.progress = nil
		h.progressMu.Unlock()
	}

	cardJSON := ""
	if isCard {
		// Card 2.0: engine passes full card JSON directly, skip all processing.
		cardJSON = normalized
		h.mu.Lock()
		h.lastContent = normalized
		h.mu.Unlock()
	} else if isProgress {
		cardJSON = buildProgressCardJSONFromPayload(payload)
	} else {
		processed := content
		if containsMarkdown(content) {
			processed = preprocessFeishuMarkdown(content)
		}
		cardJSON = buildCardJSON(sanitizeMarkdownURLs(processed))
	}
	// Route card-entity-bound messages to cardkit-v1 full-card update API.
	// Im.Message.Patch on entity-referenced messages is silently no-op for the
	// card body / header — only inline card JSON messages can be patched that way.
	h.mu.Lock()
	cardID := h.cardID
	h.mu.Unlock()
	if cardID != "" {
		return p.updateCardEntity(ctx, h, cardJSON)
	}
	return p.patchCardMessage(ctx, h.messageID, cardJSON)
}

// UpdateMessageWithStatusFooter implements core.StatusFooterUpdater: edit an
// existing card to render the body markdown plus a small/dim status-footer
// block (Lark `text_size: "notation"`). Falls through to UpdateMessage when
// the footer is empty.
func (p *Platform) UpdateMessageWithStatusFooter(ctx context.Context, previewHandle any, content, footer string) error {
	if !p.useInteractiveCard {
		return core.ErrNotSupported
	}
	if isCardJSON(content) {
		return p.UpdateMessage(ctx, previewHandle, content)
	}
	if strings.TrimSpace(footer) == "" {
		return p.UpdateMessage(ctx, previewHandle, content)
	}
	h, ok := previewHandle.(*feishuPreviewHandle)
	if !ok {
		return fmt.Errorf("%s: invalid preview handle type %T", p.tag(), previewHandle)
	}
	// Mirror UpdateMessage's existing behavior: it does not resolve
	// @mentions on the card-edit path either. SendWithStatusFooter does
	// resolve since the matching Send path resolves on the chat-thread API.
	processedBody := sanitizeMarkdownURLs(preprocessFeishuMarkdown(content))
	processedFooter := sanitizeMarkdownURLs(preprocessFeishuMarkdown(footer))
	cardJSON := buildCardJSONWithStatusFooter(processedBody, processedFooter)
	// Same card-entity routing as UpdateMessage above.
	h.mu.Lock()
	cardID := h.cardID
	h.mu.Unlock()
	if cardID != "" {
		return p.updateCardEntity(ctx, h, cardJSON)
	}
	return p.patchCardMessage(ctx, h.messageID, cardJSON)
}

func (p *Platform) patchCardMessage(ctx context.Context, messageID, cardJSON string) error {
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(cardJSON).
			Build()).
		Build()
	return p.withTransientRetry(ctx, "patch message", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "patch message", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			resp, err := client.Im.Message.Patch(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: patch message: %w", p.tag(), err)
			}
			if !resp.Success() {
				return fmt.Errorf("%s: %w", p.tag(), classifyFeishuCardAPIError("patch message", resp.Code, resp.Msg))
			}
			return nil
		})
	})
}

// updateCardEntity performs a full-card replacement on a cardkit-v1 entity via
// PUT /open-apis/cardkit/v1/cards/{card_id}. Required for messages that were
// sent as card_id references (rich-mode path) — Im.Message.Patch does not
// affect the rendered content of such messages.
//
// Reuses h.sequence as the monotonic ordering counter (shared with
// streamRichCardText so any sequence on any element/card is monotonic).
func (p *Platform) updateCardEntity(ctx context.Context, h *feishuPreviewHandle, cardJSON string) error {
	h.mu.Lock()
	if h.cardID == "" {
		h.mu.Unlock()
		return fmt.Errorf("%s: updateCardEntity: cardID not set", p.tag())
	}
	h.sequence++
	cardID := h.cardID
	seq := h.sequence
	h.mu.Unlock()

	apiPath := fmt.Sprintf("/open-apis/cardkit/v1/cards/%s", cardID)
	body := map[string]any{
		"card": map[string]any{
			"type": "card_json",
			"data": cardJSON,
		},
		"sequence": seq,
	}
	var apiResp *larkcore.ApiResp
	if err := p.withFreshTenantAccessTokenRetry(ctx, "update card entity", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
		var err error
		apiResp, err = client.Put(ctx, apiPath, body, larkcore.AccessTokenTypeTenant, options...)
		return err
	}); err != nil {
		return fmt.Errorf("%s: update card entity: %w", p.tag(), err)
	}
	if apiResp == nil || apiResp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: update card entity: HTTP status %d", p.tag(), apiResp.StatusCode)
	}
	var resp struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(apiResp.RawBody, &resp); err != nil {
		return fmt.Errorf("%s: update card entity: parse response: %w", p.tag(), err)
	}
	if resp.Code != 0 {
		return fmt.Errorf("%s: %w", p.tag(), classifyFeishuCardAPIError("update card entity", resp.Code, resp.Msg))
	}
	return nil
}

func (p *Platform) Stop() error {
	p.mu.Lock()
	p.lifecycleStopping = true
	if p.welcomeCancel != nil {
		p.welcomeCancel()
	}
	p.mu.Unlock()
	if p.isWSPrimary && p.sharedGroup != nil {
		p.sharedGroup.stopLifecycle(fmt.Errorf("feishu: primary connection stopped"))
	}
	// Issue #1618: stop the background supervisor that retries the
	// bot-info API when startup discovery fails. Without this the
	// goroutine could outlive the platform and leak into the next
	// start cycle.
	p.stopGroupFilterSupervisor()
	if p.isWSPrimary {
		remaining := unregisterSharedWS(p)
		if remaining > 0 {
			slog.Warn(p.tag()+": primary shutting down, secondary platforms will lose event source",
				"remaining", remaining)
		}
		if cancel := p.getCancel(); cancel != nil {
			cancel()
		}
	} else {
		unregisterSharedWS(p)
	}
	// Stop webhook server if running (Lark international version)
	if svr := p.getServer(); svr != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := svr.Shutdown(ctx); err != nil {
			slog.Error(p.tag()+": webhook server shutdown error", "error", err)
		}
	}
	// Flush any pending image batches so buffered images aren't lost on shutdown.
	p.flushImageBatches()
	p.dropAllStagedAttachments()
	p.flushInboundCoalesced()
	return nil
}

// DeletePreviewMessage removes a preview message so the caller can send a
// separate final message without leaving a stale interactive card behind.
func (p *Platform) DeletePreviewMessage(ctx context.Context, previewHandle any) error {
	if !p.useInteractiveCard {
		return core.ErrNotSupported
	}

	h, ok := previewHandle.(*feishuPreviewHandle)
	if !ok {
		return fmt.Errorf("%s: invalid preview handle type %T", p.tag(), previewHandle)
	}

	req := larkim.NewDeleteMessageReqBuilder().
		MessageId(h.messageID).
		Build()
	return p.withTransientRetry(ctx, "delete preview message", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "delete preview message", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			resp, err := client.Im.Message.Delete(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: delete preview message: %w", p.tag(), err)
			}
			if !resp.Success() {
				return fmt.Errorf("%s: delete preview message code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
			}
			return nil
		})
	})
}

// SendAudio uploads audio bytes to Feishu and sends a voice message.
// Implements core.AudioSender interface.
// Feishu audio messages require opus format; non-opus input is converted via ffmpeg.
func (p *Platform) SendAudio(ctx context.Context, rctx any, audio []byte, format string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: SendAudio: invalid reply context type %T", p.tag(), rctx)
	}

	if format != "opus" {
		converted, err := core.ConvertAudioToOpus(ctx, audio, format)
		if err != nil {
			return fmt.Errorf("%s: convert to opus: %w", p.tag(), err)
		}
		audio = converted
		format = "opus"
	}

	// Feishu renders the voice bubble's total length only when the upload
	// carries the duration field (milliseconds). Parse it from the Ogg/Opus
	// granule position (48 kHz sample count) so the bubble shows its length.
	durationMs := core.OpusDurationMs(audio)

	var uploadResp *larkim.CreateFileResp
	if err := p.withTransientRetry(ctx, "upload audio", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "upload audio", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			body := larkim.NewCreateFileReqBodyBuilder().
				FileType(larkim.CreateFileFileTypeOpus).
				FileName("tts_audio.opus").
				File(bytes.NewReader(audio))
			if durationMs > 0 {
				body.Duration(durationMs)
			}
			req := larkim.NewCreateFileReqBuilder().
				Body(body.Build()).
				Build()
			var err error
			uploadResp, err = client.Im.File.Create(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: upload audio: %w", p.tag(), err)
			}
			if !uploadResp.Success() {
				return fmt.Errorf("%s: upload audio code=%d msg=%s", p.tag(), uploadResp.Code, uploadResp.Msg)
			}
			return nil
		})
	}); err != nil {
		return err
	}
	if uploadResp.Data == nil || uploadResp.Data.FileKey == nil {
		return fmt.Errorf("%s: upload audio: no file_key returned", p.tag())
	}
	fileKey := *uploadResp.Data.FileKey

	slog.Debug(p.tag()+": audio uploaded", "file_key", fileKey, "format", format, "size", len(audio), "duration_ms", durationMs)

	audioMsg := larkim.MessageAudio{FileKey: fileKey}
	audioContent, err := audioMsg.String()
	if err != nil {
		return fmt.Errorf("%s: build audio message: %w", p.tag(), err)
	}

	// Diagnostic for QA-reported intermittent "audio rendered as file" in
	// P2P reply mode (see internal task t-20260615-cqjbk1). Tracking the
	// API path lets operators correlate Feishu client renders to whether
	// we used Reply (in-thread) or Create (new message) when issues
	// recur. The Reply path has historically had narrower MsgType
	// support on some Feishu desktop client versions.
	if p.shouldUseThreadOrReplyAPI(rc) {
		slog.Debug(p.tag()+": SendAudio using Reply API",
			"file_key", fileKey, "msg_id", rc.messageID, "format", format)
	} else {
		slog.Debug(p.tag()+": SendAudio using Create API",
			"file_key", fileKey, "chat_id", rc.chatID, "format", format)
	}

	return p.sendMediaMessage(ctx, rc, larkim.MsgTypeAudio, audioContent)
}

// SendVideo uploads video bytes to Feishu and sends a native video
// (MsgTypeMedia) message. Implements core.VideoSender.
//
// Feishu's File API only recognises "mp4" as the video file_type, so
// every input is uploaded under that label. Actual playback depends on
// the Feishu client (mp4 H.264 has the broadest support); other
// containers like webm / mkv typically still upload but may render as
// a download tile on some clients. The fallback path to SendFile in
// engine.go preserves at least delivery when this happens.
func (p *Platform) SendVideo(ctx context.Context, rctx any, video []byte, format string, fileName string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: SendVideo: invalid reply context type %T", p.tag(), rctx)
	}
	if fileName == "" {
		if format != "" {
			fileName = "video." + format
		} else {
			fileName = "video.mp4"
		}
	}

	var uploadResp *larkim.CreateFileResp
	if err := p.withTransientRetry(ctx, "upload video", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "upload video", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			req := larkim.NewCreateFileReqBuilder().
				Body(larkim.NewCreateFileReqBodyBuilder().
					FileType(larkim.CreateFileFileTypeMp4).
					FileName(fileName).
					File(bytes.NewReader(video)).
					Build()).
				Build()
			var err error
			uploadResp, err = client.Im.File.Create(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: upload video: %w", p.tag(), err)
			}
			if !uploadResp.Success() {
				return fmt.Errorf("%s: upload video code=%d msg=%s", p.tag(), uploadResp.Code, uploadResp.Msg)
			}
			return nil
		})
	}); err != nil {
		return err
	}
	if uploadResp.Data == nil || uploadResp.Data.FileKey == nil {
		return fmt.Errorf("%s: upload video: no file_key returned", p.tag())
	}
	fileKey := *uploadResp.Data.FileKey

	slog.Debug(p.tag()+": video uploaded", "file_key", fileKey, "format", format, "size", len(video))

	mediaMsg := larkim.MessageMedia{FileKey: fileKey}
	mediaContent, err := mediaMsg.String()
	if err != nil {
		return fmt.Errorf("%s: build video message: %w", p.tag(), err)
	}

	return p.sendMediaMessage(ctx, rc, larkim.MsgTypeMedia, mediaContent)
}

type postElement struct {
	Tag      string `json:"tag"`
	Text     string `json:"text,omitempty"`
	Language string `json:"language,omitempty"`
	ImageKey string `json:"image_key,omitempty"`
	Href     string `json:"href,omitempty"`
	UserId   string `json:"user_id,omitempty"`
	UserName string `json:"user_name,omitempty"`
}

type postFile struct {
	FileKey  string `json:"file_key"`
	FileName string `json:"file_name"`
	IsFolder bool   `json:"is_folder,omitempty"`
}

type postLang struct {
	Title   string          `json:"title"`
	Content [][]postElement `json:"content"`
	Files   []postFile      `json:"files"`
}

// parsePostBody decodes a feishu post body once, handling both formats:
// 1. {"title":"...", "content":[[...]], "files":[...]}  (receive event)
// 2. {"zh_cn":{"title":"...", "content":[[...]]}}       (some SDK versions)
// A locale-keyed body picks the first locale in sorted key order, so the text
// and the files[] handed to the agent always come from the same locale (Go
// randomizes map iteration, so two independent range loops could disagree).
// Returns nil when the body is neither shape.
func (p *Platform) parsePostBody(raw string) *postLang {
	var flat postLang
	if err := json.Unmarshal([]byte(raw), &flat); err == nil && (flat.Content != nil || flat.Files != nil) {
		return &flat
	}
	var langMap map[string]postLang
	if err := json.Unmarshal([]byte(raw), &langMap); err != nil || len(langMap) == 0 {
		slog.Error(p.tag()+": failed to parse post content", "raw_bytes", len(raw))
		return nil
	}
	keys := make([]string, 0, len(langMap))
	for k := range langMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lang := langMap[keys[0]]
	return &lang
}

func (p *Platform) extractPostParts(messageID string, post *postLang, mentions ...*larkim.MentionEvent) ([]string, []core.ImageAttachment) {
	var textParts []string
	var images []core.ImageAttachment
	if post.Title != "" {
		textParts = append(textParts, post.Title)
	}
	for _, line := range post.Content {
		for _, elem := range line {
			switch elem.Tag {
			case "text":
				if elem.Text != "" {
					textParts = append(textParts, elem.Text)
				}
			case "a":
				if elem.Text != "" && elem.Href != "" {
					textParts = append(textParts, fmt.Sprintf("[%s](%s)", elem.Text, elem.Href))
				} else if elem.Text != "" {
					textParts = append(textParts, elem.Text)
				}
			case "code_block":
				if elem.Text != "" {
					lang := elem.Language
					textParts = append(textParts, "```"+lang+"\n"+elem.Text+"\n```")
				}
			case "markdown":
				if elem.Text != "" {
					textParts = append(textParts, elem.Text)
				}
			case "at":
				if isPostBotMention(elem.UserId, p.getBotOpenID(), mentions) {
					continue
				}
				switch {
				case elem.UserId == "all":
					textParts = append(textParts, "@all")
				case elem.UserName != "":
					textParts = append(textParts, "@"+elem.UserName)
				case elem.UserId != "":
					textParts = append(textParts, "@"+p.resolveUserName(elem.UserId))
				}
			case "img":
				if elem.ImageKey != "" {
					imgData, mimeType, err := p.downloadImage(messageID, elem.ImageKey)
					if err != nil {
						slog.Error(p.tag()+": download post image failed", "error", err, "key", elem.ImageKey)
						continue
					}
					images = append(images, core.ImageAttachment{MimeType: mimeType, Data: imgData})
				}
			}
		}
	}
	return textParts, images
}

// Rich-text events can use a mention placeholder rather than an OpenID in an
// at element. Resolve its identity before rendering it as a display name.
func isPostBotMention(userID, botOpenID string, mentions []*larkim.MentionEvent) bool {
	if botOpenID == "" {
		return false
	}
	if userID == botOpenID {
		return true
	}
	for _, mention := range mentions {
		if mention != nil && mention.Key != nil && *mention.Key == userID &&
			mention.Id != nil && mention.Id.OpenId != nil && *mention.Id.OpenId == botOpenID {
			return true
		}
	}
	return false
}

// onBotMenu handles bot custom menu click events. When a menu item's
// event_key starts with "/", it is dispatched as a slash command.
// This allows users to configure menu items in the Feishu developer
// console with event_key set to commands like "/help", "/status", etc.
func (p *Platform) onBotMenu(event *larkapplication.P2BotMenuV6) error {
	if event == nil || event.Event == nil || event.Event.EventKey == nil {
		return nil
	}
	eventKey := *event.Event.EventKey

	userID := ""
	if event.Event.Operator != nil && event.Event.Operator.OperatorId != nil && event.Event.Operator.OperatorId.OpenId != nil {
		userID = *event.Event.Operator.OperatorId.OpenId
	}
	if userID == "" {
		slog.Debug(p.tag()+": bot menu event without user id", "event_key", eventKey)
		return nil
	}

	if !core.AllowList(p.allowFrom, userID) {
		slog.Debug(p.tag()+": menu event from unauthorized user", "user", userID, "event_key", eventKey)
		return nil
	}
	if p.groupOnly {
		slog.Debug(p.tag()+": bot menu skipped (group_only=true)", "user", userID)
		return nil
	}

	slog.Info(p.tag()+": bot menu clicked", "event_key", eventKey, "user", userID)

	content := eventKey
	if !strings.HasPrefix(content, "/") {
		content = "/" + content
	}

	sessionKey := p.platformName + ":" + userID + ":" + userID
	if p.getHandler() == nil {
		return nil
	}
	rctx := replyContext{chatID: userID, sessionKey: sessionKey, receiveIDType: "open_id"}
	var header *larkevent.EventHeader
	if event.EventV2Base != nil {
		header = event.EventV2Base.Header
	}
	rctx, eventID, eventTime, admitted := p.admitControlEvent(header, userID, sessionKey, userID, rctx)
	if !admitted {
		return nil
	}
	userName := p.resolveUserName(userID)
	message := &core.Message{
		SessionKey:        sessionKey,
		Platform:          p.platformName,
		MessageID:         eventID,
		ChatID:            userID,
		UserMessageTimeMs: eventTime,
		Content:           content,
		UserID:            userID,
		UserName:          userName,
		ReplyCtx:          rctx,
	}
	if p.strictInbound {
		p.deliverCoreMessage(message)
	} else {
		p.getHandler()(p.dispatchPlatform(), message)
	}
	return nil
}

// ═══════════════════════════════════════════════════════════════
// Card 2.0 rich card support (based on upstream PR #309 + #306,
// extended with "agent reply elapsed time" in the footer).
// ═══════════════════════════════════════════════════════════════

const (
	defaultToolIcon      = "app-default_outlined"
	reasoningToolIcon    = "mindmap_outlined"
	feishuCardTableLimit = 3
)

var (
	errFeishuCardRateLimited = errors.New("feishu card rate limited")
	errFeishuCardTableLimit  = errors.New("feishu card table limit")
)

type feishuCardAPIError struct {
	API     string
	Code    int
	Msg     string
	SubCode int
}

func (e *feishuCardAPIError) Error() string {
	if e == nil {
		return "feishu card api error"
	}
	if e.SubCode != 0 {
		return fmt.Sprintf("feishu card %s failed: code=%d sub_code=%d msg=%s", e.API, e.Code, e.SubCode, e.Msg)
	}
	return fmt.Sprintf("feishu card %s failed: code=%d msg=%s", e.API, e.Code, e.Msg)
}

func (e *feishuCardAPIError) Is(target error) bool {
	if e == nil {
		return false
	}
	switch target {
	case errFeishuCardRateLimited:
		return e.Code == 230020
	case errFeishuCardTableLimit:
		return e.Code == 230099 && e.SubCode == 11310 && strings.Contains(strings.ToLower(e.Msg), "table number over limit")
	default:
		return false
	}
}

var feishuCardSubCodePattern = regexp.MustCompile(`ErrCode:\s*(\d+)`)

func classifyFeishuCardAPIError(api string, code int, msg string) error {
	subCode := 0
	if m := feishuCardSubCodePattern.FindStringSubmatch(msg); len(m) == 2 {
		if parsed, err := strconv.Atoi(m[1]); err == nil {
			subCode = parsed
		}
	}
	return &feishuCardAPIError{API: api, Code: code, Msg: msg, SubCode: subCode}
}

// richCardMainTextElementID is the fixed element_id assigned to the markdown
// body block of every rich card. The cardkit-v1 streaming text update API
// targets card elements by this id (PUT /open-apis/cardkit/v1/cards/{card_id}/elements/{element_id}/content).
// Hardcoded because each rich card has exactly one streaming-text element.
const richCardMainTextElementID = "main_text"

type toolSanitizer string

const (
	toolSanitizerGeneric toolSanitizer = "generic"
	toolSanitizerSkill   toolSanitizer = "skill"
	toolSanitizerPath    toolSanitizer = "path"
	toolSanitizerSearch  toolSanitizer = "search"
	toolSanitizerURL     toolSanitizer = "url"
	toolSanitizerCommand toolSanitizer = "command"
)

type toolDescriptor struct {
	Aliases         []string
	IconToken       string
	Title           string
	Sanitizer       toolSanitizer
	ParamKeys       []string
	DetailKeys      []string
	SummaryPatterns []*regexp.Regexp
}

type toolDisplay struct {
	Title     string
	IconToken string
	Detail    string
}

// Long tool inputs (a heredoc'd Python script, a large patch) would otherwise
// fill a card with hundreds of lines. Card details keep the head of such
// values and say how much was left out.
const (
	maxToolDetailLines = 15
	maxToolDetailRunes = 1500
)

var toolDescriptors = []toolDescriptor{
	{
		Aliases:         []string{"skill"},
		IconToken:       "app-default_outlined",
		Title:           "Load skill",
		Sanitizer:       toolSanitizerSkill,
		ParamKeys:       []string{"skill", "name"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:load|use)\s+skill\s+(.+)$`)},
	},
	{
		Aliases:         []string{"read", "open"},
		IconToken:       "file-link-text_outlined",
		Title:           "Read",
		Sanitizer:       toolSanitizerPath,
		ParamKeys:       []string{"filePath", "file_path", "path", "file"},
		DetailKeys:      []string{"filePath", "file_path", "path", "file", "offset", "limit"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:read|open)\s+(?:file\s+)?(.+)$`)},
	},
	{
		Aliases:         []string{"write", "edit", "patch", "apply_patch", "file_change", "filechange"},
		IconToken:       "edit_outlined",
		Title:           "Edit",
		Sanitizer:       toolSanitizerPath,
		ParamKeys:       []string{"file_path", "path", "file"},
		DetailKeys:      []string{"filePath", "file_path", "path", "file", "patchText", "patch_text"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:edit|write|patch)\s+(?:file\s+)?(.+)$`)},
	},
	{
		Aliases:   []string{"tool_search", "tool_search_tool", "find_tools", "search_tools"},
		IconToken: "search_outlined",
		Title:     "Search tools",
		Sanitizer: toolSanitizerSearch,
		ParamKeys: []string{"query", "q"},
	},
	{
		Aliases:         []string{"web_search", "websearch", "web-search", "web.run", "web_run", "search"},
		IconToken:       "search_outlined",
		Title:           "Search web",
		Sanitizer:       toolSanitizerSearch,
		ParamKeys:       []string{"query", "q"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:search\s+(?:web\s+)?(?:for|about)|query)\s+(.+)$`)},
	},
	{
		Aliases:         []string{"web_fetch", "webfetch", "web-fetch", "fetch"},
		IconToken:       "language_outlined",
		Title:           "Fetch web page",
		Sanitizer:       toolSanitizerURL,
		ParamKeys:       []string{"url"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:fetch|open)\s+(?:web\s+page\s+)?(?:from\s+)?(.+)$`)},
	},
	{
		Aliases:         []string{"grep"},
		IconToken:       "doc-search_outlined",
		Title:           "Search text",
		Sanitizer:       toolSanitizerGeneric,
		ParamKeys:       []string{"pattern"},
		DetailKeys:      []string{"pattern", "include", "path", "file_path", "glob"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:search\s+text(?:\s+by\s+pattern)?|grep)\s+(.+)$`)},
	},
	{
		Aliases:         []string{"glob", "file_search", "filesearch"},
		IconToken:       "folder_outlined",
		Title:           "Search files",
		Sanitizer:       toolSanitizerGeneric,
		ParamKeys:       []string{"pattern", "query"},
		DetailKeys:      []string{"pattern", "include", "path"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:search\s+files(?:\s+by\s+pattern)?|glob)\s+(.+)$`)},
	},
	{
		Aliases:   []string{"write_stdin", "stdin", "command_input"},
		IconToken: "keyboard_outlined",
		Title:     "Command I/O",
		Sanitizer: toolSanitizerCommand,
		ParamKeys: []string{"chars"},
	},
	{
		Aliases:         []string{"exec", "exec_command", "bash", "shell", "run_shell_command", "command", "run"},
		IconToken:       "command_outlined",
		Title:           "Run command",
		Sanitizer:       toolSanitizerCommand,
		ParamKeys:       []string{"cmd", "command", "script", "description"},
		DetailKeys:      []string{"cmd", "command", "script", "description", "cwd", "timeout"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:run|execute)\s+(?:command|script)?\s*(.+)$`)},
	},
	{
		Aliases:         []string{"browser", "playwright", "navigate"},
		IconToken:       "browser-mac_outlined",
		Title:           "Browser",
		Sanitizer:       toolSanitizerURL,
		ParamKeys:       []string{"url"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:open|browse|visit|navigate\s+to)\s+(.+)$`)},
	},
	{
		Aliases:         []string{"agent", "task", "spawn", "spawn_agent", "wait_agent", "close_agent", "send_input", "resume_agent"},
		IconToken:       "robot_outlined",
		Title:           "Run sub-agent",
		Sanitizer:       toolSanitizerGeneric,
		ParamKeys:       []string{"task", "description", "prompt"},
		SummaryPatterns: []*regexp.Regexp{regexp.MustCompile(`(?i)^(?:run\s+sub-?agent|spawn\s+agent)\s+(.+)$`)},
	},
	{
		Aliases:   []string{"multi_tool_use", "multi_tool_use.parallel", "parallel"},
		IconToken: "list-check_outlined",
		Title:     "Run tools",
		Sanitizer: toolSanitizerGeneric,
		ParamKeys: []string{"description", "prompt"},
	},
	{
		Aliases:   []string{"update_plan", "plan_update"},
		IconToken: "list-check_outlined",
		Title:     "Update plan",
		Sanitizer: toolSanitizerGeneric,
		ParamKeys: []string{"target", "subject", "description"},
	},
	{
		Aliases:   []string{"check", "determine", "verify", "todowrite", "todo_write"},
		IconToken: "list-check_outlined",
		Title:     "Check",
		Sanitizer: toolSanitizerGeneric,
		ParamKeys: []string{"target", "subject", "description"},
	},
	{
		Aliases:   []string{"summarize", "analyze", "prepare"},
		IconToken: "report_outlined",
		Title:     "Analyze",
		Sanitizer: toolSanitizerGeneric,
		ParamKeys: []string{"target", "subject", "description"},
	},
	{
		Aliases:   []string{"mcp", "mcp_tool", "mcptool"},
		IconToken: "code_outlined",
		Title:     "MCP tool",
		Sanitizer: toolSanitizerGeneric,
		ParamKeys: []string{"tool", "name", "server"},
	},
	{
		Aliases:   []string{"permissions", "permission"},
		IconToken: "safe-settings_outlined",
		Title:     "Permissions",
		Sanitizer: toolSanitizerGeneric,
	},
	{
		Aliases:   []string{"computer_use", "computeruse"},
		IconToken: "robot_outlined",
		Title:     "Computer use",
		Sanitizer: toolSanitizerGeneric,
	},
	{
		Aliases:   []string{"code_interpreter", "codeinterpreter"},
		IconToken: "code_outlined",
		Title:     "Code interpreter",
		Sanitizer: toolSanitizerGeneric,
	},
	{
		Aliases:   []string{"ask_user_question", "askuserquestion", "request_user_input"},
		IconToken: "robot_outlined",
		Title:     "Ask user",
		Sanitizer: toolSanitizerGeneric,
	},
	{
		Aliases:   []string{"lsp"},
		IconToken: "code_outlined",
		Title:     "LSP",
		Sanitizer: toolSanitizerGeneric,
	},
}

func normalizeToolNameForDisplay(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func compactToolNameForDisplay(name string) string {
	name = normalizeToolNameForDisplay(name)
	replacer := strings.NewReplacer("_", "", "-", "", " ", "", ".", "")
	return replacer.Replace(name)
}

func toolNameDisplayVariants(name string) []string {
	normalized := normalizeToolNameForDisplay(name)
	if normalized == "" {
		return nil
	}
	variants := []string{normalized}
	for _, sep := range []string{".", ":", "/"} {
		if idx := strings.LastIndex(normalized, sep); idx >= 0 && idx+1 < len(normalized) {
			variants = append(variants, strings.TrimSpace(normalized[idx+1:]))
		}
	}
	seen := make(map[string]struct{}, len(variants))
	out := variants[:0]
	for _, variant := range variants {
		if variant == "" {
			continue
		}
		if _, ok := seen[variant]; ok {
			continue
		}
		seen[variant] = struct{}{}
		out = append(out, variant)
	}
	return out
}

func toolDescriptorMatches(desc toolDescriptor, toolName string, allowPrefix bool) bool {
	variants := toolNameDisplayVariants(toolName)
	for _, alias := range desc.Aliases {
		alias = normalizeToolNameForDisplay(alias)
		aliasCompact := compactToolNameForDisplay(alias)
		for _, variant := range variants {
			if variant == alias {
				return true
			}
			compact := compactToolNameForDisplay(variant)
			if compact == aliasCompact {
				return true
			}
			if allowPrefix && (strings.HasPrefix(variant, alias+"_") || strings.HasPrefix(variant, alias+"-") || strings.HasPrefix(compact, aliasCompact)) {
				return true
			}
		}
	}
	return false
}

func resolveToolDescriptor(toolName string) *toolDescriptor {
	for i := range toolDescriptors {
		if toolDescriptorMatches(toolDescriptors[i], toolName, false) {
			return &toolDescriptors[i]
		}
	}
	for i := range toolDescriptors {
		if toolDescriptorMatches(toolDescriptors[i], toolName, true) {
			return &toolDescriptors[i]
		}
	}
	return nil
}

func humanizeToolName(toolName string) string {
	name := strings.TrimSpace(toolName)
	if name == "" {
		return "Tool"
	}
	name = strings.NewReplacer("_", " ", "-", " ").Replace(name)
	words := strings.Fields(name)
	if len(words) == 0 {
		return "Tool"
	}
	for i, word := range words {
		if word == strings.ToUpper(word) {
			continue
		}
		lower := strings.ToLower(word)
		words[i] = strings.ToUpper(lower[:1]) + lower[1:]
	}
	return strings.Join(words, " ")
}

func buildToolDisplay(toolName, detail string) toolDisplay {
	desc := resolveToolDescriptor(toolName)
	title := humanizeToolName(toolName)
	icon := defaultToolIcon
	sanitizer := toolSanitizerGeneric
	if desc != nil {
		title = desc.Title
		icon = desc.IconToken
		sanitizer = desc.Sanitizer
	}

	rawDetail := strings.TrimSpace(detail)
	structured := false
	if desc != nil {
		if extracted := extractToolDetailFromJSON(rawDetail, *desc); extracted != "" {
			// Long fields are already capped one by one, keeping short ones
			// such as cwd/timeout/filePath visible.
			rawDetail = extracted
			structured = true
		} else if extracted := extractToolDetailFromSummary(rawDetail, *desc); extracted != "" {
			rawDetail = extracted
		}
	}
	cleanDetail := sanitizeToolDetail(sanitizer, rawDetail)
	if !structured {
		cleanDetail = truncateToolDetail(cleanDetail)
	}
	if desc != nil && desc.Title == "Read" && isSkillPathValue(cleanDetail) {
		title = "Skill Read"
	}
	if desc != nil && desc.Title == "Run command" {
		if commandTitle, commandIcon, ok := classifyCommandToolDetail(cleanDetail); ok {
			title = commandTitle
			icon = commandIcon
		}
	}
	return toolDisplay{Title: title, IconToken: icon, Detail: cleanDetail}
}

func classifyCommandToolDetail(detail string) (title, icon string, ok bool) {
	command := strings.ToLower(strings.TrimSpace(stripToolDisplayQuotes(detail)))
	if newline := strings.IndexByte(command, '\n'); newline >= 0 {
		command = command[:newline]
	}
	command = regexp.MustCompile(`^(?:cmd|command|script):\s*`).ReplaceAllString(command, "")
	if command == "" {
		return "", "", false
	}
	if strings.HasPrefix(command, "git ") || command == "git" {
		return "Git", "code_outlined", true
	}
	if strings.HasPrefix(command, "gh ") || command == "gh" {
		return "GitHub", "cloud_outlined", true
	}
	if strings.HasPrefix(command, "cc-connect ") || command == "cc-connect" {
		return "cc-connect", "robot_outlined", true
	}
	if commandHasAnyPrefix(command, "go test", "npm test", "npm run test", "pnpm test", "yarn test", "pytest", "cargo test", "swift test", "xcodebuild test") {
		return "Run tests", "list-check_outlined", true
	}
	if commandHasAnyPrefix(command, "make test", "go build", "make build", "npm run build", "pnpm build", "yarn build", "cargo build", "swift build", "xcodebuild build") {
		return "Build", "codeblock_outlined", true
	}
	if commandHasAnyPrefix(command, "ps ", "kill ", "pkill ", "launchctl ", "lsof ") {
		return "Inspect process", "computer_outlined", true
	}
	if commandHasAnyPrefix(command, "rg ", "grep ", "ag ", "ack ") || strings.Contains(command, " | grep ") || strings.Contains(command, " | rg ") {
		return "Search text", "doc-search_outlined", true
	}
	if commandHasAnyPrefix(command, "ls ", "ls\n", "ls\t", "ls;", "ls &&", "stat ", "pwd", "cat ", "sed ", "awk ", "head ", "tail ", "wc ", "strings ", "find ") {
		return "Inspect files", "file-link-text_outlined", true
	}
	if commandHasAnyPrefix(command, "curl ", "wget ", "ssh ", "scp ", "rsync ") {
		return "Network", "cloud_outlined", true
	}
	if commandHasAnyPrefix(command, "cp ", "mv ", "rm ", "mkdir ", "rmdir ", "chmod ", "chown ", "touch ") {
		return "File operation", "folder_outlined", true
	}
	if commandHasAnyPrefix(command, "sleep ", "osascript -e 'delay ", "osascript -e \"delay ") {
		return "Wait", "alarm-clock_outlined", true
	}
	return "", "", false
}

func commandHasAnyPrefix(command string, prefixes ...string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(command, prefix) {
			return true
		}
	}
	return false
}

func extractToolDetailFromJSON(text string, desc toolDescriptor) string {
	text = strings.TrimSpace(text)
	if text == "" || len(desc.ParamKeys) == 0 {
		return ""
	}
	for _, params := range toolInputObjects(text) {
		if len(desc.DetailKeys) > 0 {
			var details []string
			for _, key := range desc.DetailKeys {
				if value := extractScalarText(params[key]); value != "" {
					value = sanitizeToolDetail(desc.Sanitizer, value)
					if isLongToolDetailKey(key) {
						value = truncateToolDetail(value)
					}
					details = append(details, key+": "+value)
				}
			}
			if len(details) > 0 {
				return strings.Join(details, "\n")
			}
		}
		if desc.Title == "Search text" {
			if pattern := extractScalarText(params["pattern"]); pattern != "" {
				if target := extractScalarText(params["glob"]); target != "" {
					return pattern + " in " + target
				}
				if target := extractScalarText(params["path"]); target != "" {
					return pattern + " in " + target
				}
				if target := extractScalarText(params["file_path"]); target != "" {
					return pattern + " in " + target
				}
				return pattern
			}
		}
		for _, key := range desc.ParamKeys {
			if value := extractScalarText(params[key]); value != "" {
				return value
			}
		}
	}
	return ""
}

// toolInputObjects parses a tool input that is either a JSON object or text
// wrapping one (a markdown fence, a label in front of it). The wrapped object is
// decoded from its first "{" up to where the object ends, rather than sliced to
// the last "}" in the text, which picks the wrong brace when the trailing text
// contains one of its own.
func toolInputObjects(text string) []map[string]any {
	var whole map[string]any
	if err := json.Unmarshal([]byte(text), &whole); err == nil {
		return []map[string]any{whole}
	}
	start := strings.Index(text, "{")
	if start < 0 {
		return nil
	}
	var embedded map[string]any
	if err := json.NewDecoder(strings.NewReader(text[start:])).Decode(&embedded); err != nil {
		return nil
	}
	return []map[string]any{embedded}
}

// isLongToolDetailKey reports the tool-input fields that can run to hundreds of
// lines: commands/scripts and patch bodies.
func isLongToolDetailKey(key string) bool {
	switch key {
	case "cmd", "command", "script", "patchText", "patch_text":
		return true
	default:
		return false
	}
}

// truncateToolDetail keeps the first maxToolDetailLines lines (and at most
// maxToolDetailRunes runes) of a tool detail and notes how much was dropped.
func truncateToolDetail(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	lines := strings.Split(value, "\n")
	note := ""
	if len(lines) > maxToolDetailLines {
		note = fmt.Sprintf("(+%d more lines)", len(lines)-maxToolDetailLines)
		lines = lines[:maxToolDetailLines]
	}
	kept := strings.Join(lines, "\n")
	if runes := []rune(kept); len(runes) > maxToolDetailRunes {
		kept = string(runes[:maxToolDetailRunes])
		if note == "" {
			note = "(truncated)"
		}
	}
	if note == "" {
		return value
	}
	return strings.TrimRight(kept, "\n") + "\n" + note
}

func extractScalarText(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		return strconv.Itoa(v)
	case bool:
		return strconv.FormatBool(v)
	default:
		return ""
	}
}

func extractToolDetailFromSummary(text string, desc toolDescriptor) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(stripToolDisplayMarkdown(line))
		if line == "" {
			continue
		}
		if desc.Sanitizer == toolSanitizerURL {
			if urlText := extractFirstURL(line); urlText != "" {
				return urlText
			}
		}
		for _, pattern := range desc.SummaryPatterns {
			if match := pattern.FindStringSubmatch(line); len(match) > 1 {
				return strings.TrimSpace(match[1])
			}
		}
		if code := extractFirstCodeSpan(line); code != "" {
			return code
		}
		if quoted := extractFirstQuotedText(line); quoted != "" {
			return quoted
		}
		return line
	}
	return ""
}

func stripToolDisplayMarkdown(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "- ")
	text = strings.TrimPrefix(text, "* ")
	text = strings.Trim(text, "`")
	text = strings.Trim(text, "_")
	return strings.TrimSpace(text)
}

var (
	firstURLRe        = regexp.MustCompile(`https?://[^\s'"` + "`" + `<>]+`)
	firstCodeSpanRe   = regexp.MustCompile("`([^`]+)`")
	firstQuotedTextRe = regexp.MustCompile(`"([^"]+)"|'([^']+)'`)
	secretAssignRe    = regexp.MustCompile(`(?i)\b([A-Za-z_][A-Za-z0-9_]*(?:token|secret|password|api[_-]?key|authorization|cookie|credential|bearer|session[_-]?id|client[_-]?secret|access[_-]?key)[A-Za-z0-9_]*)=("[^"]*"|'[^']*'|[^\s"'` + "`" + `]+)`)
	authHeaderRe      = regexp.MustCompile(`(?i)(Authorization\s*:\s*(?:Bearer|Basic|Token)\s+)([^\s'"` + "`" + `]+)`)
	sensitiveNameRe   = regexp.MustCompile(`(?i)(token|secret|password|api[_-]?key|authorization|cookie|credential|bearer|session[_-]?id|client[_-]?secret|access[_-]?key)`)
)

func extractFirstURL(text string) string {
	return firstURLRe.FindString(text)
}

func extractFirstCodeSpan(text string) string {
	if match := firstCodeSpanRe.FindStringSubmatch(text); len(match) > 1 {
		return strings.TrimSpace(match[1])
	}
	return ""
}

func extractFirstQuotedText(text string) string {
	if match := firstQuotedTextRe.FindStringSubmatch(text); len(match) > 2 {
		if strings.TrimSpace(match[1]) != "" {
			return strings.TrimSpace(match[1])
		}
		return strings.TrimSpace(match[2])
	}
	return ""
}

func sanitizeToolDetail(kind toolSanitizer, value string) string {
	cleaned := sanitizeGenericToolText(value)
	if cleaned == "" {
		return ""
	}
	switch kind {
	case toolSanitizerSkill:
		cleaned = regexp.MustCompile(`(?i)^skill\s+`).ReplaceAllString(cleaned, "")
		cleaned = strings.NewReplacer("-", " ", "_", " ").Replace(cleaned)
		return strings.TrimSpace(cleaned)
	case toolSanitizerSearch:
		return stripToolDisplayQuotes(cleaned)
	case toolSanitizerURL:
		return sanitizeURLText(stripToolDisplayQuotes(cleaned))
	case toolSanitizerCommand:
		return sanitizeCommandLike(cleaned)
	case toolSanitizerPath:
		if strings.Contains(cleaned, "://") || strings.Contains(cleaned, "?") {
			return sanitizeURLText(cleaned)
		}
		return redactInlineSecrets(strings.TrimSpace(cleaned))
	default:
		return redactInlineSecrets(cleaned)
	}
}

func sanitizeGenericToolText(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	value = strings.ReplaceAll(value, "\r\n", "\n")
	return redactInlineSecrets(value)
}

func stripToolDisplayQuotes(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 {
		if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
			return strings.TrimSpace(value[1 : len(value)-1])
		}
	}
	return value
}

func sanitizeURLText(value string) string {
	value = strings.TrimSpace(strings.TrimPrefix(value, "from "))
	if value == "" {
		return ""
	}
	if u, err := url.Parse(value); err == nil && ((u.Scheme != "" && u.Host != "") || u.RawQuery != "") {
		if u.Scheme != "" && u.Host != "" {
			u.User = nil
		}
		q := u.Query()
		for key := range q {
			if sensitiveNameRe.MatchString(key) {
				q.Set(key, "[redacted]")
			}
		}
		u.RawQuery = q.Encode()
		return u.String()
	}
	return redactInlineSecrets(value)
}

func sanitizeCommandLike(value string) string {
	value = strings.TrimSpace(stripToolDisplayQuotes(value))
	value = regexp.MustCompile(`(?i)^(?:command|script|description)\s+`).ReplaceAllString(value, "")
	return redactInlineSecrets(value)
}

func redactInlineSecrets(value string) string {
	value = secretAssignRe.ReplaceAllString(value, "$1=[redacted]")
	value = authHeaderRe.ReplaceAllString(value, "$1[redacted]")
	return value
}

func isSkillPathValue(value string) bool {
	return strings.Contains(strings.ToLower(value), "/skills/")
}

var thinkingVerbs = []string{
	"Churning", "Clauding", "Coalescing", "Cogitating", "Computing",
	"Combobulating", "Concocting", "Conjuring", "Considering", "Contemplating",
	"Cooking", "Crafting", "Creating", "Crunching", "Deciphering",
	"Deliberating", "Divining", "Effecting", "Elucidating", "Enchanting",
	"Envisioning", "Finagling", "Forging", "Generating", "Germinating",
	"Hatching", "Ideating", "Imagining", "Incubating", "Inferring",
	"Manifesting", "Marinating", "Meandering", "Mulling", "Musing",
	"Noodling", "Percolating", "Perusing", "Pondering", "Processing",
	"Puzzling", "Reticulating", "Ruminating", "Scheming", "Simmering",
	"Spelunking", "Spinning", "Stewing", "Sussing", "Synthesizing",
	"Thinking", "Tinkering", "Transmuting", "Unfurling", "Unravelling",
	"Vibing", "Wandering", "Whirring", "Wizarding", "Working", "Wrangling",
}

func pickThinkingVerb() string {
	idx := time.Now().Unix() % int64(len(thinkingVerbs))
	return thinkingVerbs[idx] + "..."
}

type markdownTextMatch struct {
	start int
	end   int
	raw   string
}

type markdownLine struct {
	text       string
	start, end int
}

var feishuCardImagePattern = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]+)\)`)

const (
	richCardImageFinalWait = 4 * time.Second
	richCardImageMaxBytes  = 10 * 1024 * 1024
	richCardImageMaxCount  = 4
)

var blockedRichCardImagePrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
	netip.MustParsePrefix("2001:db8::/32"),
}

// ResolveRichCardMarkdown implements core.RichCardMarkdownResolver. It turns
// remote markdown image URLs into Feishu image keys so Card 2.0 can render them.
// Streaming frames start uploads and strip unresolved images; final frames wait
// briefly so resolved images can be embedded before the Done update.
func (p *Platform) ResolveRichCardMarkdown(ctx context.Context, markdown string, final bool) string {
	if cardJSON, ok := normalizeCardJSON(markdown); ok {
		return cardJSON
	}
	if !strings.Contains(markdown, "![") {
		return markdown
	}
	pending := map[*richCardImageUpload]struct{}{}
	resolved := p.replaceRichCardMarkdownImages(ctx, markdown, pending)
	if final && len(pending) > 0 {
		waitCtx, cancel := context.WithTimeout(ctx, richCardImageFinalWait)
		defer cancel()
		for upload := range pending {
			select {
			case <-upload.done:
			case <-waitCtx.Done():
				return p.replaceRichCardMarkdownImages(ctx, markdown, nil)
			}
		}
		resolved = p.replaceRichCardMarkdownImages(ctx, markdown, nil)
	}
	return resolved
}

func (p *Platform) replaceRichCardMarkdownImages(ctx context.Context, markdown string, pending map[*richCardImageUpload]struct{}) string {
	seen := map[string]struct{}{}
	return feishuCardImagePattern.ReplaceAllStringFunc(markdown, func(match string) string {
		parts := feishuCardImagePattern.FindStringSubmatch(match)
		if len(parts) != 3 {
			return ""
		}
		alt, value := parts[1], parts[2]
		if strings.HasPrefix(value, "img_") {
			return match
		}
		if !isRemoteRichCardImageURL(value) {
			return ""
		}
		if _, ok := seen[value]; !ok {
			if len(seen) >= richCardImageMaxCount {
				return ""
			}
			seen[value] = struct{}{}
		}
		if imageKey, ok := p.richCardImageKey(value); ok {
			return fmt.Sprintf("![%s](%s)", alt, imageKey)
		}
		if p.richCardImageFailedURL(value) {
			return ""
		}
		upload := p.ensureRichCardImageUpload(ctx, value)
		if upload != nil && pending != nil {
			pending[upload] = struct{}{}
		}
		return ""
	})
}

func (p *Platform) richCardImageKey(rawURL string) (string, bool) {
	p.richCardImageMu.Lock()
	defer p.richCardImageMu.Unlock()
	imageKey, ok := p.richCardImageResolved[rawURL]
	return imageKey, ok && imageKey != ""
}

func (p *Platform) richCardImageFailedURL(rawURL string) bool {
	p.richCardImageMu.Lock()
	defer p.richCardImageMu.Unlock()
	_, failed := p.richCardImageFailed[rawURL]
	return failed
}

func (p *Platform) ensureRichCardImageUpload(ctx context.Context, rawURL string) *richCardImageUpload {
	p.richCardImageMu.Lock()
	if p.richCardImageResolved == nil {
		p.richCardImageResolved = map[string]string{}
	}
	if p.richCardImagePending == nil {
		p.richCardImagePending = map[string]*richCardImageUpload{}
	}
	if p.richCardImageFailed == nil {
		p.richCardImageFailed = map[string]struct{}{}
	}
	if imageKey := p.richCardImageResolved[rawURL]; imageKey != "" {
		upload := &richCardImageUpload{done: make(chan struct{})}
		close(upload.done)
		p.richCardImageMu.Unlock()
		return upload
	}
	if _, failed := p.richCardImageFailed[rawURL]; failed {
		p.richCardImageMu.Unlock()
		return nil
	}
	if upload := p.richCardImagePending[rawURL]; upload != nil {
		p.richCardImageMu.Unlock()
		return upload
	}
	upload := &richCardImageUpload{done: make(chan struct{})}
	p.richCardImagePending[rawURL] = upload
	p.richCardImageMu.Unlock()

	go p.finishRichCardImageUpload(ctx, rawURL, upload)
	return upload
}

func (p *Platform) finishRichCardImageUpload(ctx context.Context, rawURL string, upload *richCardImageUpload) {
	imageKey, err := p.uploadRichCardImageURL(ctx, rawURL)

	p.richCardImageMu.Lock()
	defer p.richCardImageMu.Unlock()
	delete(p.richCardImagePending, rawURL)
	if err != nil {
		if p.richCardImageFailed == nil {
			p.richCardImageFailed = map[string]struct{}{}
		}
		p.richCardImageFailed[rawURL] = struct{}{}
		slog.Debug(p.tag()+": rich card image upload failed", "host", richCardImageURLHost(rawURL), "error", err)
	} else {
		if p.richCardImageResolved == nil {
			p.richCardImageResolved = map[string]string{}
		}
		p.richCardImageResolved[rawURL] = imageKey
		slog.Debug(p.tag()+": rich card image uploaded", "host", richCardImageURLHost(rawURL), "image_key", imageKey)
	}
	close(upload.done)
}

func (p *Platform) uploadRichCardImageURL(ctx context.Context, rawURL string) (string, error) {
	if p.richCardImageUploadFunc != nil {
		return p.richCardImageUploadFunc(ctx, rawURL)
	}
	data, mimeType, err := fetchRichCardRemoteImage(ctx, rawURL)
	if err != nil {
		return "", err
	}
	imageKey, err := p.uploadImageKey(ctx, data)
	if err != nil {
		return "", err
	}
	slog.Debug(p.tag()+": rich card image ready", "host", richCardImageURLHost(rawURL), "mime", mimeType, "bytes", len(data))
	return imageKey, nil
}

func isRemoteRichCardImageURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func richCardImageURLHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Hostname()
}

func fetchRichCardRemoteImage(ctx context.Context, rawURL string) ([]byte, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, "", errors.New("invalid remote image URL")
	}

	client := &http.Client{
		Timeout: richCardImageFinalWait,
		Transport: &http.Transport{
			DialContext:           dialPublicRichCardImageContext,
			ResponseHeaderTimeout: richCardImageFinalWait,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			if !isRemoteRichCardImageURL(req.URL.String()) {
				return errors.New("redirected to unsupported image URL")
			}
			return nil
		},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "cc-connect-feishu-rich-card-image-resolver/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Debug("feishu: close rich card image response body", "error", err)
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("remote image HTTP status %d", resp.StatusCode)
	}
	if resp.ContentLength > richCardImageMaxBytes {
		return nil, "", fmt.Errorf("remote image too large: %d bytes", resp.ContentLength)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, richCardImageMaxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > richCardImageMaxBytes {
		return nil, "", fmt.Errorf("remote image exceeds %d bytes", richCardImageMaxBytes)
	}
	mimeType := http.DetectContentType(data)
	if !isSupportedRichCardImageMIME(mimeType) {
		return nil, "", fmt.Errorf("unsupported remote image MIME %q", mimeType)
	}
	return data, mimeType, nil
}

func dialPublicRichCardImageContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}

	var ips []net.IP
	if parsed := net.ParseIP(host); parsed != nil {
		ips = []net.IP{parsed}
	} else {
		resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		for _, addr := range resolved {
			ips = append(ips, addr.IP)
		}
	}

	var firstBlocked net.IP
	for _, ip := range ips {
		if isBlockedRichCardImageIP(ip) {
			if firstBlocked == nil {
				firstBlocked = ip
			}
			continue
		}
		dialer := &net.Dialer{Timeout: richCardImageFinalWait}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	if firstBlocked != nil {
		return nil, fmt.Errorf("remote image host resolved to blocked IP %s", firstBlocked.String())
	}
	return nil, errors.New("remote image host resolved to no usable IPs")
}

func isBlockedRichCardImageIP(ip net.IP) bool {
	addr, err := netip.ParseAddr(ip.String())
	if err != nil {
		return true
	}
	addr = addr.Unmap()
	return !addr.IsGlobalUnicast() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		richCardImageIPInBlockedPrefix(addr)
}

func richCardImageIPInBlockedPrefix(addr netip.Addr) bool {
	for _, prefix := range blockedRichCardImagePrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func isSupportedRichCardImageMIME(mimeType string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/png", "image/jpeg", "image/gif", "image/bmp", "image/webp":
		return true
	default:
		return false
	}
}

func markdownLinesWithOffsets(text string) []markdownLine {
	if text == "" {
		return nil
	}
	parts := strings.SplitAfter(text, "\n")
	lines := make([]markdownLine, 0, len(parts))
	offset := 0
	for _, part := range parts {
		if part == "" {
			continue
		}
		next := offset + len(part)
		lines = append(lines, markdownLine{text: part, start: offset, end: next})
		offset = next
	}
	return lines
}

func isMarkdownTableRow(line string) bool {
	trimmed := strings.TrimSpace(line)
	return len(trimmed) >= 2 && strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|")
}

func isMarkdownTableSeparator(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !isMarkdownTableRow(trimmed) {
		return false
	}
	hasDash := false
	for _, r := range trimmed {
		switch r {
		case '|', '-', ':', ' ':
			if r == '-' {
				hasDash = true
			}
		default:
			return false
		}
	}
	return hasDash
}

func findMarkdownTablesOutsideCodeBlocks(text string) []markdownTextMatch {
	lines := markdownLinesWithOffsets(text)
	var matches []markdownTextMatch
	inCodeBlock := false
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i].text)
		if strings.HasPrefix(trimmed, "```") {
			inCodeBlock = !inCodeBlock
			continue
		}
		if inCodeBlock || i+1 >= len(lines) || !isMarkdownTableRow(lines[i].text) || !isMarkdownTableSeparator(lines[i+1].text) {
			continue
		}
		start := lines[i].start
		end := lines[i+1].end
		j := i + 2
		for j < len(lines) && isMarkdownTableRow(lines[j].text) {
			end = lines[j].end
			j++
		}
		matches = append(matches, markdownTextMatch{
			start: start,
			end:   end,
			raw:   strings.TrimSpace(text[start:end]),
		})
		i = j - 1
	}
	return matches
}

func wrapTablesBeyondLimit(text string, matches []markdownTextMatch, keepCount int) string {
	if len(matches) <= keepCount {
		return text
	}
	if keepCount < 0 {
		keepCount = 0
	}
	result := text
	for i := len(matches) - 1; i >= keepCount; i-- {
		match := matches[i]
		replacement := "```\n" + match.raw + "\n```"
		result = result[:match.start] + replacement + result[match.end:]
	}
	return result
}

func sanitizeCardMarkdownTables(text string, remainingBudget int) (string, int) {
	matches := findMarkdownTablesOutsideCodeBlocks(text)
	if len(matches) <= remainingBudget {
		return text, remainingBudget - len(matches)
	}
	return wrapTablesBeyondLimit(text, matches, remainingBudget), 0
}

func stripInvalidFeishuCardImages(text string) string {
	if !strings.Contains(text, "![") {
		return text
	}
	return feishuCardImagePattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := feishuCardImagePattern.FindStringSubmatch(match)
		if len(parts) == 3 && strings.HasPrefix(parts[2], "img_") {
			return match
		}
		return ""
	})
}

func protectFencedCodeBlocks(text string) (string, []string) {
	var blocks []string
	var b strings.Builder
	for i := 0; i < len(text); {
		start := strings.Index(text[i:], "```")
		if start < 0 {
			b.WriteString(text[i:])
			break
		}
		start += i
		end := strings.Index(text[start+3:], "```")
		if end < 0 {
			b.WriteString(text[i:])
			break
		}
		end += start + 6
		b.WriteString(text[i:start])
		placeholder := fmt.Sprintf("\x00CC_FEISHU_CODE_BLOCK_%d\x00", len(blocks))
		blocks = append(blocks, text[start:end])
		b.WriteString(placeholder)
		i = end
	}
	return b.String(), blocks
}

func restoreFencedCodeBlocks(text string, blocks []string) string {
	for i, block := range blocks {
		placeholder := fmt.Sprintf("\x00CC_FEISHU_CODE_BLOCK_%d\x00", i)
		text = strings.ReplaceAll(text, placeholder, block)
	}
	return text
}

func optimizeFeishuCardMarkdown(text string) string {
	protected, blocks := protectFencedCodeBlocks(text)
	if regexp.MustCompile(`(?m)^#{1,3} `).MatchString(protected) {
		protected = regexp.MustCompile(`(?m)^#{2,6} (.+)$`).ReplaceAllString(protected, "##### $1")
		protected = regexp.MustCompile(`(?m)^# (.+)$`).ReplaceAllString(protected, "#### $1")
	}
	protected = regexp.MustCompile(`\n{3,}`).ReplaceAllString(protected, "\n\n")
	return restoreFencedCodeBlocks(protected, blocks)
}

func prepareCardMarkdown(text string) string {
	prepared := sanitizeMarkdownURLs(preprocessFeishuMarkdown(text))
	prepared = stripInvalidFeishuCardImages(prepared)
	return optimizeFeishuCardMarkdown(prepared)
}

func sanitizeCardMarkdownSegmentsForCard(texts []string) []string {
	out := make([]string, len(texts))
	remainingBudget := feishuCardTableLimit
	for i, text := range texts {
		prepared := prepareCardMarkdown(text)
		prepared, remainingBudget = sanitizeCardMarkdownTables(prepared, remainingBudget)
		out[i] = prepared
	}
	return out
}

func sanitizeCardMarkdownForCard(text string) string {
	return sanitizeCardMarkdownSegmentsForCard([]string{text})[0]
}

func richStepDisplayName(step core.ToolStep) string {
	if step.Kind == core.ToolStepKindThinking {
		return "Thinking"
	}
	return buildToolDisplay(step.Name, step.Summary).Title
}

func richStepBody(step core.ToolStep) string {
	name := richStepDisplayName(step)
	summary := buildToolDisplay(step.Name, step.Summary).Detail
	if summary == "" {
		summary = name
	}
	if step.Kind == core.ToolStepKindThinking {
		return summary
	}

	lines := []string{summary}
	var statusParts []string
	status := strings.TrimSpace(step.Status)
	if status != "" {
		statusParts = append(statusParts, "status: "+status)
	} else if step.Success != nil {
		if *step.Success {
			statusParts = append(statusParts, "status: ok")
		} else {
			statusParts = append(statusParts, "status: failed")
		}
	}
	if step.ExitCode != nil {
		statusParts = append(statusParts, fmt.Sprintf("exit: %d", *step.ExitCode))
	}
	if len(statusParts) > 0 {
		lines = append(lines, strings.Join(statusParts, " | "))
	}
	if result := strings.TrimSpace(step.Result); result != "" {
		lines = append(lines, result)
	}
	return strings.Join(lines, "\n")
}

// normalizeCardJSON validates and trims a complete Feishu Card 2.0 payload.
// Agent-provided cards are otherwise opaque: their body elements, including
// native chart/chart_spec elements, are passed to Feishu unchanged.
func normalizeCardJSON(content string) (string, bool) {
	trimmed := strings.TrimSpace(content)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return "", false
	}
	var card struct {
		Schema string `json:"schema"`
		Body   struct {
			Elements json.RawMessage `json:"elements"`
		} `json:"body"`
	}
	if err := json.Unmarshal([]byte(trimmed), &card); err != nil || card.Schema != "2.0" || len(card.Body.Elements) == 0 {
		return "", false
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(card.Body.Elements, &elements); err != nil || elements == nil {
		return "", false
	}
	return trimmed, true
}

// isCardJSON reports whether content is a complete Feishu Card 2.0 payload.
func isCardJSON(content string) bool {
	_, ok := normalizeCardJSON(content)
	return ok
}

// isIncompleteJSONObject identifies a streamed JSON object that has not
// reached its closing tokens yet. Feishu preview paths use this to avoid
// exposing partial Card 2.0 JSON as user-visible markdown.
func isIncompleteJSONObject(content string) bool {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" || trimmed[0] != '{' || json.Valid([]byte(trimmed)) {
		return false
	}
	var value any
	err := json.Unmarshal([]byte(trimmed), &value)
	return err != nil && strings.Contains(err.Error(), "unexpected end of JSON input")
}

// buildCardJSONWithStatus builds a Feishu card JSON with a colored header
// reflecting the given status. Used as a fallback when rich-card assembly fails.
func buildCardJSONWithStatus(content string, status core.CardStatus) string {
	content = sanitizeCardMarkdownForCard(content)
	template := "grey"
	switch status {
	case core.CardStatusWorking, core.CardStatusThinking:
		template = "blue"
	case core.CardStatusDone:
		template = "green"
	case core.CardStatusError:
		template = "red"
	}
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"width_mode": "default", // schema 2.0 field; was wide_screen_mode (schema 1.0)
		},
		"header": map[string]any{
			"template": template,
			"title":    map[string]any{"tag": "plain_text", "content": ""},
		},
		"body": map[string]any{
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": content,
				},
			},
		},
	}
	b, _ := json.Marshal(card)
	return string(b)
}

func splitRichStepsByLane(steps []core.ToolStep) (reasoning []core.ToolStep, tools []core.ToolStep) {
	for _, step := range steps {
		if step.Kind == core.ToolStepKindThinking {
			reasoning = append(reasoning, step)
			continue
		}
		tools = append(tools, step)
	}
	return reasoning, tools
}

func richLaneTitle(label string, count int) string {
	if count > 0 {
		return fmt.Sprintf("%s (%d)", label, count)
	}
	return label
}

func richStepRowContent(step core.ToolStep) string {
	body := richStepBody(step)
	if step.Kind == core.ToolStepKindThinking {
		return body
	}
	name := richStepDisplayName(step)
	if body == name || strings.HasPrefix(body, name+"\n") {
		return body
	}
	return name + "\n" + body
}

func richStepElement(step core.ToolStep) map[string]any {
	text := map[string]any{
		"tag":       "plain_text",
		"content":   richStepRowContent(step),
		"text_size": "notation",
	}
	elem := map[string]any{
		"tag":  "div",
		"text": text,
	}
	if step.Kind == core.ToolStepKindThinking {
		text["text_color"] = "grey"
		elem["icon"] = map[string]any{"tag": "standard_icon", "token": reasoningToolIcon}
		return elem
	}
	elem["icon"] = map[string]any{"tag": "standard_icon", "token": buildToolDisplay(step.Name, step.Summary).IconToken}
	return elem
}

func richPlaceholderElement(text string) map[string]any {
	return map[string]any{
		"tag": "div",
		"text": map[string]any{
			"tag":        "plain_text",
			"content":    text,
			"text_size":  "notation",
			"text_color": "grey",
		},
	}
}

func richPanelElements(steps []core.ToolStep, emptyText string) []map[string]any {
	if len(steps) == 0 {
		return []map[string]any{richPlaceholderElement(emptyText)}
	}
	const maxPanelSteps = 10
	visible := steps
	hidden := 0
	if len(steps) > maxPanelSteps {
		hidden = len(steps) - maxPanelSteps
		visible = steps[hidden:]
	}
	elements := make([]map[string]any, 0, len(visible)+1)
	if hidden > 0 {
		elements = append(elements, richPlaceholderElement(fmt.Sprintf("... %d earlier steps hidden", hidden)))
	}
	for _, step := range visible {
		elements = append(elements, richStepElement(step))
	}
	return elements
}

// buildRichPanel panels start collapsed for the same reason as buildProgressPanel.
func buildRichPanel(title string, elements []map[string]any) map[string]any {
	return map[string]any{
		"tag":              "collapsible_panel",
		"expanded":         false,
		"background_color": "grey",
		"header": map[string]any{
			"title": map[string]any{"tag": "plain_text", "content": title},
		},
		"border":           map[string]any{"color": "grey"},
		"vertical_spacing": "8px",
		"padding":          "4px 8px",
		"elements":         elements,
	}
}

const maxRichCardJSONBytes = 28000

type richCardOptions struct {
	streamingConfig map[string]any
}

// buildRichCard renders a Card 2.0 "single-card" turn with collapsible
// reasoning/tool panels, streaming markdown body, status-colored header, and a
// pre-composed multi-line statusFooter (engine-owned, includes elapsed).
func buildRichCard(status core.CardStatus, _ string, steps []core.ToolStep, markdown string, streaming bool, statusFooter string, options ...richCardOptions) string {
	if cardJSON, ok := normalizeCardJSON(markdown); ok {
		return cardJSON
	}
	if isIncompleteJSONObject(markdown) {
		markdown = ""
	}
	b, err := buildRichCardJSONBytes(status, steps, markdown, streaming, statusFooter, options...)
	if err != nil {
		slog.Debug("feishu: build rich card marshal failed, fallback to basic card", "error", err)
		return buildCardJSONWithStatus(markdown, status)
	}
	if len(b) <= maxRichCardJSONBytes {
		return string(b)
	}

	// Keep Card 2.0 visible when long tool/reasoning history would exceed the
	// Feishu payload limit. Dropping to a body-only fallback is unsafe because
	// Codex intermediate messages often live only in panels, leaving markdown
	// empty and producing a blank white card on update.
	for _, limit := range []struct {
		perLane int
		textLen int
	}{
		{perLane: 10, textLen: 180},
		{perLane: 6, textLen: 120},
		{perLane: 3, textLen: 80},
	} {
		compactSteps := compactRichStepsForCardSize(steps, limit.perLane, limit.textLen)
		compact, err := buildRichCardJSONBytes(status, compactSteps, markdown, streaming, statusFooter, options...)
		if err == nil && len(compact) <= maxRichCardJSONBytes {
			slog.Debug("feishu: rich card exceeded size limit, compacted panels",
				"original_size", len(b),
				"compacted_size", len(compact),
				"steps", len(steps),
				"compacted_steps", len(compactSteps),
			)
			return string(compact)
		}
	}

	fallbackMarkdown := markdown
	if strings.TrimSpace(fallbackMarkdown) == "" {
		fallbackMarkdown = compactRichFallbackMarkdown(steps)
	}
	slog.Debug("feishu: rich card exceeds size limit, fallback to compact markdown card", "size", len(b))
	return buildCardJSONWithStatus(fallbackMarkdown, status)
}

func buildRichCardJSONBytes(status core.CardStatus, steps []core.ToolStep, markdown string, streaming bool, statusFooter string, options ...richCardOptions) ([]byte, error) {
	reasoningSteps, toolSteps := splitRichStepsByLane(steps)
	panelMaps := make([]map[string]any, 0, 2)
	if len(reasoningSteps) > 0 {
		panelMaps = append(panelMaps, buildRichPanel(
			richLaneTitle("Reasoning", len(reasoningSteps)),
			richPanelElements(reasoningSteps, "Thinking..."),
		))
	}
	if len(toolSteps) > 0 {
		panelMaps = append(panelMaps, buildRichPanel(
			richLaneTitle("Tools", len(toolSteps)),
			richPanelElements(toolSteps, "No tool steps"),
		))
	}
	if len(panelMaps) == 0 && streaming {
		panelMaps = append(panelMaps, buildRichPanel("Reasoning", richPanelElements(nil, "Thinking...")))
	}

	markdownMap := map[string]any{
		"tag":        "markdown",
		"element_id": richCardMainTextElementID, // required for cardkit-v1 streaming text update
		"content":    sanitizeCardMarkdownForCard(markdown),
	}

	// Footer: engine pre-composes a multi-line statusFooter (lines separated by \n).
	// Each line renders as its own dim "notation"-sized markdown block so they
	// visually sit below the body without being mistaken for content. Skip
	// rendering when statusFooter is empty (footer disabled / nothing to show).
	var footerElements []map[string]any
	if statusFooter != "" {
		for _, line := range strings.Split(statusFooter, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			footerElements = append(footerElements, map[string]any{
				"tag":       "markdown",
				"content":   sanitizeCardMarkdownForCard(line),
				"text_size": "notation",
			})
		}
	}

	var elements []map[string]any
	if len(panelMaps) > 0 {
		elements = append(elements, panelMaps...)
		elements = append(elements, markdownMap)
	} else {
		elements = append(elements, markdownMap)
	}
	if len(footerElements) > 0 {
		// Insert a horizontal separator between body and footer so the boundary is clear.
		elements = append(elements, map[string]any{"tag": "hr"})
		elements = append(elements, footerElements...)
	}

	// Header template color follows status.
	headerTemplate := "blue"
	headerTitle := pickThinkingVerb()
	switch status {
	case core.CardStatusDone:
		headerTemplate = "green"
		headerTitle = "Done"
	case core.CardStatusError:
		headerTemplate = "red"
		headerTitle = "Error"
	case core.CardStatusThinking, core.CardStatusWorking:
		headerTemplate = "blue"
		headerTitle = pickThinkingVerb()
	}

	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"streaming_mode":             streaming,
			"update_multi":               true,
			"enable_forward_interaction": true,
		},
		"header": map[string]any{
			"template": headerTemplate,
			"title":    map[string]any{"tag": "plain_text", "content": headerTitle},
		},
		"body": map[string]any{"elements": elements},
	}

	if streaming && len(options) > 0 && len(options[0].streamingConfig) > 0 {
		card["config"].(map[string]any)["streaming_config"] = options[0].streamingConfig
	}
	return json.Marshal(card)
}

func compactRichStepsForCardSize(steps []core.ToolStep, perLaneLimit, textLimit int) []core.ToolStep {
	if len(steps) == 0 || perLaneLimit <= 0 {
		return nil
	}
	kept := make([]core.ToolStep, 0, min(len(steps), perLaneLimit*2))
	reasoning := 0
	tools := 0
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if step.Kind == core.ToolStepKindThinking {
			if reasoning >= perLaneLimit {
				continue
			}
			reasoning++
		} else {
			if tools >= perLaneLimit {
				continue
			}
			tools++
		}
		kept = append(kept, compactRichStepText(step, textLimit))
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return kept
}

func compactRichStepText(step core.ToolStep, textLimit int) core.ToolStep {
	step.Summary = compactRichText(step.Summary, textLimit)
	step.Result = compactRichText(step.Result, textLimit)
	return step
}

func compactRichText(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	rs := []rune(strings.TrimSpace(s))
	if len(rs) <= maxRunes {
		return string(rs)
	}
	return string(rs[:maxRunes]) + "..."
}

func compactRichFallbackMarkdown(steps []core.ToolStep) string {
	compactSteps := compactRichStepsForCardSize(steps, 3, 120)
	if len(compactSteps) == 0 {
		return ""
	}
	lines := []string{"Card content is large; showing recent activity:"}
	for _, step := range compactSteps {
		line := strings.TrimSpace(richStepRowContent(step))
		if line == "" {
			continue
		}
		line = strings.ReplaceAll(line, "\n", " - ")
		lines = append(lines, "- "+line)
	}
	return strings.Join(lines, "\n")
}

func splitMarkdownByTables(md string, maxTables int) []string {
	if maxTables <= 0 {
		return []string{md}
	}
	matches := findMarkdownTablesOutsideCodeBlocks(md)
	if len(matches) <= maxTables {
		return []string{md}
	}
	parts := make([]string, 0, (len(matches)+maxTables-1)/maxTables)
	start := 0
	for i := maxTables; i < len(matches); i += maxTables {
		end := matches[i-1].end
		parts = append(parts, strings.TrimSpace(md[start:end]))
		start = end
	}
	parts = append(parts, strings.TrimSpace(md[start:]))
	return parts
}

// BuildRichCard implements core.RichCardSupporter. The engine pre-composes
// statusFooter (multi-line, '\n'-separated) and passes it through; the renderer
// splits it back into one dim notation block per line.
func (p *Platform) BuildRichCard(status core.CardStatus, title string, steps []core.ToolStep, markdown string, streaming bool, statusFooter string) string {
	return buildRichCard(status, title, steps, markdown, streaming, statusFooter, richCardOptions{streamingConfig: p.streamingConfig})
}

// SplitMarkdownByTables implements core.MarkdownTableSplitter.
func (p *Platform) SplitMarkdownByTables(md string) []string {
	return splitMarkdownByTables(md, feishuCardTableLimit)
}

// SetPreviewStatus updates the card header color to reflect the agent's current state.
func (p *Platform) SetPreviewStatus(previewHandle any, status core.CardStatus) {
	h, ok := previewHandle.(*feishuPreviewHandle)
	if !ok {
		return
	}

	h.mu.Lock()
	h.status = status
	lastContent := h.lastContent
	h.mu.Unlock()

	if lastContent == "" {
		return
	}
	if isCardJSON(lastContent) {
		// Agent-provided Card 2.0 payloads own their header and visual status.
		// Rebuilding them as markdown here would discard native chart elements.
		return
	}
	cardJSON := buildCardJSONWithStatus(lastContent, status)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp, err := p.client.Im.Message.Patch(ctx, larkim.NewPatchMessageReqBuilder().
		MessageId(h.messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(cardJSON).
			Build()).
		Build())
	if err != nil {
		slog.Debug("feishu: set preview status patch failed", "error", err)
		return
	}
	if !resp.Success() {
		slog.Debug("feishu: set preview status patch failed", "code", resp.Code, "msg", resp.Msg)
	}
}
