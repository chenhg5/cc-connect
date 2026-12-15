package dingtalk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/chenhg5/cc-connect/core"

	"github.com/open-dingtalk/dingtalk-stream-sdk-go/chatbot"
	dingtalkClient "github.com/open-dingtalk/dingtalk-stream-sdk-go/client"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/utils"
)

func init() {
	core.RegisterPlatform("dingtalk", New)
}

type replyContext struct {
	sessionWebhook            string
	sessionWebhookExpiredTime int64
	conversationId            string
	senderStaffId             string
	senderNick                string // sender display name, used to strip the injected "@<nick>" reply prefix
	messageID                 string
	isGroup                   bool
	proactive                 bool // true when constructed by ReconstructReplyCtx (no sessionWebhook)
}

// richTextContent mirrors the full structure of the DingTalk "text" JSON field,
// which the Go SDK's BotCallbackDataTextModel (Content string) silently drops.
// When a user quotes/replies to a message, DingTalk sends isReplyMsg + repliedMsg.
type richTextContent struct {
	Content    string          `json:"content"`
	IsReplyMsg bool            `json:"isReplyMsg"`
	RepliedMsg *repliedMessage `json:"repliedMsg"`
}

type repliedMessage struct {
	MsgType string          `json:"msgType"`
	Content json.RawMessage `json:"content"`
}

type repliedTextContent struct {
	Text string `json:"text"`
}

const maxQuotedMessageRunes = 4000

const (
	defaultReactionEmoji        = "🤔Thinking"
	customTextEmotionID         = "2659900"
	customTextEmotionBackground = "im_bg_1"
	cardTitleMaxRunes           = 20
	cardTitleFallback           = "reply"
)

type downloadResponse struct {
	DownloadUrl string `json:"downloadUrl"`
}

type Platform struct {
	clientID              string
	clientSecret          string
	robotCode             string
	agentID               int64 // Agent ID for work notifications API (numeric)
	allowFrom             string
	shareSessionInChannel bool
	strictInbound         bool
	strictEngine          *core.Engine
	streamClient          *dingtalkClient.StreamClient
	streamCtxCancel       context.CancelFunc
	handler               core.MessageHandler
	dedup                 core.MessageDedup
	httpClient            *http.Client
	tokenMu               sync.Mutex
	accessToken           string
	tokenExpiry           time.Time
	reactionEmoji         string
	doneEmoji             string
	// AI Card configuration
	cardTemplateID  string
	cardTemplateKey string
	cardThrottleMs  int
	// cardFinalPreviewMessage sends a normal Markdown message after an AI Card
	// turn so DingTalk refreshes the conversation-list preview.
	cardFinalPreviewMessage bool
	degradeUntil            time.Time
	degradeMu               sync.Mutex

	// atGroups enables clickable group @-mentions. When true, group replies are
	// delivered as text messages (DingTalk only highlights @ in text msgtype,
	// never in markdown/AI cards) carrying the asker's userId both inline and in
	// at.atUserIds. Default false keeps the existing markdown/card behaviour.
	atGroups bool
}

func New(opts map[string]any) (core.Platform, error) {
	clientID, _ := opts["client_id"].(string)
	clientSecret, _ := opts["client_secret"].(string)
	robotCode, _ := opts["robot_code"].(string)
	allowFrom, _ := opts["allow_from"].(string)
	core.CheckAllowFrom("dingtalk", allowFrom)
	shareSessionInChannel, _ := opts["share_session_in_channel"].(bool)
	strictInbound, _ := opts["strict_inbound_admission"].(bool)
	if clientID == "" || clientSecret == "" {
		return nil, fmt.Errorf("dingtalk: client_id and client_secret are required")
	}
	if robotCode == "" {
		robotCode = clientID // fallback to client_id if robot_code not specified
	}
	// Validate robot_code format (should not be empty after fallback)
	if robotCode == "" {
		return nil, fmt.Errorf("dingtalk: robot_code is required (or client_id)")
	}

	reactionEmoji, _ := opts["reaction_emoji"].(string)
	reactionEmoji = strings.TrimSpace(reactionEmoji)
	if reactionEmoji == "" {
		reactionEmoji = defaultReactionEmoji
	}
	if strings.EqualFold(reactionEmoji, "none") {
		reactionEmoji = ""
	}
	doneEmoji, _ := opts["done_emoji"].(string)
	doneEmoji = strings.TrimSpace(doneEmoji)
	if strings.EqualFold(doneEmoji, "none") {
		doneEmoji = ""
	}

	// agent_id is required for work notifications API (numeric type)
	// Try to read as int64 first, then float64 (JSON numbers), fallback to 0
	var agentID int64
	if v, ok := opts["agent_id"].(int64); ok {
		agentID = v
	} else if v, ok := opts["agent_id"].(float64); ok {
		agentID = int64(v)
	} else if v, ok := opts["agent_id"].(int); ok {
		agentID = int64(v)
	}
	// agent_id can be 0 for testing, but will fail in production

	// AI Card configuration
	cardTemplateID, _ := opts["card_template_id"].(string)
	cardTemplateKey, _ := opts["card_template_key"].(string)
	if cardTemplateKey == "" {
		cardTemplateKey = "content"
	}
	cardThrottleMs := 300
	if v, ok := opts["card_throttle_ms"].(float64); ok && v > 0 {
		cardThrottleMs = int(v)
	} else if v, ok := opts["card_throttle_ms"].(int64); ok && v > 0 {
		cardThrottleMs = int(v)
	} else if v, ok := opts["card_throttle_ms"].(int); ok && v > 0 {
		cardThrottleMs = v
	}
	cardFinalPreviewMessage, _ := opts["card_final_preview_message"].(bool)

	// Group clickable @-mention (default off = unchanged behaviour).
	atGroups, _ := opts["at_mention_groups"].(bool)

	return &Platform{
		clientID:                clientID,
		clientSecret:            clientSecret,
		robotCode:               robotCode,
		agentID:                 agentID,
		allowFrom:               allowFrom,
		shareSessionInChannel:   shareSessionInChannel,
		strictInbound:           strictInbound,
		httpClient:              &http.Client{Timeout: 30 * time.Second},
		reactionEmoji:           reactionEmoji,
		doneEmoji:               doneEmoji,
		cardTemplateID:          cardTemplateID,
		cardTemplateKey:         cardTemplateKey,
		cardThrottleMs:          cardThrottleMs,
		cardFinalPreviewMessage: cardFinalPreviewMessage,
		atGroups:                atGroups,
	}, nil
}

func (p *Platform) Name() string { return "dingtalk" }

func (p *Platform) RequiresStrictInboundAdmission() bool   { return p.strictInbound }
func (p *Platform) BindStrictInboundEngine(e *core.Engine) { p.strictEngine = e }
func (p *Platform) SessionIsShared(key string) bool {
	return p.shareSessionInChannel && strings.HasPrefix(key, "dingtalk:")
}
func (p *Platform) SessionActorAllowed(key, actor string) bool {
	if !p.strictInbound {
		return true
	}
	if actor == "" || !core.AllowList(p.allowFrom, actor) {
		return false
	}
	parts := strings.Split(key, ":")
	if p.shareSessionInChannel {
		return len(parts) == 3 && parts[0] == "dingtalk" && (parts[1] == "d" || parts[1] == "g") && parts[2] != ""
	}
	return len(parts) == 4 && parts[0] == "dingtalk" && (parts[1] == "d" || parts[1] == "g") && parts[2] != "" && parts[3] == actor
}

type strictDingTalkDelivery struct {
	token     *core.InboundAdmission
	committed bool
}

func (p *Platform) dispatchDingTalk(msg *core.Message, delivery *strictDingTalkDelivery, createdMs int64, conversationID string) {
	if delivery == nil {
		p.handler(p, msg)
		return
	}
	msg.ChatID = conversationID
	msg.UserMessageTimeMs = createdMs
	var err error
	if msg.Audio != nil {
		// This is the original provider voice, not a trusted STT continuation.
		msg.FromVoice = false
		err = p.strictEngine.ReceiveAdmittedVoice(p, msg, delivery.token)
	} else {
		err = p.strictEngine.ReceiveAdmittedMessage(p, msg, []*core.InboundAdmission{delivery.token})
	}
	if err != nil {
		slog.Warn("dingtalk: strict inbound claim rejected", "message_id", msg.MessageID, "error", err)
		return
	}
	delivery.committed = true
}

