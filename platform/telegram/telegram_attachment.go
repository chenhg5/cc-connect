package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const telegramDownloadLimit = 20 * 1024 * 1024

var (
	errTelegramAttachmentTooBig = errors.New("telegram attachment exceeds download limit")
	attachmentFallbackI18n      = core.NewI18n(core.LangEnglish)
)

func (p *Platform) SetLocalizer(l core.Localizer) {
	p.localizer.Store(&l)
}

func (p *Platform) attachmentNoticeText(key core.MsgKey) string {
	if l := p.localizer.Load(); l != nil && *l != nil {
		if text := (*l)(key); text != "" && text != string(key) {
			return text
		}
	}
	return attachmentFallbackI18n.T(key)
}

func (p *Platform) attachmentTooBigNotice(fileName string, size int64) string {
	detail := strings.Join(strings.Fields(fileName), " ")
	if size > 0 {
		sizeText := fmt.Sprintf("%.2f MB", float64(size)/(1024*1024))
		if detail == "" {
			detail = sizeText
		} else {
			detail += " (" + sizeText + ")"
		}
	}
	if detail == "" {
		return p.attachmentNoticeText(core.MsgTelegramTooBigNoDetail)
	}
	return fmt.Sprintf(p.attachmentNoticeText(core.MsgTelegramAttachmentTooBig), detail)
}

type attachmentNotice struct {
	rc         replyContext
	kind, text string
}

func (p *Platform) downloadAttachment(ctx context.Context, rc replyContext, kind, fileID, fileName string, size int64) ([]byte, error) {
	data, notice, err := p.fetchAttachment(ctx, rc, kind, fileID, fileName, size)
	if notice != nil {
		p.reportAttachmentFailure(ctx, notice)
	}
	return data, err
}

// Separate fetching from notification so a strict album can hold notices until its claim succeeds.
func (p *Platform) fetchAttachment(ctx context.Context, rc replyContext, kind, fileID, fileName string, size int64) ([]byte, *attachmentNotice, error) {
	var (
		data []byte
		err  error
	)
	skippedGetFile := size > telegramDownloadLimit
	if skippedGetFile {
		err = errTelegramAttachmentTooBig
	} else {
		data, err = p.downloadFile(ctx, fileID)
	}
	if err == nil {
		return data, nil, nil
	}
	if ctx.Err() != nil {
		return nil, nil, err
	}

	var notice string
	if errors.Is(err, errTelegramAttachmentTooBig) {
		slog.Warn("telegram: attachment exceeds download limit",
			"kind", kind, "message_id", rc.messageID,
			"file_name", core.HTTPErrorMessage(fileName, p.token), "size", size,
			"get_file_skipped", skippedGetFile)
		notice = p.attachmentTooBigNotice(fileName, size)
	} else {
		slog.Error("telegram: attachment download failed", "kind", kind, "message_id", rc.messageID, "error", core.SafeError(err, p.token))
		notice = p.attachmentNoticeText(core.MsgAttachmentDownloadFailed)
	}

	return nil, &attachmentNotice{rc: rc, kind: kind, text: notice}, err
}

func (p *Platform) reportAttachmentFailure(ctx context.Context, n *attachmentNotice) {
	if err := p.sendAttachmentNotice(ctx, n.rc, n.text); err != nil {
		slog.Warn("telegram: attachment notice send failed", "kind", n.kind, "message_id", n.rc.messageID, "error", core.SafeError(err, p.token))
	}
}

func (p *Platform) sendAttachmentNotice(ctx context.Context, rc replyContext, text string) error {
	bot, err := p.connectedBot("send attachment notice")
	if err != nil {
		return err
	}
	_, err = bot.SendMessage(ctx, &tgbot.SendMessageParams{
		ChatID:             rc.chatID,
		MessageThreadID:    rc.threadID,
		ReplyParameters:    &models.ReplyParameters{MessageID: rc.messageID},
		LinkPreviewOptions: &models.LinkPreviewOptions{IsDisabled: tgbot.True()},
		Text:               text,
	})
	return err
}

func (p *Platform) downloadFile(ctx context.Context, fileID string) ([]byte, error) {
	bot, err := p.connectedBot("download file")
	if err != nil {
		return nil, err
	}
	f, err := bot.GetFile(ctx, &tgbot.GetFileParams{FileID: fileID})
	if err != nil {
		if errors.Is(err, tgbot.ErrorBadRequest) && strings.Contains(strings.ToLower(err.Error()), "file is too big") {
			return nil, errTelegramAttachmentTooBig
		}
		return nil, fmt.Errorf("get file: %w", err)
	}
	if f == nil || f.FilePath == "" {
		return nil, errors.New("get file: empty file_path")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, bot.FileDownloadLink(f), nil)
	if err != nil {
		return nil, fmt.Errorf("build file download request: %w", err)
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download file: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download file: status %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}
