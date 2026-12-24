package weixin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/internal/testutil/imaction"
)

func TestWeixinTextActionJourney(t *testing.T) {
	imaction.Run(t, []string{"direct"}, newWeixinActionHarness)
}
func TestWeixinTextActionCapabilities(t *testing.T) {
	var p any = &Platform{}
	_, card := p.(core.CardSender)
	_, buttons := p.(core.InlineButtonSender)
	if card || buttons {
		t.Fatal("new native actions need their own callback contracts")
	}
}
func newWeixinActionHarness(t *testing.T, _ string, lang core.Language, failure string) *imaction.Harness {
	t.Helper()
	var mu sync.Mutex
	var requests []sendMessageReq
	var bodies []string
	var actors, keys []string
	attempts := 0
	var firstBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/ilink/bot/sendmessage" {
			t.Error("unexpected action API route")
			http.Error(w, "not allowed", http.StatusForbidden)
			return
		}
		var req sendMessageReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		requests = append(requests, req)
		n := len(requests)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// The transport records the attempted body even when HTTP never reaches here.
		if n == 1 && failure != "transport" {
			switch failure {
			case "api":
				_, _ = fmt.Fprint(w, `{"ret":1234,"errmsg":"fixture rejection"}`)
				return
			case "http":
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
				return
			case "throttle":
				_, _ = fmt.Fprint(w, `{"ret":-2,"errmsg":"prepare failed"}`)
				return
			case "rate":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprint(w, `{"ret":-2,"errmsg":"prepare failed"}`)
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"ret":0}`)
	}))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Timeout: 3 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != target.Scheme || r.URL.Host != target.Host || r.Method != http.MethodPost || r.URL.Path != "/ilink/bot/sendmessage" {
			return nil, errors.New("action fixture refused non-loopback/unexpected request")
		}
		raw, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		defer func() { _ = raw.Close() }()
		var req sendMessageReq
		if err = json.NewDecoder(raw).Decode(&req); err != nil {
			return nil, err
		}
		if len(req.Msg.ItemList) != 1 || req.Msg.ItemList[0].TextItem == nil {
			return nil, errors.New("not a text fallback")
		}
		mu.Lock()
		attempts++
		n := attempts
		body := req.Msg.ItemList[0].TextItem.Text
		bodies = append(bodies, body)
		if n == 1 {
			firstBody = body
		}
		mu.Unlock()
		if n == 1 && failure == "transport" {
			return nil, errors.New("fixture transport failure")
		}
		return transport.RoundTrip(r)
	})}
	// No data-dir, filesystem, background poller, CDN or real provider collaborator.
	p := &Platform{api: newAPIClient(server.URL, "fixture-only", "", client), httpClient: client, tokens: map[string]string{}, typingTickets: map[string]typingTicketEntry{}}
	// The receive path still schedules its normal cache lookup; a valid cache keeps
	// typing-ticket refresh local and prevents unrelated background HTTP work.
	for _, actor := range []string{"owner", "viewer"} {
		p.typingTickets[actor] = typingTicketEntry{ticket: "fixture-ticket", fetchedAt: time.Now()}
	}
	a := &imaction.Agent{}
	e := imaction.Engine(t, p, a, lang)
	seq := int64(0)
	h := &imaction.Harness{Agent: a, MissingDropped: true, FailureReplies: 1}
	if failure != "" && failure != "throttle" {
		h.FailureReplies = 2
	}
	h.Dispatch = func(actor, command string) {
		seq++
		raw, err := json.Marshal(weixinMessage{FromUserID: actor, MessageID: seq, MessageType: messageTypeUser, ContextToken: "context-" + actor, ItemList: []messageItem{{Type: messageItemText, TextItem: &textItem{Text: command}}}})
		if err != nil {
			t.Fatal(err)
		}
		var inbound weixinMessage
		if err := json.Unmarshal(raw, &inbound); err != nil {
			t.Fatal(err)
		}
		p.dispatchInbound(context.Background(), &inbound, func(p core.Platform, msg *core.Message) {
			actors = append(actors, msg.UserID)
			keys = append(keys, msg.SessionKey)
			e.ReceiveMessage(p, msg)
		})
	}
	h.Bodies = func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), bodies...) }
	h.Check = func(t *testing.T, wantActors, wantReplies []string) {
		t.Helper()
		if len(actors) != len(wantActors) {
			t.Fatal("wrong received actor count")
		}
		for i, actor := range wantActors {
			if actors[i] != actor || keys[i] != "weixin:dm:"+actor {
				t.Fatalf("projection[%d]=%q/%q", i, actors[i], keys[i])
			}
		}
		mu.Lock()
		defer mu.Unlock()
		wireActors := wantReplies
		if failure == "transport" {
			wireActors = wireActors[1:]
		}
		if attempts != len(wantReplies) || len(requests) != len(wireActors) {
			t.Fatal("unexpected retry or missing HTTP request")
		}
		for i, actor := range wireActors {
			r := requests[i]
			if r.Msg.ToUserID != actor || r.Msg.ContextToken != "context-"+actor || r.Msg.MessageType != messageTypeBot || len(r.Msg.ItemList) != 1 {
				t.Fatal("wrong peer/context/text envelope")
			}
		}
		if failure != "" && failure != "throttle" {
			if len(bodies) < 2 || !strings.Contains(bodies[1], "消息发送不完整") || bodies[1] == firstBody {
				t.Fatal("failure notice replayed action confirmation")
			}
		}
	}
	return h
}

// ilink application-level throttling suppresses the generic failure notice.
func TestWeixinTextActionThrottleDoesNotReplay(t *testing.T) {
	h := newWeixinActionHarness(t, "direct", core.LangEnglish, "throttle")
	h.Dispatch("owner", "/model switch 2")
	h.Agent.Check(t, []string{"contract-model-b"})
	if len(h.Bodies()) != 1 {
		t.Fatal("throttled confirmation retried or emitted a notice")
	}
	h.Dispatch("owner", "/model")
	h.Agent.Check(t, []string{"contract-model-b"})
	if len(h.Bodies()) != 2 || !strings.Contains(h.Bodies()[1], "Current model: contract-model-b") {
		t.Fatal("throttle lost committed state")
	}
	h.Check(t, []string{"owner", "owner"}, []string{"owner", "owner"})
}
