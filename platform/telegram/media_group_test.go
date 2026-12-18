package telegram

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// fileByIDBot resolves every file ID to a file path equal to the ID, so the
// download transport below can return content that names the file.
type fileByIDBot struct {
	*stubTelegramBot
}

func (b *fileByIDBot) GetFile(_ context.Context, params *tgbot.GetFileParams) (*models.File, error) {
	return &models.File{FilePath: params.FileID}, nil
}

func newMediaGroupTestPlatform(t *testing.T, groupReplyAll bool, debounce time.Duration) (*Platform, chan *core.Message) {
	t.Helper()
	handled := make(chan *core.Message, 4)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data:" + name)), Header: make(http.Header)}, nil
	})}
	p := &Platform{
		token:              "token",
		httpClient:         client,
		groupReplyAll:      groupReplyAll,
		mediaGroupDebounce: debounce,
	}
	p.handler = func(_ core.Platform, msg *core.Message) { handled <- msg }
	p.bot = &fileByIDBot{stubTelegramBot: newStubTelegramBot()}
	p.selfUser = &models.User{ID: 42, Username: "mybot"}
	return p, handled
}

func albumPart(id int, groupID, fileID, caption string, chat models.Chat) *models.Message {
	return &models.Message{
		ID:           id,
		MediaGroupID: groupID,
		Caption:      caption,
		Date:         int(time.Now().Unix()),
		From:         &models.User{ID: 7, Username: "alice"},
		Chat:         chat,
		Photo:        []models.PhotoSize{{FileID: "thumb-" + fileID}, {FileID: fileID}},
	}
}

func waitHandled(t *testing.T, handled chan *core.Message) *core.Message {
	t.Helper()
	select {
	case msg := <-handled:
		return msg
	case <-time.After(2 * time.Second):
		t.Fatal("message not handled")
		return nil
	}
}

func assertNoMoreHandled(t *testing.T, handled chan *core.Message) {
	t.Helper()
	select {
	case extra := <-handled:
		t.Fatalf("unexpected extra dispatch: content=%q images=%d", extra.Content, len(extra.Images))
	case <-time.After(50 * time.Millisecond):
	}
}

func TestHandleMessageMediaGroupMergesPhotosAndCaption(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, true, 10*time.Millisecond)
	private := models.Chat{ID: 100, Type: models.ChatTypePrivate}

	// Parts can arrive out of order; the caption sits on one part only.
	p.handleMessage(context.Background(), albumPart(12, "album-1", "photo-b", "", private))
	p.handleMessage(context.Background(), albumPart(11, "album-1", "photo-a", "look @mybot", private))

	got := waitHandled(t, handled)
	if got.Content != "look" {
		t.Fatalf("Content = %q, want look", got.Content)
	}
	if len(got.Images) != 2 || string(got.Images[0].Data) != "data:photo-a" || string(got.Images[1].Data) != "data:photo-b" {
		t.Fatalf("images = %d, want photo-a then photo-b", len(got.Images))
	}
	if got.SessionKey != "telegram:100:7" {
		t.Fatalf("SessionKey = %q, want telegram:100:7", got.SessionKey)
	}
	if rc := got.ReplyCtx.(replyContext); rc.messageID != 11 {
		t.Fatalf("reply messageID = %d, want caption part 11", rc.messageID)
	}
	assertNoMoreHandled(t, handled)
}

func TestHandleMessageMediaGroupsDoNotMix(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, true, 10*time.Millisecond)
	private := models.Chat{ID: 100, Type: models.ChatTypePrivate}

	p.handleMessage(context.Background(), albumPart(31, "album-a", "a", "A", private))
	p.handleMessage(context.Background(), albumPart(32, "album-b", "b", "B", private))

	got := map[string]*core.Message{}
	for i := 0; i < 2; i++ {
		m := waitHandled(t, handled)
		got[m.Content] = m
	}
	if m := got["A"]; m == nil || len(m.Images) != 1 || string(m.Images[0].Data) != "data:a" {
		t.Fatalf("album A mixed or missing")
	}
	if m := got["B"]; m == nil || len(m.Images) != 1 || string(m.Images[0].Data) != "data:b" {
		t.Fatalf("album B mixed or missing")
	}
}

func TestHandleMessageGroupMediaGroupDirectedByCaption(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, false, 10*time.Millisecond)
	group := models.Chat{ID: -100, Type: models.ChatTypeGroup, Title: "group"}

	// Only the second part mentions the bot; the whole album must still go through.
	p.handleMessage(context.Background(), albumPart(41, "album-g", "first", "", group))
	second := albumPart(42, "album-g", "second", "please inspect @mybot", group)
	second.CaptionEntities = []models.MessageEntity{{Type: models.MessageEntityTypeMention, Offset: 15, Length: 6}}
	p.handleMessage(context.Background(), second)

	got := waitHandled(t, handled)
	if got.Content != "please inspect" {
		t.Fatalf("Content = %q, want caption without bot mention", got.Content)
	}
	if len(got.Images) != 2 {
		t.Fatalf("Images = %d, want 2", len(got.Images))
	}
}

