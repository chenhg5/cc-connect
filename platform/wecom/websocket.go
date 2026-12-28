package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

const (
	wsEndpoint      = "wss://openws.work.weixin.qq.com"
	wsPingInterval  = 30 * time.Second
	wsMaxBackoff    = 30 * time.Second
	wsMaxMissedPong = 2
)

// WSPlatform implements core.Platform using the WeChat Work WebSocket long-connection
// mode (智能机器人长连接). No public URL, no message encryption, no IP allowlist required.
type WSPlatform struct {
	requireQuotedAnswers bool

	welcomeWorkers  atomic.Int32
	chatWelcome     atomic.Pointer[core.ChatWelcomeProvider]
	welcomeDisabled bool
	welcomeMessage  string
	botID           string
	secret          string
	allowFrom       string
	strictInbound   bool
	strictEngine    *core.Engine
	wsURL           string // WebSocket endpoint; defaults to wsEndpoint (公有云), 可经 ws_url 覆盖为私有化部署地址
	conn            *websocket.Conn
	handler         core.MessageHandler
	ctx             context.Context
	cancel          context.CancelFunc
	mu              sync.Mutex // protects conn writes
	dedup           core.MessageDedup
	reqSeq          atomic.Int64 // monotonic counter for generating unique req_id
	missedPong      atomic.Int32 // consecutive heartbeat acks not received
	pendingAcks     sync.Map     // req_id -> chan wsAckResult, for sequential send with ack waiting
	quota           *outboundQuota
	stopOnce        sync.Once
	stopErr         error

	groupNativeReply bool

	// This lock only guards admission/lifecycle state, never quota or network I/O.
	unauthorizedMu      sync.Mutex
	unauthorizedCancel  context.CancelFunc // non-nil until the single task exits
	unauthorizedStopped bool
}

const (
	wsAckTimeout               = 5 * time.Second
	wsMediaAckTimeout          = 30 * time.Second
	wsUnauthorizedReplyTimeout = 5 * time.Second
)

var errWSAckTimeout = errors.New("wecom-ws: ack timeout")

// wsReplyContext holds the context needed to reply to a specific message.
type wsReplyContext struct {
	reqID    string // req_id from headers of aibot_msg_callback
	chatID   string // chatid for aibot_send_msg
	chatType string // chattype: "single" or "group"
	userID   string // from.userid
	callback *wsCallbackState
}

// All copies of one group callback share its ACK key, including card replies.
type wsCallbackState struct {
	mu      sync.Mutex
	retired bool
}

// --- WebSocket protocol frame types (matching official SDK) ---

// wsFrame is the unified frame structure used for all WebSocket communication.
// Format: { cmd, headers: { req_id }, body: {...} }
// Response frames may omit cmd and include errcode/errmsg instead.
type wsFrame struct {
	Cmd     string          `json:"cmd,omitempty"`
	Headers wsFrameHeaders  `json:"headers"`
	Body    json.RawMessage `json:"body,omitempty"`
	ErrCode *int            `json:"errcode,omitempty"`
	ErrMsg  string          `json:"errmsg,omitempty"`
}

type wsFrameHeaders struct {
	ReqID string `json:"req_id"`
}

type wsAckResult struct {
	frame     wsFrame
	err       error
	uncertain bool
}

// wsMsgCallbackBody is the body of an aibot_msg_callback frame.
type wsMsgCallbackBody struct {
	MsgID    string `json:"msgid"`
	AibotID  string `json:"aibotid"`
	ChatID   string `json:"chatid"`
	ChatType string `json:"chattype"` // "single" or "group"
	From     struct {
		UserID string `json:"userid"`
	} `json:"from"`
	MsgType string `json:"msgtype"`
	Text    struct {
		Content string `json:"content"`
	} `json:"text"`
	// Voice: official field is content; some payloads used text — accept both.
	Voice struct {
		Text    string `json:"text,omitempty"`
		Content string `json:"content,omitempty"`
	} `json:"voice"`
	Image *struct {
		URL    string `json:"url"`
		Aeskey string `json:"aeskey"`
	} `json:"image,omitempty"`
	File *struct {
		URL    string `json:"url"`
		Aeskey string `json:"aeskey"`
	} `json:"file,omitempty"`
	Mixed      *wsMixedBlock `json:"mixed,omitempty"`
	Quote      *wsQuoteBlock `json:"quote,omitempty"`
	CreateTime int64         `json:"create_time"`
}

func wsVoiceText(v struct {
	Text    string `json:"text,omitempty"`
	Content string `json:"content,omitempty"`
}) string {
	if s := strings.TrimSpace(v.Content); s != "" {
		return s
	}
	return strings.TrimSpace(v.Text)
}

