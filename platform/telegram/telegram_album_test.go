package telegram

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenhg5/cc-connect/core"
	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

const testAlbumWindow = 1500 * time.Millisecond

type albumTestBot struct {
	*stubTelegramBot
	mu        sync.Mutex
	requested []string
	notices   []*tgbot.SendMessageParams
	getFile   func(context.Context)
}

func (b *albumTestBot) GetFile(ctx context.Context, p *tgbot.GetFileParams) (*models.File, error) {
	b.mu.Lock()
	b.requested = append(b.requested, p.FileID)
	b.mu.Unlock()
	if b.getFile != nil {
		b.getFile(ctx)
	}
	if p.FileID == "missing" {
		return &models.File{}, nil
	}
	return &models.File{FilePath: p.FileID}, nil
}

func (b *albumTestBot) SendMessage(_ context.Context, p *tgbot.SendMessageParams) (*models.Message, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.notices = append(b.notices, p)
	return &models.Message{ID: 99}, nil
}

func (b *albumTestBot) calls() ([]string, []*tgbot.SendMessageParams) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.requested), slices.Clone(b.notices)
}

func newAlbumTestPlatform() (*Platform, *albumTestBot, chan *core.Message) {
	b := &albumTestBot{stubTelegramBot: newStubTelegramBot()}
	handled := make(chan *core.Message, 20)
	p := &Platform{
		bot:      b,
		selfUser: &models.User{ID: 1, Username: "testbot"},
		handler:  func(_ core.Platform, msg *core.Message) { handled <- msg },
		httpClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(strings.TrimPrefix(r.URL.Path, "/file/"))),
			}, nil
		})},
	}
	return p, b, handled
}

func albumTestMessage(id int, group, caption string) *models.Message {
	name := strconv.Itoa(id)
	return &models.Message{
		ID: id, From: &models.User{ID: 53, Username: "alice"},
		Chat:         models.Chat{ID: 100, Type: models.ChatTypePrivate},
		MediaGroupID: group, Caption: caption,
		Document: &models.Document{FileID: name, FileName: name + ".pdf", MimeType: "application/pdf"},
	}
}

func requireAlbumMessage(t *testing.T, handled <-chan *core.Message) *core.Message {
	t.Helper()
	select {
	case msg := <-handled:
		return msg
	default:
		t.Fatal("expected a dispatched message")
		return nil
	}
}

func TestTelegramAlbumCombinesAttachmentsAndCaptions(t *testing.T) {
	for _, tc := range []struct {
		name               string
		photo, secondFirst bool
		firstCaption       string
		wantCaption        string
		wantAnchor         int
	}{
		{"two documents with a caption on the second", false, false, "", "résumé", 12},
		{"out of order photo and document", true, true, "Photo.", "Photo.\n\nrésumé", 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, b, handled := newAlbumTestPlatform()
				first := albumTestMessage(11, "album", tc.firstCaption)
				second := albumTestMessage(12, "album", "résumé")
				first.ReplyToMessage = &models.Message{Text: "quoted source"}
				second.ReplyToMessage = first.ReplyToMessage
				if tc.photo {
					first.Document = nil
					first.Photo = []models.PhotoSize{{FileID: "thumbnail"}, {FileID: "11"}}
				}
				incoming := []*models.Message{first, second}
				if tc.secondFirst {
					slices.Reverse(incoming)
				}
				ctx := context.Background()
				p.handleMessage(ctx, incoming[0])
				time.Sleep(time.Second)
				p.handleMessage(ctx, incoming[1])
				p.handleMessage(ctx, incoming[1]) // duplicate delivery within the batch
				time.Sleep(testAlbumWindow - time.Millisecond)
				synctest.Wait()
				if requested, _ := b.calls(); len(handled) != 0 || len(requested) != 0 {
					t.Fatalf("album dispatched or downloaded before the quiet window: dispatch=%d downloads=%v", len(handled), requested)
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()

				msg := requireAlbumMessage(t, handled)
				if requested, _ := b.calls(); len(handled) != 0 || !slices.Equal(requested, []string{"11", "12"}) {
					t.Fatalf("extra dispatches=%d, download order=%v", len(handled), requested)
				}
				if msg.Content != tc.wantCaption || msg.MessageID != strconv.Itoa(tc.wantAnchor) ||
					msg.ReplyCtx != (replyContext{chatID: 100, messageID: tc.wantAnchor}) ||
					msg.ExtraContent != "[Reply to Unknown]: quoted source" {
					t.Fatalf("merged routing or context = %+v", msg)
				}
				if tc.photo {
					if len(msg.Images) != 1 || string(msg.Images[0].Data) != "11" ||
						len(msg.Files) != 1 || string(msg.Files[0].Data) != "12" {
						t.Fatalf("missing or wrong photo/document: %+v", msg)
					}
				} else if len(msg.Files) != 2 || string(msg.Files[0].Data) != "11" || string(msg.Files[1].Data) != "12" {
					t.Fatalf("files = %+v", msg.Files)
				}
			})
		})
	}
}

