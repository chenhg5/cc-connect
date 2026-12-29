package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

var telegramConvertAudioToOpus = core.ConvertAudioToOpus

func init() {
	core.RegisterPlatform("telegram", New)
}

type replyContext struct {
	chatID    int64
	threadID  int
	messageID int
}

type callbackPendingKind int

const (
	callbackPendingReply callbackPendingKind = iota + 1
	callbackPendingButtons
	callbackPendingPrompt
)

type callbackPendingEdit struct {
	kind        callbackPendingKind
	content     string
	buttons     [][]core.ButtonOption
	prompt      string
	placeholder string
}

// callbackReplyState tracks whether an in-place edit of the callback message
// already happened, so the callback handler can fall back to collapsing the
// old keyboard only when the command produced no in-place response.
type callbackReplyState struct {
	edited    atomic.Bool
	expiresAt time.Time
	// deferred is set on strict-inbound callbacks: the handler runs before
	// durable admission succeeds, so in-place edits are buffered until the
	// claim result is known (a rejected claim must not alter the card).
	deferred bool
	pending  *callbackPendingEdit
}

type callbackReplyKey struct {
	chatID    int64
	messageID int
}

const callbackReplyStateTTL = 2 * time.Minute

func (p *Platform) registerCallbackReply(chatID int64, messageID int, st *callbackReplyState) {
	if messageID == 0 {
		return
	}
	st.expiresAt = time.Now().Add(callbackReplyStateTTL)
	p.callbackMu.Lock()
	if p.callbackStates == nil {
		p.callbackStates = make(map[callbackReplyKey]*callbackReplyState)
	}
	now := time.Now()
	for key, old := range p.callbackStates {
		if now.After(old.expiresAt) {
			delete(p.callbackStates, key)
		}
	}
	p.callbackStates[callbackReplyKey{chatID: chatID, messageID: messageID}] = st
	p.callbackMu.Unlock()
}

// takeCallbackReply returns (and removes) the live callback state for a bot
// message so the next in-place reply edits it and later unrelated replies do
// not accidentally keep editing the same message.
func (p *Platform) takeCallbackReply(chatID int64, messageID int) *callbackReplyState {
	if messageID == 0 {
		return nil
	}
	key := callbackReplyKey{chatID: chatID, messageID: messageID}
	p.callbackMu.Lock()
	defer p.callbackMu.Unlock()
	st := p.callbackStates[key]
	if st == nil {
		return nil
	}
	delete(p.callbackStates, key)
	if time.Now().After(st.expiresAt) {
		return nil
	}
	return st
}

func (p *Platform) dropCallbackReply(chatID int64, messageID int) {
	if messageID == 0 {
		return
	}
	p.callbackMu.Lock()
	delete(p.callbackStates, callbackReplyKey{chatID: chatID, messageID: messageID})
	p.callbackMu.Unlock()
}

// telegramBot abstracts the Telegram bot API methods for testability.
// *tgbot.Bot satisfies this interface.
type telegramBot interface {
	SendMessage(ctx context.Context, params *tgbot.SendMessageParams) (*models.Message, error)
	SendPhoto(ctx context.Context, params *tgbot.SendPhotoParams) (*models.Message, error)
	SendDocument(ctx context.Context, params *tgbot.SendDocumentParams) (*models.Message, error)
	SendVoice(ctx context.Context, params *tgbot.SendVoiceParams) (*models.Message, error)
	SendAudio(ctx context.Context, params *tgbot.SendAudioParams) (*models.Message, error)
	SendChatAction(ctx context.Context, params *tgbot.SendChatActionParams) (bool, error)
	EditMessageText(ctx context.Context, params *tgbot.EditMessageTextParams) (*models.Message, error)
	EditMessageReplyMarkup(ctx context.Context, params *tgbot.EditMessageReplyMarkupParams) (*models.Message, error)
	DeleteMessage(ctx context.Context, params *tgbot.DeleteMessageParams) (bool, error)
	AnswerCallbackQuery(ctx context.Context, params *tgbot.AnswerCallbackQueryParams) (bool, error)
	SetMyCommands(ctx context.Context, params *tgbot.SetMyCommandsParams) (bool, error)
	GetFile(ctx context.Context, params *tgbot.GetFileParams) (*models.File, error)
	FileDownloadLink(f *models.File) string
	SetMessageReaction(ctx context.Context, params *tgbot.SetMessageReactionParams) (bool, error)
}

type backoffTimer interface {
	C() <-chan time.Time
	Stop() bool
}

type typingTicker interface {
	C() <-chan time.Time
	Stop()
}

type retryCause int

const (
	retryCauseInitialConnectFailure retryCause = iota
	retryCauseReconnectFailure
	retryCauseConnectionLost
)

type retryLoopError struct {
	cause retryCause
	err   error
}

func (e *retryLoopError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *retryLoopError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

type stdlibBackoffTimer struct {
	*time.Timer
}

func (t *stdlibBackoffTimer) C() <-chan time.Time { return t.Timer.C }

type stdlibTypingTicker struct {
	*time.Ticker
}

func (t *stdlibTypingTicker) C() <-chan time.Time { return t.Ticker.C }

// botFactory creates a bot, returns it plus self user info and a blocking poll function.
type botFactory func(token string, onUpdate func(context.Context, *models.Update), httpClient *http.Client) (telegramBot, *models.User, func(context.Context), error)

type Platform struct {
	token                  string
	allowFrom              string
	allowChat              string // group/supergroup chat IDs allowed to reach the bot; empty or "*" = all
	strictInbound          bool
	strictEngine           *core.Engine
	groupReplyAll          bool
	shareSessionInChannel  bool
	enableReactions        bool
	forwardStickers        bool
	quietGroupQueueNotice  bool   // skip "message queued" acks in groups
	reactionEmoji          string // emoji used when enableReactions is on; default ⚡
	wakeWords              []string
	expandAutoDetails      bool
	progressStyle          string // "legacy" | "compact" — telegram has no rich card, so "card" is mapped to "compact"
	inlineUX               bool   // opt-in compact in-place button UX (set by New)
	callbackMu             sync.Mutex
	callbackStates         map[callbackReplyKey]*callbackReplyState
	httpClient             *http.Client
	offlineMessageMaxAge   time.Duration
	skippedOfflineMessages atomic.Int64
	localizer              atomic.Pointer[core.Localizer]

	mu                  sync.RWMutex
	bot                 telegramBot
	selfUser            *models.User
	handler             core.MessageHandler
	lifecycleHandler    core.PlatformLifecycleHandler
	cancel              context.CancelFunc
	stopping            bool
	generation          uint64
	unavailableNotified bool
	everConnected       bool
	newBot              botFactory
	newBackoffTimer     func(time.Duration) backoffTimer
	newTypingTicker     func(time.Duration) typingTicker
}

const (
	initialReconnectBackoff     = time.Second
	maxReconnectBackoff         = 30 * time.Second
	stableConnectionWindow      = 10 * time.Second
	defaultOfflineMessageMaxAge = 10 * time.Minute
)

func New(opts map[string]any) (core.Platform, error) {
	token, _ := opts["token"].(string)
	if token == "" {
		return nil, fmt.Errorf("telegram: token is required")
	}
	allowFrom, _ := opts["allow_from"].(string)
	core.CheckAllowFrom("telegram", allowFrom)
	allowChat, _ := opts["allow_chat"].(string)

	// Build HTTP client with optional proxy support.
	// Timeout must exceed the server-side long-poll duration (pollTimeout − 1s = 59s)
	// to avoid the HTTP client racing with Telegram's response. 90s gives 30s
	// headroom; larger uploads may need more time on slower connections (#539).
	httpTimeout := 90 * time.Second
	if raw, ok := opts["http_timeout_secs"]; ok {
		var seconds int64
		switch value := raw.(type) {
		case int:
			seconds = int64(value)
		case int64:
			seconds = value
		case float64:
			if value != math.Trunc(value) {
				return nil, fmt.Errorf("telegram: http_timeout_secs must be an integer between 61 and 3600")
			}
			seconds = int64(value)
		default:
			return nil, fmt.Errorf("telegram: http_timeout_secs must be an integer between 61 and 3600")
		}
		if seconds < 61 || seconds > 3600 {
			return nil, fmt.Errorf("telegram: http_timeout_secs must be between 61 and 3600")
		}
		httpTimeout = time.Duration(seconds) * time.Second
	}
	offlineMessageMaxAge := defaultOfflineMessageMaxAge
	if raw, ok := opts["offline_message_max_age_mins"]; ok {
		const maxMinutes = int64(math.MaxInt64 / int64(time.Minute))
		var minutes int64
		switch value := raw.(type) {
		case int:
			minutes = int64(value)
		case int64:
			minutes = value
		case float64:
			if math.IsNaN(value) || value != math.Trunc(value) || value < 0 || value > float64(maxMinutes) {
				return nil, fmt.Errorf("telegram: offline_message_max_age_mins must be a non-negative integer")
			}
			minutes = int64(value)
		default:
			return nil, fmt.Errorf("telegram: offline_message_max_age_mins must be a non-negative integer")
		}
		if minutes < 0 || minutes > maxMinutes {
			return nil, fmt.Errorf("telegram: offline_message_max_age_mins is out of range")
		}
		offlineMessageMaxAge = time.Duration(minutes) * time.Minute
	}
	httpClient := &http.Client{Timeout: httpTimeout}
	if proxyURL, _ := opts["proxy"].(string); proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("telegram: invalid proxy URL %q: %w", proxyURL, err)
		}
		proxyUser, _ := opts["proxy_username"].(string)
		proxyPass, _ := opts["proxy_password"].(string)
		if proxyUser != "" {
			u.User = url.UserPassword(proxyUser, proxyPass)
		}
		httpClient.Transport = &http.Transport{Proxy: http.ProxyURL(u)}
		slog.Info("telegram: using proxy", "proxy", u.Host, "auth", proxyUser != "")
	}

	groupReplyAll, _ := opts["group_reply_all"].(bool)
	shareSessionInChannel, _ := opts["share_session_in_channel"].(bool)
	strictInbound, _ := opts["strict_inbound_admission"].(bool)
	enableReactions, _ := opts["enable_reactions"].(bool)
	forwardStickers, _ := opts["forward_stickers"].(bool)
	quietGroupQueueNotice, _ := opts["quiet_group_queue_notice"].(bool)
	reactionEmoji, _ := opts["reaction_emoji"].(string)
	reactionEmoji = strings.TrimSpace(reactionEmoji)
	if reactionEmoji == "" {
		reactionEmoji = defaultReactionEmoji
	}
	expandAutoDetails, _ := opts["expand_auto_details"].(bool)

	// Default to "compact" so streaming edits work out of the box. Telegram has
	// no rich card UI, so "card" is normalized to "compact". Users can opt out
	// via progress_style = "legacy" to restore the old "send full text once"
	// behavior.
	progressStyle := "compact"
	if v, ok := opts["progress_style"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "":
			// keep default
		case "legacy":
			progressStyle = "legacy"
		case "compact", "card":
			progressStyle = "compact"
		default:
			return nil, fmt.Errorf("telegram: invalid progress_style %q (want legacy, compact, or card)", v)
		}
	}

	var wakeWords []string
	if v, ok := opts["wake_words"].(string); ok {
		wakeWords = parseWakeWords(v)
	}

	return &Platform{
		token:                 token,
		allowFrom:             allowFrom,
		allowChat:             allowChat,
		strictInbound:         strictInbound,
		groupReplyAll:         groupReplyAll,
		shareSessionInChannel: shareSessionInChannel,
		enableReactions:       enableReactions,
		forwardStickers:       forwardStickers,
		quietGroupQueueNotice: quietGroupQueueNotice,
		reactionEmoji:         reactionEmoji,
		wakeWords:             wakeWords,
		expandAutoDetails:     expandAutoDetails,
		progressStyle:         progressStyle,
		inlineUX:              true,
		httpClient:            httpClient,
		offlineMessageMaxAge:  offlineMessageMaxAge,
	}, nil
}