func newWebSocket(opts map[string]any) (core.Platform, error) {
	botID, _ := opts["bot_id"].(string)
	secret, _ := opts["bot_secret"].(string)
	if botID == "" || secret == "" {
		return nil, fmt.Errorf("wecom-ws: bot_id and bot_secret are required for websocket mode")
	}
	allowFrom, _ := opts["allow_from"].(string)
	strictInbound, _ := opts["strict_inbound_admission"].(bool)
	groupNativeReply, _ := opts["group_native_reply"].(bool)
	wsURL, _ := opts["ws_url"].(string)
	wsURL = strings.TrimSpace(wsURL)
	if wsURL == "" {
		wsURL = wsEndpoint
	}

	quota, err := newOutboundQuota(opts, quotaAccountKey{mode: "websocket", endpoint: quotaEndpoint(wsURL), appID: botID})
	if err != nil {
		return nil, err
	}

	requireQuotedAnswers, _ := opts["require_quoted_answers"].(bool)
	welcomeEnabled, hasWelcomeSetting := opts["welcome_enabled"].(bool)
	welcomeMessage, _ := opts["welcome_message"].(string)
	return &WSPlatform{
		requireQuotedAnswers: requireQuotedAnswers,

		welcomeDisabled:  hasWelcomeSetting && !welcomeEnabled,
		welcomeMessage:   welcomeMessage,
		botID:            botID,
		secret:           secret,
		allowFrom:        allowFrom,
		strictInbound:    strictInbound,
		wsURL:            wsURL,
		quota:            quota,
		groupNativeReply: groupNativeReply,
	}, nil
}

// generateReqID creates a unique req_id with the given prefix (e.g. "ping_1", "aibot_subscribe_2").
func (p *WSPlatform) generateReqID(prefix string) string {
	seq := p.reqSeq.Add(1)
	return fmt.Sprintf("%s_%d", prefix, seq)
}

func (p *WSPlatform) Name() string { return "wecom" }

func (p *WSPlatform) RequiresQuotedQuestionReply(replyCtx any) bool {
	rc, ok := replyCtx.(wsReplyContext)
	return p.requireQuotedAnswers && ok && rc.chatType == "group"
}

func (p *WSPlatform) RequiresStrictInboundAdmission() bool   { return p.strictInbound }
func (p *WSPlatform) BindStrictInboundEngine(e *core.Engine) { p.strictEngine = e }

func (p *WSPlatform) Start(handler core.MessageHandler) error {
	p.handler = handler
	p.ctx, p.cancel = context.WithCancel(context.Background())

	go p.connectLoop()
	return nil
}

// connectLoop establishes the WebSocket connection and reconnects on failure with
// exponential backoff (1s → 2s → 4s → ... → 30s max).
func (p *WSPlatform) connectLoop() {
	backoff := time.Second
	for {
		select {
		case <-p.ctx.Done():
			return
		default:
		}

		start := time.Now()
		err := p.runConnection()
		if p.ctx.Err() != nil {
			return // shutting down
		}

		// If the connection was alive for a meaningful period, reset backoff
		if time.Since(start) > 2*wsPingInterval {
			backoff = time.Second
		}

		slog.Warn("wecom-ws: connection lost, reconnecting", "error", err, "backoff", backoff)
		select {
		case <-time.After(backoff):
		case <-p.ctx.Done():
			return
		}

		backoff *= 2
		if backoff > wsMaxBackoff {
			backoff = wsMaxBackoff
		}
	}
}