func TestHandleMessageGroupMediaGroupNotDirectedIsIgnored(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, false, 10*time.Millisecond)
	group := models.Chat{ID: -100, Type: models.ChatTypeGroup, Title: "group"}

	p.handleMessage(context.Background(), albumPart(51, "album-x", "x1", "holiday", group))
	p.handleMessage(context.Background(), albumPart(52, "album-x", "x2", "", group))

	assertNoMoreHandled(t, handled)
}

func TestHandleMessageSinglePhotoDispatchesImmediately(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, true, time.Hour)
	private := models.Chat{ID: 100, Type: models.ChatTypePrivate}

	p.handleMessage(context.Background(), albumPart(21, "", "photo-one", "one", private))

	select {
	case got := <-handled:
		if got.Content != "one" || len(got.Images) != 1 {
			t.Fatalf("got content=%q images=%d, want one/1", got.Content, len(got.Images))
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("single photo was delayed")
	}
}

func TestStopDropsPendingMediaGroups(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, true, 20*time.Millisecond)
	private := models.Chat{ID: 100, Type: models.ChatTypePrivate}

	p.handleMessage(context.Background(), albumPart(61, "album-s", "s", "bye", private))
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case m := <-handled:
		t.Fatalf("album dispatched after Stop: %q", m.Content)
	case <-time.After(80 * time.Millisecond):
	}
}

func TestHandleMessageMediaGroupDroppedWhenAPartFailsToDownload(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, true, 10*time.Millisecond)
	p.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if name == "broken" {
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader("boom")), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data:" + name)), Header: make(http.Header)}, nil
	})}
	private := models.Chat{ID: 100, Type: models.ChatTypePrivate}

	p.handleMessage(context.Background(), albumPart(81, "album-f", "fine", "two photos", private))
	p.handleMessage(context.Background(), albumPart(82, "album-f", "broken", "", private))

	select {
	case m := <-handled:
		t.Fatalf("partial album dispatched: content=%q images=%d", m.Content, len(m.Images))
	case <-time.After(200 * time.Millisecond):
	}
}

func TestStopBlocksMediaGroupThatAlreadyLeftTheBuffer(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, true, 10*time.Millisecond)
	started := make(chan struct{})
	release := make(chan struct{})
	p.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-release
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("data")), Header: make(http.Header)}, nil
	})}
	private := models.Chat{ID: 100, Type: models.ChatTypePrivate}

	p.handleMessage(context.Background(), albumPart(91, "album-late", "late", "late", private))
	select {
	case <-started: // the album has left the buffer and is downloading
	case <-time.After(2 * time.Second):
		t.Fatal("album download did not start")
	}

	stopped := make(chan struct{})
	go func() {
		_ = p.Stop()
		close(stopped)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mediaGroupMu.Lock()
		marked := p.mediaGroupsStopped
		p.mediaGroupMu.Unlock()
		if marked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Stop did not mark media groups stopped")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-stopped:
		t.Fatal("Stop returned while an album was still in flight")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after the in-flight album finished")
	}
	select {
	case m := <-handled:
		t.Fatalf("album dispatched after Stop: %q", m.Content)
	default:
	}
}

func TestHandleMessageMediaGroupKeepsLinksFromEveryCaption(t *testing.T) {
	p, handled := newMediaGroupTestPlatform(t, true, 10*time.Millisecond)
	private := models.Chat{ID: 100, Type: models.ChatTypePrivate}

	first := albumPart(101, "album-l", "l1", "see docs", private)
	first.CaptionEntities = []models.MessageEntity{{Type: models.MessageEntityTypeTextLink, Offset: 4, Length: 4, URL: "https://example.com/docs"}}
	second := albumPart(102, "album-l", "l2", "and site", private)
	second.CaptionEntities = []models.MessageEntity{{Type: models.MessageEntityTypeTextLink, Offset: 4, Length: 4, URL: "https://example.com/site"}}
	p.handleMessage(context.Background(), first)
	p.handleMessage(context.Background(), second)

	got := waitHandled(t, handled)
	want := "see [docs](https://example.com/docs)\nand [site](https://example.com/site)"
	if got.Content != want {
		t.Fatalf("Content = %q, want %q", got.Content, want)
	}
	assertNoMoreHandled(t, handled)
}