func (p *Platform) Name() string { return "telegram" }

func (p *Platform) RequiresStrictInboundAdmission() bool   { return p.strictInbound }
func (p *Platform) BindStrictInboundEngine(e *core.Engine) { p.strictEngine = e }
func (p *Platform) SessionIsShared(key string) bool {
	if !p.strictInbound || !p.shareSessionInChannel {
		return false
	}
	parts := strings.Split(key, ":")
	return (len(parts) == 2 || len(parts) == 3) && parts[0] == p.Name() && parts[1] != "" && (len(parts) == 2 || parts[2] != "")
}
func (p *Platform) SessionActorAllowed(key, actor string) bool {
	if !p.strictInbound {
		return true
	}
	if actor == "" || !core.AllowList(p.allowFrom, actor) {
		return false
	}
	parts := strings.Split(key, ":")
	if len(parts) < 2 || len(parts) > 4 || parts[0] != p.Name() {
		return false
	}
	for _, part := range parts[1:] {
		if part == "" {
			return false
		}
	}
	if p.shareSessionInChannel {
		return len(parts) == 2 || len(parts) == 3
	}
	return (len(parts) == 3 || len(parts) == 4) && parts[len(parts)-1] == actor
}

type strictTelegramDelivery struct {
	token     *core.InboundAdmission
	committed bool
}

// ProgressStyle reports the streaming-progress style for this platform.
//
// Telegram supports MessageUpdater.UpdateMessage, so we default to "compact"
// to enable progressive edits of long agent responses. Without this, the
// engine falls back to legacy mode and sends the entire reply (which can be
// 30k+ characters) in one final p.Send — users perceive it as "spinner spins
// for minutes, then a wall of text appears".
//
// To restore the old single-send behavior set progress_style = "legacy" in
// the platform options.
func (p *Platform) ProgressStyle() string {
	if p == nil || p.progressStyle == "" {
		return "compact"
	}
	return p.progressStyle
}

func (p *Platform) SupportsCommentaryFlush() bool { return true }

func (p *Platform) Start(handler core.MessageHandler) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopping {
		return fmt.Errorf("telegram: platform stopped")
	}
	if p.newBot == nil {
		p.newBot = defaultNewBot
	}
	if p.newBackoffTimer == nil {
		p.newBackoffTimer = func(d time.Duration) backoffTimer {
			return &stdlibBackoffTimer{Timer: time.NewTimer(d)}
		}
	}
	if p.newTypingTicker == nil {
		p.newTypingTicker = func(d time.Duration) typingTicker {
			return &stdlibTypingTicker{Ticker: time.NewTicker(d)}
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	p.handler = handler
	p.cancel = cancel
	p.bot = nil
	p.selfUser = nil

	go p.connectLoop(ctx)
	return nil
}

func (p *Platform) SetLifecycleHandler(h core.PlatformLifecycleHandler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lifecycleHandler = h
}

func defaultNewBot(token string, onUpdate func(context.Context, *models.Update), httpClient *http.Client) (telegramBot, *models.User, func(context.Context), error) {
	handler := func(ctx context.Context, b *tgbot.Bot, update *models.Update) {
		onUpdate(ctx, update)
	}
	opts := []tgbot.Option{
		tgbot.WithDefaultHandler(handler),
		tgbot.WithNotAsyncHandlers(),
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: time.Minute}
	}
	opts = append(opts, tgbot.WithHTTPClient(time.Minute, telegramReplyPollClient{client: httpClient}),
		tgbot.WithErrorsHandler(func(err error) { logTelegramBotError(err, token) }))
	b, err := tgbot.New(token, opts...)
	if err != nil {
		return nil, nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	me, err := b.GetMe(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("getMe: %w", err)
	}

	// Start polling with Telegram's pending updates intact. A getUpdates call
	// with offset=-1 acknowledges earlier offline messages before we see them.
	self := &models.User{ID: me.ID, IsBot: me.IsBot, FirstName: me.FirstName, Username: me.Username}
	return newRateLimitRetryBot(b), self, b.Start, nil
}

func (p *Platform) connectLoop(ctx context.Context) {
	backoff := initialReconnectBackoff

	for {
		if ctx.Err() != nil || p.isStopping() {
			return
		}

		startedAt := time.Now()
		err := p.runConnection(ctx)
		if ctx.Err() != nil || p.isStopping() {
			return
		}

		wait := backoff
		if time.Since(startedAt) >= stableConnectionWindow {
			wait = initialReconnectBackoff
			backoff = initialReconnectBackoff
		} else if backoff < maxReconnectBackoff {
			backoff *= 2
			if backoff > maxReconnectBackoff {
				backoff = maxReconnectBackoff
			}
		}

		if err != nil {
			cause := retryCauseReconnectFailure
			if retryErr, ok := err.(*retryLoopError); ok {
				cause = retryErr.cause
			}
			slog.Warn(retryLogMessage(cause), "error", err, "backoff", wait)
			if cause == retryCauseInitialConnectFailure || cause == retryCauseReconnectFailure {
				p.notifyUnavailable(err)
			}
		}

		timer := p.makeBackoffTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
	}
}

func (p *Platform) runConnection(ctx context.Context) error {
	factory := p.getNewBot()
	b, me, startPoll, err := factory(p.token, p.processUpdate, p.httpClient)
	if err != nil {
		cause := retryCauseInitialConnectFailure
		if p.hasEverConnected() {
			cause = retryCauseReconnectFailure
		}
		return &retryLoopError{
			cause: cause,
			err:   fmt.Errorf("telegram: connect failed: %w", err),
		}
	}
	if ctx.Err() != nil || p.isStopping() {
		return nil
	}

	gen, ok := p.publishBot(b, me)
	if !ok {
		return nil
	}

	slog.Info("telegram: connected", "bot", me.Username)
	p.emitReady(gen)
	summaryDone := make(chan struct{})
	stopSummary := make(chan struct{})
	go func() {
		defer close(summaryDone)
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				p.logSkippedOfflineMessages()
			case <-stopSummary:
				p.logSkippedOfflineMessages()
				return
			}
		}
	}()

	// Start polling — blocks until ctx is cancelled or connection drops.
	startPoll(ctx)
	close(stopSummary)
	<-summaryDone

	p.clearBot(gen, b)
	return nil
}

func (p *Platform) processUpdate(ctx context.Context, update *models.Update) {
	if update.CallbackQuery != nil {
		p.handleCallbackQuery(ctx, update.CallbackQuery)
		return
	}

	if update.Message == nil {
		return
	}
	p.handleMessage(ctx, update.Message)
}

