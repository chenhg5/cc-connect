package main

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/config"
	"github.com/chenhg5/cc-connect/core"
)

func TestBridgeStartupRequiredTransport(t *testing.T) {
	occupied, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()

	enabled := true
	bridge := config.BridgeConfig{
		Enabled: &enabled,
		Token:   "test-token",
		Port:    occupied.Addr().(*net.TCPAddr).Port,
	}
	static := config.ProjectConfig{Name: "static", Platforms: []config.PlatformConfig{{Type: "telegram"}}}
	bridgeOnly := config.ProjectConfig{Name: "external"}
	for _, tc := range []struct {
		name     string
		projects []config.ProjectConfig
		required bool
	}{
		{"all bridge", []config.ProjectConfig{bridgeOnly}, true},
		{"mixed", []config.ProjectConfig{static, bridgeOnly}, true},
		{"all static", []config.ProjectConfig{static}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Bridge: bridge, Projects: tc.projects}
			server, err := startBridge(cfg, nil)
			if tc.required {
				if server != nil || !errors.Is(err, syscall.EADDRINUSE) || !strings.Contains(err.Error(), `project "external"`) {
					t.Fatalf("expected startup failure for external project, got server=%v err=%v", server != nil, err)
				}
			} else if err != nil || server == nil || server.Listening() || server.LastError() == "" {
				t.Fatalf("expected degraded Bridge status, got server=%v err=%v", server != nil, err)
			}
		})
	}
}

func TestBridgeOnlyStartupAuthenticationAndShutdown(t *testing.T) {
	reservation, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	port := reservation.Addr().(*net.TCPAddr).Port
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	enabled := true
	cfg := &config.Config{
		Bridge:   config.BridgeConfig{Enabled: &enabled, Port: port},
		Projects: []config.ProjectConfig{{Name: "external"}},
	}
	engine := core.NewEngine("external", &stubMainAgent{}, nil, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	if err := engine.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Stop(); err != nil {
			t.Error(err)
		}
	})
	engines := []*core.Engine{engine}

	if server, err := startBridge(cfg, engines); server != nil || err == nil || !strings.Contains(err.Error(), "token is required") {
		t.Fatalf("expected missing token to fail startup, got server=%v err=%v", server != nil, err)
	}

	cfg.Bridge.Insecure = &enabled
	server, err := startBridge(cfg, engines)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Stop)
	if !server.Listening() || len(server.ConnectedAdapters()) != 0 {
		t.Fatal("Bridge should be listening before an adapter connects")
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/bridge/sessions?project=external&session_key=test:chat:user", port))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("insecure Bridge status = %d, want 200", resp.StatusCode)
	}

	server.Stop()
	rebound, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		t.Fatalf("Bridge port still occupied after shutdown: %v", err)
	}
	if err := rebound.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBridgeOnlyStartupInvalidListenerPath(t *testing.T) {
	enabled := true
	cfg := &config.Config{
		Bridge:   config.BridgeConfig{Enabled: &enabled, Token: "test-token", Path: "/bridge/sessions"},
		Projects: []config.ProjectConfig{{Name: "external"}},
	}
	if server, err := startBridge(cfg, nil); server != nil || err == nil || !strings.Contains(err.Error(), "invalid WebSocket path") {
		t.Fatalf("expected listener initialization error, got server=%v err=%v", server != nil, err)
	}
}