func (p *Platform) Start(handler core.MessageHandler) error {
	p.handler = handler

	p.streamClient = dingtalkClient.NewStreamClient(
		dingtalkClient.WithAppCredential(dingtalkClient.NewAppCredentialConfig(p.clientID, p.clientSecret)),
	)

	// Register a raw frame handler instead of RegisterChatBotCallbackRouter so we
	// can access the original JSON (df.Data). The SDK's BotCallbackDataModel drops
	// fields like text.isReplyMsg and text.repliedMsg during deserialization.
	p.streamClient.RegisterRouter(utils.SubscriptionTypeKCallback, payload.BotMessageCallbackTopic,
		func(ctx context.Context, df *payload.DataFrame) (*payload.DataFrameResponse, error) {
			p.onRawMessage(df.Data)
			return payload.NewSuccessDataFrameResponse(), nil
		})

	ctx, cancel := context.WithCancel(context.Background())
	p.streamCtxCancel = cancel

	// Run the stream in a restart loop. The SDK's processLoop() runs in a background
	// goroutine and handles keepalive pings internally. If the goroutine exits
	// (e.g. server closes idle connection), Start() returns and we attempt to reconnect.
	// This ensures the bot stays connected even after long periods of silence.
	go func() {
		defer slog.Info("dingtalk: stream runner exited")
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			func() {
				defer func() {
					if r := recover(); r != nil {
						slog.Error("dingtalk: stream panic recovered, will reconnect",
							"panic", r)
					}
				}()
				if err := p.streamClient.Start(ctx); err != nil {
					slog.Warn("dingtalk: stream disconnected, reconnecting", "error", err)
				}
			}()

			// Brief pause before reconnecting to avoid tight loop on persistent failures.
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
		}
	}()

	slog.Info("dingtalk: stream connected", "client_id", p.clientID)
	return nil
}