func (p *Platform) handleMessage(ctx context.Context, msg *models.Message) {
	// Telegram retains updates while the bot is offline, so their timestamps
	// can predate this process. Message IDs are deduplicated by the engine.
	if p.offlineMessageMaxAge > 0 && msg.Date > 0 && time.Since(time.Unix(int64(msg.Date), 0)) > p.offlineMessageMaxAge {
		p.skippedOfflineMessages.Add(1)
		return
	}
	if msg.From == nil {
		return
	}

	userName := msg.From.Username
	if userName == "" {
		userName = strings.TrimSpace(msg.From.FirstName + " " + msg.From.LastName)
	}

	// Use MessageThreadID only when it meaningfully isolates a sub-session:
	//  - Forum groups (IsForum=true): Topics feature — thread ID is the topic ID.
	//  - Non-group chats (private, channel): thread ID is safe to use since
	//    there are no "reply threads" that would accidentally fragment sessions.
	// Regular groups (IsForum=false): thread replies produce a non-zero
	// MessageThreadID, but using it would split an existing session each time
	// a user replies to a specific message — so we ignore it there.
	isGroup := msg.Chat.Type == models.ChatTypeGroup || msg.Chat.Type == models.ChatTypeSupergroup
	threadID := 0
	if msg.Chat.IsForum || !isGroup {
		threadID = msg.MessageThreadID
	}
	if isGroup && !p.groupChatAllowed(msg.Chat.ID) {
		slog.Debug("telegram: message from unauthorized group chat", "chat", msg.Chat.ID)
		return
	}
	sessionKey := p.buildSessionKey(msg.Chat.ID, threadID, msg.From.ID)
	channelKey := buildChannelKey(msg.Chat.ID, threadID)

	userID := strconv.FormatInt(msg.From.ID, 10)
	if !core.AllowList(p.allowFrom, userID) {
		slog.Debug("telegram: message from unauthorized user", "user", userID)
		return
	}

	chatName := ""
	if isGroup {
		chatName = msg.Chat.Title
	}

	if isGroup && !p.groupReplyAll {
		slog.Debug("telegram: checking group message", "text_len", len(msg.Text), "is_command", isCommand(msg))
		if !p.isDirectedAtBot(msg) {
			return
		}
	}
	var delivery *strictTelegramDelivery
	if p.strictInbound {
		if p.strictEngine == nil || p.messageHandler() == nil || msg.ID <= 0 || msg.Date <= 0 || core.IsOldMessage(time.Unix(int64(msg.Date), 0)) {
			return
		}
		token, err := p.strictEngine.AdmitInbound(core.InboundAdmissionRequest{
			Platform: p, Namespace: channelKey, SessionKey: sessionKey,
			ActorID: userID, MessageID: strconv.Itoa(msg.ID),
			CreateTimeMs: int64(msg.Date) * 1000, TTL: 25 * time.Hour,
		})
		if err != nil {
			slog.Info("telegram: strict inbound admission rejected", "message_id", msg.ID, "error", err)
			return
		}
		delivery = &strictTelegramDelivery{token: token}
		defer func() {
			if !delivery.committed {
				_ = p.strictEngine.CancelInbound(delivery.token)
			} else if p.enableReactions {
				// A strict delivery must be durably claimed before this outbound effect.
				go p.reactToMessage(ctx, msg.Chat.ID, msg.ID, p.incomingReactionEmoji())
			}
		}()
	}

	rctx := replyContext{chatID: msg.Chat.ID, threadID: threadID, messageID: msg.ID}
	if p.enableReactions && delivery == nil {
		go p.reactToMessage(ctx, msg.Chat.ID, msg.ID, p.incomingReactionEmoji())
	}
	botName := p.botUsername()

	if msg.Dice != nil {
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			Content:    formatDiceContent(msg.Dice),
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			ReplyCtx:   rctx,
		}, msg, delivery)
		return
	}

	// Stickers are ignored unless forward_stickers is set, so enabling this
	// platform does not start agent turns for every sticker by default.
	if msg.Sticker != nil && p.forwardStickers {
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			Content:    formatStickerContent(msg.Sticker),
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			ReplyCtx:   rctx,
		}, msg, delivery)
		return
	}

	if len(msg.Photo) > 0 {
		best := msg.Photo[len(msg.Photo)-1]
		imgData, err := p.downloadAttachment(ctx, rctx, "photo", best.FileID, "", int64(best.FileSize))
		if err != nil {
			return
		}
		caption := stripBotMention(msg.Caption, botName)
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			Content:    caption,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Images:     []core.ImageAttachment{{MimeType: "image/jpeg", Data: imgData}},
			ReplyCtx:   rctx,
		}, msg, delivery)
		return
	}

	if msg.Voice != nil {
		slog.Debug("telegram: voice received", "user", userName, "duration", msg.Voice.Duration)
		audioData, err := p.downloadAttachment(ctx, rctx, "voice", msg.Voice.FileID, "", msg.Voice.FileSize)
		if err != nil {
			return
		}
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Audio: &core.AudioAttachment{
				MimeType: msg.Voice.MimeType,
				Data:     audioData,
				Format:   "ogg",
				Duration: msg.Voice.Duration,
			},
			ReplyCtx: rctx,
		}, msg, delivery)
		return
	}

	if msg.Audio != nil {
		slog.Debug("telegram: audio file received", "user", userName)
		audioData, err := p.downloadAttachment(ctx, rctx, "audio", msg.Audio.FileID, msg.Audio.FileName, msg.Audio.FileSize)
		if err != nil {
			return
		}
		format := "mp3"
		if msg.Audio.MimeType != "" {
			parts := strings.SplitN(msg.Audio.MimeType, "/", 2)
			if len(parts) == 2 {
				format = parts[1]
			}
		}
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Audio: &core.AudioAttachment{
				MimeType: msg.Audio.MimeType,
				Data:     audioData,
				Format:   format,
				Duration: msg.Audio.Duration,
			},
			ReplyCtx: rctx,
		}, msg, delivery)
		return
	}

	if msg.Document != nil {
		slog.Info("telegram: document received", "user", userName, "file_name", msg.Document.FileName, "mime", msg.Document.MimeType, "file_id", msg.Document.FileID)
		fileData, err := p.downloadAttachment(ctx, rctx, "document", msg.Document.FileID, msg.Document.FileName, msg.Document.FileSize)
		if err != nil {
			return
		}
		caption := stripBotMention(msg.Caption, botName)
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			Content:    caption,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Files:      []core.FileAttachment{{MimeType: msg.Document.MimeType, Data: fileData, FileName: msg.Document.FileName}},
			ReplyCtx:   rctx,
		}, msg, delivery)
		return
	}

	if msg.Location != nil {
		slog.Info("telegram: location received", "user", userName, "latitude", msg.Location.Latitude, "longitude", msg.Location.Longitude)
		p.dispatchMessage(&core.Message{
			SessionKey: sessionKey, Platform: "telegram",
			UserID: userID, UserName: userName, ChatName: chatName,
			MessageID:  strconv.Itoa(msg.ID),
			ChannelKey: channelKey,
			Location: &core.LocationAttachment{
				Latitude:             msg.Location.Latitude,
				Longitude:            msg.Location.Longitude,
				HorizontalAccuracy:   msg.Location.HorizontalAccuracy,
				LivePeriod:           msg.Location.LivePeriod,
				Heading:              msg.Location.Heading,
				ProximityAlertRadius: msg.Location.ProximityAlertRadius,
			},
			ReplyCtx: rctx,
		}, msg, delivery)
		return
	}
	if msg.Text == "" {
		return
	}

	text := stripBotMention(msg.Text, botName)
	slog.Debug("telegram: message received", "user", userName, "chat", msg.Chat.ID)
	p.dispatchMessage(&core.Message{
		SessionKey: sessionKey, Platform: "telegram",
		UserID: userID, UserName: userName, ChatName: chatName,
		Content:    text,
		MessageID:  strconv.Itoa(msg.ID),
		ChannelKey: channelKey,
		ReplyCtx:   rctx,
	}, msg, delivery)
}

func (p *Platform) logSkippedOfflineMessages() {
	if count := p.skippedOfflineMessages.Swap(0); count > 0 {
		slog.Info("telegram: skipped stale offline messages", "count", count)
	}
}

func (p *Platform) dispatchMessage(msg *core.Message, tgMsg *models.Message, delivery *strictTelegramDelivery) {
	// Enrich with platform-specific context (reply quotes, location text, etc.)
	var extras []string
	if replyText := enrichReplyContent(tgMsg); replyText != "" {
		extras = append(extras, replyText)
	}
	if locText := enrichLocation(msg); locText != "" {
		extras = append(extras, locText)
	}
	// Inline text_link entities: rewrite "label" → "[label](url)" so the agent
	// receives the URL. Telegram drops the href when forwarding plain text (#1207).
	msg.Content = enrichTextLinks(msg.Content, tgMsg.Entities)
	if tgMsg.Caption != "" {
		msg.Content = enrichTextLinks(msg.Content, tgMsg.CaptionEntities)
	}
	if len(extras) > 0 {
		msg.ExtraContent = strings.Join(extras, "\n")
	}
	if p.quietGroupQueueNotice && (tgMsg.Chat.Type == models.ChatTypeGroup || tgMsg.Chat.Type == models.ChatTypeSupergroup) {
		msg.QuietQueueNotice = true
	}

	handler := p.messageHandler()
	if handler == nil {
		return
	}
	if tgMsg.Date > 0 {
		msg.SentAtMs = int64(tgMsg.Date) * 1000
	}
	if delivery == nil {
		handler(p, msg)
		return
	}
	// The caller's session key may intentionally ignore a non-forum group
	// thread ID. Bind the namespace to that same channel key.
	msg.ChatID = msg.ChannelKey
	msg.UserMessageTimeMs = int64(tgMsg.Date) * 1000
	var err error
	if msg.Audio != nil {
		err = p.strictEngine.ReceiveAdmittedVoice(p, msg, delivery.token)
	} else {
		err = p.strictEngine.ReceiveAdmittedMessage(p, msg, []*core.InboundAdmission{delivery.token})
	}
	if err != nil {
		slog.Warn("telegram: strict inbound claim rejected", "message_id", msg.MessageID, "error", err)
		return
	}
	delivery.committed = true
}

func (p *Platform) messageHandler() core.MessageHandler {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.handler
}

// defaultReactionEmoji is the reaction added to incoming messages when
// enable_reactions is on and reaction_emoji is not set.
const defaultReactionEmoji = "⚡"

// incomingReactionEmoji returns the configured reaction for incoming messages.
func (p *Platform) incomingReactionEmoji() string {
	if p.reactionEmoji == "" {
		return defaultReactionEmoji
	}
	return p.reactionEmoji
}

// reactToMessage sets an emoji reaction on a Telegram message.
// It is called asynchronously so it never blocks the message dispatch path.
func (p *Platform) reactToMessage(ctx context.Context, chatID int64, messageID int, emoji string) {
	bot, err := p.connectedBot("react")
	if err != nil {
		return
	}
	if _, err := bot.SetMessageReaction(ctx, &tgbot.SetMessageReactionParams{
		ChatID:    chatID,
		MessageID: messageID,
		Reaction: []models.ReactionType{{
			Type:              models.ReactionTypeTypeEmoji,
			ReactionTypeEmoji: &models.ReactionTypeEmoji{Emoji: emoji},
		}},
	}); err != nil {
		slog.Debug("telegram: set reaction failed", "error", err)
	}
}

// groupChatAllowed reports whether a group or supergroup chat passes the
// allow_chat filter. Private chats are not filtered here; allow_from covers them.
func (p *Platform) groupChatAllowed(chatID int64) bool {
	return core.AllowList(p.allowChat, strconv.FormatInt(chatID, 10))
}

func isTelegramGroupChat(t models.ChatType) bool {
	return t == models.ChatTypeGroup || t == models.ChatTypeSupergroup
}

func (p *Platform) buildSessionKey(chatID int64, threadID int, userID int64) string {
	if p.shareSessionInChannel {
		if threadID != 0 {
			return fmt.Sprintf("telegram:%d:%d", chatID, threadID)
		}
		return fmt.Sprintf("telegram:%d", chatID)
	}
	if threadID != 0 {
		return fmt.Sprintf("telegram:%d:%d:%d", chatID, threadID, userID)
	}
	return fmt.Sprintf("telegram:%d:%d", chatID, userID)
}

func buildChannelKey(chatID int64, threadID int) string {
	if threadID != 0 {
		return fmt.Sprintf("%d:%d", chatID, threadID)
	}
	return strconv.FormatInt(chatID, 10)
}

func stripBotMention(text, botName string) string {
	if botName == "" {
		return text
	}
	text = strings.ReplaceAll(text, "@"+botName, "")
	return strings.TrimSpace(text)
}

// formatStickerContent describes a sticker as text instead of downloading it.
// Stickers are often animated (.tgs) or video (.webm) and cannot be passed as
// images directly, so the agent gets the emoji, the pack name and the file_id;
// the file_id lets a tool that has the bot token download the sticker if needed.
func formatStickerContent(sticker *models.Sticker) string {
	var b strings.Builder
	b.WriteString("[Telegram sticker]")
	if emoji := strings.TrimSpace(sticker.Emoji); emoji != "" {
		b.WriteString("\nemoji: " + emoji)
	}
	if set := strings.TrimSpace(sticker.SetName); set != "" {
		b.WriteString("\nset: " + set)
	}
	switch {
	case sticker.IsAnimated:
		b.WriteString("\nformat: animated (tgs)")
	case sticker.IsVideo:
		b.WriteString("\nformat: video (webm)")
	default:
		b.WriteString("\nformat: static (webp)")
	}
	b.WriteString("\nfile_id: " + strings.TrimSpace(sticker.FileID))
	return b.String()
}

