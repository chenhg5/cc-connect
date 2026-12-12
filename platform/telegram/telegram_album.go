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
	timer      *time.Timer
}

func (p *Platform) bufferAlbum(ctx context.Context, msg *models.Message, message core.Message, threadID int, addressed bool) {
	key := albumKey{message.SessionKey, msg.MediaGroupID, msg.From.ID}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopping || p.bot == nil || ctx.Err() != nil {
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
		return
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
}

// discardAlbumsLocked stops pending timers. The poll context owns downloads
// already detached from this map.
func (p *Platform) discardAlbumsLocked() {
	for _, album := range p.albums {
		album.timer.Stop()
	}
	clear(p.albums)
}

func (p *Platform) flushAlbum(ctx context.Context, key albumKey, album *telegramAlbum, revision uint64) {
	p.mu.Lock()
	if p.albums[key] != album || album.revision != revision {
		p.mu.Unlock()
		return
	}
	delete(p.albums, key)
	if !album.addressed || p.stopping || p.generation != album.generation || p.selfUser == nil || ctx.Err() != nil {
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
		rc := replyContext{chatID: item.Chat.ID, threadID: album.threadID, messageID: id}
		if p.enableReactions {
			go p.reactToMessage(ctx, rc.chatID, rc.messageID, "⚡")
		}
		p.downloadAlbumItem(ctx, rc, item, message)
	}
	if len(message.Images)+len(message.Files) == 0 {
		return
	}
	message.Content = strings.Join(captions, "\n\n")
	message.ExtraContent = strings.Join(extras, "\n")
	message.MessageID = strconv.Itoa(anchor.ID)
	message.ReplyCtx = replyContext{chatID: anchor.Chat.ID, threadID: album.threadID, messageID: anchor.ID}

	p.mu.RLock()
	handler := p.handler
	active := !p.stopping && p.bot != nil && p.generation == album.generation && ctx.Err() == nil
	p.mu.RUnlock()
	if !active || handler == nil {
		return
	}
	slog.Info("telegram: album received", "session", key.sessionKey, "media_group_id", key.groupID,
		"items", len(ids), "images", len(message.Images), "files", len(message.Files))
	handler(p, message)
}

func (p *Platform) downloadAlbumItem(ctx context.Context, rc replyContext, item *models.Message, message *core.Message) {
	if len(item.Photo) > 0 {
		photo := item.Photo[len(item.Photo)-1]
		if data, err := p.downloadAttachment(ctx, rc, "photo", photo.FileID, "", int64(photo.FileSize)); err == nil {
			message.Images = append(message.Images, core.ImageAttachment{MimeType: "image/jpeg", Data: data})
		}
		return
	}
	doc := item.Document
	if data, err := p.downloadAttachment(ctx, rc, "document", doc.FileID, doc.FileName, doc.FileSize); err == nil {
		message.Files = append(message.Files, core.FileAttachment{MimeType: doc.MimeType, Data: data, FileName: doc.FileName})
	}
}