// runConnection dials, subscribes, and processes messages until disconnection.
func (p *WSPlatform) runConnection() error {
	slog.Info("wecom-ws: connecting", "endpoint", p.wsURL)

	conn, _, err := websocket.DefaultDialer.DialContext(p.ctx, p.wsURL, nil)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}

	p.mu.Lock()
	p.conn = conn
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.conn = nil
		p.mu.Unlock()
		conn.Close()

		// Drain pending ACK channels so waiting goroutines are unblocked
		// and stale entries do not accumulate across reconnections.
		// Collect keys first, then delete — Range+Delete in callback is
		// not guaranteed safe by the sync.Map contract.
		var staleKeys []any
		p.pendingAcks.Range(func(key, value any) bool {
			if ch, ok := value.(chan wsAckResult); ok {
				select {
				case ch <- wsAckResult{err: fmt.Errorf("wecom-ws: connection closed"), uncertain: true}:
				default:
				}
			}
			staleKeys = append(staleKeys, key)
			return true
		})
		for _, k := range staleKeys {
			p.pendingAcks.Delete(k)
		}
	}()

	// Send subscribe (auth) frame
	// Format: { cmd: "aibot_subscribe", headers: { req_id }, body: { bot_id, secret } }
	subReqID := p.generateReqID("aibot_subscribe")
	subFrame := map[string]any{
		"cmd":     "aibot_subscribe",
		"headers": map[string]string{"req_id": subReqID},
		"body": map[string]string{
			"bot_id": p.botID,
			"secret": p.secret,
		},
	}
	if err := p.writeJSON(subFrame); err != nil {
		return fmt.Errorf("subscribe: %w", err)
	}

	// Read subscribe response: { headers: { req_id }, errcode: 0, errmsg: "ok" }
	var subResp wsFrame
	if err := conn.ReadJSON(&subResp); err != nil {
		return fmt.Errorf("subscribe response: %w", err)
	}
	if subResp.ErrCode == nil || *subResp.ErrCode != 0 {
		errCode := 0
		if subResp.ErrCode != nil {
			errCode = *subResp.ErrCode
		}
		return fmt.Errorf("subscribe failed: errcode=%d errmsg=%s", errCode, subResp.ErrMsg)
	}
	slog.Info("wecom-ws: subscribed successfully", "bot_id", p.botID)
	p.missedPong.Store(0)

	// Start heartbeat goroutine
	heartCtx, heartCancel := context.WithCancel(p.ctx)
	defer heartCancel()
	go p.heartbeat(heartCtx, conn)

	// Read loop
	for {
		select {
		case <-p.ctx.Done():
			return p.ctx.Err()
		default:
		}

		_, raw, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}

		var frame wsFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			slog.Warn("wecom-ws: invalid json", "error", err)
			continue
		}

		p.handleFrame(frame)
	}
}

// handleFrame dispatches incoming frames by cmd or req_id prefix.
func (p *WSPlatform) handleFrame(frame wsFrame) {
	switch frame.Cmd {
	case "aibot_msg_callback":
		p.handleMsgCallback(frame)
	case "aibot_event_callback":
		p.handleEventCallback(frame)
	case "":
		// Response frame (no cmd): identify by req_id prefix
		reqID := frame.Headers.ReqID
		switch {
		case strings.HasPrefix(reqID, "ping"):
			p.missedPong.Store(0)
			slog.Debug("wecom-ws: heartbeat ack received")
		case strings.HasPrefix(reqID, "aibot_subscribe"):
			// Late subscribe ack (should have been consumed in runConnection)
			slog.Debug("wecom-ws: late subscribe ack")
		default:
			var ackErr error
			if frame.ErrCode != nil && *frame.ErrCode != 0 {
				ackErr = fmt.Errorf("wecom-ws: ack error: errcode=%d errmsg=%s", *frame.ErrCode, frame.ErrMsg)
				slog.Warn("wecom-ws: reply/send ack error", "req_id", reqID, "errcode", *frame.ErrCode, "errmsg", frame.ErrMsg)
			} else {
				slog.Debug("wecom-ws: reply/send ack ok", "req_id", reqID)
			}
			p.dispatchAck(reqID, wsAckResult{frame: frame, err: ackErr})
		}
	default:
		slog.Debug("wecom-ws: unhandled cmd", "cmd", frame.Cmd)
	}
}

func (p *WSPlatform) dispatchAck(reqID string, result wsAckResult) {
	ch, ok := p.pendingAcks.LoadAndDelete(reqID)
	if !ok {
		return
	}
	resultCh, ok := ch.(chan wsAckResult)
	if !ok {
		slog.Warn("wecom-ws: unexpected ack channel type", "req_id", reqID)
		return
	}
	resultCh <- result
}

func (p *WSPlatform) heartbeat(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(wsPingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			missed := int(p.missedPong.Load())
			if missed >= wsMaxMissedPong {
				slog.Warn("wecom-ws: no heartbeat ack for consecutive pings, connection considered dead",
					"missed", missed)
				conn.Close()
				return
			}

			p.missedPong.Add(1)
			pingFrame := map[string]any{
				"cmd":     "ping",
				"headers": map[string]string{"req_id": p.generateReqID("ping")},
			}
			if err := p.writeJSON(pingFrame); err != nil {
				slog.Warn("wecom-ws: ping failed", "error", err)
				return
			}
			slog.Debug("wecom-ws: ping sent", "missed_pong", p.missedPong.Load())
		}
	}
}