// onRawMessage is the entry point for incoming messages. It receives the raw
// JSON from the DingTalk Stream SDK (df.Data) and parses it into the SDK's
// BotCallbackDataModel plus our own richTextContent to recover fields that
// the SDK's typed model silently drops (isReplyMsg, repliedMsg).
func (p *Platform) onRawMessage(rawJSON string) {
	var data chatbot.BotCallbackDataModel
	if err := json.Unmarshal([]byte(rawJSON), &data); err != nil {
		slog.Error("dingtalk: failed to parse callback data", "error", err)
		return
	}

	// Parse the full "text" object from raw JSON to recover isReplyMsg/repliedMsg.
	// The SDK's BotCallbackDataTextModel only has Content string, losing these fields.
	var envelope struct {
		Text      richTextContent `json:"text"`
		RobotCode string          `json:"robotCode"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &envelope); err != nil {
		slog.Warn("dingtalk: failed to parse rich text content", "error", err)
	}

	p.onMessage(&data, &envelope.Text, envelope.RobotCode)
}

func (p *Platform) onMessage(data *chatbot.BotCallbackDataModel, richText *richTextContent, callbackRobotCode string) {
	slog.Debug("dingtalk: message received", "user", data.SenderNick, "msgtype", data.Msgtype)

	if p.dedup.IsDuplicate(data.MsgId) {
		slog.Debug("dingtalk: duplicate message ignored", "msg_id", data.MsgId)
		return
	}

	if data.CreateAt > 0 {
		msgTime := time.Unix(data.CreateAt/1000, (data.CreateAt%1000)*int64(time.Millisecond))
		if core.IsOldMessage(msgTime) {
			slog.Debug("dingtalk: ignoring old message after restart", "create_at", data.CreateAt)
			return
		}
	}

	if !core.AllowList(p.allowFrom, data.SenderStaffId) {
		slog.Debug("dingtalk: message from unauthorized user", "user", data.SenderStaffId)
		p.replyUnauthorized(data)
		return
	}

	convType := "d" // direct (1:1)
	if data.ConversationType == "2" {
		convType = "g" // group
	}

	var sessionKey string
	if p.shareSessionInChannel {
		sessionKey = fmt.Sprintf("dingtalk:%s:%s", convType, data.ConversationId)
	} else {
		sessionKey = fmt.Sprintf("dingtalk:%s:%s:%s", convType, data.ConversationId, data.SenderStaffId)
	}
	var delivery *strictDingTalkDelivery
	if p.strictInbound {
		if p.strictEngine == nil || p.handler == nil || data.MsgId == "" || data.CreateAt <= 0 ||
			data.ConversationId == "" || data.SenderStaffId == "" {
			return
		}
		token, err := p.strictEngine.AdmitInbound(core.InboundAdmissionRequest{
			Platform: p, Namespace: data.ConversationId, SessionKey: sessionKey,
			ActorID: data.SenderStaffId, MessageID: data.MsgId, CreateTimeMs: data.CreateAt,
			TTL: 25 * time.Hour,
		})
		if err != nil {
			slog.Info("dingtalk: strict inbound admission rejected", "message_id", data.MsgId, "error", err)
			return
		}
		delivery = &strictDingTalkDelivery{token: token}
		defer func() {
			if !delivery.committed {
				_ = p.strictEngine.CancelInbound(delivery.token)
			}
		}()
	}

	// Handle audio messages
	if data.Msgtype == "audio" {
		p.handleAudioMessage(data, sessionKey, delivery)
		return
	}

	// Handle richText messages, including images embedded alongside text.
	if data.Msgtype == "richText" {
		text, pictureDownloads := extractRichText(data.Content)
		images := make([]core.ImageAttachment, 0, len(pictureDownloads))
		for _, picture := range pictureDownloads {
			img, err := p.downloadImage(picture.DownloadCode, callbackRobotCode)
			if err != nil && picture.FallbackCode != "" {
				slog.Warn("dingtalk: retrying richText image with legacy download code", "error", err, "msg_id", data.MsgId)
				img, err = p.downloadImage(picture.FallbackCode, callbackRobotCode)
			}
			if err != nil {
				slog.Error("dingtalk: failed to download richText image", "error", err, "msg_id", data.MsgId)
				continue
			}
			images = append(images, img)
		}
		if text == "" && len(images) == 0 {
			slog.Debug("dingtalk: richText message with no extractable content", "msg_id", data.MsgId)
			return
		}
		// Recover quote/reply info for richText messages (same as text path below).
		// The SDK's BotCallbackDataTextModel only has Content; we parse the raw
		// "text" object via richTextContent to recover isReplyMsg / repliedMsg.
		if richText != nil && richText.IsReplyMsg && richText.RepliedMsg != nil {
			slog.Debug("dingtalk: reply message detected in richText", "msgType", richText.RepliedMsg.MsgType)
			text = p.formatReplyContent(richText, text)
		}
		msg := &core.Message{
			SessionKey: sessionKey,
			Platform:   "dingtalk",
			UserID:     data.SenderStaffId,
			UserName:   data.SenderNick,
			ChatName:   data.ConversationTitle,
			Content:    text,
			MessageID:  data.MsgId,
			ChannelKey: data.ConversationId,
			ReplyCtx: replyContext{
				sessionWebhook:            data.SessionWebhook,
				sessionWebhookExpiredTime: data.SessionWebhookExpiredTime,
				conversationId:            data.ConversationId,
				senderStaffId:             data.SenderStaffId,
				senderNick:                data.SenderNick,
				messageID:                 data.MsgId,
				isGroup:                   data.ConversationType == "2",
			},
			Images: images,
		}
		p.dispatchDingTalk(msg, delivery, data.CreateAt, data.ConversationId)
		return
	}

	// Handle image messages
	// DingTalk delivers image messages as either "image" or "picture" depending
	// on the client and robot type. Both carry the same downloadCode field.
	if data.Msgtype == "image" || data.Msgtype == "picture" {
		p.handleImageMessage(data, sessionKey, delivery)
		return
	}

	// Handle file messages (PDF, txt, docx, …). Same downloadCode mechanism as
	// images, but the payload also carries fileName / fileSize that we surface
	// to the agent via core.FileAttachment.FileName.
	if data.Msgtype == "file" {
		p.handleFileMessage(data, sessionKey, delivery)
		return
	}

	// Extract message content, recovering quoted/reply info from richText.
	messageContent := data.Text.Content
	if richText != nil && richText.IsReplyMsg && richText.RepliedMsg != nil {
		slog.Debug("dingtalk: reply message detected", "msgType", richText.RepliedMsg.MsgType)
		messageContent = p.formatReplyContent(richText, messageContent)
	}

	// Handle text messages (default)
	msg := &core.Message{
		SessionKey: sessionKey,
		Platform:   "dingtalk",
		UserID:     data.SenderStaffId,
		UserName:   data.SenderNick,
		ChatName:   data.ConversationTitle,
		Content:    messageContent,
		MessageID:  data.MsgId,
		ChannelKey: data.ConversationId,
		ReplyCtx: replyContext{
			sessionWebhook:            data.SessionWebhook,
			sessionWebhookExpiredTime: data.SessionWebhookExpiredTime,
			conversationId:            data.ConversationId,
			senderStaffId:             data.SenderStaffId,
			senderNick:                data.SenderNick,
			messageID:                 data.MsgId,
			isGroup:                   data.ConversationType == "2",
		},
	}

	p.dispatchDingTalk(msg, delivery, data.CreateAt, data.ConversationId)
}

func (p *Platform) replyUnauthorized(data *chatbot.BotCallbackDataModel) {
	if data == nil || data.SessionWebhook == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := p.Reply(ctx, replyContext{
		sessionWebhook:            data.SessionWebhook,
		sessionWebhookExpiredTime: data.SessionWebhookExpiredTime,
		conversationId:            data.ConversationId,
		senderStaffId:             data.SenderStaffId,
		senderNick:                data.SenderNick,
		isGroup:                   data.ConversationType == "2",
	}, core.UnauthorizedAccessMessage)
	if err != nil {
		slog.Warn("dingtalk: unauthorized reply failed", "error", err)
	}
}

type richTextImageDownload struct {
	DownloadCode string
	FallbackCode string
}

// extractRichText extracts plain text and embedded image download codes from a
// DingTalk richText content payload. New callbacks use downloadCode with the
// v1.0 API; pictureDownloadCode is retained as a legacy fallback.
// The expected structure is: {"richText": [{"text": "..."}, {"text": "...", "attrs": {...}}, ...]}
func extractRichText(content interface{}) (string, []richTextImageDownload) {
	m, ok := content.(map[string]interface{})
	if !ok {
		return "", nil
	}
	parts, ok := m["richText"].([]interface{})
	if !ok {
		return "", nil
	}
	var b strings.Builder
	var pictureDownloads []richTextImageDownload
	for _, part := range parts {
		item, ok := part.(map[string]interface{})
		if !ok {
			continue
		}
		if text, ok := item["text"].(string); ok {
			b.WriteString(text)
		}
		downloadCode, _ := item["downloadCode"].(string)
		fallbackCode, _ := item["pictureDownloadCode"].(string)
		downloadCode = strings.TrimSpace(downloadCode)
		fallbackCode = strings.TrimSpace(fallbackCode)
		if downloadCode == "" {
			downloadCode, fallbackCode = fallbackCode, ""
		} else if fallbackCode == downloadCode {
			fallbackCode = ""
		}
		if downloadCode != "" {
			pictureDownloads = append(pictureDownloads, richTextImageDownload{
				DownloadCode: downloadCode,
				FallbackCode: fallbackCode,
			})
		}
	}
	return strings.TrimSpace(b.String()), pictureDownloads
}

func (p *Platform) handleAudioMessage(data *chatbot.BotCallbackDataModel, sessionKey string, delivery *strictDingTalkDelivery) {
	slog.Debug("dingtalk: audio message received", "user", data.SenderNick)

	// Parse audio content from the raw content
	audioData, ok := data.Content.(map[string]interface{})
	if !ok {
		slog.Error("dingtalk: invalid audio content type", "type", fmt.Sprintf("%T", data.Content))
		return
	}

	downloadCode, _ := audioData["downloadCode"].(string)
	recognition, _ := audioData["recognition"].(string)

	if downloadCode == "" {
		slog.Error("dingtalk: audio message missing downloadCode")
		return
	}
	useRecognition := func() {
		msg := &core.Message{
			SessionKey: sessionKey,
			Platform:   "dingtalk",
			UserID:     data.SenderStaffId,
			UserName:   data.SenderNick,
			Content:    recognition,
			MessageID:  data.MsgId,
			ChannelKey: data.ConversationId,
			ReplyCtx: replyContext{
				sessionWebhook:            data.SessionWebhook,
				sessionWebhookExpiredTime: data.SessionWebhookExpiredTime,
				conversationId:            data.ConversationId,
				senderStaffId:             data.SenderStaffId,
				senderNick:                data.SenderNick,
				messageID:                 data.MsgId,
				isGroup:                   data.ConversationType == "2",
			},
			FromVoice: true,
		}
		p.dispatchDingTalk(msg, delivery, data.CreateAt, data.ConversationId)
	}
	// A provider transcript is already usable as an ordinary original delivery.
	// Strict mode claims that text directly; raw audio requires configured STT.
	if delivery != nil && recognition != "" {
		useRecognition()
		return
	}

	// Download audio file
	audioBytes, mimeType, err := p.downloadAudio(downloadCode)
	if err != nil {
		slog.Error("dingtalk: failed to download audio", "error", err)
		// Fallback to recognition text if available
		if recognition != "" {
			useRecognition()
		}
		return
	}

	slog.Info("dingtalk: audio downloaded successfully", "size", len(audioBytes), "mime", mimeType)
	format := "amr" // DingTalk typically uses AMR format.
	if delivery != nil {
		// Strict STT can use a directly supported provider MIME without an
		// unnecessary format conversion. Legacy format handling stays intact.
		switch strings.ToLower(strings.TrimSpace(mimeType)) {
		case "audio/mpeg", "audio/mp3":
			format = "mp3"
		case "audio/wav", "audio/x-wav":
			format = "wav"
		case "audio/mp4", "audio/x-m4a":
			format = "m4a"
		case "audio/webm":
			format = "webm"
		}
	}

	// Create message with audio attachment
	msg := &core.Message{
		SessionKey: sessionKey,
		Platform:   "dingtalk",
		UserID:     data.SenderStaffId,
		UserName:   data.SenderNick,
		Content:    recognition, // Use recognition as text content
		MessageID:  data.MsgId,
		ChannelKey: data.ConversationId,
		ReplyCtx: replyContext{
			sessionWebhook:            data.SessionWebhook,
			sessionWebhookExpiredTime: data.SessionWebhookExpiredTime,
			conversationId:            data.ConversationId,
			senderStaffId:             data.SenderStaffId,
			senderNick:                data.SenderNick,
			messageID:                 data.MsgId,
			isGroup:                   data.ConversationType == "2",
		},
		FromVoice: true,
		Audio: &core.AudioAttachment{
			MimeType: mimeType,
			Data:     audioBytes,
			Format:   format,
		},
	}

	p.dispatchDingTalk(msg, delivery, data.CreateAt, data.ConversationId)
}

func (p *Platform) handleImageMessage(data *chatbot.BotCallbackDataModel, sessionKey string, delivery *strictDingTalkDelivery) {
	slog.Debug("dingtalk: image message received", "user", data.SenderNick)

	// Parse image content from the raw content
	imageData, ok := data.Content.(map[string]interface{})
	if !ok {
		slog.Error("dingtalk: invalid image content type", "type", fmt.Sprintf("%T", data.Content))
		return
	}

	downloadCode, _ := imageData["downloadCode"].(string)
	if downloadCode == "" {
		slog.Error("dingtalk: image message missing downloadCode")
		return
	}

	img, err := p.downloadImage(downloadCode)
	if err != nil {
		slog.Error("dingtalk: failed to download image", "error", err)
		return
	}

	msg := &core.Message{
		SessionKey: sessionKey,
		Platform:   "dingtalk",
		UserID:     data.SenderStaffId,
		UserName:   data.SenderNick,
		MessageID:  data.MsgId,
		ReplyCtx: replyContext{
			sessionWebhook:            data.SessionWebhook,
			sessionWebhookExpiredTime: data.SessionWebhookExpiredTime,
			conversationId:            data.ConversationId,
			senderStaffId:             data.SenderStaffId,
			senderNick:                data.SenderNick,
			messageID:                 data.MsgId,
			isGroup:                   data.ConversationType == "2",
		},
		Images: []core.ImageAttachment{img},
	}

	p.dispatchDingTalk(msg, delivery, data.CreateAt, data.ConversationId)
}

func (p *Platform) downloadImage(downloadCode string, robotCodes ...string) (core.ImageAttachment, error) {
	// Download image file using the same messageFiles/download API as audio.
	downloadURL, err := p.getDownloadURL(downloadCode, robotCodes...)
	if err != nil {
		return core.ImageAttachment{}, fmt.Errorf("get download URL: %w", err)
	}

	resp, err := p.httpClient.Get(downloadURL)
	if err != nil {
		return core.ImageAttachment{}, fmt.Errorf("http get: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return core.ImageAttachment{}, fmt.Errorf("download returned status %d", resp.StatusCode)
	}

	const maxImageBytes = 25 * 1024 * 1024 // 25 MiB, same cap as other platforms
	imgBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return core.ImageAttachment{}, fmt.Errorf("read image data: %w", err)
	}
	if len(imgBytes) > maxImageBytes {
		return core.ImageAttachment{}, fmt.Errorf("image too large: size %d exceeds limit %d", len(imgBytes), maxImageBytes)
	}

	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "image/png"
	}

	slog.Info("dingtalk: image downloaded successfully", "size", len(imgBytes), "mime", mimeType)
	return core.ImageAttachment{MimeType: mimeType, Data: imgBytes}, nil
}

// handleFileMessage downloads a file attachment (msgtype=file) and dispatches
// it to the engine as a core.FileAttachment so the agent can read its contents.
// Mirrors handleImageMessage but uses a larger size cap (50 MiB) and preserves
// the file name reported by DingTalk.
func (p *Platform) handleFileMessage(data *chatbot.BotCallbackDataModel, sessionKey string, delivery *strictDingTalkDelivery) {
	slog.Debug("dingtalk: file message received", "user", data.SenderNick)

	fileData, ok := data.Content.(map[string]interface{})
	if !ok {
		slog.Error("dingtalk: invalid file content type", "type", fmt.Sprintf("%T", data.Content))
		return
	}

	downloadCode, _ := fileData["downloadCode"].(string)
	if downloadCode == "" {
		slog.Error("dingtalk: file message missing downloadCode")
		return
	}

	fileName, _ := fileData["fileName"].(string)

	downloadURL, err := p.getDownloadURL(downloadCode)
	if err != nil {
		slog.Error("dingtalk: failed to get file download URL", "error", err)
		return
	}

	resp, err := p.httpClient.Get(downloadURL)
	if err != nil {
		slog.Error("dingtalk: failed to download file", "error", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		slog.Error("dingtalk: file download returned status", "status", resp.StatusCode)
		return
	}

	// DingTalk caps single file at 100 MiB; 50 MiB is plenty for agent inputs
	// and matches what other platforms accept without OOM risk.
	const maxFileBytes = 50 * 1024 * 1024
	fileBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes+1))
	if err != nil {
		slog.Error("dingtalk: failed to read file data", "error", err)
		return
	}
	if len(fileBytes) > maxFileBytes {
		slog.Error("dingtalk: file too large, dropping", "size", len(fileBytes), "limit", maxFileBytes, "file_name", fileName)
		return
	}

	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	slog.Info("dingtalk: file downloaded successfully", "size", len(fileBytes), "mime", mimeType, "file_name", fileName)

	msg := &core.Message{
		SessionKey: sessionKey,
		Platform:   "dingtalk",
		UserID:     data.SenderStaffId,
		UserName:   data.SenderNick,
		ChatName:   data.ConversationTitle,
		MessageID:  data.MsgId,
		ChannelKey: data.ConversationId,
		ReplyCtx: replyContext{
			sessionWebhook:            data.SessionWebhook,
			sessionWebhookExpiredTime: data.SessionWebhookExpiredTime,
			conversationId:            data.ConversationId,
			senderStaffId:             data.SenderStaffId,
			senderNick:                data.SenderNick,
			messageID:                 data.MsgId,
			isGroup:                   data.ConversationType == "2",
		},
		Files: []core.FileAttachment{{
			MimeType: mimeType,
			Data:     fileBytes,
			FileName: fileName,
		}},
	}

	p.dispatchDingTalk(msg, delivery, data.CreateAt, data.ConversationId)
}

func (p *Platform) downloadAudio(downloadCode string, robotCodes ...string) ([]byte, string, error) {
	// Get download URL
	downloadURL, err := p.getDownloadURL(downloadCode, robotCodes...)
	if err != nil {
		return nil, "", fmt.Errorf("get download URL: %w", err)
	}

	// Download audio file
	resp, err := p.httpClient.Get(downloadURL)
	if err != nil {
		return nil, "", fmt.Errorf("http get: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("download returned status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read response: %w", err)
	}

	// Determine MIME type from Content-Type header
	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "audio/amr" // Default to AMR if not specified
	}

	return data, mimeType, nil
}

func (p *Platform) getDownloadURL(downloadCode string, robotCodes ...string) (string, error) {
	token, err := p.getAccessToken()
	if err != nil {
		return "", fmt.Errorf("get access token: %w", err)
	}

	robotCode := p.robotCode
	if len(robotCodes) > 0 && strings.TrimSpace(robotCodes[0]) != "" {
		robotCode = strings.TrimSpace(robotCodes[0])
	}
	reqBody := map[string]string{
		"downloadCode": downloadCode,
		"robotCode":    robotCode,
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://api.dingtalk.com/v1.0/robot/messageFiles/download",
		bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("do request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		errorBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if detail := strings.TrimSpace(string(errorBody)); detail != "" {
			return "", fmt.Errorf("api returned status %d: %s", resp.StatusCode, detail)
		}
		return "", fmt.Errorf("api returned status %d", resp.StatusCode)
	}

	var result downloadResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	if result.DownloadUrl == "" {
		return "", fmt.Errorf("empty downloadUrl in response")
	}

	return result.DownloadUrl, nil
}

func (p *Platform) getAccessToken() (string, error) {
	p.tokenMu.Lock()
	defer p.tokenMu.Unlock()

	// Return cached token if still valid
	if p.accessToken != "" && time.Now().Before(p.tokenExpiry) {
		return p.accessToken, nil
	}

	// Request new access token using DingTalk's new API (api.dingtalk.com/v1.0/oauth2/accessToken)
	// This requires POST request with JSON body
	url := "https://api.dingtalk.com/v1.0/oauth2/accessToken"

	reqBody := map[string]string{
		"appKey":    p.clientID,
		"appSecret": p.clientSecret,
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return "", fmt.Errorf("marshal request: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("do request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return "", core.HTTPError("dingtalk: access token", resp.StatusCode, body, p.clientSecret)
	}

	var tokenResp struct {
		AccessToken string `json:"accessToken"`
		ExpireIn    int    `json:"expireIn"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}

	if tokenResp.AccessToken == "" {
		return "", fmt.Errorf("empty accessToken in response")
	}

	// Cache token with 5 minutes buffer before expiry.
	// When the server omits expireIn (or sends 0/negative), fall back to the
	// documented DingTalk default (7200s = 2h) — without this, tokenExpiry
	// would land at time.Now() and every subsequent getAccessToken() would
	// re-fetch a fresh token, hammering the access-token API.
	p.accessToken = tokenResp.AccessToken
	expiry := tokenResp.ExpireIn
	if expiry <= 0 {
		slog.Warn("dingtalk: missing/invalid expireIn in token response, defaulting to 7200s", "got", tokenResp.ExpireIn)
		expiry = 7200
	}
	if expiry > 300 {
		expiry -= 300 // 5 minute buffer
	}
	p.tokenExpiry = time.Now().Add(time.Duration(expiry) * time.Second)

	slog.Debug("dingtalk: access token refreshed", "expires_at", p.tokenExpiry)
	return p.accessToken, nil
}

