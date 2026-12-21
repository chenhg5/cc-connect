package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/google/uuid"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// Bound the backlog independently for each configured chat. Feishu's reply
// UUID also deduplicates transport retries for one hour.
const groupVoiceTranscriptQueueLimit = 32

type groupVoiceTranscriptQueue struct {
	slots    chan struct{} // one slot reserved per pending note, excluding the active note
	mu       sync.Mutex
	pending  []groupVoiceNote
	running  bool
	latestMS int64
	dedup    *core.MessageDedup
}

type groupVoiceNote struct {
	ctx          context.Context
	reply        replyContext
	actor        string
	content      string
	lateSentAtMS int64 // original send time for out-of-order deliveries
}

var groupVoiceEnglish = core.NewI18n(core.LangEnglish)
var groupVoiceMentionTag = regexp.MustCompile(`(?i)<at\b`)

func newGroupVoiceTranscriptQueues(chats map[string]struct{}) map[string]*groupVoiceTranscriptQueue {
	if len(chats) == 0 {
		return nil
	}
	queues := make(map[string]*groupVoiceTranscriptQueue, len(chats))
	for chat := range chats {
		queues[chat] = &groupVoiceTranscriptQueue{
			slots: make(chan struct{}, groupVoiceTranscriptQueueLimit),
			dedup: core.NewMessageDedup(time.Hour),
		}
	}
	return queues
}

