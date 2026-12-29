package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

func TestTelegramAttachmentDownloadNotice(t *testing.T) {
	// Keep the expected limit independent of the implementation.
	const limit = 20 * 1024 * 1024
	const emptyPath = `{"ok":true,"result":{}}`
	const filePath = `{"ok":true,"result":{"file_path":"internal-marker.bin"}}`
	const tooBig = `{"ok":false,"error_code":400,"description":"Bad Request: file is too big"}`
	const retryNotice = "⚠️ 附件下载失败，请重新发送。"
	const sizeNotice = "⚠️ 文件超过 Telegram 机器人 20 MB 的接收上限，无法下载：%s。请压缩或分卷后重新发送。"
	const noDetailNotice = "⚠️ 文件超过 Telegram 机器人 20 MB 的接收上限，无法下载。请压缩或分卷后重新发送。"
	withSize := fmt.Sprintf(sizeNotice, "22.10 MB")
	withName := fmt.Sprintf(sizeNotice, "report.docx (22.10 MB)")
	document := func(msg *models.Message, size int64) {
		msg.Document = &models.Document{FileID: "attachment", FileName: "report.docx", FileSize: size}
	}
	oversized := func(msg *models.Message) { document(msg, 23173530) }

	tests := []struct {
		name            string
		prepare         func(*models.Message)
		allowFrom       string
		replyAll        bool
		getFileResponse string
		fileStatus      int
		networkFailure  bool
		sendFailure     bool
		wantGetFile     int
		wantDownloads   int
		wantNotices     int
		wantThread      string
		wantText        string
		wantDispatch    bool
	}{
		{
			name: "photo preflight", prepare: func(msg *models.Message) {
				msg.Photo = []models.PhotoSize{{FileID: "small", FileSize: 100}, {FileID: "large", FileSize: 23173530}}
			},
			wantNotices: 1, wantThread: "31", wantText: withSize,
		},
		{
			name: "voice preflight", prepare: func(msg *models.Message) {
				msg.Voice = &models.Voice{FileID: "attachment", FileSize: 23173530}
			},
			wantNotices: 1, wantThread: "31", wantText: withSize,
		},
		{
			name: "audio preflight", prepare: func(msg *models.Message) {
				msg.Audio = &models.Audio{FileID: "attachment", FileName: "recording.mp3", FileSize: 23173530}
			},
			wantNotices: 1, wantThread: "31", wantText: fmt.Sprintf(sizeNotice, "recording.mp3 (22.10 MB)"),
		},
		{
			name: "document preflight", prepare: oversized,
			wantNotices: 1, wantThread: "31", wantText: withName,
		},
		{
			name: "Bot API rejects unknown size", prepare: func(msg *models.Message) { document(msg, 0) },
			getFileResponse: tooBig, wantGetFile: 1, wantNotices: 1, wantThread: "31",
			wantText: fmt.Sprintf(sizeNotice, "report.docx"),
		},
		{
			name: "Bot API rejects without name or size", prepare: func(msg *models.Message) {
				msg.Voice = &models.Voice{FileID: "attachment"}
			},
			getFileResponse: tooBig, wantGetFile: 1, wantNotices: 1, wantThread: "31", wantText: noDetailNotice,
		},
		{
			name: "filename with percent and whitespace", prepare: func(msg *models.Message) {
				document(msg, 23173530)
				msg.Document.FileName = "  report  100%\tfinal.docx "
			},
			wantNotices: 1, wantThread: "31", wantText: fmt.Sprintf(sizeNotice, "report 100% final.docx (22.10 MB)"),
		},
		{
			name: "at limit still requests getFile", prepare: func(msg *models.Message) { document(msg, limit) },
			getFileResponse: tooBig, wantGetFile: 1, wantNotices: 1, wantThread: "31",
			wantText: fmt.Sprintf(sizeNotice, "report.docx (20.00 MB)"),
		},
		{
			name: "photo without file path", prepare: func(msg *models.Message) {
				msg.Photo = []models.PhotoSize{{FileID: "attachment"}}
			},
			getFileResponse: emptyPath, wantGetFile: 1, wantNotices: 1, wantThread: "31", wantText: retryNotice,
		},
		{
			name: "voice file HTTP error", prepare: func(msg *models.Message) {
				msg.Voice = &models.Voice{FileID: "attachment"}
			},
			getFileResponse: filePath, fileStatus: 502, wantGetFile: 1, wantDownloads: 1,
			wantNotices: 1, wantThread: "31", wantText: retryNotice,
		},
		{
			name: "audio file network error", prepare: func(msg *models.Message) {
				msg.Audio = &models.Audio{FileID: "attachment", FileName: "recording.mp3"}
			},
			getFileResponse: filePath, networkFailure: true, wantGetFile: 1,
			wantNotices: 1, wantThread: "31", wantText: retryNotice,
		},
		{
			name: "document getFile internal error", prepare: func(msg *models.Message) { document(msg, 0) },
			getFileResponse: `{"ok":false,"error_code":400,"description":"internal-marker TEST_TOKEN https://example.invalid/file"}`,
			wantGetFile:     1, wantNotices: 1, wantThread: "31", wantText: retryNotice,
		},
		{
			name: "unauthorized even with reply all", allowFrom: "99", replyAll: true, prepare: oversized,
		},
		{
			name: "group attachment not directed at bot", prepare: func(msg *models.Message) {
				oversized(msg)
				msg.Caption = ""
				msg.CaptionEntities = nil
			},
		},
		{
			name: "reply all in ordinary group", replyAll: true, prepare: func(msg *models.Message) {
				oversized(msg)
				msg.Caption = ""
				msg.CaptionEntities = nil
				msg.Chat.IsForum = false
			},
			wantNotices: 1, wantText: withName,
		},
		{
			name: "reply to bot in topic", prepare: func(msg *models.Message) {
				oversized(msg)
				msg.Caption = ""
				msg.CaptionEntities = nil
				msg.ReplyToMessage = &models.Message{From: &models.User{ID: 1}}
			},
			wantNotices: 1, wantThread: "31", wantText: withName,
		},
		{
			name: "notice send failure", prepare: oversized, sendFailure: true,
			wantNotices: 1, wantThread: "31", wantText: withName,
		},
		{
			name: "download success still dispatches", prepare: func(msg *models.Message) { document(msg, 5) },
			getFileResponse: filePath, fileStatus: 200, wantGetFile: 1, wantDownloads: 1, wantDispatch: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msg := &models.Message{
				ID: 82, MessageThreadID: 31, From: &models.User{ID: 53},
				Chat:    models.Chat{ID: -123, Type: models.ChatTypeSupergroup, IsForum: true},
				Caption: "@testbot", CaptionEntities: []models.MessageEntity{
					{Type: models.MessageEntityTypeMention, Length: len("@testbot")},
				},
			}
			tc.prepare(msg)

			var mu sync.Mutex
			var getFileCalls, downloads, notices int
			var text, chat, thread, parseMode string
			var reply models.ReplyParameters
			p := newTelegramTestPlatform(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/getFile"):
					getFileCalls++
					_, _ = io.WriteString(w, tc.getFileResponse)
				case strings.HasPrefix(r.URL.Path, "/file/") && tc.fileStatus != 0:
					downloads++
					w.WriteHeader(tc.fileStatus)
					_, _ = io.WriteString(w, "bytes")
				case strings.HasSuffix(r.URL.Path, "/sendMessage"):
					notices++
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Errorf("parse sendMessage form: %v", err)
					}
					text = r.FormValue("text")
					chat = r.FormValue("chat_id")
					thread = r.FormValue("message_thread_id")
					parseMode = r.FormValue("parse_mode")
					if err := json.Unmarshal([]byte(r.FormValue("reply_parameters")), &reply); err != nil {
						t.Errorf("decode reply parameters: %v", err)
					}
					if tc.sendFailure {
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, `{"ok":false,"error_code":403,"description":"synthetic send failure"}`)
						return
					}
					_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":83}}`)
				default:
					t.Error("unexpected Telegram request")
					w.WriteHeader(http.StatusNotFound)
				}
			})
			p.allowFrom = tc.allowFrom
			p.groupReplyAll = tc.replyAll
			if l, ok := any(p).(core.LocalizerAware); ok {
				l.SetLocalizer(core.NewI18n(core.LangChinese).T)
			}
			if tc.networkFailure {
				p.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return nil, errors.New("synthetic file network error")
				})}
			}
			var dispatched []*core.Message
			p.handler = func(_ core.Platform, msg *core.Message) { dispatched = append(dispatched, msg) }

			p.handleMessage(context.Background(), msg)

			mu.Lock()
			defer mu.Unlock()
			if getFileCalls != tc.wantGetFile || downloads != tc.wantDownloads || notices != tc.wantNotices {
				t.Errorf("getFile/download/notice count = %d/%d/%d, want %d/%d/%d", getFileCalls, downloads, notices, tc.wantGetFile, tc.wantDownloads, tc.wantNotices)
			}
			if tc.wantNotices != 0 {
				if text != tc.wantText {
					t.Errorf("notice text = %q, want %q", text, tc.wantText)
				}
				if chat != "-123" || thread != tc.wantThread || reply.MessageID != 82 || reply.AllowSendingWithoutReply || parseMode != "" {
					t.Errorf("notice chat=%q thread=%q reply=%+v parse_mode=%q, want original message in thread %q and plain text", chat, thread, reply, parseMode, tc.wantThread)
				}
			}
			if tc.wantDispatch {
				if len(dispatched) != 1 || len(dispatched[0].Files) != 1 || string(dispatched[0].Files[0].Data) != "bytes" {
					t.Error("expected one dispatched document with original bytes")
				}
			} else if len(dispatched) != 0 {
				t.Errorf("dispatched %d messages despite an attachment failure or filter", len(dispatched))
			}
		})
	}
}

