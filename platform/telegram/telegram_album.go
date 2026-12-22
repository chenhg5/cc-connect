package telegram

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

const albumWindow = 1500 * time.Millisecond

type albumKey struct {
	sessionKey string
	groupID    string
	senderID   int64
}

type telegramAlbum struct {
	message    core.Message
	threadID   int
	generation uint64
	revision   uint64
	addressed  bool
	items      map[int]*models.Message
	tokens     []*core.InboundAdmission
	admitting  int
	timer      *time.Timer
}

func (p *Platform) bufferAlbum(ctx context.Context, msg *models.Message, message core.Message, threadID int, addressed bool) {
	key := albumKey{message.SessionKey, msg.MediaGroupID, msg.From.ID}

	p.mu.Lock()
	if p.stopping || p.bot == nil || ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	if p.albums == nil {
		p.albums = make(map[albumKey]*telegramAlbum)
	}
	album := p.albums[key]
	if album == nil {
		album = &telegramAlbum{
			message: message, threadID: threadID, generation: p.generation,
			items: make(map[int]*models.Message),
		}
		p.albums[key] = album
	}
	if _, duplicate := album.items[msg.ID]; duplicate {
		p.mu.Unlock()
		return
	}
	if p.strictInbound {
		// Reserve the stage identity across admission. A reset or disconnect
		// can remove it while Core is working. Never enter Core under p.mu.
		album.admitting++
		p.mu.Unlock()
		token := p.admitMessage(msg, message.ChannelKey, message.SessionKey, message.UserID)
		p.mu.Lock()
		album.admitting--
		if p.albums[key] != album || ctx.Err() != nil || token == nil {
			if p.albums[key] == album && album.admitting == 0 && len(album.items) == 0 {
				delete(p.albums, key)
			}
			p.mu.Unlock()
			if token != nil {
				_ = p.strictEngine.CancelInbound(token)
			}
			return
		}
		album.tokens = append(album.tokens, token)
	}
	album.items[msg.ID] = msg
	album.addressed = album.addressed || addressed
	if album.timer != nil {
		album.timer.Stop()
	}
	// A stopped timer's callback may already be waiting on p.mu.
	album.revision++
	revision := album.revision
	album.timer = time.AfterFunc(albumWindow, func() { p.flushAlbum(ctx, key, album, revision) })
	p.mu.Unlock()
}

// Core already invalidated all tokens for this session and holds the
// admission gate. Only remove local stages here, including other senders
// in a shared session.
func (p *Platform) ClearStrictInboundStage(sessionKey, _ string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.discardAlbumsLocked(sessionKey)
}

func (p *Platform) discardAlbumsLocked(sessionKey string) []*core.InboundAdmission {
	var tokens []*core.InboundAdmission
	for key, album := range p.albums {
		if sessionKey != "" && key.sessionKey != sessionKey {
			continue
		}
		if album.timer != nil {
			album.timer.Stop()
		}
		delete(p.albums, key)
		tokens = append(tokens, album.tokens...)
	}
	return tokens
}

func (p *Platform) cancelAlbumTokens(tokens []*core.InboundAdmission) {
	for _, token := range tokens {
		_ = p.strictEngine.CancelInbound(token)
	}
}

