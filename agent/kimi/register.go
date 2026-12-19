//go:build !no_kimi

package kimi

import "github.com/chenhg5/cc-connect/core"

func init() {
	core.RegisterAgent("kimi", New)
}
