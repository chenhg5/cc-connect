package feishu

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestFileDownloadCompletesAfterNewerTextWithoutStaleTimestamp(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
		_, _ = fmt.Fprint(w, "file contents")
	}))
	defer srv.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	delivered := make(chan *core.Message, 2)
	p := &Platform{
		platformName:         "feishu",
		domain:               srv.URL,
		resourceDownloadHTTP: srv.Client(),
		fetchResourceToken:   func(context.Context) (string, error) { return "test-token", nil },
		handler:              func(_ core.Platform, msg *core.Message) { delivered <- msg },
	}
	admitted := p.admitInboundCreateTime("session", 1000)
	if !admitted {
		t.Fatal("file was not admitted at ingress")
	}
	fileDone := make(chan struct{})
	go func() {
		defer close(fileDone)
		p.dispatchMessage(context.Background(), "file", `{"file_key":"fk","file_name":"a.txt"}`, nil,
			"om_file", "session", "", "", replyContext{admittedBeforeAsync: admitted}, "", 1000)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("file download did not start")
	}
	p.dispatchMessage(context.Background(), "text", `{"text":"read the file"}`, nil,
		"om_text", "session", "", "", replyContext{}, "", 2000)
	select {
	case msg := <-delivered:
		if msg.MessageID != "om_text" || msg.UserMessageTimeMs != 2000 {
			t.Fatalf("newer text not delivered first: %+v", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("newer text was not delivered")
	}
	close(release)
	<-fileDone
	select {
	case msg := <-delivered:
		if msg.MessageID != "om_file" || len(msg.Files) != 1 || string(msg.Files[0].Data) != "file contents" {
			t.Fatalf("downloaded file lost: %+v", msg)
		}
		if msg.UserMessageTimeMs != 0 {
			t.Fatalf("downloaded file retains stale ordering timestamp %d", msg.UserMessageTimeMs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("downloaded file was not delivered")
	}
}