// formatDiceContent renders a Telegram dice/animated-emoji message (🎲🎯🏀⚽🎳🎰)
// as plain text so the agent can see the emoji and the rolled value.
func formatDiceContent(dice *models.Dice) string {
	if dice == nil {
		return ""
	}
	emoji := strings.TrimSpace(dice.Emoji)
	if emoji == "" {
		emoji = "🎲"
	}
	v := dice.Value

	switch emoji {
	case "🎲":
		return fmt.Sprintf("[Rolled 🎲: %d/6]", v)
	case "🎯":
		label := "dart"
		switch v {
		case 6:
			label = "dart hit the bullseye"
		case 1:
			label = "dart missed the board"
		}
		return fmt.Sprintf("[Rolled 🎯: %s (%d/6)]", label, v)
	case "🏀":
		label := "basketball missed"
		if v >= 4 {
			label = "basketball scored"
		}
		return fmt.Sprintf("[Rolled 🏀: %s (%d/5)]", label, v)
	case "⚽":
		label := "football missed"
		if v >= 3 {
			label = "football scored"
		}
		return fmt.Sprintf("[Rolled ⚽: %s (%d/5)]", label, v)
	case "🎳":
		label := "bowling"
		switch v {
		case 6:
			label = "bowling strike"
		case 1:
			label = "bowling gutter ball"
		}
		return fmt.Sprintf("[Rolled 🎳: %s (%d/6)]", label, v)
	case "🎰":
		label := "slot machine"
		switch v {
		case 1:
			label = "slot machine triple BAR"
		case 22:
			label = "slot machine triple grapes"
		case 43:
			label = "slot machine triple lemons"
		case 64:
			label = "slot machine JACKPOT"
		}
		return fmt.Sprintf("[Rolled 🎰: %s (%d/64)]", label, v)
	default:
		return fmt.Sprintf("[Rolled %s: %d]", emoji, v)
	}
}

func (p *Platform) getNewBot() botFactory {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.newBot
}

func (p *Platform) makeBackoffTimer(d time.Duration) backoffTimer {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.newBackoffTimer(d)
}

func (p *Platform) isStopping() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.stopping
}

func (p *Platform) publishBot(b telegramBot, me *models.User) (uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopping {
		return 0, false
	}
	p.generation++
	p.bot = b
	p.selfUser = me
	return p.generation, true
}

func (p *Platform) emitReady(gen uint64) {
	p.mu.RLock()
	if p.stopping || p.generation != gen || p.bot == nil {
		p.mu.RUnlock()
		return
	}
	handler := p.lifecycleHandler
	p.mu.RUnlock()
	p.markReady()

	if handler != nil {
		handler.OnPlatformReady(p)
	}
}

func (p *Platform) clearBot(gen uint64, b telegramBot) {
	notify := false
	p.mu.Lock()
	if p.bot == b && p.generation == gen {
		p.bot = nil
		p.selfUser = nil
		notify = !p.stopping
	}
	p.mu.Unlock()

	if notify {
		p.notifyUnavailable(fmt.Errorf("telegram: connection lost"))
	}
}

func (p *Platform) connectedBot(action string) (telegramBot, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.bot == nil {
		return nil, fmt.Errorf("telegram: %s: bot not connected", action)
	}
	return p.bot, nil
}

func (p *Platform) botUsername() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.selfUser == nil {
		return ""
	}
	return p.selfUser.Username
}

func (p *Platform) hasEverConnected() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.everConnected
}

func (p *Platform) markReady() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.everConnected = true
	p.unavailableNotified = false
}

func (p *Platform) notifyUnavailable(err error) {
	var handler core.PlatformLifecycleHandler

	p.mu.Lock()
	if p.stopping || err == nil || p.unavailableNotified {
		p.mu.Unlock()
		return
	}
	p.unavailableNotified = true
	handler = p.lifecycleHandler
	p.mu.Unlock()

	if handler != nil {
		handler.OnPlatformUnavailable(p, err)
	}
}

func retryLogMessage(cause retryCause) string {
	switch cause {
	case retryCauseInitialConnectFailure:
		return "telegram: initial connection failed, retrying"
	case retryCauseConnectionLost:
		return "telegram: connection lost, retrying"
	default:
		return "telegram: reconnect failed, retrying"
	}
}

func (p *Platform) handleCallbackQuery(ctx context.Context, cb *models.CallbackQuery) {
	msg := cb.Message.Message
	if msg == nil {
		return
	}

	bot, err := p.connectedBot("callback query")
	if err != nil {
		slog.Debug("telegram: ignoring callback for disconnected bot", "error", err)
		return
	}

	data := cb.Data
	chatID := msg.Chat.ID
	msgID := msg.ID
	userID := strconv.FormatInt(cb.From.ID, 10)

	if !core.AllowList(p.allowFrom, userID) {
		slog.Debug("telegram: callback from unauthorized user", "user", userID)
		return
	}
	if isTelegramGroupChat(msg.Chat.Type) && !p.groupChatAllowed(chatID) {
		slog.Debug("telegram: callback from unauthorized group chat", "chat", chatID)
		return
	}

	// Answer the callback to clear the loading indicator
	if _, err := bot.AnswerCallbackQuery(ctx, &tgbot.AnswerCallbackQueryParams{CallbackQueryID: cb.ID}); err != nil {
		slog.Debug("telegram: answer callback failed", "error", err)
	}

	userName := cb.From.Username
	if userName == "" {
		userName = strings.TrimSpace(cb.From.FirstName + " " + cb.From.LastName)
	}

	isGroupChat := msg.Chat.Type == models.ChatTypeGroup || msg.Chat.Type == models.ChatTypeSupergroup
	threadID := 0
	// IsForum is not reliably present in the Chat object embedded in a CallbackQuery
	// message. Use MessageThreadID directly: non-zero means we're in a forum topic,
	// zero means a regular group (no topic isolation needed).
	if !isGroupChat || msg.MessageThreadID != 0 {
		threadID = msg.MessageThreadID
	}
	sessionKey := p.buildSessionKey(chatID, threadID, cb.From.ID)
	channelKey := buildChannelKey(chatID, threadID)
	if p.strictInbound && (cb.ID == "" || !p.SessionActorAllowed(sessionKey, userID)) {
		return
	}

	isGroup := isGroupChat
	chatName := ""
	if isGroup {
		chatName = msg.Chat.Title
	}
	rctx := replyContext{chatID: chatID, threadID: threadID, messageID: msgID}

	emptyMarkup := &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}}

	// Command callbacks (cmd:/lang en, cmd:/mode yolo, etc.)
	if strings.HasPrefix(data, "cmd:") {
		command := strings.TrimPrefix(data, "cmd:")
		callbackMsg := &core.Message{
			SessionKey: sessionKey, Platform: "telegram", UserID: userID,
			UserName: userName, ChatName: chatName, Content: command,
			MessageID: strconv.Itoa(msgID), ChannelKey: channelKey, ReplyCtx: rctx,
			FromCallback: true,
		}
		collapseCallback := func() {
			editText := msg.Text
			if label := callbackLabel(msg, data, command); label != "" {
				editText = msg.Text + "\n\n> " + label
			}
			if _, err := bot.EditMessageText(ctx, &tgbot.EditMessageTextParams{
				ChatID:      chatID,
				MessageID:   msgID,
				Text:        editText,
				ReplyMarkup: emptyMarkup,
			}); err != nil {
				slog.Debug("telegram: callback edit failed", "error", err)
			}
		}
		if !p.SupportsInlineUX() {
			// Legacy adapters/tests: collapse the card before dispatch so the
			// keyboard is gone even if the handler never replies.
			if p.strictInbound && !p.dispatchCallbackMessage(callbackMsg, cb.ID, channelKey) {
				return
			}
			collapseCallback()
			if !p.strictInbound {
				p.dispatchCallbackMessage(callbackMsg, cb.ID, channelKey)
			}
			return
		}
		// Inline UX: let the handler edit the callback message in place first.
		// Only when nothing edited it do we collapse it with the clicked label
		// (never an opaque token) and drop the old keyboard.
		cbState := &callbackReplyState{deferred: p.strictInbound}
		p.registerCallbackReply(chatID, msgID, cbState)
		if p.strictInbound {
			if !p.dispatchCallbackMessage(callbackMsg, cb.ID, channelKey) {
				p.dropCallbackReply(chatID, msgID)
				p.deliverCallbackPendingAsNew(ctx, chatID, threadID, msgID, cbState)
				return
			}
			p.applyCallbackPending(ctx, chatID, threadID, msgID, cbState)
			if !cbState.edited.Load() {
				collapseCallback()
			}
			return
		}
		p.dispatchCallbackMessage(callbackMsg, cb.ID, channelKey)
		if !cbState.edited.Load() {
			collapseCallback()
		}

		return
	}

	// AskUserQuestion callbacks (askq:qIdx:optIdx)
	if strings.HasPrefix(data, "askq:") {
		parts := strings.SplitN(data, ":", 3)
		choiceLabel := data
		if len(parts) == 3 {
			if msg.ReplyMarkup != nil {
				for _, row := range msg.ReplyMarkup.InlineKeyboard {
					for _, btn := range row {
						if btn.CallbackData == data {
							choiceLabel = "✅ " + btn.Text
						}
					}
				}
			}
		}

		origText := msg.Text
		if origText == "" {
			origText = "(question)"
		}
		callbackMsg := &core.Message{
			SessionKey: sessionKey, Platform: "telegram", UserID: userID,
			UserName: userName, ChatName: chatName, Content: data,
			MessageID: strconv.Itoa(msgID), ChannelKey: channelKey, ReplyCtx: rctx,
		}
		if p.strictInbound && !p.dispatchCallbackMessage(callbackMsg, cb.ID, channelKey) {
			return
		}
		if _, err := bot.EditMessageText(ctx, &tgbot.EditMessageTextParams{
			ChatID:      chatID,
			MessageID:   msgID,
			Text:        origText + "\n\n" + choiceLabel,
			ReplyMarkup: emptyMarkup,
		}); err != nil {
			slog.Debug("telegram: callback edit failed", "error", err)
		}
		if !p.strictInbound {
			p.dispatchCallbackMessage(callbackMsg, cb.ID, channelKey)
		}

		return
	}

	request, action, ok := core.ParsePermissionButton(data)
	if !ok {
		slog.Debug("telegram: unknown callback data", "data_len", len(data))
		return
	}
	responseText := strings.ReplaceAll(action, "_", " ")
	if request != "" {
		responseText = data
	}

	var choiceLabel string
	switch action {
	case "allow":
		choiceLabel = "✅ Allowed"
	case "deny":
		choiceLabel = "❌ Denied"
	case "allow_all":
		choiceLabel = "✅ Allow All"
	}

	origText := msg.Text
	if origText == "" {
		origText = "(permission request)"
	}
	callbackMsg := &core.Message{
		SessionKey: sessionKey, Platform: "telegram", UserID: userID,
		UserName: userName, ChatName: chatName, Content: responseText,
		MessageID: strconv.Itoa(msgID), ChannelKey: channelKey, ReplyCtx: rctx,
		IsPermissionResponse: true,
	}
	if p.strictInbound && !p.dispatchCallbackMessage(callbackMsg, cb.ID, channelKey) {
		return
	}
	if _, err := bot.EditMessageText(ctx, &tgbot.EditMessageTextParams{
		ChatID:      chatID,
		MessageID:   msgID,
		Text:        origText + "\n\n" + choiceLabel,
		ReplyMarkup: emptyMarkup,
	}); err != nil {
		slog.Debug("telegram: permission callback edit failed", "error", err)
	}
	if !p.strictInbound {
		p.dispatchCallbackMessage(callbackMsg, cb.ID, channelKey)
	}

}

