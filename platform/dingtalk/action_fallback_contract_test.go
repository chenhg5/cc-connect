package dingtalk

import (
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

func TestDingTalkTextActionJourney(t *testing.T) {
	imaction.Run(t, []string{"direct", "group", "shared_group"}, newDingTalkActionHarness)
}
func TestDingTalkTextActionCapabilities(t *testing.T) {
	var p any = &Platform{}
	_, card := p.(core.CardSender)
	_, buttons := p.(core.InlineButtonSender)
	if card || buttons {
		t.Fatal("new native actions need their own callback contracts")
	}
}
func newDingTalkActionHarness(t *testing.T, scope string, lang core.Language, failure string) *imaction.Harness {
	t.Helper()
	type outbound struct {
		Type     string `json:"msgtype"`
		Markdown struct {
			Title string `json:"title"`
			Text  string `json:"text"`
		} `json:"markdown"`
	}
	var mu sync.Mutex
	var bodies, paths []string
	var actors, keys []string
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/session/") {
			t.Error("unexpected action API route")
			http.Error(w, "not allowed", http.StatusForbidden)
			return
		}
		var req outbound
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if req.Type != "markdown" || req.Markdown.Title == "" || req.Markdown.Text == "" {
			t.Error("invalid text-action markdown envelope")
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		n := len(paths)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 && failure != "transport" {
			switch failure {
			case "api":
				_, _ = fmt.Fprint(w, `{"errcode":400,"errmsg":"fixture rejection"}`)
				return
			case "http":
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
				return
			case "rate":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprint(w, `{"errcode":429}`)
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"errcode":0}`)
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
		if r.URL.Scheme != target.Scheme || r.URL.Host != target.Host || r.Method != http.MethodPost || (r.URL.Path != "/session/owner" && r.URL.Path != "/session/viewer" && r.URL.Path != "/session/missing") {
			return nil, errors.New("action fixture refused non-loopback/unexpected request")
		}
		raw, err := r.GetBody()
		if err != nil {
			return nil, err
		}
		defer func() { _ = raw.Close() }()
		var req outbound
		if err = json.NewDecoder(raw).Decode(&req); err != nil {
			return nil, err
		}
		mu.Lock()
		attempts++
		n := attempts
		bodies = append(bodies, req.Markdown.Text)
		mu.Unlock()
		if n == 1 && failure == "transport" {
			return nil, errors.New("fixture transport failure")
		}
		return transport.RoundTrip(r)
	})}
	previous := core.HTTPClient
	core.HTTPClient = client
	t.Cleanup(func() { core.HTTPClient = previous })
	p := &Platform{httpClient: client, shareSessionInChannel: scope == "shared_group"}
	a := &imaction.Agent{}
	e := imaction.Engine(t, p, a, lang)
	p.handler = func(p core.Platform, msg *core.Message) {
		actors = append(actors, msg.UserID)
		keys = append(keys, msg.SessionKey)
		e.ReceiveMessage(p, msg)
	}
	seq := 0
	h := &imaction.Harness{Agent: a, FailureReplies: 1}
	h.Dispatch = func(actor, command string) {
		seq++
		kind := "1"
		if scope != "direct" {
			kind = "2"
		}
		pathActor := actor
		if actor == "" {
			pathActor = "missing"
		}
		raw, err := json.Marshal(map[string]any{"msgId": fmt.Sprintf("fixture-%d", seq), "msgtype": "text", "senderStaffId": actor, "senderNick": "Fixture", "conversationType": kind, "conversationId": "conversation-fixture", "sessionWebhook": server.URL + "/session/" + pathActor, "text": map[string]string{"content": command}})
		if err != nil {
			t.Fatal(err)
		}
		p.onRawMessage(string(raw))
	}
	h.Bodies = func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), bodies...) }
	h.Check = func(t *testing.T, wantActors, wantReplies []string) {
		t.Helper()
		if len(actors) != len(wantActors) {
			t.Fatal("wrong received actor count")
		}
		kind := "d"
		if scope != "direct" {
			kind = "g"
		}
		for i, actor := range wantActors {
			key := "dingtalk:" + kind + ":conversation-fixture"
			if scope != "shared_group" {
				key += ":" + actor
			}
			if actors[i] != actor || keys[i] != key {
				t.Fatalf("projection[%d]=%q/%q want actor=%q key=%q", i, actors[i], keys[i], actor, key)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		wireActors := wantReplies
		if failure == "transport" {
			wireActors = wireActors[1:]
		}
		if attempts != len(wantReplies) || len(paths) != len(wireActors) {
			t.Fatal("unexpected retry or missing HTTP request")
		}
		for i, actor := range wireActors {
			if actor == "" {
				actor = "missing"
			}
			if paths[i] != "/session/"+actor {
				t.Fatal("response used another actor's webhook")
			}
		}
	}
	return h
}