func (p *WSPlatform) handleMsgCallback(frame wsFrame) {
	var body wsMsgCallbackBody
	if err := json.Unmarshal(frame.Body, &body); err != nil {
		slog.Warn("wecom-ws: parse msg_callback body failed", "error", err)
		return
	}

	reqID := frame.Headers.ReqID

	if p.dedup.IsDuplicate(body.MsgID) {
		slog.Debug("wecom-ws: skipping duplicate message", "msg_id", body.MsgID)
		return
	}

	if body.CreateTime > 0 {
		if core.IsOldMessage(time.Unix(body.CreateTime, 0)) {
			slog.Debug("wecom-ws: ignoring old message", "create_time", body.CreateTime)
			return
		}
	}

	chatID := body.ChatID
	if chatID == "" {
		chatID = body.From.UserID
	}
	rctx := wsReplyContext{
		reqID:    reqID,
		chatID:   chatID,
		chatType: body.ChatType,
		userID:   body.From.UserID,
	}

	if !core.AllowList(p.allowFrom, body.From.UserID) {
		slog.Debug("wecom-ws: message from unauthorized user", "user", body.From.UserID)
		p.replyUnauthorized(rctx)
		return
	}

	if p.groupNativeReply && body.ChatType == "group" && reqID != "" {
		rctx.callback = &wsCallbackState{}
	}
	sessionKey := fmt.Sprintf("wecom:%s:%s", chatID, body.From.UserID)
	var admission *core.InboundAdmission
	transferred := false
	if p.strictInbound {
		if p.handler == nil {
			return
		}
		var err error
		admission, err = admitWeComInbound(p, p.strictEngine, chatID, sessionKey, body.From.UserID, body.MsgID, body.CreateTime)
		if err != nil {
			return
		}
		defer func() {
			if !transferred {
				_ = p.strictEngine.CancelInbound(admission)
			}
		}()
	}

	// WS mode does not provide display names; the protocol only carries userID.
	// Name resolution would require a separate HTTP API call with corpSecret,
	// which is unavailable in WebSocket-only mode.
	chatName := ""
	if body.ChatType == "group" {
		chatName = body.ChatID
	}

	current, quoted := wsCollectInboundParts(&body)
	quotedContent := formatWSQuotedContent(quoted)

	switch body.MsgType {
	case "voice":
		vt := stripWeComAtMentions(wsVoiceText(body.Voice), p.botID, body.AibotID)
		if vt != "" {
			current.content = append([]string{vt}, current.content...)
		}
		if len(current.content) == 0 && quotedContent == "" && !current.hasMedia() && !quoted.hasMedia() {
			slog.Debug("wecom-ws: voice message with empty transcription, ignoring")
			return
		}
		if current.hasMedia() || quoted.hasMedia() {
			slog.Info("wecom-ws: voice + media", "user", body.From.UserID, "images", len(current.images)+len(quoted.images), "files", len(current.files)+len(quoted.files))
			transferred = true
			go p.deliverWSMediaInboundWithAdmission(&body, sessionKey, chatName, rctx, current, quoted, true, admission)
			return
		}
		content := stripWeComAtMentions(strings.Join(current.content, "\n"), p.botID, body.AibotID)
		slog.Debug("wecom-ws: voice received (transcribed)", "user", body.From.UserID, "len", len(content))
		transferred = true
		go dispatchWeComInbound(p, p.strictEngine, p.handler, &core.Message{
			SessionKey: sessionKey, Platform: "wecom",
			MessageID:     body.MsgID,
			QuotedContent: strings.Join(quoted.content, "\n"),
			UserID:        body.From.UserID, UserName: body.From.UserID,
			ChatID: chatID, ChatName: chatName, ChatType: body.ChatType,
			Content: content, ExtraContent: quotedContent, ReplyCtx: rctx, FromVoice: true,
		}, admission, body.CreateTime, chatID)
		return
	}

	if !current.hasMedia() && !quoted.hasMedia() {
		if len(current.content) == 0 && quotedContent == "" {
			slog.Warn("wecom-ws: no text or media in message", "msg_type", body.MsgType, "msg_id", body.MsgID)
			return
		}
		content := stripWeComAtMentions(strings.Join(current.content, "\n"), p.botID, body.AibotID)
		slog.Debug("wecom-ws: text received", "user", body.From.UserID, "len", len(content))
		transferred = true
		go dispatchWeComInbound(p, p.strictEngine, p.handler, &core.Message{
			SessionKey: sessionKey, Platform: "wecom",
			MessageID:     body.MsgID,
			QuotedContent: strings.Join(quoted.content, "\n"),
			UserID:        body.From.UserID, UserName: body.From.UserID,
			ChatID: chatID, ChatName: chatName, ChatType: body.ChatType,
			Content: content, ExtraContent: quotedContent, ReplyCtx: rctx,
		}, admission, body.CreateTime, chatID)
		return
	}

	slog.Info("wecom-ws: media message", "msg_type", body.MsgType, "user", body.From.UserID,
		"images", len(current.images)+len(quoted.images), "files", len(current.files)+len(quoted.files), "text_parts", len(current.content))
	transferred = true
	go p.deliverWSMediaInboundWithAdmission(&body, sessionKey, chatName, rctx, current, quoted, false, admission)
}

