package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestServiceURLCredentialsRejected(t *testing.T) {
	checks := map[string]func(*http.Request) bool{
		"webhook":    NewWebhookServer(0, "secret", "").authenticate,
		"management": NewManagementServer(0, "secret", nil).authenticate,
		"bridge":     NewBridgeServer(0, "secret", "", nil).authenticate,
	}
	for name, authenticate := range checks {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/?token=secret", nil)
			if authenticate(request) {
				t.Fatal("credentials in URLs must be refused")
			}
			request.Header.Set("Authorization", "Bearer secret")
			if authenticate(request) {
				t.Fatal("a valid header must not make a credential-bearing URL acceptable")
			}
			request.URL.RawQuery = ""
			if !authenticate(request) {
				t.Fatal("valid credentials in a header must continue to work")
			}
		})
	}
}

func TestBridgeURLCredentialsRejectedWithValidTicket(t *testing.T) {
	bridge := NewBridgeServer(0, "secret", "/bridge/ws", nil)
	ticket, err := bridge.issueWebTicket()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(bridge.handleWS))
	defer server.Close()

	base := "ws" + strings.TrimPrefix(server.URL, "http")
	socket, response, err := websocket.DefaultDialer.Dial(base+"?token=secret&ticket="+ticket, nil)
	if err == nil {
		_ = socket.Close()
		t.Fatal("URL token must be rejected even with a valid ticket")
	}
	if response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("response=%v error=%v", response, err)
	}

	socket, _, err = websocket.DefaultDialer.Dial(base+"?ticket="+ticket, nil)
	if err != nil {
		t.Fatalf("rejected URL credential must not consume valid ticket: %v", err)
	}
	_ = socket.Close()
}

func TestBridgeBrowserCredentialsUseSubprotocol(t *testing.T) {
	_, address := startTestBridge(t, "secret")
	dialer := websocket.Dialer{Subprotocols: []string{"cc-connect", "cc-connect-token.c2VjcmV0"}}
	connection, _, err := dialer.Dial(address, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	if connection.Subprotocol() != "cc-connect" {
		t.Fatalf("credential must not be echoed: %q", connection.Subprotocol())
	}
	register(t, connection, "browser", []string{"text"})
}

func TestBridgeBoundsConnectionsBeforeRegistration(t *testing.T) {
	bridge, address := startTestBridge(t, "secret")
	headers := http.Header{"Authorization": {"Bearer secret"}}
	for i := 0; i < 16; i++ {
		connection, _, err := websocket.DefaultDialer.Dial(address, headers)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = connection.Close() }()
	}
	connection, response, err := websocket.DefaultDialer.Dial(address, headers)
	if err == nil {
		_ = connection.Close()
		t.Fatal("seventeenth connection accepted")
	}
	if response == nil || response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("response=%v error=%v", response, err)
	}
	bridge.Stop()
	{
		// Stop closes pending registration sockets as well as registered adapters.
		deadline := time.Now().Add(time.Second)
		for bridge.activeConnections.Load() != 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if bridge.activeConnections.Load() != 0 {
			t.Fatal("pending registration sockets survived Stop")
		}
	}
}

func TestBridgeTrafficBudget(t *testing.T) {
	now := time.Now()
	budget := bridgeBudget{since: now}
	if !budget.take(64<<20, now) || budget.take(1, now) {
		t.Fatal("byte limit not enforced")
	}
	if !budget.take(1, now.Add(time.Minute)) {
		t.Fatal("budget did not reset")
	}
	budget = bridgeBudget{since: now}
	for i := 0; i < 600; i++ {
		if !budget.take(0, now) {
			t.Fatalf("message %d rejected", i)
		}
	}
	if budget.take(0, now) {
		t.Fatal("message limit not enforced")
	}
}

func TestInsecureBridgeRejectsRemoteRequestsEvenWhenProxied(t *testing.T) {
	bridge := NewBridgeServerInsecure(0, "", "", nil)
	request := httptest.NewRequest(http.MethodGet, "/bridge/ws", nil)
	request.RemoteAddr = "10.1.2.3:1234"
	request.Header.Set("X-Forwarded-For", "127.0.0.1")
	if bridge.authenticate(request) {
		t.Fatal("private management proxy must not expose an insecure bridge")
	}
	request.RemoteAddr = "127.0.0.1:1234"
	if !bridge.authenticate(request) {
		t.Fatal("explicit local development must still work")
	}
}

