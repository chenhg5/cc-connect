//go:build !no_acp

package acp

import "github.com/chenhg5/cc-connect/core"

func init() {
	core.RegisterAgent("acp", New)
}