// useProactiveAPI avoids stale session webhooks while preserving expiry-less legacy contexts.
func (rc replyContext) useProactiveAPI() bool {
	// Leave one HTTP request timeout before expiry; do not assume a fixed webhook lifetime.
	return rc.proactive || rc.sessionWebhook == "" ||
		(rc.sessionWebhookExpiredTime > 0 && time.Now().Add(30*time.Second).UnixMilli() >= rc.sessionWebhookExpiredTime)
}

// validateSendResponse checks provider acceptance, not end-user receipt, without logging private bodies.
func validateSendResponse(resp *http.Response, proactive bool) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return fmt.Errorf("dingtalk: read send response (delivery unconfirmed): %w", err)
	}
	var result struct {
		ErrCode                   *int     `json:"errcode"`
		Code                      string   `json:"code"`
		ProcessQueryKey           string   `json:"processQueryKey"`
		InvalidStaffIDList        []string `json:"invalidStaffIdList"`
		FlowControlledStaffIDList []string `json:"flowControlledStaffIdList"`
	}
	decodeErr := json.Unmarshal(body, &result)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("dingtalk: send rejected: status=%d, code=%q", resp.StatusCode, result.Code)
	}
	if decodeErr != nil {
		return fmt.Errorf("dingtalk: invalid send response (delivery unconfirmed): %w", decodeErr)
	}
	if result.ErrCode != nil && *result.ErrCode != 0 {
		return fmt.Errorf("dingtalk: send rejected: errcode=%d", *result.ErrCode)
	}
	if result.Code != "" {
		return fmt.Errorf("dingtalk: send rejected: code=%q", result.Code)
	}
	if !proactive {
		if result.ErrCode == nil {
			return fmt.Errorf("dingtalk: webhook response missing errcode (delivery unconfirmed)")
		}
		return nil
	}
	if len(result.InvalidStaffIDList) > 0 || len(result.FlowControlledStaffIDList) > 0 {
		return fmt.Errorf("dingtalk: proactive send rejected recipients: invalid=%d, rate_limited=%d",
			len(result.InvalidStaffIDList), len(result.FlowControlledStaffIDList))
	}
	if strings.TrimSpace(result.ProcessQueryKey) == "" {
		return fmt.Errorf("dingtalk: proactive response missing processQueryKey (delivery unconfirmed)")
	}
	return nil
}