func (p *Platform) dispatchCallbackMessage(msg *core.Message, callbackID, channelKey string) bool {
	if p.strictInbound {
		// Telegram's callback query has a unique provider ID and actual
		// clicker but no click timestamp. The bot card's date is not the click.
		msg.MessageID = callbackID
		msg.ChatID = channelKey
		msg.ProviderTimestampAbsent = true
		if p.strictEngine == nil {
			return false
		}
		return p.strictEngine.ReceiveTimestampFreeOriginal(p, msg)
	}
	p.handler(p, msg)
	return true
}

// isDirectedAtBot checks whether a group message is directed at this bot:
//   - Command with @thisbot suffix (e.g. /help@thisbot)
//   - Command without @suffix (broadcast to all bots — accept it)
//   - Command with @otherbot suffix → reject
//   - Non-command: accept if bot is @mentioned, message is a reply to bot,
//     or text/caption contains a configured wake word (wake_words option)
func (p *Platform) isDirectedAtBot(msg *models.Message) bool {
	p.mu.RLock()
	self := p.selfUser
	p.mu.RUnlock()
	if self == nil {
		slog.Debug("telegram: ignoring group routing, self user unknown")
		return false
	}
	botName := self.Username

	// Commands: /cmd or /cmd@botname
	if isCommand(msg) {
		atIdx := strings.Index(msg.Text, "@")
		spaceIdx := strings.Index(msg.Text, " ")
		cmdEnd := len(msg.Text)
		if spaceIdx > 0 {
			cmdEnd = spaceIdx
		}
		if atIdx > 0 && atIdx < cmdEnd {
			target := msg.Text[atIdx+1 : cmdEnd]
			slog.Debug("telegram: command with @suffix", "bot", botName, "target_len", len(target), "match", strings.EqualFold(target, botName))
			return strings.EqualFold(target, botName)
		}
		slog.Debug("telegram: command without @suffix, accepting", "bot", botName, "text_len", len(msg.Text))
		return true // /cmd without @suffix — accept
	}

	// Non-command: check @mention
	if msg.Entities != nil {
		for _, e := range msg.Entities {
			if e.Type == models.MessageEntityTypeMention {
				mention := extractEntityText(msg.Text, e.Offset, e.Length)
				slog.Debug("telegram: checking mention", "bot", botName, "mention_len", len(mention), "match", strings.EqualFold(mention, "@"+botName))
				if strings.EqualFold(mention, "@"+botName) {
					return true
				}
			}
		}
	}

	if p.containsWakeWord(msg.Text) {
		return true
	}

	// Check if replying to a message from this bot
	if msg.ReplyToMessage != nil && msg.ReplyToMessage.From != nil {
		slog.Debug("telegram: checking reply", "bot_id", self.ID, "reply_from_id", msg.ReplyToMessage.From.ID)
		if msg.ReplyToMessage.From.ID == self.ID {
			return true
		}
	}

	// Also check caption entities (for photos with captions)
	if msg.CaptionEntities != nil {
		for _, e := range msg.CaptionEntities {
			if e.Type == models.MessageEntityTypeMention {
				mention := extractEntityText(msg.Caption, e.Offset, e.Length)
				if strings.EqualFold(mention, "@"+botName) {
					return true
				}
			}
		}
	}

	if p.containsWakeWord(msg.Caption) {
		return true
	}

	slog.Debug("telegram: ignoring group message not directed at bot", "chat", msg.Chat.ID, "bot", botName, "text_len", len(msg.Text), "entity_count", len(msg.Entities))
	return false
}

// parseWakeWords splits a comma-separated wake_words option into trimmed,
// lower-cased, non-empty words.
func parseWakeWords(raw string) []string {
	var words []string
	for _, w := range strings.Split(raw, ",") {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
			words = append(words, w)
		}
	}
	return words
}

// containsWakeWord reports whether text contains any configured wake word
// (case-insensitive substring match). With no wake words configured it is
// always false, so default group routing is unchanged.
func (p *Platform) containsWakeWord(text string) bool {
	if len(p.wakeWords) == 0 || strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, w := range p.wakeWords {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

func isCommand(msg *models.Message) bool {
	for _, e := range msg.Entities {
		if e.Type == models.MessageEntityTypeBotCommand && e.Offset == 0 {
			return true
		}
	}
	return false
}

type inputRichMessage struct {
	Markdown            string `json:"markdown,omitempty"`
	HTML                string `json:"html,omitempty"`
	IsRTL               bool   `json:"is_rtl,omitempty"`
	SkipEntityDetection bool   `json:"skip_entity_detection,omitempty"`
}

type sendRichMessageParams struct {
	ChatID          any                          `json:"chat_id"`
	MessageThreadID int                          `json:"message_thread_id,omitempty"`
	RichMessage     inputRichMessage             `json:"rich_message"`
	ReplyParameters *models.ReplyParameters      `json:"reply_parameters,omitempty"`
	ReplyMarkup     *models.InlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

type editRichMessageParams struct {
	ChatID      any                          `json:"chat_id"`
	MessageID   int                          `json:"message_id"`
	RichMessage inputRichMessage             `json:"rich_message"`
	ReplyMarkup *models.InlineKeyboardMarkup `json:"reply_markup,omitempty"`
}

// richAPIAllowed reports whether the direct Bot API rich-message HTTP path
// should be attempted. A non-native telegramBot implementation (test stub)
// signals that the stub is the only API surface; a nil bot (tests injecting an
// httpClient transport) still uses the rich HTTP path.
func (p *Platform) richAPIAllowed() bool {
	p.mu.RLock()
	b := p.bot
	p.mu.RUnlock()
	if b == nil {
		return true
	}
	_, ok := b.(*tgbot.Bot)
	return ok
}

func (p *Platform) sendRichMessage(ctx context.Context, chatID any, threadID int, replyMsgID int, content string, markup *models.InlineKeyboardMarkup) (*models.Message, error) {
	if !p.richAPIAllowed() {
		return nil, fmt.Errorf("telegram: rich api unavailable for non-native bot")
	}
	cleanMd := p.formatRichMarkdown(content)
	isRTL := core.IsRTL(cleanMd)

	var replyParams *models.ReplyParameters
	if replyMsgID != 0 {
		replyParams = &models.ReplyParameters{MessageID: replyMsgID}
	}

	payload := sendRichMessageParams{
		ChatID:          chatID,
		MessageThreadID: threadID,
		RichMessage: inputRichMessage{
			Markdown: cleanMd,
			IsRTL:    isRTL,
		},
		ReplyParameters: replyParams,
		ReplyMarkup:     markup,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	apiURL := "https://api.telegram.org/bot" + p.token + "/sendRichMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := p.httpClient
	if client == nil {
		client = http.DefaultClient
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var tgResp struct {
		OK          bool            `json:"ok"`
		Result      *models.Message `json:"result"`
		Description string          `json:"description"`
		ErrorCode   int             `json:"error_code"`
	}
	if err := json.Unmarshal(bodyBytes, &tgResp); err != nil {
		return nil, fmt.Errorf("decode sendRichMessage response: %w", err)
	}

	if !tgResp.OK {
		return nil, fmt.Errorf("sendRichMessage (code %d): %s", tgResp.ErrorCode, tgResp.Description)
	}

	return tgResp.Result, nil
}

func (p *Platform) formatRichMarkdown(content string) string {
	cleanMarkdown := core.StripANSI(content)
	return core.FormatSmartTelegramRichMarkdownWithOptions(cleanMarkdown, core.TelegramRichMarkdownOptions{
		ExpandAutoDetails: p.expandAutoDetails,
	})
}

func (p *Platform) editRichMessage(ctx context.Context, chatID any, messageID int, content string, markup *models.InlineKeyboardMarkup) (*models.Message, error) {
	if !p.richAPIAllowed() {
		return nil, fmt.Errorf("telegram: rich api unavailable for non-native bot")
	}
	cleanMd := p.formatRichMarkdown(content)
	isRTL := core.IsRTL(cleanMd)

	payload := editRichMessageParams{
		ChatID:    chatID,
		MessageID: messageID,
		RichMessage: inputRichMessage{
			Markdown: cleanMd,
			IsRTL:    isRTL,
		},
		ReplyMarkup: markup,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	apiURL := "https://api.telegram.org/bot" + p.token + "/editMessageText"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	client := p.httpClient
	if client == nil {
		client = http.DefaultClient
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var tgResp struct {
		OK          bool            `json:"ok"`
		Result      *models.Message `json:"result"`
		Description string          `json:"description"`
		ErrorCode   int             `json:"error_code"`
	}
	if err := json.Unmarshal(bodyBytes, &tgResp); err != nil {
		return nil, fmt.Errorf("decode editMessageText response: %w", err)
	}

	if !tgResp.OK {
		if strings.Contains(tgResp.Description, "not modified") {
			return nil, nil
		}
		return nil, fmt.Errorf("editMessageText (code %d): %s", tgResp.ErrorCode, tgResp.Description)
	}

	return tgResp.Result, nil
}

func (p *Platform) Reply(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}

	// Callback replies replace the originating button message in place and
	// remove its keyboard. If the edit fails (message deleted/too old), fall
	// back to a normal reply so the user still gets the result.
	if st := p.takeCallbackReply(rc.chatID, rc.messageID); st != nil {
		if st.deferred {
			st.pending = &callbackPendingEdit{kind: callbackPendingReply, content: content}
			return nil
		}
		if err := p.editMessageContentAndMarkup(ctx, rc.chatID, rc.messageID, content, emptyInlineKeyboardMarkup()); err == nil {
			st.edited.Store(true)
			return nil
		} else {
			slog.Debug("telegram: in-place reply edit failed, sending new reply", "error", err)
		}
	}

	// Try native Telegram Bot API 10.x sendRichMessage first
	if _, err := p.sendRichMessage(ctx, rc.chatID, rc.threadID, rc.messageID, content, nil); err == nil {
		return nil
	} else {
		slog.Debug("telegram: sendRichMessage fallback", "error", err)
	}

	bot, err := p.connectedBot("reply")
	if err != nil {
		return err
	}

	html := core.FormatSmartTelegramHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
		ReplyParameters: &models.ReplyParameters{MessageID: rc.messageID},
	}

	if _, err := bot.SendMessage(ctx, params); err != nil {
		errMsg := err.Error()
		// Handle HTML parsing errors by falling back to plain text
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, sending as plain text",
				"method", "Reply",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			_, err = bot.SendMessage(ctx, params)
		}
		if err != nil && strings.Contains(err.Error(), "message is too long") {
			// Handle message too long by splitting and sending as multiple messages
			slog.Warn("telegram: message too long, splitting into chunks",
				"method", "Reply",
				"html_len", len(html),
			)
			return p.sendChunked(ctx, bot, rc, content, rc.messageID, nil)
		}
		if err != nil {
			return fmt.Errorf("telegram: send: %w", err)
		}
	}
	return nil
}

// Send sends a new message (not a reply)
func (p *Platform) Send(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}

	// Try native Telegram Bot API 10.x sendRichMessage first
	if _, err := p.sendRichMessage(ctx, rc.chatID, rc.threadID, 0, content, nil); err == nil {
		return nil
	} else {
		slog.Debug("telegram: sendRichMessage fallback", "error", err)
	}

	bot, err := p.connectedBot("send")
	if err != nil {
		return err
	}

	html := core.FormatSmartTelegramHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
	}

	if _, err := bot.SendMessage(ctx, params); err != nil {
		errMsg := err.Error()
		// Handle HTML parsing errors by falling back to plain text
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, sending as plain text",
				"method", "Send",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			_, err = bot.SendMessage(ctx, params)
		}
		if err != nil && strings.Contains(err.Error(), "message is too long") {
			// Handle message too long by splitting and sending as multiple messages
			slog.Warn("telegram: message too long, splitting into chunks",
				"method", "Send",
				"html_len", len(html),
			)
			return p.sendChunked(ctx, bot, rc, content, 0, nil)
		}
		if err != nil {
			return fmt.Errorf("telegram: send: %w", err)
		}
	}
	return nil
}

func (p *Platform) SendImage(ctx context.Context, rctx any, img core.ImageAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	bot, err := p.connectedBot("send image")
	if err != nil {
		return err
	}

	name := img.FileName
	if name == "" {
		name = "image"
	}
	slog.Debug("telegram: sending image", "chat_id", rc.chatID, "name", name, "size", len(img.Data))
	params := &tgbot.SendPhotoParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Photo:           &models.InputFileUpload{Filename: name, Data: bytes.NewReader(img.Data)},
	}
	if _, err := bot.SendPhoto(ctx, params); err != nil {
		return fmt.Errorf("telegram: send image: %w", err)
	}
	return nil
}