func (p *Platform) flushAlbum(ctx context.Context, key albumKey, album *telegramAlbum, revision uint64) {
	p.mu.Lock()
	if p.albums[key] != album || album.revision != revision {
		p.mu.Unlock()
		return
	}
	delete(p.albums, key)
	committed := false
	defer func() {
		if !committed {
			p.cancelAlbumTokens(album.tokens)
		}
	}()
	if !album.addressed || p.handler == nil || p.stopping || p.generation != album.generation || p.selfUser == nil || ctx.Err() != nil {
		p.mu.Unlock()
		return
	}
	botName := p.selfUser.Username
	p.mu.Unlock()

	ids := make([]int, 0, len(album.items))
	for id := range album.items {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	message := &album.message
	anchor := album.items[ids[0]]
	var captions, extras []string
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		item := album.items[id]
		caption := strings.TrimSpace(rewriteTextEntities(item.Caption, item.CaptionEntities, botName))
		if caption != "" {
			if len(captions) == 0 {
				anchor = item
			}
			captions = append(captions, caption)
		}
		if extra := enrichReplyContent(item); extra != "" && !slices.Contains(extras, extra) {
			extras = append(extras, extra)
		}
	}
	message.Content = strings.Join(captions, "\n\n")
	message.ExtraContent = strings.Join(extras, "\n")
	message.MessageID = strconv.Itoa(anchor.ID)
	message.ReplyCtx = replyContext{chatID: anchor.Chat.ID, threadID: album.threadID, messageID: anchor.ID}

	notices, ok := p.downloadAlbum(ctx, album, ids)
	if !ok {
		return
	}
	if p.strictInbound {
		message.ChatID = message.ChannelKey
		message.UserMessageTimeMs = int64(anchor.Date) * 1000
		if err := p.strictEngine.ReceiveAdmittedMessage(p, message, album.tokens); err != nil {
			slog.Warn("telegram: strict album delivery failed", "message_id", message.MessageID, "error", err)
			return
		}
		committed = true
		for _, notice := range notices {
			if !p.albumActive(ctx, album) {
				return
			}
			p.reportAttachmentFailure(ctx, notice)
		}
		if p.enableReactions && p.albumActive(ctx, album) {
			for _, id := range ids {
				go p.reactToMessage(ctx, anchor.Chat.ID, id, "⚡")
			}
		}
		return
	}
	handler := p.messageHandler()
	if handler == nil {
		return
	}
	slog.Info("telegram: album received", "session", key.sessionKey, "media_group_id", key.groupID,
		"items", len(ids), "images", len(message.Images), "files", len(message.Files))
	handler(p, message)
}

func (p *Platform) downloadAlbum(ctx context.Context, album *telegramAlbum, ids []int) ([]*attachmentNotice, bool) {
	var notices []*attachmentNotice
	for _, id := range ids {
		if !p.albumActive(ctx, album) {
			return nil, false
		}
		item := album.items[id]
		rc := replyContext{chatID: item.Chat.ID, threadID: album.threadID, messageID: id}
		if !p.strictInbound && p.enableReactions {
			go p.reactToMessage(ctx, rc.chatID, id, "⚡")
		}
		if notice := p.downloadAlbumItem(ctx, rc, item, &album.message); notice != nil {
			if p.strictInbound {
				notices = append(notices, notice)
			} else {
				p.reportAttachmentFailure(ctx, notice)
			}
		}
	}
	return notices, p.albumActive(ctx, album) && len(album.message.Images)+len(album.message.Files) > 0
}

func (p *Platform) albumActive(ctx context.Context, album *telegramAlbum) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return !p.stopping && p.bot != nil && p.generation == album.generation && ctx.Err() == nil
}

func (p *Platform) downloadAlbumItem(ctx context.Context, rc replyContext, item *models.Message, message *core.Message) *attachmentNotice {
	if len(item.Photo) > 0 {
		photo := item.Photo[len(item.Photo)-1]
		data, notice, err := p.fetchAttachment(ctx, rc, "photo", photo.FileID, "", int64(photo.FileSize))
		if err == nil {
			message.Images = append(message.Images, core.ImageAttachment{MimeType: "image/jpeg", Data: data})
		}
		return notice
	}
	doc := item.Document
	data, notice, err := p.fetchAttachment(ctx, rc, "document", doc.FileID, doc.FileName, doc.FileSize)
	if err == nil {
		message.Files = append(message.Files, core.FileAttachment{MimeType: doc.MimeType, Data: data, FileName: doc.FileName})
	}
	return notice
}