func TestTelegramAlbumSeparateGroupsAndImmediateNonAlbum(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, _, handled := newAlbumTestPlatform()
		ctx := context.Background()
		p.handleMessage(ctx, albumTestMessage(21, "A", "A"))
		p.handleMessage(ctx, albumTestMessage(22, "B", ""))
		p.handleMessage(ctx, albumTestMessage(23, "A", ""))
		single := albumTestMessage(24, "", "single")
		p.handleMessage(ctx, single)
		if got := requireAlbumMessage(t, handled); got.Content != "single" || len(got.Files) != 1 || len(handled) != 0 {
			t.Fatalf("expected immediate standalone attachment only, got %+v", got)
		}
		text := albumTestMessage(25, "", "")
		text.Text, text.Document = "plain text", nil
		p.handleMessage(ctx, text)
		if got := requireAlbumMessage(t, handled); got.Content != "plain text" || len(handled) != 0 {
			t.Fatalf("expected immediate standalone text only, got %+v", got)
		}
		time.Sleep(testAlbumWindow)
		synctest.Wait()
		if len(handled) != 2 {
			t.Fatalf("expected exactly two album dispatches, got %d", len(handled))
		}
		got := make(map[string]int)
		for len(handled) > 0 {
			msg := <-handled
			if msg.Content == "" && (msg.MessageID != "22" || msg.ReplyCtx != (replyContext{chatID: 100, messageID: 22})) {
				t.Fatalf("wrong anchor for captionless album: %+v", msg)
			}
			got[msg.Content] += len(msg.Files)
		}
		if len(got) != 2 || got["A"] != 2 || got[""] != 1 {
			t.Fatalf("album groups = %v", got)
		}
	})
}