// ReplyWithAt sends a reply with @mention support. Uses text msgtype (not markdown)
// because only text type supports highlighted/blue @mentions in DingTalk.
func (p *Platform) ReplyWithAt(ctx context.Context, rctx any, content string, atUsers []string, atAll bool) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("dingtalk: invalid reply context type %T", rctx)
	}
	if rc.useProactiveAPI() {
		return p.sendProactiveMessage(ctx, rc, content)
	}

	payload := map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": content},
	}
	if len(atUsers) > 0 || atAll {
		payload["at"] = map[string]any{
			"atUserIds": atUsers,
			"isAtAll":   atAll,
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("dingtalk: marshal reply: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rc.sessionWebhook, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("dingtalk: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := core.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk: send reply: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	return validateSendResponse(resp, false)
}

func (p *Platform) Reply(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("dingtalk: invalid reply context type %T", rctx)
	}

	// Fall back to the existing proactive API when the webhook is unavailable or expired.
	if rc.useProactiveAPI() {
		return p.sendProactiveMessage(ctx, rc, content)
	}

	atUserIds := extractAtUserIds(content)

	content = preprocessDingTalkMarkdown(content)

	payload := map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]string{"title": cardTitleFromContent(content), "text": content},
	}
	if len(atUserIds) > 0 {
		payload["at"] = map[string]any{
			"atUserIds": atUserIds,
			"isAtAll":   false,
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("dingtalk: marshal reply: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rc.sessionWebhook, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("dingtalk: create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := core.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk: send reply: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	return validateSendResponse(resp, false)
}

// Send sends a new message, using OpenAPI when the session webhook is missing or expired.
func (p *Platform) Send(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("dingtalk: invalid reply context type %T", rctx)
	}
	if rc.useProactiveAPI() {
		return p.sendProactiveMessage(ctx, rc, content)
	}
	// Group clickable @-mention: deliver as text (only text highlights @ in
	// DingTalk). Fall back to the original markdown path on any failure.
	if p.atGroups && rc.isGroup && rc.senderStaffId != "" {
		if err := p.ReplyWithAt(ctx, rctx, mentionText(content, rc.senderStaffId, rc.senderNick), []string{rc.senderStaffId}, false); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Warn("dingtalk: group text @-reply failed, falling back to markdown", "error", err)
		} else {
			return nil
		}
	}
	return p.Reply(ctx, rctx, content)
}

type dingtalkTextEmotion struct {
	EmotionID    string `json:"emotionId"`
	EmotionName  string `json:"emotionName"`
	Text         string `json:"text"`
	BackgroundID string `json:"backgroundId"`
}

type dingtalkEmotionRequest struct {
	RobotCode          string              `json:"robotCode"`
	OpenMsgID          string              `json:"openMsgId"`
	OpenConversationID string              `json:"openConversationId"`
	EmotionType        int                 `json:"emotionType"`
	EmotionName        string              `json:"emotionName"`
	TextEmotion        dingtalkTextEmotion `json:"textEmotion"`
}

