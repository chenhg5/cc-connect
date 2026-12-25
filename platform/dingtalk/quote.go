package dingtalk

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	maxQuoteJournalEntries = 500
	maxQuotedFileBytes     = 50 * 1024 * 1024 // 50 MiB, matches handleFileMessage
)

// quoteEnvelope aggregates quote/reply metadata from both nested "text.*" fields
// and top-level callback JSON fields (DingTalk desktop/mobile clients vary).
type quoteEnvelope struct {
	IsReplyMsg              bool
	RepliedMsg              *repliedMessage
	OriginalMsgID           string
	OriginalProcessQueryKey string
}

func (q *quoteEnvelope) HasQuote() bool {
	if q == nil {
		return false
	}
	return q.RepliedMsg != nil ||
		strings.TrimSpace(q.OriginalMsgID) != "" ||
		strings.TrimSpace(q.OriginalProcessQueryKey) != ""
}

func quoteFromRichText(rt *richTextContent) *quoteEnvelope {
	if rt == nil {
		return nil
	}
	if !rt.IsReplyMsg && rt.RepliedMsg == nil {
		return nil
	}
	return &quoteEnvelope{
		IsReplyMsg: rt.IsReplyMsg,
		RepliedMsg: rt.RepliedMsg,
	}
}

func (m *repliedMessage) effectiveMsgType() string {
	if m == nil {
		return ""
	}
	if s := strings.TrimSpace(m.MsgType); s != "" {
		return s
	}
	return strings.TrimSpace(m.MsgTypeLower)
}

func (m *repliedMessage) effectiveCreatedAt() int64 {
	if m == nil {
		return 0
	}
	if m.CreatedAt > 0 {
		return m.CreatedAt
	}
	return m.CreateAt
}

type quoteJournalEntry struct {
	Kind         string // "text", "markdown", "image", "file", "richText", "audio"
	Text         string
	FileName     string
	DownloadCode string
	FallbackCode string
	RobotCode    string
	CreatedAt    int64
}

type botReplyRecord struct {
	SentAtMs int64
	Text     string
}

// quoteJournal is a bounded thread-safe ring cache of recent inbound/outbound
// messages keyed by DingTalk msgId / processQueryKey, plus a per-conversation
// recent bot-reply ring (for sessionWebhook replies that have no processQueryKey).
type quoteJournal struct {
	mu         sync.RWMutex
	entries    map[string]quoteJournalEntry
	order      []string
	maxSize    int
	botReplies map[string][]botReplyRecord
}

func newQuoteJournal(maxSize int) *quoteJournal {
	if maxSize <= 0 {
		maxSize = maxQuoteJournalEntries
	}
	return &quoteJournal{
		entries:    make(map[string]quoteJournalEntry, maxSize),
		order:      make([]string, 0, maxSize),
		maxSize:    maxSize,
		botReplies: make(map[string][]botReplyRecord),
	}
}

