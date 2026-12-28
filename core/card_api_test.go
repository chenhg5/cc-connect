package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type rawCardCall struct {
	replyCtx  any
	messageID string
	card      string
	uuid      string
}

// stubRawCardPlatform sends and patches native cards.
type stubRawCardPlatform struct {
	stubPlatformEngine
	cardMu  sync.Mutex
	sends   []rawCardCall
	updates []rawCardCall
	noID    bool // SendRawCard succeeds without reporting a message id
}

func (p *stubRawCardPlatform) SendRawCard(_ context.Context, replyCtx any, card json.RawMessage, uuid string) (string, error) {
	p.cardMu.Lock()
	defer p.cardMu.Unlock()
	p.sends = append(p.sends, rawCardCall{replyCtx: replyCtx, card: string(card), uuid: uuid})
	if p.noID {
		return "", nil
	}
	return "om_card_1", nil
}

func (p *stubRawCardPlatform) UpdateRawCard(_ context.Context, messageID string, card json.RawMessage) error {
	p.cardMu.Lock()
	defer p.cardMu.Unlock()
	p.updates = append(p.updates, rawCardCall{messageID: messageID, card: string(card)})
	return nil
}

func postJSON(t *testing.T, handler http.HandlerFunc, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	return rec
}

const testCard = `{"schema":"2.0","header":{"title":{"tag":"plain_text","content":"Receipt"}},"body":{"elements":[]}}`