func (p *Platform) sendEmotion(ctx context.Context, rc replyContext, emoji string, recall bool) error {
	emoji = strings.TrimSpace(emoji)
	if emoji == "" || rc.messageID == "" || rc.conversationId == "" {
		return nil
	}
	if p.httpClient == nil {
		p.httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	token, err := p.getAccessToken()
	if err != nil {
		return fmt.Errorf("dingtalk: get access token for emotion: %w", err)
	}

	path := "/v1.0/robot/emotion/reply"
	if recall {
		path = "/v1.0/robot/emotion/recall"
	}
	requestBody := dingtalkEmotionRequest{
		RobotCode:          p.robotCode,
		OpenMsgID:          rc.messageID,
		OpenConversationID: rc.conversationId,
		EmotionType:        2,
		EmotionName:        emoji,
		TextEmotion: dingtalkTextEmotion{
			EmotionID:    customTextEmotionID,
			EmotionName:  emoji,
			Text:         emoji,
			BackgroundID: customTextEmotionBackground,
		},
	}
	body, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("dingtalk: marshal emotion request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.dingtalk.com"+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("dingtalk: create emotion request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk: emotion request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return core.HTTPError("dingtalk: emotion", resp.StatusCode, respBody, token)
	}
	if len(respBody) == 0 {
		return nil
	}
	var result struct {
		Success *bool `json:"success"`
	}
	if err := json.Unmarshal(respBody, &result); err == nil && result.Success != nil && !*result.Success {
		return fmt.Errorf("dingtalk: emotion returned success=false")
	}
	return nil
}

// StartTyping adds a DingTalk emotion to the user's message while the agent is processing.
func (p *Platform) StartTyping(ctx context.Context, rctx any) (stop func()) {
	rc, ok := rctx.(replyContext)
	if !ok || p.reactionEmoji == "" || rc.messageID == "" || rc.conversationId == "" {
		return func() {}
	}
	if err := p.sendEmotion(ctx, rc, p.reactionEmoji, false); err != nil {
		slog.Debug("dingtalk: add typing emotion failed", "error", err)
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.sendEmotion(ctx, rc, p.reactionEmoji, true); err != nil {
			slog.Debug("dingtalk: recall typing emotion failed", "error", err)
		}
	}
}

// AddDoneReaction adds a DingTalk done emotion when configured.
func (p *Platform) AddDoneReaction(rctx any) {
	rc, ok := rctx.(replyContext)
	if !ok || p.doneEmoji == "" || rc.messageID == "" || rc.conversationId == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.sendEmotion(ctx, rc, p.doneEmoji, false); err != nil {
		slog.Debug("dingtalk: add done emotion failed", "error", err)
	}
}

// SendImage uploads and sends an image via the matching DingTalk conversation API.
// Implements core.ImageSender.
func (p *Platform) SendImage(ctx context.Context, rctx any, img core.ImageAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("dingtalk: SendImage: invalid reply context type %T", rctx)
	}

	name := img.FileName
	if name == "" {
		name = "image.png"
	}

	mediaID, err := p.uploadMedia(ctx, img.Data, name, "image")
	if err != nil {
		return fmt.Errorf("dingtalk: upload image: %w", err)
	}

	slog.Debug("dingtalk: image uploaded", "media_id", mediaID, "size", len(img.Data))

	token, err := p.getAccessToken()
	if err != nil {
		return fmt.Errorf("dingtalk: get access token: %w", err)
	}

	msgParamBytes, _ := json.Marshal(map[string]string{"photoURL": mediaID})
	apiURL, requestBody, err := p.attachmentSendRequest(rc, "sampleImageMsg", string(msgParamBytes))
	if err != nil {
		return fmt.Errorf("dingtalk: prepare image message: %w", err)
	}

	body, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("dingtalk: marshal image message: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		apiURL,
		bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("dingtalk: create image request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk: send image request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	slog.Debug("dingtalk: image message response", "status", resp.StatusCode, "body_bytes", len(respBody))

	if resp.StatusCode != http.StatusOK {
		return core.HTTPError("dingtalk: send image", resp.StatusCode, respBody, token)
	}

	slog.Info("dingtalk: image message sent", "media_id", mediaID, "user", rc.senderStaffId)
	return nil
}

var _ core.ImageSender = (*Platform)(nil)
var _ core.StreamingCardPlatform = (*Platform)(nil)
var _ core.ReplyContextReconstructor = (*Platform)(nil)
var _ core.TypingIndicator = (*Platform)(nil)
var _ core.TypingIndicatorDone = (*Platform)(nil)

// CreateStreamingCard creates a new streaming card for the given reply context.
// Implements core.StreamingCardPlatform.
func (p *Platform) CreateStreamingCard(ctx context.Context, replyCtx any) (core.StreamingCard, error) {
	if p.cardTemplateID == "" {
		return nil, fmt.Errorf("dingtalk: card_template_id not configured")
	}
	if p.isCardDegraded() {
		return nil, fmt.Errorf("dingtalk: card API temporarily degraded")
	}
	rc, ok := replyCtx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("dingtalk: invalid reply context type %T", replyCtx)
	}
	if p.bypassCardForGroupAt(rc) {
		// Group @-mention replies must go out as text (see mentionText); returning
		// an error here makes the engine fall back to the normal message path
		// (p.Send), where the text @-mention is produced.
		return nil, fmt.Errorf("dingtalk: group at-mention bypasses streaming card")
	}
	return p.createAICard(ctx, rc)
}

// SendFile uploads and sends a file via the matching DingTalk conversation API.
// Implements core.FileSender.
func (p *Platform) SendFile(ctx context.Context, rctx any, file core.FileAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("dingtalk: SendFile: invalid reply context type %T", rctx)
	}

	name := file.FileName
	if name == "" {
		name = "file"
	}

	mediaID, err := p.uploadMedia(ctx, file.Data, name, "file")
	if err != nil {
		return fmt.Errorf("dingtalk: upload file: %w", err)
	}

	slog.Debug("dingtalk: file uploaded", "media_id", mediaID, "name", name, "size", len(file.Data))

	token, err := p.getAccessToken()
	if err != nil {
		return fmt.Errorf("dingtalk: get access token: %w", err)
	}

	ext := ""
	if idx := strings.LastIndex(name, "."); idx >= 0 {
		ext = name[idx+1:]
	}

	msgParamBytes, _ := json.Marshal(map[string]string{
		"mediaId":  mediaID,
		"fileName": name,
		"fileType": ext,
	})
	apiURL, requestBody, err := p.attachmentSendRequest(rc, "sampleFile", string(msgParamBytes))
	if err != nil {
		return fmt.Errorf("dingtalk: prepare file message: %w", err)
	}

	body, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("dingtalk: marshal file message: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		apiURL,
		bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("dingtalk: create file request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk: send file request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	slog.Debug("dingtalk: file message response", "status", resp.StatusCode, "body_bytes", len(respBody))

	if resp.StatusCode != http.StatusOK {
		return core.HTTPError("dingtalk: send file", resp.StatusCode, respBody, token)
	}

	slog.Info("dingtalk: file message sent", "media_id", mediaID, "name", name, "user", rc.senderStaffId)
	return nil
}

var _ core.FileSender = (*Platform)(nil)

func (p *Platform) attachmentSendRequest(rc replyContext, msgKey, msgParam string) (string, map[string]any, error) {
	requestBody := map[string]any{
		"robotCode": p.robotCode,
		"msgKey":    msgKey,
		"msgParam":  msgParam,
	}

	if rc.isGroup {
		if rc.conversationId == "" {
			return "", nil, fmt.Errorf("group message requires conversationId")
		}
		requestBody["openConversationId"] = rc.conversationId
		return "https://api.dingtalk.com/v1.0/robot/groupMessages/send", requestBody, nil
	}
	if rc.senderStaffId != "" {
		requestBody["userIds"] = []string{rc.senderStaffId}
		return "https://api.dingtalk.com/v1.0/robot/oToMessages/batchSend", requestBody, nil
	}
	return "", nil, fmt.Errorf("requires conversationId (group) or senderStaffId (direct)")
}

// SendAudio uploads audio bytes to DingTalk and sends a voice message.
// Implements core.AudioSender interface.
// Uses DingTalk oToMessages API with msgKey: "sampleAudio" (voice messages).
// DingTalk voice messages only support ogg/amr formats (not mp3).
func (p *Platform) SendAudio(ctx context.Context, rctx any, audio []byte, format string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("dingtalk: SendAudio: invalid reply context type %T", rctx)
	}

	slog.Debug("dingtalk: SendAudio called", "format", format, "size", len(audio), "conversation_id", rc.conversationId)

	// Convert MP3 to OGG if needed (DingTalk voice messages only support ogg/amr)
	if strings.ToLower(format) == "mp3" {
		slog.Debug("dingtalk: converting MP3 to OGG format (DingTalk requirement)")
		oggAudio, err := core.ConvertMP3ToOGG(ctx, audio)
		if err != nil {
			slog.Warn("dingtalk: MP3 to OGG conversion failed", "error", err)
			// Fallback: try AMR format instead
			amrAudio, err := core.ConvertMP3ToAMR(ctx, audio)
			if err != nil {
				return fmt.Errorf("dingtalk: convert MP3 to AMR failed: %w", err)
			}
			audio = amrAudio
			format = "amr"
		} else {
			audio = oggAudio
			format = "ogg"
		}
		slog.Debug("dingtalk: audio converted", "new_format", format, "new_size", len(audio))
	}

	// Compress audio if too large (DingTalk limit is 2MB)
	const maxAudioSize = 2 * 1024 * 1024
	if len(audio) > maxAudioSize {
		slog.Debug("dingtalk: audio too large, compressing", "size", len(audio), "max", maxAudioSize)
		compressed, compressedFormat, err := p.compressAudio(ctx, audio, format)
		if err != nil {
			slog.Warn("dingtalk: compression failed, using original", "error", err)
		} else {
			audio = compressed
			format = compressedFormat
			slog.Debug("dingtalk: audio compressed", "new_size", len(audio), "new_format", format)
		}
	}

	// Upload audio to DingTalk media API
	mediaID, err := p.uploadMedia(ctx, audio, fmt.Sprintf("audio.%s", format), "voice")
	if err != nil {
		return fmt.Errorf("dingtalk: upload audio: %w", err)
	}

	slog.Debug("dingtalk: audio uploaded", "media_id", mediaID, "format", format, "size", len(audio))

	// Calculate duration from audio size (rough estimate based on bitrate)
	// NOTE: This is an approximation. For accurate duration, consider using ffprobe or go-audio library.
	// OGG (Opus 64kbps): ~8KB/sec, AMR-NB (12.2kbps): ~4KB/sec, MP3 (128kbps): ~16KB/sec
	var duration int
	if format == "ogg" {
		duration = len(audio) / 8000
	} else if format == "amr" {
		duration = len(audio) / 4000
	} else if format == "mp3" {
		duration = len(audio) / 16000
	} else {
		duration = len(audio) / 32000
	}
	if duration == 0 {
		duration = 1
	}

	durationMs := duration * 1000

	// Use oToMessages API with msgKey: "sampleAudio" for voice messages
	// This is the official API for sending voice messages in bot conversations
	token, err := p.getAccessToken()
	if err != nil {
		return fmt.Errorf("dingtalk: get access token: %w", err)
	}

	// Build oToMessages API request with sampleAudio msgKey
	// msgParam must be a JSON string, not an object
	msgParamJSON := fmt.Sprintf(`{"mediaId":"%s","duration":"%d"}`, mediaID, durationMs)
	requestBody := map[string]interface{}{
		"robotCode": p.robotCode,
		"userIds":   []string{rc.senderStaffId},
		"msgKey":    "sampleAudio",
		"msgParam":  msgParamJSON,
	}

	body, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("dingtalk: marshal audio message: %w", err)
	}

	slog.Debug("dingtalk: sending voice via oToMessages API", "media_id", mediaID, "duration", durationMs, "user_id", rc.senderStaffId)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://api.dingtalk.com/v1.0/robot/oToMessages/batchSend",
		bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("dingtalk: create audio request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk: send audio request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(resp.Body)
	slog.Debug("dingtalk: oToMessages API response", "status", resp.StatusCode, "body_bytes", len(respBody))

	if resp.StatusCode != 200 {
		return core.HTTPError("dingtalk: send audio", resp.StatusCode, respBody, token)
	}

	slog.Info("dingtalk: voice message sent successfully", "media_id", mediaID, "conversation_id", rc.conversationId)
	return nil
}

// compressAudio compresses audio if it exceeds size limits.
// Uses ffmpeg to convert WAV to MP3 format (DingTalk supported, ~10:1 compression ratio).
func (p *Platform) compressAudio(ctx context.Context, audio []byte, format string) ([]byte, string, error) {
	// Only WAV format can be compressed to MP3
	if strings.ToLower(format) != "wav" {
		return nil, "", fmt.Errorf("only WAV format can be compressed, got: %s", format)
	}

	return p.compressAudioWithFFmpeg(ctx, audio, format)
}

// compressAudioWithFFmpeg compresses audio using ffmpeg with stdin/stdout pipes.
// Converts WAV to MP3 format (64 kbps for voice).
func (p *Platform) compressAudioWithFFmpeg(ctx context.Context, audio []byte, format string) ([]byte, string, error) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, "", fmt.Errorf("ffmpeg not found: %w", err)
	}

	args := []string{
		"-i", "pipe:0",
		"-ar", "16000", // 16kHz sample rate for voice
		"-ac", "1", // mono
		"-b:a", "64k", // 64 kbps bitrate (voice quality)
		"-f", "mp3",
		"-y",
		"pipe:1",
	}
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	cmd.Stdin = bytes.NewReader(audio)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, "", fmt.Errorf("ffmpeg compression failed: %w (stderr: %s)", err, stderr.String())
	}

	return stdout.Bytes(), "mp3", nil
}