// Reply sends a response message via aibot_respond_msg using the stream format.
// Uses the req_id from the original callback.
// The stream content field is a full-replacement (not incremental append), so we
// send the complete content in one frame with finish=true.
// Markdown is natively supported by the stream reply format.
func (p *WSPlatform) Reply(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(wsReplyContext)
	if !ok {
		return fmt.Errorf("wecom-ws: invalid reply context type %T", rctx)
	}
	if content == "" {
		return nil
	}

	if rc.callback != nil {
		if len(repairBoldFlanking(content)) > 20480 {
			return p.Send(ctx, rc, content)
		}
		rc.callback.mu.Lock()
		if rc.callback.retired {
			rc.callback.mu.Unlock()
			return p.Send(ctx, rc, content)
		}
		defer rc.callback.mu.Unlock()
	}
	if err := p.replyStream(ctx, rc, content); err != nil {
		slog.Error("wecom-ws: reply failed", "user", rc.userID, "error", err)
		return err
	}
	slog.Debug("wecom-ws: reply sent", "user", rc.userID, "len", len(content))
	return nil
}

// Denial notices are best effort. Admit before spawning so hostile callbacks
// cannot build up goroutines, timers, or waiters, even across different chats.
func (p *WSPlatform) replyUnauthorized(rc wsReplyContext) {
	p.unauthorizedMu.Lock()
	if p.unauthorizedStopped || p.unauthorizedCancel != nil {
		p.unauthorizedMu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), wsUnauthorizedReplyTimeout)
	p.unauthorizedCancel = cancel
	p.unauthorizedMu.Unlock()

	go func() {
		defer func() {
			cancel()
			p.unauthorizedMu.Lock()
			p.unauthorizedCancel = nil
			p.unauthorizedMu.Unlock()
		}()
		if err := p.replyStream(ctx, rc, core.UnauthorizedAccessMessage); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				slog.Debug("wecom-ws: unauthorized reply cancelled", "error", err)
			} else {
				slog.Warn("wecom-ws: unauthorized reply failed", "error", err)
			}
		}
	}()
}

// replyStream leaves error logging to the caller, so expected cancellation of a
// best-effort denial does not also emit the normal Reply error log.
func (p *WSPlatform) replyStream(ctx context.Context, rc wsReplyContext, content string) error {
	ctx, cancel := p.quota.context(ctx)
	defer cancel()
	chatID := rc.chatID
	if chatID == "" {
		chatID = rc.userID
	}

	streamID := p.generateReqID("stream")
	frame := map[string]any{
		"cmd":     "aibot_respond_msg",
		"headers": map[string]string{"req_id": rc.reqID},
		"body": map[string]any{
			"msgtype": "stream",
			"stream": map[string]any{
				"id":      streamID,
				"finish":  true,
				"content": repairBoldFlanking(content),
			},
		},
	}
	if rc.callback != nil {
		return p.writeCallback(ctx, rc, frame)
	}
	return p.writeWithQuota(ctx, frame, quotaTarget{recipient: chatID})
}

// writeCallback runs with callback.mu held. After an uncertain write or ACK
// wait, a delayed ACK must never confirm another message with this req_id.
func (p *WSPlatform) writeCallback(ctx context.Context, rc wsReplyContext, frame map[string]any) error {
	result, err := p.writeAndWaitResult(ctx, frame, rc.reqID, wsAckTimeout, quotaTarget{recipient: rc.chatID})
	if err != nil {
		rc.callback.retired = true
		return fmt.Errorf("wecom-ws: callback reply: %w", groupAckError(result, err))
	}
	if result.uncertain {
		rc.callback.retired = true
	}
	return groupAckError(result, nil)
}

