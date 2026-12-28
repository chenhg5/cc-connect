package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

func TestWSGroupReply_FollowupsKeepOriginatingMessage(t *testing.T) {
	frames := make(chan wsFrame, 4)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			var frame wsFrame
			if err := conn.ReadJSON(&frame); err != nil {
				return
			}
			frames <- frame
			if err := conn.WriteJSON(map[string]any{"headers": frame.Headers, "errcode": 0}); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	p, messages := newCapturedWSPlatform()
	p.conn = conn
	p.groupNativeReply = true
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			var ack wsFrame
			if err := conn.ReadJSON(&ack); err != nil {
				return
			}
			p.handleFrame(ack)
		}
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		<-readerDone
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var replies []any
	for _, item := range []struct{ id, user string }{{"a", "alice"}, {"b", "bob"}, {"c", "alice"}} {
		body := wsMsgCallbackBody{MsgID: item.id, ChatID: "group1", ChatType: "group", MsgType: "text"}
		body.From.UserID, body.Text.Content = item.user, "@bot question "+item.id
		p.handleMsgCallback(wsCallbackFrame(t, "req-"+item.id, body))
		select {
		case msg := <-messages:
			replies = append(replies, msg.ReplyCtx)
		case <-ctx.Done():
			t.Fatal("callback did not deliver message")
		}
	}
	// Reply in a different order after all questions have arrived.
	for _, i := range []int{1, 0, 2} {
		reqID := []string{"req-a", "req-b", "req-c"}[i]
		answer := "answer for " + reqID
		if err := p.Send(ctx, replies[i], answer); err != nil {
			t.Fatal(err)
		}
		select {
		case frame := <-frames:
			var body struct {
				ChatID   string `json:"chatid"`
				Markdown struct {
					Content string `json:"content"`
				} `json:"markdown"`
			}
			if err := json.Unmarshal(frame.Body, &body); err != nil {
				t.Fatal(err)
			}
			if frame.Cmd != "aibot_respond_msg" || frame.Headers.ReqID != reqID || body.ChatID != "" || body.Markdown.Content != answer {
				t.Fatalf("reply lost originating message or changed answer: %+v body=%s", frame, frame.Body)
			}
		case <-ctx.Done():
			t.Fatal("outbound reply missing")
		}
	}
	p.groupNativeReply = false
	body := wsMsgCallbackBody{MsgID: "default", ChatID: "group1", ChatType: "group", MsgType: "text"}
	body.From.UserID, body.Text.Content = "alice", "question"
	p.handleMsgCallback(wsCallbackFrame(t, "req-default", body))
	select {
	case msg := <-messages:
		if err := p.Send(ctx, msg.ReplyCtx, "default answer"); err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("missing group message with quoting disabled")
	}
	select {
	case frame := <-frames:
		if frame.Cmd != "aibot_send_msg" || frame.Headers.ReqID == "req-default" {
			t.Fatal("disabled option changed proactive send")
		}
	case <-ctx.Done():
		t.Fatal("missing proactive send")
	}
}

func TestWSGroupReply_LateACKCannotConfirmNextSend(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			firstCtx, cancelFirst := context.WithCancel(context.Background())
			defer cancelFirst()
			frames := make(chan wsFrame, 1)
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = conn.Close() }()
				var first, next wsFrame
				if err := conn.ReadJSON(&first); err != nil {
					return
				}
				if mode == "cancel" {
					cancelFirst()
				}
				// Hold the old ACK until the next message has been sent.
				if err := conn.ReadJSON(&next); err != nil {
					return
				}
				frames <- next
				if err := conn.WriteJSON(map[string]any{"headers": first.Headers, "errcode": 0}); err != nil {
					return
				}
				_ = conn.WriteJSON(map[string]any{"headers": next.Headers, "errcode": 40001})
			}))
			t.Cleanup(server.Close)
			conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			p, messages := newCapturedWSPlatform()
			p.conn = conn
			p.groupNativeReply = true
			readerDone := make(chan struct{})
			go func() {
				defer close(readerDone)
				for {
					var ack wsFrame
					if err := conn.ReadJSON(&ack); err != nil {
						return
					}
					p.handleFrame(ack)
				}
			}()
			t.Cleanup(func() {
				_ = conn.Close()
				<-readerDone
			})
			body := wsMsgCallbackBody{MsgID: "late-ack", ChatID: "group1", ChatType: "group", MsgType: "text"}
			body.From.UserID, body.Text.Content = "alice", "question"
			p.handleMsgCallback(wsCallbackFrame(t, "req-late-ack", body))
			var replyCtx any
			select {
			case msg := <-messages:
				replyCtx = msg.ReplyCtx
			case <-time.After(time.Second):
				t.Fatal("callback did not deliver message")
			}
			first, next := p.Reply, p.Send
			if mode == "cancel" {
				first, next = p.Send, p.Reply
			}
			if err := first(firstCtx, replyCtx, "first answer"); !errors.Is(err, core.ErrMaybeDelivered) {
				t.Fatalf("missing ACK must report uncertain delivery: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := next(ctx, replyCtx, "next answer"); err == nil || errors.Is(err, core.ErrMaybeDelivered) || !strings.Contains(err.Error(), "40001") {
				t.Fatalf("late ACK hid the next message's rejection: %v", err)
			}
			select {
			case frame := <-frames:
				if frame.Cmd != "aibot_send_msg" || frame.Headers.ReqID == "req-late-ack" {
					t.Fatalf("failed callback ACK key was reused: %+v", frame)
				}
			case <-ctx.Done():
				t.Fatal("fallback message missing")
			}
		})
	}
}

func TestWSGroupReply_PartialDelivery(t *testing.T) {
	for _, mode := range []string{"notConnected", "rejectedFirst", "rejectedSecond", "timeoutSecond"} {
		t.Run(mode, func(t *testing.T) {
			p, _ := newCapturedWSPlatform()
			rc := wsReplyContext{reqID: "partial", chatID: "group", callback: &wsCallbackState{}}
			// Exercise the normal Send entry point; an isolated peer returns only
			// the ACKs needed by each scenario.
			if mode != "notConnected" {
				upgrader := websocket.Upgrader{}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer func() { _ = conn.Close() }()
					i := 0
					for {
						var frame wsFrame
						if err := conn.ReadJSON(&frame); err != nil {
							return
						}
						i++
						if mode == "timeoutSecond" && i == 2 {
							continue
						}
						code := 0
						if mode == "rejectedFirst" || (mode == "rejectedSecond" && i == 2) {
							code = 40001
						}
						if err := conn.WriteJSON(map[string]any{"headers": frame.Headers, "errcode": code}); err != nil {
							return
						}
					}
				}))
				t.Cleanup(server.Close)
				conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
				if err != nil {
					t.Fatal(err)
				}
				p.conn = conn
				done := make(chan struct{})
				go func() {
					defer close(done)
					for {
						var ack wsFrame
						if err := conn.ReadJSON(&ack); err != nil {
							return
						}
						p.handleFrame(ack)
					}
				}()
				t.Cleanup(func() { _ = conn.Close(); <-done })
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := p.Send(ctx, rc, strings.Repeat("x", 2200))
			maybe := mode == "rejectedSecond" || mode == "timeoutSecond"
			if err == nil || errors.Is(err, core.ErrMaybeDelivered) != maybe {
				t.Fatalf("mode %s: want uncertain=%v, got %v", mode, maybe, err)
			}
		})
	}
}
