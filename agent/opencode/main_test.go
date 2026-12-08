package opencode

import (
	"fmt"
	"os"
	"testing"
)

// testDataHomeEnv marks a test binary whose XDG_DATA_HOME already points at
// a scratch directory, so re-executed fixture processes reuse it.
const testDataHomeEnv = "CC_OPENCODE_TEST_DATA_HOME"

// TestMain points XDG_DATA_HOME at a scratch directory. A resumed session
// reads descendant usage from <XDG_DATA_HOME>/opencode/opencode.db and
// persists its meter next to it. Without this, tests that resume a session
// would query the developer's real OpenCode database (slow enough to change
// turn timing) and leave meter files in it.
func TestMain(m *testing.M) {
	if os.Getenv(testDataHomeEnv) != "" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "cc-connect-opencode-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create test data home:", err)
		os.Exit(1)
	}
	for key, value := range map[string]string{"XDG_DATA_HOME": dir, testDataHomeEnv: dir} {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintln(os.Stderr, "set", key+":", err)
			os.Exit(1)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