// Send uses proactive Markdown unless the originating group callback is available.
func (p *WSPlatform) Send(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(wsReplyContext)
	if !ok {
		return fmt.Errorf("wecom-ws: invalid reply context type %T", rctx)
	}
	if content == "" {
		return nil
	}
	if rc.chatID == "" {
		return fmt.Errorf("wecom-ws: chatID is empty, cannot send proactive message")
	}

	ctx, cancel := p.quota.context(ctx)
	defer cancel()
	if rc.callback != nil {
		rc.callback.mu.Lock()
		defer rc.callback.mu.Unlock()
	}
	chunks := splitProactiveMarkdown(repairBoldFlanking(content), 2000)
	for i, chunk := range chunks {
		body := map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]string{"content": chunk},
		}
		var err error
		if rc.callback != nil && !rc.callback.retired {
			err = p.writeCallback(ctx, rc, map[string]any{
				"cmd":     "aibot_respond_msg",
				"headers": map[string]string{"req_id": rc.reqID},
				"body":    body,
			})
		} else {
			reqID := p.generateReqID("aibot_send_msg")
			body["chatid"] = rc.chatID
			frame := map[string]any{
				"cmd":     "aibot_send_msg",
				"headers": map[string]string{"req_id": reqID},
				"body":    body,
			}
			target := quotaTarget{recipient: rc.chatID}
			if rc.callback != nil {
				result, waitErr := p.writeAndWaitResult(ctx, frame, reqID, wsAckTimeout, target)
				err = groupAckError(result, waitErr)
			} else {
				err = p.writeAndWaitAck(ctx, frame, reqID, target)
			}
		}
		if err != nil {
			slog.Error("wecom-ws: send failed", "user", rc.userID, "chunk", i, "error", err)
			if rc.callback != nil && i > 0 {
				return fmt.Errorf("wecom-ws: reply partially delivered: %w; send error: %w", core.ErrMaybeDelivered, err)
			}
			return err
		}
	}
	slog.Debug("wecom-ws: message sent", "user", rc.userID, "chunks", len(chunks), "total_len", len(content))
	return nil
}

var _ core.CardSender = (*WSPlatform)(nil)

// SendCard sends a structured card via aibot_send_msg. Implements core.CardSender.
func (p *WSPlatform) SendCard(ctx context.Context, rctx any, card *core.Card) error {
	rc, ok := rctx.(wsReplyContext)
	if !ok {
		return fmt.Errorf("wecom-ws: send card: invalid reply context type %T", rctx)
	}
	if rc.chatID == "" {
		return fmt.Errorf("wecom-ws: chatID is empty, cannot send proactive card")
	}

	cardPayload, err := buildWeComTemplateCard(card)
	if err != nil {
		return fmt.Errorf("wecom-ws: build template card: %w", err)
	}

	reqID := p.generateReqID("aibot_send_msg")
	frame := map[string]any{
		"cmd":     "aibot_send_msg",
		"headers": map[string]string{"req_id": reqID},
		"body": map[string]any{
			"chatid":        rc.chatID,
			"msgtype":       "template_card",
			"template_card": cardPayload,
		},
	}
	if err := p.writeAndWaitAck(ctx, frame, reqID, quotaTarget{recipient: rc.chatID}); err != nil {
		slog.Error("wecom-ws: send card failed", "user", rc.userID, "error", err)
		return err
	}
	slog.Debug("wecom-ws: card sent", "user", rc.userID)
	return nil
}

// ReplyCard replies with a structured card via aibot_respond_msg. Implements core.CardSender.
func (p *WSPlatform) ReplyCard(ctx context.Context, rctx any, card *core.Card) error {
	rc, ok := rctx.(wsReplyContext)
	if !ok {
		return fmt.Errorf("wecom-ws: reply card: invalid reply context type %T", rctx)
	}
	if rc.reqID == "" {
		return p.SendCard(ctx, rctx, card)
	}

	cardPayload, err := buildWeComTemplateCard(card)
	if err != nil {
		return fmt.Errorf("wecom-ws: build template card: %w", err)
	}

	frame := map[string]any{
		"cmd":     "aibot_respond_msg",
		"headers": map[string]string{"req_id": rc.reqID},
		"body": map[string]any{
			"msgtype":       "template_card",
			"template_card": cardPayload,
		},
	}
	if rc.callback != nil {
		rc.callback.mu.Lock()
		defer rc.callback.mu.Unlock()
		if rc.callback.retired {
			return p.SendCard(ctx, rc, card)
		}
		return p.writeCallback(ctx, rc, frame)
	}
	if err := p.writeWithQuota(ctx, frame, quotaTarget{recipient: rc.chatID}); err != nil {
		slog.Error("wecom-ws: reply card failed", "user", rc.userID, "error", err)
		return err
	}
	slog.Debug("wecom-ws: card reply sent", "user", rc.userID)
	return nil
}