// uploadMedia uploads a file to DingTalk media API and returns the media ID.
// mediaType should be "voice" or "image".
func (p *Platform) uploadMedia(ctx context.Context, data []byte, fileName, mediaType string) (string, error) {
	token, err := p.getAccessToken()
	if err != nil {
		return "", fmt.Errorf("get access token: %w", err)
	}

	uploadURL := fmt.Sprintf("https://oapi.dingtalk.com/media/upload?access_token=%s&type=%s", token, mediaType)

	body := bytes.NewBuffer(nil)
	writer := multipart.NewWriter(body)

	part, err := writer.CreateFormFile("media", fileName)
	if err != nil {
		return "", fmt.Errorf("create form file: %w", err)
	}

	if _, err := part.Write(data); err != nil {
		return "", fmt.Errorf("write media data: %w", err)
	}

	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("close multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, body)
	if err != nil {
		return "", fmt.Errorf("create upload request: %w", err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("upload request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read upload response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", core.HTTPError("dingtalk: upload media", resp.StatusCode, respBody, token)
	}

	slog.Debug("dingtalk: media upload response", "status", resp.StatusCode, "body_bytes", len(respBody))

	var uploadResp struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
		MediaID string `json:"media_id"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(respBody, &uploadResp); err != nil {
		return "", fmt.Errorf("decode upload response: %w (body_bytes=%d)", err, len(respBody))
	}

	if uploadResp.ErrCode != 0 {
		return "", fmt.Errorf("upload API error %d", uploadResp.ErrCode)
	}

	if uploadResp.MediaID == "" {
		return "", fmt.Errorf("empty media_id in upload response (body_bytes=%d)", len(respBody))
	}

	slog.Debug("dingtalk: media uploaded successfully", "media_id", uploadResp.MediaID, "type", mediaType, "size", len(data))
	return uploadResp.MediaID, nil
}

func (p *Platform) Stop() error {
	if p.streamCtxCancel != nil {
		p.streamCtxCancel()
	}
	if p.streamClient != nil {
		p.streamClient.Close()
	}
	return nil
}

// formatReplyContent prepends quoted text to the message content when the user
// replies to / quotes a previous message. richText is parsed from the raw JSON
// "text" object which the SDK's BotCallbackDataTextModel silently drops.
func (p *Platform) formatReplyContent(richText *richTextContent, fallback string) string {
	content := richText.Content
	if content == "" {
		content = fallback
	}

	if richText.RepliedMsg == nil {
		return content
	}

	quotedText := p.extractQuotedMessageText(richText.RepliedMsg)
	if quotedText == "" {
		return content
	}

	return fmt.Sprintf("引用: \"%s\"\n\n%s", quotedText, content)
}

func (p *Platform) extractQuotedMessageText(msg *repliedMessage) string {
	if msg == nil {
		return ""
	}

	switch msg.MsgType {
	case "text":
		return p.extractQuotedTextMessageText(msg.Content)
	case "interactiveCard":
		return p.extractInteractiveCardQuotedText(msg.Content)
	default:
		slog.Debug("dingtalk: quoted message type not supported", "type", msg.MsgType)
		return ""
	}
}

func (p *Platform) extractQuotedTextMessageText(raw json.RawMessage) string {
	var repliedContent repliedTextContent
	if err := json.Unmarshal(raw, &repliedContent); err != nil {
		slog.Debug("dingtalk: failed to parse replied message content", "error", err)
		return ""
	}
	return repliedContent.Text
}

func (p *Platform) extractInteractiveCardQuotedText(raw json.RawMessage) string {
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		slog.Debug("dingtalk: failed to parse quoted interactiveCard content", "error", err)
		return ""
	}
	text := p.extractInteractiveCardTextValue(payload, 0)
	if text == "" {
		slog.Debug("dingtalk: quoted interactiveCard content has no extractable text")
	}
	return normalizeQuotedMessageText(text)
}

func (p *Platform) extractInteractiveCardTextValue(value any, depth int) string {
	if depth > 4 {
		return ""
	}

	switch v := value.(type) {
	case string:
		decoded, ok := decodeJSONObjectOrArray(v)
		if !ok {
			return ""
		}
		return p.extractInteractiveCardTextValue(decoded, depth+1)
	case map[string]any:
		for _, key := range p.interactiveCardTemplateKeys() {
			if text := p.extractInteractiveCardPath(v, depth, "cardData", "cardParamMap", key); text != "" {
				return text
			}
		}
		for _, key := range p.interactiveCardTemplateKeys() {
			if text := p.extractInteractiveCardPath(v, depth, "cardParamMap", key); text != "" {
				return text
			}
		}
		for _, key := range p.interactiveCardTopLevelKeys() {
			if text := p.extractInteractiveCardPath(v, depth, key); text != "" {
				return text
			}
		}
	case []any:
		for _, item := range v {
			if text := p.extractInteractiveCardTextValue(item, depth+1); text != "" {
				return text
			}
		}
	}
	return ""
}

func (p *Platform) extractInteractiveCardPath(root map[string]any, depth int, path ...string) string {
	var current any = root
	for _, part := range path {
		m, ok := mapFromJSONValue(current)
		if !ok {
			return ""
		}
		next, ok := m[part]
		if !ok {
			return ""
		}
		current = next
	}
	return p.extractInteractiveCardLeafText(current, depth+1)
}

func (p *Platform) extractInteractiveCardLeafText(value any, depth int) string {
	if depth > 4 {
		return ""
	}

	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any, []any:
		return p.extractInteractiveCardTextValue(value, depth+1)
	default:
		return ""
	}
}

func (p *Platform) interactiveCardTemplateKeys() []string {
	key := strings.TrimSpace(p.cardTemplateKey)
	if key == "" {
		key = "content"
	}
	if key == "content" {
		return []string{"content"}
	}
	return []string{key, "content"}
}

func (p *Platform) interactiveCardTopLevelKeys() []string {
	return []string{"content", "text", "markdown", "title"}
}

func mapFromJSONValue(value any) (map[string]any, bool) {
	switch v := value.(type) {
	case map[string]any:
		return v, true
	case string:
		decoded, ok := decodeJSONObjectOrArray(v)
		if !ok {
			return nil, false
		}
		m, ok := decoded.(map[string]any)
		return m, ok
	default:
		return nil, false
	}
}

func decodeJSONObjectOrArray(s string) (any, bool) {
	text := strings.TrimSpace(s)
	if text == "" || (!strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[")) {
		return nil, false
	}
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

func normalizeQuotedMessageText(s string) string {
	text := strings.TrimSpace(s)
	if text == "" {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= maxQuotedMessageRunes {
		return text
	}
	return string(runes[:maxQuotedMessageRunes]) + "..."
}

// ReconstructReplyCtx implements core.ReplyContextReconstructor.
// Session key format: "dingtalk:{convType}:{conversationId}:{senderStaffId}" or "dingtalk:{convType}:{conversationId}"
// where convType is "g" (group) or "d" (direct/1:1).
func (p *Platform) ReconstructReplyCtx(sessionKey string) (any, error) {
	if !strings.HasPrefix(sessionKey, "dingtalk:") {
		return nil, fmt.Errorf("dingtalk: not a dingtalk session key: %q", sessionKey)
	}

	stripped := strings.TrimPrefix(sessionKey, "dingtalk:")
	parts := strings.SplitN(stripped, ":", 3)

	if len(parts) < 2 {
		return nil, fmt.Errorf("dingtalk: invalid session key format: %q", sessionKey)
	}

	convType := parts[0]
	if convType != "g" && convType != "d" {
		return nil, fmt.Errorf("dingtalk: invalid conversation type %q in session key: %q", convType, sessionKey)
	}

	conversationId := parts[1]
	if conversationId == "" {
		return nil, fmt.Errorf("dingtalk: empty conversationId in session key: %q", sessionKey)
	}

	var senderStaffId string
	if len(parts) > 2 {
		senderStaffId = parts[2]
	}

	return replyContext{
		conversationId: conversationId,
		senderStaffId:  senderStaffId,
		isGroup:        convType == "g",
		proactive:      true,
	}, nil
}

// sendProactiveMessage sends a message using the DingTalk group/direct message API
// instead of the temporary sessionWebhook. This enables cc-connect send, cron,
// webhook, and other proactive messaging features.
func (p *Platform) sendProactiveMessage(ctx context.Context, rc replyContext, content string) error {
	token, err := p.getAccessToken()
	if err != nil {
		return fmt.Errorf("dingtalk: get access token for proactive send: %w", err)
	}

	content = preprocessDingTalkMarkdown(content)

	var apiURL string
	var requestBody map[string]any

	if rc.isGroup && rc.conversationId != "" {
		// Group message via /v1.0/robot/groupMessages/send
		apiURL = "https://api.dingtalk.com/v1.0/robot/groupMessages/send"
		msgParam, _ := json.Marshal(map[string]string{"text": content})
		requestBody = map[string]any{
			"robotCode":          p.robotCode,
			"openConversationId": rc.conversationId,
			"msgKey":             "sampleMarkdown",
			"msgParam":           string(msgParam),
		}
	} else if rc.senderStaffId != "" {
		// Direct message via /v1.0/robot/oToMessages/batchSend
		apiURL = "https://api.dingtalk.com/v1.0/robot/oToMessages/batchSend"
		msgParam, _ := json.Marshal(map[string]string{"title": cardTitleFromContent(content), "text": content})
		requestBody = map[string]any{
			"robotCode": p.robotCode,
			"userIds":   []string{rc.senderStaffId},
			"msgKey":    "sampleMarkdown",
			"msgParam":  string(msgParam),
		}
	} else {
		return fmt.Errorf("dingtalk: proactive send requires conversationId (group) or senderStaffId (direct)")
	}

	body, err := json.Marshal(requestBody)
	if err != nil {
		return fmt.Errorf("dingtalk: marshal proactive message: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("dingtalk: create proactive request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("dingtalk: proactive send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if err := validateSendResponse(resp, true); err != nil {
		return err
	}

	slog.Debug("dingtalk: proactive message sent", "api", apiURL, "status", resp.StatusCode)
	return nil
}

var atUserIDRegexp = regexp.MustCompile(`@(\d{4,})`)

// extractAtUserIds extracts @userId patterns from content for DingTalk's atUserIds field.
// Matches @ followed by numeric DingTalk user IDs (e.g. @194252073827812352).
func extractAtUserIds(content string) []string {
	matches := atUserIDRegexp.FindAllStringSubmatch(content, -1)
	seen := make(map[string]bool)
	var ids []string
	for _, m := range matches {
		if len(m) > 1 && !seen[m[1]] {
			seen[m[1]] = true
			ids = append(ids, m[1])
		}
	}
	return ids
}

// stripLeadingMention removes one leading mention of the sender. It compensates
// for an EXTERNAL component (the ACP filter, acp-filter.js) that injects an
// "@<name>" prefix into agent replies; cc-connect itself never injects mentions
// into reply bodies. Only the exact sender nick or the exact staff-ID mention is
// stripped, so tokens that merely start with "@" — file paths ("@src/main.go"),
// TODO markers ("@TODO:") or salutations ("@Alice") — survive verbatim.
func stripLeadingMention(content, nick, staffID string) string {
	for _, name := range [2]string{nick, staffID} {
		if name == "" {
			continue
		}
		rest, ok := strings.CutPrefix(content, "@"+name)
		if !ok {
			continue
		}
		if rest == "" {
			return ""
		}
		// The mention must end at a word boundary so "@123" cannot match "@1234".
		if c := rest[0]; c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			return strings.TrimLeft(rest, " \t\n\r")
		}
	}
	return content
}

// bypassCardForGroupAt reports whether streaming-card delivery should be skipped
// so a group reply can be sent as a text message with a clickable @-mention.
// When it returns true, CreateStreamingCard reports an error so the engine falls
// back to its normal Send() path, which builds the text @-mention.
func (p *Platform) bypassCardForGroupAt(rc replyContext) bool {
	return p.atGroups && rc.isGroup
}

// mentionText formats reply content for a clickable DingTalk group @-mention.
//
// DingTalk highlights an @ only when the text body contains "@<userId>" AND the
// same id is present in at.atUserIds (text msgtype only — markdown and
// ActionCard render an @ as plain text). The injected "@<nick>" prefix
// (see stripLeadingMention) is dropped first so the mention is not duplicated.
//
// It intentionally strips only ONE leading mention (the externally injected
// one); see extractAtUserIds for full @userId extraction.
func mentionText(content, staffID, nick string) string {
	if staffID == "" {
		return content
	}
	body := stripLeadingMention(content, nick, staffID)
	if strings.TrimSpace(body) == "" {
		return "@" + staffID
	}
	return "@" + staffID + " " + body
}

// preprocessDingTalkMarkdown adapts content for DingTalk's markdown renderer:
//   - Leading spaces → non-breaking spaces (prevents markdown from stripping indentation)
//   - Single \n between non-empty prose lines → trailing two-space forced line break
//   - Code blocks are left untouched
func preprocessDingTalkMarkdown(s string) string {
	lines := strings.Split(s, "\n")
	codeLines := make([]bool, len(lines))
	inCodeBlock := false

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			// Both delimiters belong to the code region, including an
			// indented closing fence. Preserve them verbatim too.
			codeLines[i] = true
			inCodeBlock = !inCodeBlock
			continue
		}
		if inCodeBlock {
			codeLines[i] = true
			continue
		}
		spaceCount := len(line) - len(strings.TrimLeft(line, " "))
		if spaceCount > 0 {
			lines[i] = strings.Repeat("\u00A0", spaceCount) + line[spaceCount:]
		}
	}

	var sb strings.Builder
	for i, line := range lines {
		sb.WriteString(line)
		if i < len(lines)-1 {
			if !codeLines[i] && !codeLines[i+1] && line != "" && lines[i+1] != "" {
				sb.WriteString("  \n")
			} else {
				sb.WriteString("\n")
			}
		}
	}
	return sb.String()
}

// cardTitleFromContent derives a short single-line preview title from message
// content, suitable for the DingTalk chat list and notification previews
// (the `markdown.title` field on sampleMarkdown messages).
//
// Behaviour:
//   - Strips markdown formatting via core.StripMarkdown so titles don't show
//     leftover ** / # / ` markers.
//   - Trims whitespace, takes the first non-empty line, and truncates to
//     cardTitleMaxRunes runes (Chinese / emoji counted as 1 rune each so we
//     never split a multi-byte character mid-codepoint).
//   - Falls back to cardTitleFallback when nothing readable remains — empty
//     input, whitespace-only, pure emoji, or content that strips down to
//     only orphan markdown markers (e.g. "****", "####"). Pure emoji is
//     treated as not-readable on purpose: the user's spec lists emoji-only
//     as a fallback case, and showing a lone 🎉 as a DingTalk chat list
//     preview is usually less helpful than the previous "reply".
//
// Previously both Reply and sendProactiveMessage hardcoded "reply", which
// made every DingTalk chat list entry look identical regardless of what the
// agent actually said (#1269).
func cardTitleFromContent(content string) string {
	if strings.TrimSpace(content) == "" {
		return cardTitleFallback
	}
	stripped := strings.TrimSpace(core.StripMarkdown(content))
	if stripped == "" || !hasReadableChar(stripped) {
		return cardTitleFallback
	}
	if idx := strings.IndexByte(stripped, '\n'); idx >= 0 {
		stripped = strings.TrimSpace(stripped[:idx])
		if stripped == "" || !hasReadableChar(stripped) {
			return cardTitleFallback
		}
	}
	runes := []rune(stripped)
	if len(runes) > cardTitleMaxRunes {
		return string(runes[:cardTitleMaxRunes])
	}
	return stripped
}

// hasReadableChar reports whether s contains at least one letter or digit
// (including CJK ideographs). Used to decide whether a stripped title has
// enough semantic content to show in the chat list — pure markdown markers,
// pure emoji, and pure whitespace are treated as "not readable".
func hasReadableChar(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
