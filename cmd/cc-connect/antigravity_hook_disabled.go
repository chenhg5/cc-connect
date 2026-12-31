//go:build no_antigravity

package main

import (
	"fmt"
	"os"
)

func runAntigravityPermissionHook() {
	fmt.Fprintln(os.Stderr, "Error: Antigravity support was excluded from this build (no_antigravity).")
	os.Exit(1)
}