func (p *WSPlatform) handleEventCallback(frame wsFrame) {
	var body struct {
		ChatType   string `json:"chattype"`
		MsgID      string `json:"msgid"`
		CreateTime int64  `json:"create_time"`
		AibotID    string `json:"aibotid"`
		ChatID     string `json:"chatid"`
		From       struct {
			UserID string `json:"userid"`
		} `json:"from"`
		MsgType string `json:"msgtype"`
		Event   struct {
			EventType string `json:"eventtype"`
			EventKey  string `json:"event_key"`
			TaskID    string `json:"task_id"`
		} `json:"event"`
	}

	if err := json.Unmarshal(frame.Body, &body); err != nil {
		slog.Warn("wecom-ws: parse event_callback body failed", "error", err)
		return
	}

	if body.Event.EventType == "enter_chat" {
		if p.welcomeEligible(frame, body.From.UserID, body.ChatID, body.ChatType, body.AibotID, body.MsgType) {
			if p.welcomeWorkers.Add(1) > 8 {
				p.welcomeWorkers.Add(-1)
				return
			}
			base := p.ctx
			if base == nil {
				base = context.Background()
			}
			deadline, cancel := context.WithTimeout(base, 4*time.Second)
			go func() {
				defer cancel()
				defer p.welcomeWorkers.Add(-1)
				p.deliverChatWelcome(deadline, frame, body.From.UserID, body.ChatID, body.ChatType, body.AibotID, body.MsgType)
			}()
		}
		return
	}
	if body.Event.EventType == "template_card_event" {
		slog.Info("wecom-ws: template_card_event received", "user", body.From.UserID, "event_key", body.Event.EventKey, "task_id", body.Event.TaskID)
		if !core.AllowList(p.allowFrom, body.From.UserID) {
			slog.Warn("wecom-ws: event rejected by allow_from", "user", body.From.UserID)
			return
		}
		chatID := body.ChatID
		if chatID == "" {
			chatID = body.From.UserID
		}
		sessionKey := fmt.Sprintf("wecom:%s:%s", chatID, body.From.UserID)
		var admission *core.InboundAdmission
		if p.strictInbound {
			if p.handler == nil {
				return
			}
			var err error
			admission, err = admitWeComInbound(p, p.strictEngine, chatID, sessionKey, body.From.UserID, body.MsgID, body.CreateTime)
			if err != nil {
				return
			}
		}
		chatName := chatID
		rctx := wsReplyContext{reqID: frame.Headers.ReqID, userID: body.From.UserID, chatID: chatID}

		responseText, isPerm := parseWeComCardAction(body.Event.EventKey)
		go dispatchWeComInbound(p, p.strictEngine, p.handler, &core.Message{
			SessionKey:           sessionKey,
			Platform:             "wecom",
			MessageID:            body.MsgID,
			UserID:               body.From.UserID,
			UserName:             body.From.UserID,
			ChatID:               chatID,
			ChatName:             chatName,
			Content:              responseText,
			ReplyCtx:             rctx,
			IsPermissionResponse: isPerm,
		}, admission, body.CreateTime, chatID)
	} else {
		slog.Debug("wecom-ws: event callback received (ignored)", "req_id", frame.Headers.ReqID, "event_type", body.Event.EventType)
	}
}

// ReconstructReplyCtx rebuilds a reply context from a session key.
// Session key format: "wecom:{chatID}:{userID}".
// The reconstructed context has no req_id, so Reply() (which needs req_id for
// aibot_respond_msg) won't work — the engine should use Send() (aibot_send_msg)
// for cron/relay scenarios.
func (p *WSPlatform) ReconstructReplyCtx(sessionKey string) (any, error) {
	// wecom:{chatID}:{userID}
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) < 3 || parts[0] != "wecom" {
		return nil, fmt.Errorf("wecom-ws: invalid session key %q", sessionKey)
	}
	return wsReplyContext{chatID: parts[1], userID: parts[2]}, nil
}

func (p *WSPlatform) Stop() error {
	p.stopOnce.Do(func() {
		p.unauthorizedMu.Lock()
		p.unauthorizedStopped = true
		cancel := p.unauthorizedCancel
		p.unauthorizedMu.Unlock()
		if cancel != nil {
			cancel()
		}
		p.quota.close()
		if p.cancel != nil {
			p.cancel()
		}
		p.mu.Lock()
		conn := p.conn
		p.mu.Unlock()
		if conn != nil {
			p.stopErr = conn.Close()
		}
	})
	return p.stopErr
}