func (p *Platform) SendFile(ctx context.Context, rctx any, file core.FileAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	bot, err := p.connectedBot("send file")
	if err != nil {
		return err
	}

	name := file.FileName
	if name == "" {
		name = "attachment"
	}
	params := &tgbot.SendDocumentParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Document:        &models.InputFileUpload{Filename: name, Data: bytes.NewReader(file.Data)},
	}
	if _, err := bot.SendDocument(ctx, params); err != nil {
		return fmt.Errorf("telegram: send file: %w", err)
	}
	return nil
}

// SendAudio sends synthesized audio back to Telegram.
// It prefers voice messages and falls back to audio files for mp3/m4a on sendVoice failure.
func (p *Platform) SendAudio(ctx context.Context, rctx any, audio []byte, format string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: SendAudio: invalid reply context type %T", rctx)
	}

	sendData := audio
	sendFormat := strings.ToLower(strings.TrimSpace(format))
	if sendFormat == "" {
		sendFormat = "ogg"
	}

	switch sendFormat {
	case "ogg", "opus", "mp3", "m4a":
		// Attempt these formats directly with sendVoice first.
	default:
		converted, err := telegramConvertAudioToOpus(ctx, audio, sendFormat)
		if err != nil {
			return fmt.Errorf("telegram: SendAudio: convert %s to opus: %w", sendFormat, err)
		}
		sendData = converted
		sendFormat = "opus"
	}

	if err := p.sendVoice(ctx, rc, sendData, sendFormat); err != nil {
		if sendFormat == "mp3" || sendFormat == "m4a" {
			if fallbackErr := p.sendAudio(ctx, rc, sendData, sendFormat); fallbackErr == nil {
				return nil
			} else {
				return fmt.Errorf(
					"telegram: SendAudio: %w",
					errors.Join(
						fmt.Errorf("sendVoice failed: %w", err),
						fmt.Errorf("sendAudio fallback failed: %w", fallbackErr),
					),
				)
			}
		}
		return fmt.Errorf("telegram: SendAudio: sendVoice: %w", err)
	}
	return nil
}

func (p *Platform) sendVoice(ctx context.Context, rc replyContext, audio []byte, format string) error {
	bot, err := p.connectedBot("send voice")
	if err != nil {
		return err
	}
	params := &tgbot.SendVoiceParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Voice:           &models.InputFileUpload{Filename: "tts_audio." + telegramAudioFileExt(format), Data: bytes.NewReader(audio)},
	}
	if _, err := bot.SendVoice(ctx, params); err != nil {
		return err
	}
	return nil
}

func (p *Platform) sendAudio(ctx context.Context, rc replyContext, audio []byte, format string) error {
	bot, err := p.connectedBot("send audio")
	if err != nil {
		return err
	}
	params := &tgbot.SendAudioParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Audio:           &models.InputFileUpload{Filename: "tts_audio." + telegramAudioFileExt(format), Data: bytes.NewReader(audio)},
	}
	if _, err := bot.SendAudio(ctx, params); err != nil {
		return err
	}
	return nil
}

func telegramAudioFileExt(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "oga":
		return "ogg"
	case "":
		return "bin"
	default:
		return strings.ToLower(strings.TrimSpace(format))
	}
}

func (*Platform) SupportsResumeChoices() bool           { return true }
func (*Platform) SupportsScopedPermissionButtons() bool { return true }

// SendWithButtons sends a message with an inline keyboard (or replaces the
// originating callback message in place when rctx came from a button click).
func (p *Platform) SendWithButtons(ctx context.Context, rctx any, content string, buttons [][]core.ButtonOption) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}

	markup := inlineKeyboardMarkupFromOptions(buttons)
	var rows [][]models.InlineKeyboardButton
	if markup != nil {
		rows = markup.InlineKeyboard
	}

	if st := p.takeCallbackReply(rc.chatID, rc.messageID); st != nil {
		if st.deferred {
			st.pending = &callbackPendingEdit{kind: callbackPendingButtons, content: content, buttons: buttons}
			return nil
		}
		editMarkup := markup
		if editMarkup == nil {
			editMarkup = emptyInlineKeyboardMarkup()
		}
		if err := p.editMessageContentAndMarkup(ctx, rc.chatID, rc.messageID, content, editMarkup); err == nil {
			st.edited.Store(true)
			return nil
		} else {
			slog.Debug("telegram: in-place buttons edit failed, sending new message", "error", err)
		}
	}

	if markup == nil {
		markup = emptyInlineKeyboardMarkup()
	}

	// Try native Telegram Bot API 10.x sendRichMessage first
	if _, err := p.sendRichMessage(ctx, rc.chatID, rc.threadID, 0, content, markup); err == nil {
		return nil
	} else {
		slog.Debug("telegram: sendRichMessage with buttons fallback", "error", err)
	}

	bot, err := p.connectedBot("send with buttons")
	if err != nil {
		return err
	}

	html := core.FormatSmartTelegramHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
		ReplyMarkup:     markup,
	}

	if _, err := bot.SendMessage(ctx, params); err != nil {
		errMsg := err.Error()
		// Handle HTML parsing errors by falling back to plain text
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, sending as plain text",
				"method", "SendWithButtons",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			_, err = bot.SendMessage(ctx, params)
		}
		if err != nil && strings.Contains(err.Error(), "message is too long") {
			// Handle message too long: first chunk with buttons, rest without
			slog.Warn("telegram: message too long, splitting into chunks",
				"method", "SendWithButtons",
				"html_len", len(html),
			)
			return p.sendChunked(ctx, bot, rc, content, 0, rows)
		}
		if err != nil {
			return fmt.Errorf("telegram: sendWithButtons: %w", err)
		}
	}
	return nil
}

// DeletePreviewMessage deletes a stale preview message so the caller can send a fresh one.
func (p *Platform) DeletePreviewMessage(ctx context.Context, previewHandle any) error {
	h, ok := previewHandle.(*telegramPreviewHandle)
	if !ok {
		return fmt.Errorf("telegram: invalid preview handle type %T", previewHandle)
	}
	bot, err := p.connectedBot("delete preview")
	if err != nil {
		return err
	}
	_, err = bot.DeleteMessage(ctx, &tgbot.DeleteMessageParams{ChatID: h.chatID, MessageID: h.messageID})
	if err != nil {
		slog.Debug("telegram: delete preview message failed", "error", err)
	}
	return err
}

func (p *Platform) ReconstructReplyCtx(sessionKey string) (any, error) {
	// Formats:
	//   telegram:{chatID}                      - shared session, no topic
	//   telegram:{chatID}:{threadID}           - shared session, with topic
	//   telegram:{chatID}:{userID}             - per-user session, no topic
	//   telegram:{chatID}:{threadID}:{userID}  - per-user session, with topic
	parts := strings.SplitN(sessionKey, ":", 5)
	if len(parts) < 2 || parts[0] != "telegram" {
		return nil, fmt.Errorf("telegram: invalid session key %q", sessionKey)
	}
	chatID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("telegram: invalid chat ID in %q", sessionKey)
	}

	threadID := 0
	switch len(parts) {
	case 2:
		// telegram:{chatID}
	case 3:
		if p.shareSessionInChannel {
			// telegram:{chatID}:{threadID}
			threadID, err = strconv.Atoi(parts[2])
			if err != nil {
				slog.Warn("telegram: invalid thread ID", "raw_len", len(parts[2]), "error", core.SafeError(err, parts[2]))
			}
		}
		// else: telegram:{chatID}:{userID} — no threadID
	case 4:
		// telegram:{chatID}:{threadID}:{userID}
		threadID, err = strconv.Atoi(parts[2])
		if err != nil {
			slog.Warn("telegram: invalid thread ID", "raw_len", len(parts[2]), "error", core.SafeError(err, parts[2]))
		}
	}

	return replyContext{chatID: chatID, threadID: threadID}, nil
}

// telegramPreviewHandle stores the chat, thread, and message IDs for an editable preview message.
type telegramPreviewHandle struct {
	chatID    int64
	threadID  int
	messageID int
}

// SendPreviewStart sends a new message and returns a handle for subsequent edits.
func (p *Platform) SendPreviewStart(ctx context.Context, rctx any, content string) (any, error) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}

	// Try native Telegram Bot API 10.x sendRichMessage first
	if msg, err := p.sendRichMessage(ctx, rc.chatID, rc.threadID, 0, content, nil); err == nil && msg != nil {
		return &telegramPreviewHandle{chatID: rc.chatID, threadID: rc.threadID, messageID: msg.ID}, nil
	} else {
		slog.Debug("telegram: sendRichMessage preview start fallback", "error", err)
	}

	bot, err := p.connectedBot("send preview")
	if err != nil {
		return nil, err
	}

	html := core.FormatSmartTelegramHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
	}

	sent, err := bot.SendMessage(ctx, params)
	if err != nil {
		errMsg := err.Error()
		// Handle HTML parsing errors by falling back to plain text
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, sending preview as plain text",
				"method", "SendPreviewStart",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			sent, err = bot.SendMessage(ctx, params)
		} else if strings.Contains(errMsg, "message is too long") {
			// Preview messages shouldn't be chunked; fall back to plain text
			slog.Warn("telegram: preview too long, sending as plain text",
				"method", "SendPreviewStart",
				"html_len", len(html),
				"content_len", len(content),
			)
			params.Text = content
			params.ParseMode = ""
			sent, err = bot.SendMessage(ctx, params)
		}
		if err != nil {
			return nil, fmt.Errorf("telegram: send preview: %w", err)
		}
	}
	return &telegramPreviewHandle{chatID: rc.chatID, threadID: rc.threadID, messageID: sent.ID}, nil
}

