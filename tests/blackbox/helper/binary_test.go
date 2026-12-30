package helper

import (
	"fmt"
	"net"
	"testing"
)

func TestFreeBridgePortReleasesReservation(t *testing.T) {
	port := freeBridgePort(t)
	if port <= 0 {
		t.Fatalf("expected an ephemeral port, got %d", port)
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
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

func TestStartupPortCollisionRecognizesRedactedOperationalLogs(t *testing.T) {
	const bridgeCollision = `time=2026-12-14T04:27:03Z level=ERROR source=main.main:1125 msg=[redacted] startup_cause=bridge_addr_in_use addr=[redacted] error=[redacted]`
	if !startupPortCollision(bridgeCollision) {
		t.Fatal("redacted bridge_addr_in_use must be retryable")
	}
	const gatewayCollision = `time=2026-12-14T04:28:03Z level=WARN source=core.(*Engine).Start:2501 msg=[redacted] startup_cause=listener_addr_in_use project=[redacted] platform=[redacted] error=[redacted]`
	const expectedExit = `time=2026-12-14T04:28:03Z level=ERROR source=main.main:1079 msg=[redacted] startup_cause=all_engines_failed`
	if !startupPortCollision(gatewayCollision + "\n" + expectedExit) {
		t.Fatal("redacted gateway collision + all_engines_failed must be retryable")
	}
	const unrelatedRedactedErr = `time=2026-12-14T04:28:03Z level=ERROR source=main.main:999 msg=[redacted] error=[redacted]`
	if startupPortCollision(unrelatedRedactedErr + "\n" + bridgeCollision) {
		t.Fatal("earlier redacted error must prevent retry")
	}
	const redactedActivity = `time=2026-12-14T04:28:03Z level=INFO source=core.(*Engine).handleMessage:123 msg=[redacted]`
	if startupPortCollision(bridgeCollision + "\n" + redactedActivity) {
		t.Fatal("redacted message handling activity must prevent retry")
	}
}