// writeJSON sends a JSON message over the WebSocket connection with mutex protection.
func (p *WSPlatform) writeJSON(v any) error {
	_, err := p.writeJSONContext(context.Background(), v)
	return err
}

func (p *WSPlatform) writeJSONContext(ctx context.Context, v any) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if p.conn == nil {
		return false, fmt.Errorf("wecom-ws: not connected")
	}
	return true, p.conn.WriteJSON(v)
}

func (p *WSPlatform) writeWithQuota(ctx context.Context, frame any, targets ...quotaTarget) error {
	if len(targets) == 0 {
		_, err := p.writeJSONContext(ctx, frame)
		return err
	}
	permit, err := p.quota.acquire(ctx, targets[0])
	if err != nil {
		return fmt.Errorf("wecom-ws: outbound quota: %w", err)
	}
	attempted, err := p.writeJSONContext(ctx, frame)
	permit.finish(attempted)
	return err
}

// writeAndWaitAck sends a frame and waits for the server ack before returning.
// Falls back to non-blocking on timeout to avoid deadlocks.
func (p *WSPlatform) writeAndWaitAck(ctx context.Context, frame map[string]any, reqID string, targets ...quotaTarget) error {
	return p.writeAndWaitAckWithTimeout(ctx, frame, reqID, wsAckTimeout, targets...)
}

func (p *WSPlatform) writeAndWaitAckWithTimeout(ctx context.Context, frame map[string]any, reqID string, timeout time.Duration, targets ...quotaTarget) error {
	result, err := p.writeAndWaitResult(ctx, frame, reqID, timeout, targets...)
	if errors.Is(err, errWSAckTimeout) {
		slog.Debug("wecom-ws: ack timeout, proceeding", "req_id", reqID)
		return nil
	}
	if err != nil {
		return err
	}
	return result.err
}

func (p *WSPlatform) writeAndWaitAckStrict(ctx context.Context, frame map[string]any, reqID string, timeout time.Duration, targets ...quotaTarget) error {
	result, err := p.writeAndWaitResult(ctx, frame, reqID, timeout, targets...)
	if errors.Is(err, errWSAckTimeout) {
		return fmt.Errorf("wecom-ws: ack timeout waiting for %s", reqID)
	}
	if err != nil {
		return err
	}
	return result.err
}

func (p *WSPlatform) writeAndWaitFrameWithTimeout(ctx context.Context, frame map[string]any, reqID string, timeout time.Duration, targets ...quotaTarget) (wsFrame, error) {
	result, err := p.writeAndWaitResult(ctx, frame, reqID, timeout, targets...)
	if errors.Is(err, errWSAckTimeout) {
		return wsFrame{}, fmt.Errorf("wecom-ws: ack timeout waiting for %s", reqID)
	}
	if err != nil {
		return wsFrame{}, err
	}
	if result.err != nil {
		return wsFrame{}, result.err
	}
	return result.frame, nil
}

func (p *WSPlatform) writeAndWaitResult(ctx context.Context, frame map[string]any, reqID string, timeout time.Duration, targets ...quotaTarget) (wsAckResult, error) {
	// A queued frame does not belong to any connection yet. Register its ACK
	// only after admission so reconnect teardown cannot fail an unsent request.
	var permit *quotaPermit
	if len(targets) > 0 {
		var err error
		permit, err = p.quota.acquire(ctx, targets[0])
		if err != nil {
			return wsAckResult{}, fmt.Errorf("wecom-ws: outbound quota: %w", err)
		}
	}
	ch := make(chan wsAckResult, 1)
	p.pendingAcks.Store(reqID, ch)

	attempted, err := p.writeJSONContext(ctx, frame)
	permit.finish(attempted)
	if err != nil {
		p.pendingAcks.Delete(reqID)
		return wsAckResult{uncertain: attempted}, err
	}

	select {
	case result := <-ch:
		return result, nil
	case <-ctx.Done():
		p.pendingAcks.Delete(reqID)
		return wsAckResult{uncertain: true}, ctx.Err()
	case <-time.After(timeout):
		p.pendingAcks.Delete(reqID)
		return wsAckResult{uncertain: true}, errWSAckTimeout
	}
}

// groupAckError distinguishes known rejection or pre-write failure from an
// attempted write whose delivery cannot be established. Legacy callers retain
// their previous ACK behavior.
func groupAckError(result wsAckResult, err error) error {
	if err == nil {
		err = result.err
	}
	if result.uncertain && err != nil {
		return fmt.Errorf("wecom-ws: uncertain delivery: %w: %w", core.ErrMaybeDelivered, err)
	}
	return err
}