// UpdateMessage edits an existing message identified by previewHandle.
func (p *Platform) UpdateMessage(ctx context.Context, previewHandle any, content string) error {
	h, ok := previewHandle.(*telegramPreviewHandle)
	if !ok {
		return fmt.Errorf("telegram: invalid preview handle type %T", previewHandle)
	}

	// Try native Telegram Bot API 10.x editRichMessage first
	if _, err := p.editRichMessage(ctx, h.chatID, h.messageID, content, nil); err == nil {
		return nil
	} else {
		slog.Debug("telegram: editRichMessage fallback", "error", err)
	}

	bot, err := p.connectedBot("update message")
	if err != nil {
		return err
	}

	html := core.FormatSmartTelegramHTML(content)
	slog.Debug("telegram: UpdateMessage",
		"content_len", len(content), "html_len", len(html),
		"content_prefix", truncateForLog(content, 80),
		"html_prefix", truncateForLog(html, 80))

	params := &tgbot.EditMessageTextParams{
		ChatID:    h.chatID,
		MessageID: h.messageID,
		Text:      html,
		ParseMode: models.ParseModeHTML,
	}

	if _, err := bot.EditMessageText(ctx, params); err != nil {
		errMsg := err.Error()
		slog.Debug("telegram: UpdateMessage HTML failed", "error", errMsg)
		if strings.Contains(errMsg, "not modified") {
			return nil
		}
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, editing as plain text",
				"method", "UpdateMessage",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			if _, err2 := bot.EditMessageText(ctx, params); err2 != nil {
				if strings.Contains(err2.Error(), "not modified") {
					return nil
				}
				return fmt.Errorf("telegram: edit message: %w", err2)
			}
			return nil
		}
		return fmt.Errorf("telegram: edit message: %w", err)
	}
	slog.Debug("telegram: UpdateMessage HTML success")
	return nil
}

// telegramMaxMessageLen is the maximum message length for Telegram.
// Telegram's limit is 4096 characters for text messages.
const telegramMaxMessageLen = 4096

// sendChunked splits the source before rendering so each HTML request is
// independently formatted. If a chunk cannot be rendered or is still too long
// after formatting, its plain fallback retains the original source characters.
// Reply targets and keyboards belong only to the first logical chunk.
func (p *Platform) sendChunked(ctx context.Context, bot telegramBot, rc replyContext, content string, replyID int, rows [][]models.InlineKeyboardButton) error {
	// Parsing the middle of an overlong prose line as new Markdown can turn
	// a literal '#' or '-' into a heading/list. Prefer literal text for that
	// fallback; the splitter already closes and reopens code fences safely.
	literalFragments, inCode := false, false
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
		} else if !inCode && utf8.RuneCountInString(line) > telegramMaxMessageLen {
			literalFragments = true
			break
		}
	}
	chunks := core.SplitMessageCodeFenceAware(content, telegramMaxMessageLen)
	for i, chunk := range chunks {
		// Smart folding trims fragment edges; basic HTML preserves spaces
		// that became boundaries only because this message was split.
		text := core.MarkdownToSimpleHTML(chunk)
		if literalFragments {
			text = html.EscapeString(chunk)
		}
		params := &tgbot.SendMessageParams{
			ChatID:          rc.chatID,
			MessageThreadID: rc.threadID,
			Text:            text,
			ParseMode:       models.ParseModeHTML,
		}
		if i == 0 && replyID != 0 {
			params.ReplyParameters = &models.ReplyParameters{MessageID: replyID}
		}
		if i == 0 && len(rows) > 0 {
			params.ReplyMarkup = &models.InlineKeyboardMarkup{InlineKeyboard: rows}
		}
		if _, err := bot.SendMessage(ctx, params); err != nil {
			// A table or other formatting may expand a source chunk past the
			// limit. Both formatting failures fall back to the source chunk.
			if strings.Contains(err.Error(), "can't parse") || strings.Contains(err.Error(), "message is too long") {
				params.Text = chunk
				params.ParseMode = ""
				if _, err2 := bot.SendMessage(ctx, params); err2 != nil {
					return fmt.Errorf("telegram: send chunk %d: %w", i, err2)
				}
			} else {
				return fmt.Errorf("telegram: send chunk %d: %w", i, err)
			}
		}
	}
	return nil
}

// StartTyping sends a "typing…" chat action and repeats every 5 seconds
// until the returned stop function is called.
func (p *Platform) StartTyping(ctx context.Context, rctx any) (stop func()) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return func() {}
	}

	params := &tgbot.SendChatActionParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Action:          models.ChatActionTyping,
	}

	if bot, err := p.connectedBot("typing"); err == nil {
		if _, err := bot.SendChatAction(ctx, params); err != nil {
			slog.Debug("telegram: initial typing send failed", "error", err)
		}
	} else {
		return func() {}
	}

	done := make(chan struct{})
	go func() {
		ticker := p.newTypingTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C():
				bot, err := p.connectedBot("typing")
				if err != nil {
					slog.Debug("telegram: typing stopped", "error", err)
					return
				}
				if _, err := bot.SendChatAction(ctx, params); err != nil {
					slog.Debug("telegram: typing send failed", "error", err)
				}
			}
		}
	}()

	return func() { close(done) }
}

func truncateForLog(s string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxLen {
		return s
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "..."
}

const telegramBotCommandDescriptionLimit = 40

// truncateTelegramBotDescription keeps Telegram command descriptions within a
// conservative safety budget. Telegram documents a larger per-field limit, but
// shorter descriptions avoid command menu registration failures when many
// commands are installed. Byte slicing breaks UTF-8 for CJK text and triggers
// "text must be encoded in UTF-8" from the API (#119).
func truncateTelegramBotDescription(s string) string {
	const max = telegramBotCommandDescriptionLimit
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-3]) + "..."
}

func (p *Platform) Stop() error {
	p.mu.Lock()
	if p.stopping {
		p.mu.Unlock()
		return nil
	}
	p.stopping = true
	cancel := p.cancel
	p.cancel = nil
	p.bot = nil
	p.selfUser = nil
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	return nil
}

// RegisterCommands registers bot commands with Telegram for the command menu.
func (p *Platform) RegisterCommands(commands []core.BotCommandInfo) error {
	bot, err := p.connectedBot("register commands")
	if err != nil {
		return err
	}

	// Telegram limits: max 100 commands; keep descriptions conservatively short
	// to avoid menu registration failures with larger command sets.
	var tgCommands []models.BotCommand
	seen := make(map[string]bool)
	for _, c := range commands {
		cmd := sanitizeTelegramCommand(c.Command)
		if cmd == "" || seen[cmd] {
			continue
		}
		seen[cmd] = true
		desc := truncateTelegramBotDescription(c.Description)
		tgCommands = append(tgCommands, models.BotCommand{
			Command:     cmd,
			Description: desc,
		})
	}

	// Limit to 100 commands
	if len(tgCommands) > 100 {
		tgCommands = tgCommands[:100]
	}

	if len(tgCommands) == 0 {
		slog.Debug("telegram: no commands to register")
		return nil
	}

	ctx := context.Background()
	if _, err := bot.SetMyCommands(ctx, &tgbot.SetMyCommandsParams{Commands: tgCommands}); err != nil {
		return fmt.Errorf("telegram: setMyCommands failed: %w", err)
	}

	slog.Info("telegram: registered bot commands", "count", len(tgCommands))
	return nil
}

// extractEntityText extracts a substring from text using Telegram's UTF-16 code unit
// offset and length. Telegram Bot API entity offsets are measured in UTF-16 code units,
// not bytes or Unicode code points, so direct byte slicing produces wrong results
// when the text contains non-ASCII characters (e.g. Chinese, emoji).
func extractEntityText(text string, offsetUTF16, lengthUTF16 int) string {
	encoded := utf16.Encode([]rune(text))
	endUTF16 := offsetUTF16 + lengthUTF16
	if offsetUTF16 < 0 || lengthUTF16 < 0 || endUTF16 > len(encoded) {
		return ""
	}
	return string(utf16.Decode(encoded[offsetUTF16:endUTF16]))
}

// enrichTextLinks rewrites text_link entities in-place: each entity that carries
// a URL (type "text_link") is rewritten from "label" to "[label](url)" so the
// agent receives the full hyperlink. Plain "url" entities (bare URLs in the
// text) are left unchanged — they are already visible. (#1207)
func enrichTextLinks(text string, entities []models.MessageEntity) string {
	if len(entities) == 0 || text == "" {
		return text
	}
	// Work in UTF-16 code units (Telegram's coordinate system).
	runes := []rune(text)
	utf16Encoded := utf16.Encode(runes)

	// Collect text_link replacements sorted by descending offset so we can
	// safely apply them right-to-left without shifting earlier offsets.
	type replacement struct {
		start, end int // UTF-16 code unit offsets
		url        string
	}
	var repls []replacement
	for _, e := range entities {
		if e.Type != models.MessageEntityTypeTextLink || e.URL == "" {
			continue
		}
		end := e.Offset + e.Length
		if e.Offset < 0 || e.Length <= 0 || end > len(utf16Encoded) {
			continue
		}
		repls = append(repls, replacement{e.Offset, end, e.URL})
	}
	if len(repls) == 0 {
		return text
	}
	// Sort descending by start offset for right-to-left substitution.
	for i := 0; i < len(repls)-1; i++ {
		for j := i + 1; j < len(repls); j++ {
			if repls[j].start > repls[i].start {
				repls[i], repls[j] = repls[j], repls[i]
			}
		}
	}
	// Apply substitutions on the UTF-16 slice and rebuild.
	for _, r := range repls {
		label := string(utf16.Decode(utf16Encoded[r.start:r.end]))
		markdown := fmt.Sprintf("[%s](%s)", label, r.url)
		replacement16 := utf16.Encode([]rune(markdown))
		utf16Encoded = append(utf16Encoded[:r.start], append(replacement16, utf16Encoded[r.end:]...)...)
	}
	return string(utf16.Decode(utf16Encoded))
}

// sanitizeTelegramCommand converts a command name to Telegram-compatible format.
// Telegram rules: 1-32 chars, lowercase letters/digits/underscores, must start with a letter.
// Returns "" if the command cannot be sanitized (e.g. empty or no letter to start with).
func sanitizeTelegramCommand(cmd string) string {
	cmd = strings.ToLower(cmd)
	var b strings.Builder
	for _, c := range cmd {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	result := b.String()
	// Collapse consecutive underscores
	for strings.Contains(result, "__") {
		result = strings.ReplaceAll(result, "__", "_")
	}
	result = strings.Trim(result, "_")
	// Must start with a letter
	if len(result) == 0 || result[0] < 'a' || result[0] > 'z' {
		return ""
	}
	if len(result) > 32 {
		result = result[:32]
	}
	return result
}

// ── Inline UX capabilities ─────────────────────────────────────────

// SupportsInlineUX opts Telegram into the compact, in-place button UX.
func (p *Platform) SupportsInlineUX() bool { return p.inlineUX }

func emptyInlineKeyboardMarkup() *models.InlineKeyboardMarkup {
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}}
}