func TestTelegramAttachmentNoticeTranslations(t *testing.T) {
	for _, lang := range []core.Language{
		core.LangEnglish, core.LangChinese, core.LangTraditionalChinese, core.LangJapanese, core.LangSpanish,
	} {
		t.Run(string(lang), func(t *testing.T) {
			p := &Platform{}
			p.SetLocalizer(core.NewI18n(lang).T)
			template := p.attachmentNoticeText(core.MsgTelegramAttachmentTooBig)
			if strings.Count(template, "%s") != 1 {
				t.Fatalf("expected exactly one %%s: %q", template)
			}
			noDetail := p.attachmentNoticeText(core.MsgTelegramTooBigNoDetail)
			failed := p.attachmentNoticeText(core.MsgAttachmentDownloadFailed)
			for _, text := range []string{template, noDetail, failed} {
				if strings.Contains(text, "飞书") || strings.Contains(text, "飛書") || strings.Contains(strings.ToLower(text), "feishu") {
					t.Errorf("deployment-specific wording: %q", text)
				}
			}
			for _, tc := range []struct {
				name   string
				size   int64
				detail string
			}{
				{"  report 100%.docx ", 23229332, "report 100%.docx (22.15 MB)"},
				{"", 23229332, "22.15 MB"},
				{"report 100%.docx", 0, "report 100%.docx"},
				{"  ", 0, ""},
			} {
				want := noDetail
				if tc.detail != "" {
					want = fmt.Sprintf(template, tc.detail)
				}
				got := p.attachmentTooBigNotice(tc.name, tc.size)
				if got != want {
					t.Errorf("notice = %q, want %q", got, want)
				}
				t.Log(got)
			}
		})
	}
}