func TestTelegramAlbumGroupAdmissionAndPartialFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		deny string
	}{
		{name: "caption targets bot and its attachment fails"},
		{name: "unaddressed album", deny: "mention"},
		{name: "unauthorized mention cannot admit album", deny: "sender"},
		{name: "other authorized sender cannot admit album", deny: "shared session"},
		{name: "mention in another topic cannot admit album", deny: "topic"},
		{name: "stale mention cannot admit album", deny: "age"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, b, handled := newAlbumTestPlatform()
				p.shareSessionInChannel = true
				p.allowFrom = "53"
				p.offlineMessageMaxAge = 10 * time.Minute
				const mention = "@TESTBOT"
				first := albumTestMessage(31, "group", "")
				second := albumTestMessage(32, "group", mention+" 📄 report")
				for _, msg := range []*models.Message{first, second} {
					msg.Chat = models.Chat{ID: -123, Type: models.ChatTypeSupergroup, Title: "Docs", IsForum: true}
					msg.MessageThreadID = 7
				}
				second.CaptionEntities = []models.MessageEntity{
					{Type: models.MessageEntityTypeMention, Length: len(mention)},
					{Type: models.MessageEntityTypeTextLink, Offset: len(mention) + 4, Length: 6, URL: "https://example.test/@testbot"},
				}
				second.Document.FileID = "missing"
				switch tc.deny {
				case "mention":
					second.CaptionEntities = nil
				case "sender":
					second.From.ID = 99
				case "shared session":
					p.allowFrom = "*"
					second.From.ID = 99
				case "topic":
					second.MessageThreadID = 8
				case "age":
					second.Date = int(time.Now().Add(-time.Hour).Unix())
				}
				p.handleMessage(context.Background(), first)
				p.handleMessage(context.Background(), second)
				time.Sleep(testAlbumWindow)
				synctest.Wait()

				requested, notices := b.calls()
				switch tc.deny {
				case "topic", "shared session":
					if len(handled) != 0 || !slices.Equal(requested, []string{"missing"}) || len(notices) != 1 {
						t.Fatalf("album gate leaked: dispatches=%d downloads=%v notices=%d", len(handled), requested, len(notices))
					}
				case "":
					got := requireAlbumMessage(t, handled)
					if len(handled) != 0 || len(got.Files) != 1 || got.Files[0].FileName != "31.pdf" ||
						got.Content != "📄 [report](https://example.test/@testbot)" || got.MessageID != "32" ||
						got.ReplyCtx != (replyContext{chatID: -123, threadID: 7, messageID: 32}) ||
						got.SessionKey != "telegram:-123:7" || got.ChannelKey != "-123:7" ||
						!slices.Equal(requested, []string{"31", "missing"}) {
						t.Fatalf("partial album = %+v, downloads=%v", got, requested)
					}
					if len(notices) != 1 || notices[0].ReplyParameters == nil ||
						notices[0].ReplyParameters.MessageID != 32 || notices[0].MessageThreadID != 7 ||
						notices[0].Text != p.attachmentNoticeText(core.MsgAttachmentDownloadFailed) {
						t.Fatalf("expected existing failure notice in topic, got %v", notices)
					}
				default:
					if len(handled) != 0 || len(requested) != 0 || len(notices) != 0 {
						t.Fatalf("filtered album produced I/O: dispatches=%d downloads=%v notices=%d", len(handled), requested, len(notices))
					}
				}
			})
		})
	}
}

func TestTelegramAlbumDiscardedOnStopOrDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name, end string
		inFlight  bool
	}{
		{"stop before timer", "stop", false},
		{"stop during download", "stop", true},
		{"disconnect before timer", "disconnect", false},
		{"disconnect during download", "disconnect", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, b, handled := newAlbumTestPlatform()
				started := make(chan struct{})
				returned := make(chan struct{})
				if tc.inFlight {
					b.getFile = func(ctx context.Context) {
						close(started)
						<-ctx.Done()
						close(returned)
					}
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				p.cancel = cancel
				admitted, disconnect, disconnected := make(chan struct{}), make(chan struct{}), make(chan struct{})
				p.newBot = func(_ string, update func(context.Context, *models.Update), _ *http.Client) (telegramBot, *models.User, func(context.Context), error) {
					return b, &models.User{ID: 1, Username: "testbot"}, func(ctx context.Context) {
						update(ctx, &models.Update{Message: albumTestMessage(41, "drop", "old caption")})
						close(admitted)
						<-disconnect
					}, nil
				}
				errs := make(chan error, 1)
				go func() {
					defer close(disconnected)
					errs <- p.runConnection(ctx)
				}()
				<-admitted
				if tc.inFlight {
					time.Sleep(testAlbumWindow)
					synctest.Wait()
					select {
					case <-started:
					default:
						cancel()
						close(disconnect)
						t.Fatal("download did not start after window")
					}
				}
				if tc.end == "stop" {
					if err := p.Stop(); err != nil {
						t.Error(err)
					}
				}
				close(disconnect)
				<-disconnected
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * testAlbumWindow)
				synctest.Wait()
				requested, notices := b.calls()
				if tc.inFlight {
					select {
					case <-returned:
					default:
						t.Error("in-flight download did not observe cancellation")
					}
				} else if len(requested) != 0 {
					t.Errorf("pending batch reached getFile: %v", requested)
				}
				if len(handled) != 0 || len(notices) != 0 {
					t.Fatalf("closed batch delivered %d turns and %d notices", len(handled), len(notices))
				}
			})
		})
	}
}