func TestBridgeStopRejectsNewSockets(t *testing.T) {
	bridge := NewBridgeServer(0, "secret", "", nil)
	bridge.Stop()
	server := httptest.NewServer(http.HandlerFunc(bridge.handleWS))
	defer server.Close()
	address := "ws" + server.URL[len("http"):]
	socket, response, err := websocket.DefaultDialer.Dial(address, http.Header{"Authorization": {"Bearer secret"}})
	if err == nil {
		_ = socket.Close()
		t.Fatal("stopped bridge accepted a new socket")
	}
	if response == nil || response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("response=%v error=%v", response, err)
	}
}

func TestServiceURLCredentialsWarnOnceAndNoSecretLeak(t *testing.T) {
	const sentinel = "super-secret-value"
	buf, restore := captureSlog(t)
	defer restore()

	ws := NewWebhookServer(0, "secret", "/hook")
	mgmt := NewManagementServer(0, "secret", nil)
	bridge := NewBridgeServer(0, "secret", "/bridge/ws", nil)

	cases := []struct {
		name          string
		handler       http.Handler
		method        string
		target        string
		wantPath      string
		wantMsgPrefix string
	}{
		{
			name:          "webhook",
			handler:       http.HandlerFunc(ws.handleHook),
			method:        http.MethodPost,
			target:        "/hook?token=" + sentinel,
			wantPath:      "/hook",
			wantMsgPrefix: "webhook: rejected request using URL credentials",
		},
		{
			name:          "management",
			handler:       mgmt.wrap(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
			method:        http.MethodGet,
			target:        "/api/v1/status?token=" + sentinel,
			wantPath:      "/api/v1/status",
			wantMsgPrefix: "management: rejected request using URL credentials",
		},
		{
			name:          "bridge",
			handler:       http.HandlerFunc(bridge.handleWS),
			method:        http.MethodGet,
			target:        "/bridge/ws?token=" + sentinel,
			wantPath:      "/bridge/ws",
			wantMsgPrefix: "bridge: rejected request using URL credentials",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var wg sync.WaitGroup
			for i := 0; i < 4; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					req := httptest.NewRequest(tc.method, tc.target, nil)
					rec := httptest.NewRecorder()
					tc.handler.ServeHTTP(rec, req)
					if rec.Code != http.StatusUnauthorized {
						t.Errorf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
					}
				}()
			}
			wg.Wait()

			// Also verify userinfo rejection on the same server does not emit a second warning.
			userReq := httptest.NewRequest(tc.method, "https://user:"+sentinel+"@example.com"+tc.wantPath, nil)
			userRec := httptest.NewRecorder()
			tc.handler.ServeHTTP(userRec, userReq)
			if userRec.Code != http.StatusUnauthorized {
				t.Fatalf("userinfo status = %d, want %d", userRec.Code, http.StatusUnauthorized)
			}

			rawLogs := buf.String()
			if strings.Contains(rawLogs, sentinel) {
				t.Fatalf("secret leaked into logs: %s", rawLogs)
			}

			var matches int
			for _, line := range strings.Split(strings.TrimSpace(rawLogs), "\n") {
				if line == "" {
					continue
				}
				var rec struct {
					Level string `json:"level"`
					Msg   string `json:"msg"`
					Path  string `json:"path"`
				}
				if err := json.Unmarshal([]byte(line), &rec); err != nil {
					t.Fatalf("invalid json log line %q: %v", line, err)
				}
				if strings.HasPrefix(rec.Msg, tc.wantMsgPrefix) {
					matches++
					if rec.Level != "WARN" {
						t.Errorf("level = %q, want WARN", rec.Level)
					}
					if rec.Path != tc.wantPath {
						t.Errorf("path = %q, want %q", rec.Path, tc.wantPath)
					}
				}
			}
			if matches != 1 {
				t.Fatalf("warning count for %s = %d, want 1; logs:\n%s", tc.name, matches, rawLogs)
			}
		})
	}

	// Verify Bridge REST authHTTP shares urlTokenRejectWarnOnce with handleWS.
	restReq := httptest.NewRequest(http.MethodGet, "/bridge/sessions?token="+sentinel, nil)
	restRec := httptest.NewRecorder()
	bridge.authHTTP(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })(restRec, restReq)
	if restRec.Code != http.StatusUnauthorized {
		t.Fatalf("bridge REST status = %d, want %d", restRec.Code, http.StatusUnauthorized)
	}
	if strings.Contains(buf.String(), sentinel) {
		t.Fatalf("secret leaked into logs after REST check: %s", buf.String())
	}
	var bridgeWarnCount int
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec struct {
			Msg string `json:"msg"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err == nil && strings.HasPrefix(rec.Msg, "bridge: rejected request using URL credentials") {
			bridgeWarnCount++
		}
	}
	if bridgeWarnCount != 1 {
		t.Fatalf("bridge warning count across WS+REST = %d, want 1", bridgeWarnCount)
	}
}
