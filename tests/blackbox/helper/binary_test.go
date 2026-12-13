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

func TestStartupPortCollisionDoesNotHideIndependentFailure(t *testing.T) {
	const collision = `level=ERROR msg="bridge: failed to start server" error="listen tcp :123: bind: address already in use"`
	for _, failure := range []string{
		"panic: unrelated startup invariant failed",
		"fatal error: concurrent map writes",
		`level=ERROR msg="unrelated startup invariant failed"`,
		`level=ERROR msg="config load failed" error="invalid config"`,
		`level=FATAL msg="startup failed"`,
	} {
		for _, log := range []string{failure + "\n" + collision, collision + "\n" + failure} {
			if startupPortCollision(log) {
				t.Errorf("independent failure must prevent retry: %s", log)
			}
		}
	}
}

func TestStartupPortCollisionAllowsOnlyExpectedGatewayExit(t *testing.T) {
	const collision = `level=WARN msg="platform start failed" error="cloud_web: gateway listen: listen tcp 127.0.0.1:123: bind: address already in use"`
	const exit = `level=ERROR msg="all engines failed to start, exiting"`
	if !startupPortCollision(collision + "\n" + exit) {
		t.Fatal("gateway bind failure's expected exit must remain retryable")
	}
	for _, log := range []string{
		exit + "\n" + collision,
		`level=ERROR msg="unrelated startup invariant failed"` + "\n" + collision + "\n" + exit,
		`bridge: failed to start server: address already in use` + "\n" + exit,
	} {
		if startupPortCollision(log) {
			t.Errorf("unexplained fatal exit must prevent retry: %s", log)
		}
	}
}

func TestStartupPortCollisionDistinguishesNonfatalWarning(t *testing.T) {
	const collision = `level=ERROR msg="bridge: failed to start server" error="bind: address already in use"`
	const warning = `level=WARN msg="api server unavailable" error="listen unix socket: bind: invalid argument"`
	if !startupPortCollision(collision + "\n" + warning) {
		t.Fatal("a later optional API warning must not disable bind recovery")
	}
	if startupPortCollision(warning + "\n" + collision) {
		t.Fatal("an earlier non-bind error must prevent retry")
	}
}