// inlineKeyboardMarkupFromOptions converts core button rows into Telegram
// markup. It returns nil when there are no buttons so callers can omit the
// reply_markup field.
func inlineKeyboardMarkupFromOptions(buttons [][]core.ButtonOption) *models.InlineKeyboardMarkup {
	var rows [][]models.InlineKeyboardButton
	for _, row := range buttons {
		var btns []models.InlineKeyboardButton
		for _, b := range row {
			if b.Text == "" || b.Data == "" {
				continue
			}
			btns = append(btns, models.InlineKeyboardButton{Text: b.Text, CallbackData: b.Data})
		}
		if len(btns) > 0 {
			rows = append(rows, btns)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// callbackLabel returns the human label for a clicked cmd: callback. The
// clicked button text is preferred over the raw command (P1-1); opaque
// callback commands never fall back to the raw command string.
func callbackLabel(msg *models.Message, data, command string) string {
	if msg.ReplyMarkup != nil {
		for _, row := range msg.ReplyMarkup.InlineKeyboard {
			for _, b := range row {
				if b.CallbackData == data && strings.TrimSpace(b.Text) != "" {
					return b.Text
				}
			}
		}
	}
	if isOpaqueCallbackCommand(command) {
		return ""
	}
	return command
}

func isOpaqueCallbackCommand(command string) bool {
	return strings.HasPrefix(command, core.ResumeChoicePrefix) ||
		strings.HasPrefix(command, "/switch id:") ||
		strings.HasPrefix(command, "/delete ~")
}

// editMessageContentAndMarkup replaces the text and inline keyboard of an
// existing message. markup must be non-nil: pass an empty keyboard to remove
// the buttons. "message is not modified" is treated as success.
func (p *Platform) editMessageContentAndMarkup(ctx context.Context, chatID int64, messageID int, content string, markup *models.InlineKeyboardMarkup) error {
	if markup == nil {
		markup = emptyInlineKeyboardMarkup()
	}
	if _, err := p.editRichMessage(ctx, chatID, messageID, content, markup); err == nil {
		return nil
	} else {
		slog.Debug("telegram: editRichMessage fallback", "error", err)
	}
	bot, err := p.connectedBot("edit message")
	if err != nil {
		return err
	}
	html := core.FormatSmartTelegramHTML(content)
	params := &tgbot.EditMessageTextParams{
		ChatID:      chatID,
		MessageID:   messageID,
		Text:        html,
		ParseMode:   models.ParseModeHTML,
		ReplyMarkup: markup,
	}
	if _, err := bot.EditMessageText(ctx, params); err != nil {
		errMsg := err.Error()
		if strings.Contains(errMsg, "not modified") {
			return nil
		}
		if strings.Contains(errMsg, "can't parse") {
			slog.Warn("telegram: HTML rejected by Telegram, editing as plain text",
				"method", "editMessageContentAndMarkup",
				"error", errMsg,
				"html_prefix", truncateForLog(html, 200),
				"html_len", len(html),
			)
			params.Text = content
			params.ParseMode = ""
			if _, err2 := bot.EditMessageText(ctx, params); err2 != nil {
				if strings.Contains(err2.Error(), "not modified") {
					return nil
				}
				return fmt.Errorf("telegram: edit message: %w", err2)
			}
			return nil
		}
		return fmt.Errorf("telegram: edit message: %w", err)
	}
	return nil
}

func (p *Platform) clearMessageButtonsAt(ctx context.Context, chatID int64, messageID int) error {
	bot, err := p.connectedBot("clear buttons")
	if err != nil {
		return err
	}
	_, err = bot.EditMessageReplyMarkup(ctx, &tgbot.EditMessageReplyMarkupParams{
		ChatID:      chatID,
		MessageID:   messageID,
		ReplyMarkup: emptyInlineKeyboardMarkup(),
	})
	if err != nil {
		if strings.Contains(err.Error(), "not modified") {
			return nil
		}
		return fmt.Errorf("telegram: clear message buttons: %w", err)
	}
	return nil
}

// applyCallbackPending performs the in-place edit buffered while a strict
// inbound callback was being admitted. Called only after the claim succeeded.
func (p *Platform) applyCallbackPending(ctx context.Context, chatID int64, threadID, msgID int, st *callbackReplyState) {
	pe := st.pending
	if pe == nil {
		return
	}
	st.pending = nil
	rctx := replyContext{chatID: chatID, threadID: threadID, messageID: msgID}
	switch pe.kind {
	case callbackPendingReply:
		if err := p.editMessageContentAndMarkup(ctx, chatID, msgID, pe.content, emptyInlineKeyboardMarkup()); err == nil {
			st.edited.Store(true)
			return
		}
		_ = p.Reply(ctx, rctx, pe.content)
	case callbackPendingButtons:
		editMarkup := inlineKeyboardMarkupFromOptions(pe.buttons)
		if editMarkup == nil {
			editMarkup = emptyInlineKeyboardMarkup()
		}
		if err := p.editMessageContentAndMarkup(ctx, chatID, msgID, pe.content, editMarkup); err == nil {
			st.edited.Store(true)
			return
		}
		_ = p.SendWithButtons(ctx, rctx, pe.content, pe.buttons)
	case callbackPendingPrompt:
		if err := p.clearMessageButtonsAt(ctx, chatID, msgID); err == nil {
			st.edited.Store(true)
		}
		_ = p.sendPromptMessage(ctx, rctx, pe.prompt, pe.placeholder)
	}
}

// deliverCallbackPendingAsNew delivers a reply buffered during a rejected
// strict-inbound callback as a normal new message, leaving the old card
// untouched (a blocked durable claim must not alter controls).
func (p *Platform) deliverCallbackPendingAsNew(ctx context.Context, chatID int64, threadID, msgID int, st *callbackReplyState) {
	pe := st.pending
	if pe == nil {
		return
	}
	st.pending = nil
	rctx := replyContext{chatID: chatID, threadID: threadID, messageID: msgID}
	switch pe.kind {
	case callbackPendingReply:
		_ = p.Reply(ctx, rctx, pe.content)
	case callbackPendingButtons:
		_ = p.SendWithButtons(ctx, rctx, pe.content, pe.buttons)
	case callbackPendingPrompt:
		_ = p.sendPromptMessage(ctx, rctx, pe.prompt, pe.placeholder)
	}
}

// SendPreviewStartWithButtons starts a preview/progress message with inline
// buttons (used for the running-task stop button).
func (p *Platform) SendPreviewStartWithButtons(ctx context.Context, rctx any, content string, buttons [][]core.ButtonOption) (any, error) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	markup := inlineKeyboardMarkupFromOptions(buttons)

	if msg, err := p.sendRichMessage(ctx, rc.chatID, rc.threadID, 0, content, markup); err == nil && msg != nil {
		return &telegramPreviewHandle{chatID: rc.chatID, threadID: rc.threadID, messageID: msg.ID}, nil
	} else {
		slog.Debug("telegram: sendRichMessage preview with buttons fallback", "error", err)
	}

	bot, err := p.connectedBot("send preview")
	if err != nil {
		return nil, err
	}
	html := core.FormatSmartTelegramHTML(content)
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            html,
		ParseMode:       models.ParseModeHTML,
		ReplyMarkup:     markup,
	}
	sent, err := bot.SendMessage(ctx, params)
	if err != nil {
		errMsg := err.Error()
		if strings.Contains(errMsg, "can't parse") || strings.Contains(errMsg, "message is too long") {
			params.Text = content
			params.ParseMode = ""
			sent, err = bot.SendMessage(ctx, params)
		}
		if err != nil {
			return nil, fmt.Errorf("telegram: send preview: %w", err)
		}
	}
	return &telegramPreviewHandle{chatID: rc.chatID, threadID: rc.threadID, messageID: sent.ID}, nil
}

// UpdateMessageWithButtons replaces a preview/progress message's content and
// inline keyboard. An empty buttons slice removes the keyboard.
func (p *Platform) UpdateMessageWithButtons(ctx context.Context, previewHandle any, content string, buttons [][]core.ButtonOption) error {
	h, ok := previewHandle.(*telegramPreviewHandle)
	if !ok {
		return fmt.Errorf("telegram: invalid preview handle type %T", previewHandle)
	}
	markup := inlineKeyboardMarkupFromOptions(buttons)
	if markup == nil {
		markup = emptyInlineKeyboardMarkup()
	}
	return p.editMessageContentAndMarkup(ctx, h.chatID, h.messageID, content, markup)
}

// ClearMessageButtons removes only the inline keyboard from a preview/progress
// message, leaving its text untouched (so a concurrent "stopped" edit survives).
func (p *Platform) ClearMessageButtons(ctx context.Context, previewHandle any) error {
	h, ok := previewHandle.(*telegramPreviewHandle)
	if !ok {
		return fmt.Errorf("telegram: invalid preview handle type %T", previewHandle)
	}
	return p.clearMessageButtonsAt(ctx, h.chatID, h.messageID)
}

// PromptTextInput sends a ForceReply prompt and returns immediately. The next
// plain-text reply from the user is delivered to the engine, which resolves
// the pending prompt (rename / search).
func (p *Platform) PromptTextInput(ctx context.Context, rctx any, prompt, placeholder string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("telegram: invalid reply context type %T", rctx)
	}
	// Coming from a button: drop the old panel's keyboard so it cannot be
	// tapped again while waiting for the typed reply.
	if st := p.takeCallbackReply(rc.chatID, rc.messageID); st != nil {
		if st.deferred {
			st.pending = &callbackPendingEdit{kind: callbackPendingPrompt, prompt: prompt, placeholder: placeholder}
			return nil
		}
		if err := p.clearMessageButtonsAt(ctx, rc.chatID, rc.messageID); err == nil {
			st.edited.Store(true)
		}
	}
	return p.sendPromptMessage(ctx, rc, prompt, placeholder)
}

func (p *Platform) sendPromptMessage(ctx context.Context, rc replyContext, prompt, placeholder string) error {
	bot, err := p.connectedBot("prompt text input")
	if err != nil {
		return err
	}
	params := &tgbot.SendMessageParams{
		ChatID:          rc.chatID,
		MessageThreadID: rc.threadID,
		Text:            core.FormatSmartTelegramHTML(prompt),
		ParseMode:       models.ParseModeHTML,
		ReplyMarkup: &models.ForceReply{
			ForceReply:            true,
			InputFieldPlaceholder: truncateForLog(placeholder, 64),
		},
	}
	if _, err := bot.SendMessage(ctx, params); err != nil {
		if strings.Contains(err.Error(), "can't parse") {
			params.Text = prompt
			params.ParseMode = ""
			if _, err2 := bot.SendMessage(ctx, params); err2 != nil {
				return fmt.Errorf("telegram: prompt input: %w", err2)
			}
			return nil
		}
		return fmt.Errorf("telegram: prompt input: %w", err)
	}
	return nil
}

var _ core.AudioSender = (*Platform)(nil)