func (j *quoteJournal) PutBotReply(conversationID, text string, sentAtMs int64) {
	conversationID = strings.TrimSpace(conversationID)
	text = strings.TrimSpace(text)
	if j == nil || conversationID == "" || text == "" {
		return
	}
	if sentAtMs <= 0 {
		sentAtMs = time.Now().UnixMilli()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	list := append(j.botReplies[conversationID], botReplyRecord{SentAtMs: sentAtMs, Text: text})
	if len(list) > 30 {
		list = list[len(list)-30:]
	}
	j.botReplies[conversationID] = list
}

func (j *quoteJournal) MatchBotReply(conversationID string, createdAtMs int64) (string, bool) {
	conversationID = strings.TrimSpace(conversationID)
	if j == nil || conversationID == "" || createdAtMs <= 0 {
		return "", false
	}
	if createdAtMs < 1_000_000_000_000 {
		createdAtMs *= 1000
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	list := j.botReplies[conversationID]
	const maxSkewMs = 10_000
	bestDiff := int64(maxSkewMs + 1)
	bestText := ""
	for _, r := range list {
		diff := createdAtMs - r.SentAtMs
		if diff < 0 {
			diff = -diff
		}
		if diff <= maxSkewMs && diff < bestDiff {
			bestDiff = diff
			bestText = r.Text
		}
	}
	if bestText != "" {
		return bestText, true
	}
	return "", false
}

func (j *quoteJournal) Put(key string, entry quoteJournalEntry) {
	key = strings.TrimSpace(key)
	if j == nil || key == "" {
		return
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	if _, exists := j.entries[key]; !exists {
		if len(j.order) >= j.maxSize {
			evict := j.order[0]
			j.order = j.order[1:]
			delete(j.entries, evict)
		}
		j.order = append(j.order, key)
	}
	j.entries[key] = entry
}

func (j *quoteJournal) Get(keys ...string) (quoteJournalEntry, bool) {
	if j == nil {
		return quoteJournalEntry{}, false
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if e, ok := j.entries[k]; ok {
			return e, true
		}
	}
	return quoteJournalEntry{}, false
}

func (p *Platform) quotes() *quoteJournal {
	p.quoteCacheMu.Lock()
	defer p.quoteCacheMu.Unlock()
	if p.quoteCache == nil {
		p.quoteCache = newQuoteJournal(maxQuoteJournalEntries)
	}
	return p.quoteCache
}

type quotedReplyResult struct {
	Text     string
	Images   []core.ImageAttachment
	Files    []core.FileAttachment
	CacheHit bool
}

func formatMessageWithQuote(quotedText, userContent string) string {
	if quotedText == "" {
		return userContent
	}
	if strings.TrimSpace(userContent) == "" {
		return fmt.Sprintf("引用: \"%s\"", quotedText)
	}
	return fmt.Sprintf("引用: \"%s\"\n\n%s", quotedText, userContent)
}

// downloadFile downloads a DingTalk file attachment by downloadCode and returns
// a core.FileAttachment (50 MiB cap), preserving fileName reported by DingTalk.
func (p *Platform) downloadFile(downloadCode, fileName string, robotCodes ...string) (core.FileAttachment, error) {
	if p.httpClient == nil {
		p.httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	downloadURL, err := p.getDownloadURL(downloadCode, robotCodes...)
	if err != nil {
		return core.FileAttachment{}, fmt.Errorf("get file download URL: %w", err)
	}

	resp, err := p.httpClient.Get(downloadURL)
	if err != nil {
		return core.FileAttachment{}, fmt.Errorf("http get file: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return core.FileAttachment{}, fmt.Errorf("file download returned status %d", resp.StatusCode)
	}

	fileBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxQuotedFileBytes+1))
	if err != nil {
		return core.FileAttachment{}, fmt.Errorf("read file data: %w", err)
	}
	if len(fileBytes) > maxQuotedFileBytes {
		return core.FileAttachment{}, fmt.Errorf("file too large: size %d exceeds limit %d", len(fileBytes), maxQuotedFileBytes)
	}

	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	slog.Info("dingtalk: file downloaded successfully", "size", len(fileBytes), "mime", mimeType, "file_name", fileName)
	return core.FileAttachment{
		MimeType: mimeType,
		Data:     fileBytes,
		FileName: fileName,
	}, nil
}

// resolveQuotedReply extracts quoted text AND downloads quoted images/files so
// that quoting a text, markdown, card, richText, image, or file message delivers
// full fidelity context to the agent.
func (p *Platform) resolveQuotedReply(quote *quoteEnvelope, conversationID, chatbotUserID, callbackRobotCode string) quotedReplyResult {
	var res quotedReplyResult
	if quote == nil || !quote.HasQuote() {
		return res
	}

	msg := quote.RepliedMsg
	msgType := msg.effectiveMsgType()
	var contentMap map[string]any
	var contentKeys []string
	if msg != nil && len(msg.Content) > 0 {
		if m, ok := decodeJSONMap(msg.Content); ok {
			contentMap = m
			contentKeys = sortedMapKeys(m)
		}
	}

	switch msgType {
	case "text":
		res.Text = p.extractQuotedTextMessageText(msg.Content)
		if res.Text == "" && contentMap != nil {
			res.Text = firstStringField(contentMap, "text", "content")
		}

	case "markdown", "sampleMarkdown":
		res.Text = extractQuotedMarkdownText(msg.Content, contentMap)

	case "interactiveCard":
		res.Text = p.extractInteractiveCardQuotedText(msg.Content)

	case "richText":
		if contentMap != nil {
			rtText, pictureDownloads := extractRichText(contentMap)
			for _, pic := range pictureDownloads {
				img, err := p.downloadImageWithFallback(pic.DownloadCode, pic.FallbackCode, callbackRobotCode)
				if err != nil {
					slog.Warn("dingtalk: failed to download quoted richText image", "error", err)
					continue
				}
				res.Images = append(res.Images, img)
			}
			res.Text = normalizeQuotedMessageText(rtText)
			if len(res.Images) > 0 {
				if res.Text == "" {
					res.Text = fmt.Sprintf("[引用富文本图片，共 %d 张，已附带原图]", len(res.Images))
				} else {
					res.Text = fmt.Sprintf("%s\n[附带 %d 张引用原图]", res.Text, len(res.Images))
				}
			}
		}

	case "picture", "image":
		dlCode, fallbackCode := extractMediaDownloadCodes(contentMap)
		if dlCode != "" {
			img, err := p.downloadImageWithFallback(dlCode, fallbackCode, callbackRobotCode)
			if err != nil {
				slog.Warn("dingtalk: failed to download quoted image", "error", err)
				res.Text = formatQuotedFallbackMeta(msg, quote, conversationID, fmt.Sprintf("引用图片下载失败: %v", err))
			} else {
				res.Images = append(res.Images, img)
				res.Text = "[引用图片，已附带原图]"
			}
		}

	case "file":
		dlCode, _ := extractMediaDownloadCodes(contentMap)
		fileName := firstStringField(contentMap, "fileName", "file_name", "name")
		if dlCode != "" {
			att, err := p.downloadFile(dlCode, fileName, callbackRobotCode)
			if err != nil {
				slog.Warn("dingtalk: failed to download quoted file", "error", err, "file_name", fileName)
				note := "引用文件下载失败"
				if fileName != "" {
					note = fmt.Sprintf("引用文件 %q 下载失败", fileName)
				}
				res.Text = formatQuotedFallbackMeta(msg, quote, conversationID, fmt.Sprintf("%s: %v", note, err))
			} else {
				res.Files = append(res.Files, att)
				if fileName != "" {
					res.Text = fmt.Sprintf("[引用文件: %s，已自动下载并附带路径]", fileName)
				} else {
					res.Text = "[引用文件，已自动下载并附带路径]"
				}
			}
		} else if fileName != "" {
			res.Text = formatQuotedFallbackMeta(msg, quote, conversationID, fmt.Sprintf("引用文件 %q（钉钉回调未附带下载码）", fileName))
		}

	case "audio", "voice":
		if contentMap != nil {
			if rec := firstStringField(contentMap, "recognition", "text"); rec != "" {
				res.Text = fmt.Sprintf("[引用语音转写] %s", normalizeQuotedMessageText(rec))
			}
		}
		if res.Text == "" {
			res.Text = formatQuotedFallbackMeta(msg, quote, conversationID, "引用语音消息")
		}

	case "video":
		dlCode, _ := extractMediaDownloadCodes(contentMap)
		fileName := firstStringField(contentMap, "fileName", "file_name")
		if fileName == "" {
			fileName = "quoted-video.mp4"
		}
		if dlCode != "" {
			att, err := p.downloadFile(dlCode, fileName, callbackRobotCode)
			if err == nil {
				res.Files = append(res.Files, att)
				res.Text = fmt.Sprintf("[引用视频: %s，已自动下载并附带路径]", fileName)
			} else {
				slog.Warn("dingtalk: failed to download quoted video", "error", err)
			}
		}

	default:
		// Defensive recovery: some DingTalk clients send unknownMsgType or custom
		// msgTypes while still embedding text/markdown/richText/downloadCode.
		if contentMap != nil {
			if dlCode, fallbackCode := extractMediaDownloadCodes(contentMap); dlCode != "" {
				fileName := firstStringField(contentMap, "fileName", "file_name")
				if fileName != "" {
					if att, err := p.downloadFile(dlCode, fileName, callbackRobotCode); err == nil {
						res.Files = append(res.Files, att)
						res.Text = fmt.Sprintf("[引用文件: %s，已自动下载并附带路径]", fileName)
					}
				} else {
					if img, err := p.downloadImageWithFallback(dlCode, fallbackCode, callbackRobotCode); err == nil {
						res.Images = append(res.Images, img)
						res.Text = "[引用图片，已附带原图]"
					}
				}
			}
			if res.Text == "" {
				if rtText, pics := extractRichText(contentMap); rtText != "" || len(pics) > 0 {
					for _, pic := range pics {
						if img, err := p.downloadImageWithFallback(pic.DownloadCode, pic.FallbackCode, callbackRobotCode); err == nil {
							res.Images = append(res.Images, img)
						}
					}
					res.Text = normalizeQuotedMessageText(rtText)
					if res.Text == "" && len(res.Images) > 0 {
						res.Text = fmt.Sprintf("[引用图片，共 %d 张，已附带原图]", len(res.Images))
					}
				}
			}
			if res.Text == "" {
				res.Text = normalizeQuotedMessageText(firstStringField(contentMap, "text", "markdown", "content", "title"))
			}
		}
	}

	// Fallback 1: look up our local Quote Journal by msgId / originalMsgId / originalProcessQueryKey.
	if res.Text == "" && len(res.Images) == 0 && len(res.Files) == 0 {
		var msgID string
		if msg != nil {
			msgID = msg.MsgID
		}
		if cached, ok := p.quotes().Get(msgID, quote.OriginalMsgID, quote.OriginalProcessQueryKey); ok {
			res.CacheHit = true
			robotCode := cached.RobotCode
			if robotCode == "" {
				robotCode = callbackRobotCode
			}
			switch cached.Kind {
			case "image":
				if cached.DownloadCode != "" {
					if img, err := p.downloadImageWithFallback(cached.DownloadCode, cached.FallbackCode, robotCode); err == nil {
						res.Images = append(res.Images, img)
						res.Text = "[引用图片，已从缓存下载码恢复原图]"
					}
				}
				if res.Text == "" {
					res.Text = "[引用图片]"
					if cached.FileName != "" {
						res.Text = fmt.Sprintf("[引用图片: %s]", cached.FileName)
					}
				}
			case "file":
				if cached.DownloadCode != "" {
					if att, err := p.downloadFile(cached.DownloadCode, cached.FileName, robotCode); err == nil {
						res.Files = append(res.Files, att)
						res.Text = fmt.Sprintf("[引用文件: %s，已从缓存下载码恢复]", cached.FileName)
					}
				}
				if res.Text == "" && cached.FileName != "" {
					res.Text = fmt.Sprintf("[引用文件: %s]", cached.FileName)
				}
			default:
				if cached.Text != "" {
					res.Text = normalizeQuotedMessageText(cached.Text)
				}
			}
		}
	}

	// Fallback 1b: if user quoted a bot reply sent via sessionWebhook (which has no
	// processQueryKey) and DingTalk delivered msgType=unknownMsgType, match the bot's
	// recent reply in this conversation by senderId==chatbotUserId and timestamp.
	if res.Text == "" && len(res.Images) == 0 && len(res.Files) == 0 &&
		msg != nil && chatbotUserID != "" && msg.SenderID == chatbotUserID {
		if text, ok := p.quotes().MatchBotReply(conversationID, msg.effectiveCreatedAt()); ok {
			res.CacheHit = true
			res.Text = normalizeQuotedMessageText(text)
		}
	}

	// Fallback 2: never silently drop a quote when DingTalk omits content (e.g. unknownMsgType).
	// Pass structured metadata so the agent (with dws) can look up the exact message/file.
	if res.Text == "" && len(res.Images) == 0 && len(res.Files) == 0 {
		res.Text = formatQuotedFallbackMeta(msg, quote, conversationID, "引用了历史消息，钉钉回调未直接下发正文或附件")
	}

	slog.Info("dingtalk: quote resolved",
		"msg_type", msgType,
		"has_text", res.Text != "",
		"quoted_images", len(res.Images),
		"quoted_files", len(res.Files),
		"cache_hit", res.CacheHit,
		"content_keys", strings.Join(contentKeys, ","),
	)
	return res
}

func (p *Platform) downloadImageWithFallback(downloadCode, fallbackCode, callbackRobotCode string) (core.ImageAttachment, error) {
	if p.httpClient == nil {
		p.httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	img, err := p.downloadImage(downloadCode, callbackRobotCode)
	if err != nil && fallbackCode != "" && fallbackCode != downloadCode {
		slog.Warn("dingtalk: retrying quoted image with fallback download code", "error", err)
		img, err = p.downloadImage(fallbackCode, callbackRobotCode)
	}
	return img, err
}

func extractQuotedMarkdownText(raw json.RawMessage, contentMap map[string]any) string {
	if contentMap == nil {
		var ok bool
		contentMap, ok = decodeJSONMap(raw)
		if !ok {
			return ""
		}
	}
	text := strings.TrimSpace(firstStringField(contentMap, "text", "markdown", "content"))
	title := strings.TrimSpace(firstStringField(contentMap, "title"))
	if text == "" {
		return normalizeQuotedMessageText(title)
	}
	if title != "" && title != cardTitleFallback && !strings.Contains(text, title) {
		return normalizeQuotedMessageText(title + "\n" + text)
	}
	return normalizeQuotedMessageText(text)
}

func extractMediaDownloadCodes(m map[string]any) (string, string) {
	if m == nil {
		return "", ""
	}
	primary := strings.TrimSpace(firstStringField(m, "downloadCode", "download_code"))
	fallback := strings.TrimSpace(firstStringField(m, "pictureDownloadCode", "picture_download_code"))
	if primary == "" {
		return fallback, ""
	}
	if fallback == primary {
		fallback = ""
	}
	return primary, fallback
}

func decodeJSONMap(raw json.RawMessage) (map[string]any, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err == nil && m != nil {
		return m, true
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil {
		if decoded, ok := mapFromJSONValue(asStr); ok {
			return decoded, true
		}
	}
	return nil, false
}

func firstStringField(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func formatQuotedFallbackMeta(msg *repliedMessage, quote *quoteEnvelope, conversationID, reason string) string {
	parts := make([]string, 0, 6)
	if mt := msg.effectiveMsgType(); mt != "" {
		parts = append(parts, "msgType="+mt)
	}
	if msg != nil && strings.TrimSpace(msg.MsgID) != "" {
		parts = append(parts, "msgId="+strings.TrimSpace(msg.MsgID))
	}
	if quote != nil && strings.TrimSpace(quote.OriginalMsgID) != "" {
		orig := strings.TrimSpace(quote.OriginalMsgID)
		if msg == nil || orig != strings.TrimSpace(msg.MsgID) {
			parts = append(parts, "originalMsgId="+orig)
		}
	}
	if quote != nil && strings.TrimSpace(quote.OriginalProcessQueryKey) != "" {
		parts = append(parts, "originalProcessQueryKey="+strings.TrimSpace(quote.OriginalProcessQueryKey))
	}
	if msg != nil && strings.TrimSpace(msg.SenderNick) != "" {
		parts = append(parts, "sender="+strings.TrimSpace(msg.SenderNick))
	}
	if ts := msg.effectiveCreatedAt(); ts > 0 {
		// DingTalk timestamps are typically milliseconds; handle seconds defensively.
		var t time.Time
		if ts > 1_000_000_000_000 {
			t = time.UnixMilli(ts)
		} else {
			t = time.Unix(ts, 0)
		}
		parts = append(parts, "createdAt="+t.In(time.FixedZone("CST", 8*3600)).Format(time.RFC3339))
	}
	if strings.TrimSpace(conversationID) != "" {
		parts = append(parts, "conversationId="+strings.TrimSpace(conversationID))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("[%s]", reason)
	}
	return fmt.Sprintf("[%s: %s]", reason, strings.Join(parts, ", "))
}
