package helper

import "testing"

func TestFreePortPairKeepsBridgeAndGatewayDistinct(t *testing.T) {
	for i := 0; i < 20; i++ {
		bridge, gateway := freePortPair(t)
		if bridge <= 0 || gateway <= 0 || bridge == gateway {
			t.Fatalf("bridge port %d and gateway port %d must be distinct", bridge, gateway)
		}
	}
}

func TestStartupPortCollisionRequiresListenerEvidence(t *testing.T) {
	for _, tc := range []struct {
		log  string
		want bool
	}{
		{`level=ERROR msg="bridge: failed to start server" error="listen tcp :123: bind: address already in use"`, true},
		{`level=WARN error="cloud_web: gateway listen: listen tcp 127.0.0.1:123: bind: address already in use"`, true},
		{`bridge: failed to start server: Only one usage of each socket address is normally permitted`, true},
		{`bridge: failed to start server: permission denied`, false},
		{`agent tool output: address already in use`, false},
		{"bridge: failed to start server: permission denied\nother: address already in use", false},
		{`unknown agent type`, false},
		{`bridge: failed to start server: address already in use` + "\n" + `msg="timer: executing job"`, false},
		{`msg="session spawned"` + "\n" + `bridge: failed to start server: address already in use`, false},
	} {
		if got := startupPortCollision(tc.log); got != tc.want {
			t.Errorf("startupPortCollision(%q)=%v want %v", tc.log, got, tc.want)
		}
	}
}