// A card goes out as it is and the answer names its message.
func TestHandleSend_CardReturnsMessageID(t *testing.T) {
	p := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.interactiveStates["feishu:oc_p2p:ou_owner"] = &interactiveState{platform: p, replyCtx: "reply-ctx"}
	api := &APIServer{engines: map[string]*Engine{"test": e}}

	rec := postJSON(t, api.handleSend, "/send", `{"session_key":"feishu:oc_p2p:ou_owner","card":`+testCard+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp["message_id"] != "om_card_1" || resp["status"] != "ok" {
		t.Fatalf("response = %s (%v)", rec.Body.String(), err)
	}
	if len(p.sends) != 1 || p.sends[0].replyCtx != "reply-ctx" || p.sends[0].uuid != "" {
		t.Fatalf("sends = %+v", p.sends)
	}
	var sent, want any
	_ = json.Unmarshal([]byte(p.sends[0].card), &sent)
	_ = json.Unmarshal([]byte(testCard), &want)
	if !jsonEqual(sent, want) {
		t.Fatalf("card changed on the way: %s", p.sends[0].card)
	}
	if got := p.getSent(); len(got) != 0 {
		t.Fatalf("a card send also sent text %q", got)
	}
}

// A card's optional uuid reaches the platform unchanged, so a retried send
// with the same uuid is deduplicated there.
func TestHandleSend_CardCarriesUUID(t *testing.T) {
	p := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.interactiveStates["feishu:oc_p2p:ou_owner"] = &interactiveState{platform: p, replyCtx: "reply-ctx"}
	api := &APIServer{engines: map[string]*Engine{"test": e}}
	uuid := "asst-" + strings.Repeat("a", 40)
	rec := postJSON(t, api.handleSend, "/send", `{"session_key":"feishu:oc_p2p:ou_owner","uuid":"`+uuid+`","card":`+testCard+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(p.sends) != 1 || p.sends[0].uuid != uuid {
		t.Fatalf("sends = %+v", p.sends)
	}
}

// A session that has gone idle is still reachable by its key.
func TestHandleSend_CardToIdleSession(t *testing.T) {
	p := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	reconstructing := &stubCardReconstructPlatform{stubRawCardPlatform: p}
	e := NewEngine("test", &stubAgent{}, []Platform{reconstructing}, "", LangEnglish)
	defer e.cancel()
	api := &APIServer{engines: map[string]*Engine{"test": e}}
	rec := postJSON(t, api.handleSend, "/send", `{"session_key":"feishu:oc_p2p:ou_owner","card":`+testCard+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(p.sends) != 1 || p.sends[0].replyCtx != "rebuilt:feishu:oc_p2p:ou_owner" {
		t.Fatalf("sends = %+v", p.sends)
	}
}

type stubCardReconstructPlatform struct {
	*stubRawCardPlatform
}

func (p *stubCardReconstructPlatform) ReconstructReplyCtx(sessionKey string) (any, error) {
	return "rebuilt:" + sessionKey, nil
}

func TestHandleSend_CardRejections(t *testing.T) {
	cards := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	plain := &stubPlatformEngine{n: "slack"}
	e := NewEngine("test", &stubAgent{}, []Platform{cards, plain}, "", LangEnglish)
	defer e.cancel()
	e.interactiveStates["feishu:oc:ou"] = &interactiveState{platform: cards, replyCtx: "c"}
	e.interactiveStates["slack:C1:U1"] = &interactiveState{platform: plain, replyCtx: "s"}
	api := &APIServer{engines: map[string]*Engine{"test": e}}

	for name, tc := range map[string]struct {
		body string
		code int
	}{
		"not an object":         {`{"session_key":"feishu:oc:ou","card":"hello"}`, http.StatusBadRequest},
		"with a message":        {`{"session_key":"feishu:oc:ou","card":` + testCard + `,"message":"hi"}`, http.StatusBadRequest},
		"platform without card": {`{"session_key":"slack:C1:U1","card":` + testCard + `}`, http.StatusNotImplemented},
		"uuid over 50":          {`{"session_key":"feishu:oc:ou","uuid":"` + strings.Repeat("u", 51) + `","card":` + testCard + `}`, http.StatusBadRequest},
		"uuid of 51 runes":      {`{"session_key":"feishu:oc:ou","uuid":"` + strings.Repeat("键", 51) + `","card":` + testCard + `}`, http.StatusBadRequest},
		"uuid without card":     {`{"session_key":"feishu:oc:ou","uuid":"asst-1","message":"hi"}`, http.StatusBadRequest},
		"with at_users":         {`{"session_key":"feishu:oc:ou","card":` + testCard + `,"at_users":["u1"]}`, http.StatusBadRequest},
		"with at_all":           {`{"session_key":"feishu:oc:ou","card":` + testCard + `,"at_all":true}`, http.StatusBadRequest},
		"with work_dir":         {`{"session_key":"feishu:oc:ou","card":` + testCard + `,"work_dir":"/repo"}`, http.StatusBadRequest},
		"with cwd":              {`{"session_key":"feishu:oc:ou","card":` + testCard + `,"cwd":"/repo"}`, http.StatusBadRequest},
		"card over the limit":   {`{"session_key":"feishu:oc:ou","card":{"t":"` + strings.Repeat("x", MaxCardBytes) + `"}}`, http.StatusRequestEntityTooLarge},
	} {
		if rec := postJSON(t, api.handleSend, "/send", tc.body); rec.Code != tc.code {
			t.Errorf("%s: status = %d, want %d, body=%s", name, rec.Code, tc.code, rec.Body.String())
		}
	}
	if len(cards.sends) != 0 || len(plain.getSent()) != 0 {
		t.Fatalf("rejected requests sent something: cards=%+v text=%q", cards.sends, plain.getSent())
	}
}

// A plain text send keeps its old answer.
func TestHandleSend_TextKeepsStatusOK(t *testing.T) {
	p := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.interactiveStates["feishu:oc:ou"] = &interactiveState{platform: p, replyCtx: "c"}
	api := &APIServer{engines: map[string]*Engine{"test": e}}
	rec := postJSON(t, api.handleSend, "/send", `{"session_key":"feishu:oc:ou","message":"hi"}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"status":"ok"}` {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestHandleCardsUpdate(t *testing.T) {
	cards := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{cards}, "", LangEnglish)
	defer e.cancel()
	api := &APIServer{engines: map[string]*Engine{"test": e}}

	rec := postJSON(t, api.handleCardsUpdate, "/cards/update", `{"project":"test","message_id":"om_card_1","card":`+testCard+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(cards.updates) != 1 || cards.updates[0].messageID != "om_card_1" || !strings.Contains(cards.updates[0].card, `"Receipt"`) {
		t.Fatalf("updates = %+v", cards.updates)
	}

	for name, tc := range map[string]struct {
		body string
		code int
	}{
		"missing message id": {`{"card":` + testCard + `}`, http.StatusBadRequest},
		"missing card":       {`{"message_id":"om_1"}`, http.StatusBadRequest},
		"card not an object": {`{"message_id":"om_1","card":[1]}`, http.StatusBadRequest},
		"unknown project":    {`{"project":"nope","message_id":"om_1","card":` + testCard + `}`, http.StatusNotFound},
	} {
		if rec := postJSON(t, api.handleCardsUpdate, "/cards/update", tc.body); rec.Code != tc.code {
			t.Errorf("%s: status = %d, want %d, body=%s", name, rec.Code, tc.code, rec.Body.String())
		}
	}
	if rec := httptest.NewRecorder(); true {
		api.handleCardsUpdate(rec, httptest.NewRequest(http.MethodGet, "/cards/update", bytes.NewReader(nil)))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET: status = %d", rec.Code)
		}
	}

	plainEngine := NewEngine("plain", &stubAgent{}, []Platform{&stubPlatformEngine{n: "slack"}}, "", LangEnglish)
	defer plainEngine.cancel()
	plainAPI := &APIServer{engines: map[string]*Engine{"plain": plainEngine}}
	if rec := postJSON(t, plainAPI.handleCardsUpdate, "/cards/update", `{"message_id":"om_1","card":`+testCard+`}`); rec.Code != http.StatusNotImplemented {
		t.Errorf("platform without cards: status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// cardPlatformForSessionKey resolves a plain key by its first segment and a
// workspace-prefixed key (multi-workspace mode) by the ":name:" it contains.
func TestCardPlatformForSessionKey(t *testing.T) {
	feishu := &stubPlatformEngine{n: "feishu"}
	slack := &stubPlatformEngine{n: "slack"}
	e := NewEngine("test", &stubAgent{}, []Platform{feishu, slack}, "", LangEnglish)
	defer e.cancel()
	for _, tc := range []struct {
		key, platform, stripped string
	}{
		{"feishu:oc_1:u_1", "feishu", "feishu:oc_1:u_1"},
		{"slack:C1:U1", "slack", "slack:C1:U1"},
		{"/root/work:feishu:oc_1:u_1", "feishu", "feishu:oc_1:u_1"},
		{`C:\work:slack:C1:U1`, "slack", "slack:C1:U1"},
		{"telegram:1:2", "", "telegram:1:2"},
		{"", "", ""},
	} {
		p, stripped := e.cardPlatformForSessionKey(tc.key)
		got := ""
		if p != nil {
			got = p.Name()
		}
		if got != tc.platform || stripped != tc.stripped {
			t.Errorf("cardPlatformForSessionKey(%q) = (%q, %q), want (%q, %q)", tc.key, got, stripped, tc.platform, tc.stripped)
		}
	}
}

// A workspace-prefixed session key that /send accepts for a card also picks
// the platform for /cards/update.
func TestCards_WorkspacePrefixedSessionKeyOnBothEndpoints(t *testing.T) {
	p := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	reconstructing := &stubCardReconstructPlatform{stubRawCardPlatform: p}
	plain := &stubPlatformEngine{n: "slack"}
	e := NewEngine("test", &stubAgent{}, []Platform{plain, reconstructing}, "", LangEnglish)
	defer e.cancel()
	api := &APIServer{engines: map[string]*Engine{"test": e}}
	const key = "/root/work:feishu:oc_1:u_1"

	rec := postJSON(t, api.handleSend, "/send", `{"session_key":"`+key+`","card":`+testCard+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("send: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(p.sends) != 1 || p.sends[0].replyCtx != "rebuilt:feishu:oc_1:u_1" {
		t.Fatalf("sends = %+v", p.sends)
	}
	rec = postJSON(t, api.handleCardsUpdate, "/cards/update", `{"session_key":"`+key+`","message_id":"om_card_1","card":`+testCard+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if len(p.updates) != 1 || p.updates[0].messageID != "om_card_1" {
		t.Fatalf("updates = %+v", p.updates)
	}

	// A key that names no platform is a 400 on update, not a guess.
	rec = postJSON(t, api.handleCardsUpdate, "/cards/update", `{"session_key":"/root/work:telegram:1:2","message_id":"om_card_1","card":`+testCard+`}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown platform: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if want := `no platform found for session key "/root/work:telegram:1:2"`; !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("unknown platform: body=%q, want it to contain %q", rec.Body.String(), want)
	}
	if len(p.updates) != 1 {
		t.Fatalf("an unresolvable key updated a card: %+v", p.updates)
	}
}

// Several card platforms: a session key picks one by name; platforms that
// share a name cannot be told apart, and the error says so.
func TestUpdateCard_SeveralCardPlatforms(t *testing.T) {
	feishu := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	lark := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "lark"}}
	e := NewEngine("test", &stubAgent{}, []Platform{feishu, lark}, "", LangEnglish)
	defer e.cancel()

	if err := e.UpdateCard("", "om_1", json.RawMessage(testCard)); err == nil || !strings.Contains(err.Error(), "pass session_key") {
		t.Fatalf("no session key: err = %v", err)
	}
	if err := e.UpdateCard("/root/work:lark:oc_1:u_1", "om_1", json.RawMessage(testCard)); err != nil {
		t.Fatalf("lark key: %v", err)
	}
	if len(lark.updates) != 1 || len(feishu.updates) != 0 {
		t.Fatalf("updates: lark=%+v feishu=%+v", lark.updates, feishu.updates)
	}

	twin := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e2 := NewEngine("twins", &stubAgent{}, []Platform{feishu, twin}, "", LangEnglish)
	defer e2.cancel()
	err := e2.UpdateCard("feishu:oc_1:u_1", "om_1", json.RawMessage(testCard))
	if err == nil || strings.Contains(err.Error(), "pass session_key") || !strings.Contains(err.Error(), `named "feishu"`) {
		t.Fatalf("same-name platforms: err = %v", err)
	}
	if rec := httptest.NewRecorder(); true {
		http.Error(rec, err.Error(), cardErrorStatus(err))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("same-name platforms: status = %d", rec.Code)
		}
	}
	if len(feishu.updates) != 0 || len(twin.updates) != 0 {
		t.Fatalf("an ambiguous update reached a platform: %+v %+v", feishu.updates, twin.updates)
	}
}

// A card update waits for the outgoing rate limiter like a send does.
func TestUpdateCard_WaitsForOutgoingRateLimit(t *testing.T) {
	cards := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{cards}, "", LangEnglish)
	e.SetOutgoingRateLimitCfg(OutgoingRateLimitCfg{MaxPerSecond: 0.001, Burst: 1}, nil)
	if err := e.UpdateCard("", "om_1", json.RawMessage(testCard)); err != nil {
		t.Fatalf("first update: %v", err)
	}
	// The bucket is empty now; with the engine stopped the wait gives up
	// instead of reaching the platform.
	e.cancel()
	if err := e.UpdateCard("", "om_1", json.RawMessage(testCard)); err == nil {
		t.Fatal("second update: expected the rate-limit wait to fail on a stopped engine")
	}
	if len(cards.updates) != 1 {
		t.Fatalf("updates = %d, want 1 (the throttled update must not reach the platform)", len(cards.updates))
	}
}

// /send and /cards/update accept the same card sizes: a card of
// MaxCardBytes goes through both, a larger one is 413 on both, and so is an
// oversized /cards/update body.
func TestCardEndpoints_ShareCardSizeLimit(t *testing.T) {
	cards := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{cards}, "", LangEnglish)
	defer e.cancel()
	e.interactiveStates["feishu:oc:ou"] = &interactiveState{platform: cards, replyCtx: "c"}
	api := &APIServer{engines: map[string]*Engine{"test": e}}
	cardOfSize := func(n int) string {
		const frame = `{"t":""}`
		return `{"t":"` + strings.Repeat("x", n-len(frame)) + `"}`
	}
	for _, tc := range []struct {
		size int
		code int
	}{{MaxCardBytes, http.StatusOK}, {MaxCardBytes + 1, http.StatusRequestEntityTooLarge}} {
		card := cardOfSize(tc.size)
		if rec := postJSON(t, api.handleSend, "/send", `{"session_key":"feishu:oc:ou","card":`+card+`}`); rec.Code != tc.code {
			t.Errorf("send %d bytes: status = %d, want %d, body=%.200s", tc.size, rec.Code, tc.code, rec.Body.String())
		}
		if rec := postJSON(t, api.handleCardsUpdate, "/cards/update", `{"message_id":"om_1","card":`+card+`}`); rec.Code != tc.code {
			t.Errorf("update %d bytes: status = %d, want %d, body=%.200s", tc.size, rec.Code, tc.code, rec.Body.String())
		}
	}
	padded := `{"message_id":"om_1","pad":"` + strings.Repeat("x", cardUpdateBodyLimit) + `","card":{}}`
	if rec := postJSON(t, api.handleCardsUpdate, "/cards/update", padded); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized update body: status = %d, body=%.200s", rec.Code, rec.Body.String())
	}
	if len(cards.sends) != 1 || len(cards.updates) != 1 {
		t.Fatalf("sends = %d, updates = %d, want 1 each", len(cards.sends), len(cards.updates))
	}
}

// A card the platform accepted without reporting a message id is answered
// 200 with status "sent_without_id", not "ok" with an empty id.
func TestHandleSend_CardSentWithoutMessageID(t *testing.T) {
	p := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}, noID: true}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.interactiveStates["feishu:oc:ou"] = &interactiveState{platform: p, replyCtx: "c"}
	api := &APIServer{engines: map[string]*Engine{"test": e}}
	rec := postJSON(t, api.handleSend, "/send", `{"session_key":"feishu:oc:ou","card":`+testCard+`}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp["status"] != CardSendStatusNoID || resp["message_id"] != "" {
		t.Fatalf("response = %s (%v)", rec.Body.String(), err)
	}
	if len(p.sends) != 1 {
		t.Fatalf("sends = %+v", p.sends)
	}
}

// A uuid stays bound to the session and card it was first sent with for
// the platform's window: the same card again (a retry, whitespace aside)
// reaches the platform, which deduplicates it; a different card or session
// is refused with 409 instead of being answered "ok" while the chat keeps
// the first card. After the window the uuid is free again.
func TestHandleSend_CardUUIDBoundToFirstCard(t *testing.T) {
	p := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.interactiveStates["feishu:oc:ou"] = &interactiveState{platform: p, replyCtx: "c"}
	e.interactiveStates["feishu:oc2:ou"] = &interactiveState{platform: p, replyCtx: "c2"}
	now := time.Unix(1_800_000_000, 0)
	e.cardUUIDs.now = func() time.Time { return now }
	api := &APIServer{engines: map[string]*Engine{"test": e}}
	const otherCard = `{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"done"}]}}`
	send := func(session, card string) int {
		return postJSON(t, api.handleSend, "/send", `{"session_key":"`+session+`","uuid":"build-1","card":`+card+`}`).Code
	}

	if code := send("feishu:oc:ou", testCard); code != http.StatusOK {
		t.Fatalf("first send: status = %d", code)
	}
	if code := send("feishu:oc:ou", "\n  "+strings.ReplaceAll(testCard, ",", ", ")); code != http.StatusOK {
		t.Fatalf("retry of the same card: status = %d", code)
	}
	if code := send("feishu:oc:ou", otherCard); code != http.StatusConflict {
		t.Fatalf("same uuid, different card: status = %d, want 409", code)
	}
	if code := send("feishu:oc2:ou", testCard); code != http.StatusConflict {
		t.Fatalf("same uuid, different session: status = %d, want 409", code)
	}
	if len(p.sends) != 2 {
		t.Fatalf("platform sends = %d, want 2 (the refused ones must not reach it)", len(p.sends))
	}
	now = now.Add(cardUUIDWindow)
	if code := send("feishu:oc:ou", otherCard); code != http.StatusOK {
		t.Fatalf("after the window: status = %d", code)
	}
}

// A send that fails before reaching the platform (the engine is stopping,
// so the outgoing rate limiter gives up) does not keep its uuid: a
// corrected card can use it right away. A send that reached the platform
// keeps it.
func TestHandleSend_CardUUIDFreedWhenSendNeverReachedPlatform(t *testing.T) {
	p := &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	defer e.cancel()
	e.interactiveStates["feishu:oc:ou"] = &interactiveState{platform: p, replyCtx: "c"}
	api := &APIServer{engines: map[string]*Engine{"test": e}}
	const otherCard = `{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"fixed"}]}}`
	send := func(card string) *httptest.ResponseRecorder {
		return postJSON(t, api.handleSend, "/send", `{"session_key":"feishu:oc:ou","uuid":"build-1","card":`+card+`}`)
	}

	// Drain the only token, then stop the engine's context: the next send
	// waits for a token and gives up without reaching the platform.
	e.SetOutgoingRateLimitCfg(OutgoingRateLimitCfg{MaxPerSecond: 0.001, Burst: 1}, nil)
	if err := e.outgoingRL.Wait(context.Background(), "feishu"); err != nil {
		t.Fatal(err)
	}
	liveCtx := e.ctx
	stopped, stop := context.WithCancel(context.Background())
	stop()
	e.ctx = stopped
	if rec := send(testCard); rec.Code == http.StatusOK || len(p.sends) != 0 {
		t.Fatalf("send while stopping: status = %d, platform sends = %d; want a failure that never reached the platform", rec.Code, len(p.sends))
	}
	e.ctx = liveCtx
	e.outgoingRL = nil

	if rec := send(otherCard); rec.Code != http.StatusOK {
		t.Fatalf("corrected card with the unused uuid: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec := send(testCard); rec.Code != http.StatusConflict {
		t.Fatalf("first card again after the corrected one was sent: status = %d, want 409", rec.Code)
	}
	if len(p.sends) != 1 {
		t.Fatalf("platform sends = %d, want 1", len(p.sends))
	}
}

// settle keeps a uuid while another send of the same card holds it or once
// any send went to the platform, and drops it otherwise.
func TestCardUUIDGuard_Settle(t *testing.T) {
	var g cardUUIDGuard
	a := cardDigest("s", json.RawMessage(`{"n":1}`))
	b := cardDigest("s", json.RawMessage(`{"n":2}`))
	mustClaim := func(d [32]byte) {
		t.Helper()
		if err := g.claim("k", d); err != nil {
			t.Fatal(err)
		}
	}

	mustClaim(a)
	g.settle("k", a, false)
	mustClaim(b) // unused uuid: free again
	g.settle("k", b, false)

	mustClaim(a)
	mustClaim(a) // a concurrent retry of the same card
	g.settle("k", a, false)
	if g.claim("k", b) == nil {
		t.Fatal("uuid freed while another send of the same card still held it")
	}
	g.settle("k", a, true)
	if g.claim("k", b) == nil {
		t.Fatal("uuid freed after a send reached the platform")
	}

	mustClaim(a)
	g.settle("k", a, false) // a later send that never reached the platform
	if g.claim("k", b) == nil {
		t.Fatal("uuid freed by a failed send after an earlier one reached the platform")
	}
}

// Concurrent sends that reuse one uuid for different cards: exactly one is
// let through.
func TestCardUUIDGuard_ConcurrentClaims(t *testing.T) {
	var g cardUUIDGuard
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if g.claim("k", cardDigest("s", json.RawMessage(`{"n":`+strconv.Itoa(i)+`}`))) == nil {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d of 8 different cards claimed one uuid, want 1", won)
	}
}

// The guard stays bounded: a full table drops expired uuids, else the
// oldest one.
func TestCardUUIDGuard_Bounded(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	g := cardUUIDGuard{now: func() time.Time { return now }}
	digest := cardDigest("s", json.RawMessage(`{}`))
	for i := 0; i < maxCardUUIDs; i++ {
		if err := g.claim("k"+strconv.Itoa(i), digest); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Millisecond)
	}
	if err := g.claim("new", digest); err != nil || len(g.entries) != maxCardUUIDs {
		t.Fatalf("claim on a full table: err=%v entries=%d", err, len(g.entries))
	}
	if _, ok := g.entries["k0"]; ok {
		t.Fatal("the oldest uuid was not evicted")
	}
	now = now.Add(cardUUIDWindow)
	if err := g.claim("later", digest); err != nil || len(g.entries) != 1 {
		t.Fatalf("expired uuids were not dropped: err=%v entries=%d", err, len(g.entries))
	}
}

// /send and /cards/update pick the project the same way.
func TestCardEndpoints_ResolveProjectAlike(t *testing.T) {
	newEngine := func(name string) *Engine {
		e := NewEngine(name, &stubAgent{}, []Platform{&stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}}, "", LangEnglish)
		t.Cleanup(e.cancel)
		return e
	}
	api := &APIServer{engines: map[string]*Engine{"a": newEngine("a"), "b": newEngine("b")}}
	for name, tc := range map[string]struct {
		project string
		code    int
	}{
		"no project, two configured": {"", http.StatusBadRequest},
		"unknown project":            {`"project":"nope",`, http.StatusNotFound},
	} {
		cardBody := `{` + tc.project + `"session_key":"feishu:oc:ou","card":` + testCard + `,"message_id":"om_1"}`
		for _, c := range []struct {
			what    string
			handler http.HandlerFunc
			path    string
			body    string
		}{
			{"send text", api.handleSend, "/send", `{` + tc.project + `"session_key":"feishu:oc:ou","message":"hi"}`},
			{"send card", api.handleSend, "/send", cardBody},
			{"update card", api.handleCardsUpdate, "/cards/update", cardBody},
		} {
			if rec := postJSON(t, c.handler, c.path, c.body); rec.Code != tc.code {
				t.Errorf("%s, %s: status = %d, want %d, body=%s", name, c.what, rec.Code, tc.code, rec.Body.String())
			}
		}
	}
}

// Updating a card does not reconstruct reply context, but its configured
// platform selection must agree with an idle send for the same key.
func TestCards_IdleSendAndUpdatePlatformSelectionParity(t *testing.T) {
	feishu := &stubCardReconstructPlatform{stubRawCardPlatform: &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "feishu"}}}
	other := &stubCardReconstructPlatform{stubRawCardPlatform: &stubRawCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "other"}}}
	e := NewEngine("test", &stubAgent{}, []Platform{other, feishu}, "", LangEnglish)
	defer e.cancel()
	for _, key := range []string{"feishu:oc_1:ou_1", "/work/tree:feishu:oc_1:ou_1", `C:\work:other:c1:u1`, "/work/tree:unknown:c1:u1"} {
		t.Run(key, func(t *testing.T) {
			updatePlatform, stripped := e.cardPlatformForSessionKey(key)
			_, sendPlatform, context, err := e.resolveOutboundSessionTarget(key, false)
			if updatePlatform == nil {
				if err == nil || sendPlatform != nil {
					t.Fatalf("send accepted a key rejected by update: platform=%v err=%v", sendPlatform, err)
				}
				return
			}
			if err != nil || sendPlatform != updatePlatform || context != "rebuilt:"+stripped {
				t.Fatalf("resolver mismatch: update=%v send=%v reply context=%v error=%v", updatePlatform, sendPlatform, context, err)
			}
		})
	}
}
