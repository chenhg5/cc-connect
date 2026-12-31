//go:build no_yuanbao

package main

import (
	"fmt"
	"os"
)

func runYuanbao(args []string) {
	fmt.Fprintln(os.Stderr, "Error: Yuanbao support was excluded from this build (no_yuanbao).")
	os.Exit(1)
}