func (p *Platform) SetVoiceTranscriber(transcribe func(context.Context, *core.AudioAttachment) (string, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.voiceTranscriber = transcribe
}

func (p *Platform) handleGroupVoiceTranscript(msg *larkim.EventMessage, chatID, actor, senderType string, createTimeMS int64) bool {
	queue := p.groupVoiceTranscripts[chatID]
	if queue == nil {
		return false
	}
	// Only this bot's marked replies in opted-in chats bypass normal routing.
	if senderType == "app" && actor != "" && (actor == p.appID || actor == p.getBotOpenID()) &&
		stringValue(msg.MessageType) == "text" &&
		(stringValue(msg.ParentId) != "" || stringValue(msg.RootId) != "") {
		var body struct{ Text string }
		if json.Unmarshal([]byte(stringValue(msg.Content)), &body) == nil {
			if title, _, ok := strings.Cut(body.Text, "\n"); ok && core.IsGroupVoiceTranscriptTitle(title) {
				return true
			}
		}
	}

	if stringValue(msg.MessageType) != "audio" {
		return false
	}
	messageID := stringValue(msg.MessageId)
	if senderType != "user" || messageID == "" || createTimeMS <= 0 || !p.groupVoiceAllowed(chatID, actor) {
		return true
	}

	p.mu.RLock()
	ctx := p.eventCtx
	p.mu.RUnlock()
	if ctx == nil || ctx.Err() != nil {
		return true
	}
	note := groupVoiceNote{
		ctx: ctx, actor: actor, content: stringValue(msg.Content),
		reply: replyContext{messageID: messageID, chatID: chatID, sessionKey: p.makeSessionKey(msg, chatID, actor)},
	}
	p.enqueueGroupVoiceTranscript(queue, note, createTimeMS)
	return true
}

func (p *Platform) groupVoiceAllowed(chatID, actor string) bool {
	return actor != "" && p.groupVoiceTranscripts[chatID] != nil &&
		core.AllowList(p.allowChat, chatID) && core.AllowList(p.allowFromForChat(chatID), actor)
}

func (p *Platform) enqueueGroupVoiceTranscript(queue *groupVoiceTranscriptQueue, note groupVoiceNote, createTimeMS int64) {
	// Wait in the caller instead of spawning a goroutine for each delivery
	// that arrives while the queue is full. Shutdown releases blocked callers.
	select {
	case queue.slots <- struct{}{}:
	case <-note.ctx.Done():
		return
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if note.ctx.Err() != nil || queue.dedup.IsDuplicate(note.reply.messageID) {
		<-queue.slots
		return
	}
	// Process in admission order. Keep the original send time for a note that
	// arrived behind a newer one so its reply can show why it appears later.
	if createTimeMS < queue.latestMS {
		note.lateSentAtMS = createTimeMS
	}
	queue.latestMS = max(queue.latestMS, createTimeMS)
	queue.pending = append(queue.pending, note)
	if !queue.running {
		queue.running = true
		go p.drainGroupVoiceTranscripts(queue)
	}
}

func (p *Platform) drainGroupVoiceTranscripts(queue *groupVoiceTranscriptQueue) {
	for {
		queue.mu.Lock()
		if len(queue.pending) == 0 {
			queue.running = false
			queue.pending = nil
			queue.mu.Unlock()
			return
		}
		note := queue.pending[0]
		queue.pending[0] = groupVoiceNote{}
		queue.pending = queue.pending[1:]
		<-queue.slots
		queue.mu.Unlock()
		p.replyGroupVoiceTranscript(note)
	}
}

func (p *Platform) groupVoiceNoteAllowed(ctx context.Context, note groupVoiceNote) bool {
	return ctx.Err() == nil && p.groupVoiceAllowed(note.reply.chatID, note.actor) &&
		!p.isMessageRecalled(note.reply.messageID)
}

func (p *Platform) replyGroupVoiceTranscript(note groupVoiceNote) {
	// Each note gets its own IO budget. The platform lifecycle can cancel both
	// the resource fetch and the STT provider during shutdown.
	ctx, cancel := context.WithTimeout(note.ctx, 5*time.Minute)
	defer cancel()
	if !p.groupVoiceNoteAllowed(ctx, note) {
		return
	}

	text := p.transcribeGroupVoice(ctx, note)
	if !p.groupVoiceNoteAllowed(note.ctx, note) {
		return
	}
	if text == "" {
		text = p.localize(core.MsgGroupVoiceTranscriptFailed, groupVoiceEnglish.T(core.MsgGroupVoiceTranscriptFailed))
	}
	sender := p.resolveUserName(note.actor)
	title := p.localize(core.MsgGroupVoiceTranscriptTitle, groupVoiceEnglish.T(core.MsgGroupVoiceTranscriptTitle))
	message := title + "\n" + sender + ": " + text
	if note.lateSentAtMS > 0 {
		sentAt := time.UnixMilli(note.lateSentAtMS).UTC().Format(time.RFC3339Nano)
		lateNotice := p.localize(core.MsgGroupVoiceTranscriptLate, groupVoiceEnglish.T(core.MsgGroupVoiceTranscriptLate))
		message += "\n" + fmt.Sprintf(lateNotice, sentAt)
	}
	// Keep recognized speech and sender names literal, including any apparent
	// Feishu mention tags. No mention resolution or agent dispatch is needed.
	message = groupVoiceMentionTag.ReplaceAllStringFunc(message, func(tag string) string {
		return "<\u200b" + tag[1:]
	})
	body, _ := json.Marshal(map[string]string{"text": message})
	if !p.groupVoiceNoteAllowed(note.ctx, note) {
		return
	}

	replyCtx, cancelReply := context.WithTimeout(note.ctx, 30*time.Second)
	defer cancelReply()
	key := uuid.NewSHA1(uuid.NameSpaceOID, []byte("feishu-group-voice:"+note.reply.messageID)).String()
	if err := p.replyMessageWithUUID(replyCtx, note.reply, "text", string(body), key); err != nil {
		slog.Warn(p.tag()+": group voice transcript reply failed", "error", err)
	}
}

func (p *Platform) transcribeGroupVoice(ctx context.Context, note groupVoiceNote) string {
	p.mu.RLock()
	transcribe := p.voiceTranscriber
	p.mu.RUnlock()
	if transcribe == nil {
		return ""
	}
	var body struct {
		FileKey string `json:"file_key"`
	}
	if json.Unmarshal([]byte(note.content), &body) != nil || body.FileKey == "" {
		return ""
	}
	data, err := p.downloadResourceChunked(ctx, note.reply.messageID, body.FileKey, "file")
	if err != nil || !p.groupVoiceNoteAllowed(ctx, note) {
		return ""
	}
	text, err := transcribe(ctx, &core.AudioAttachment{Data: data, Format: "ogg", MimeType: "audio/opus"})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(text)
}
