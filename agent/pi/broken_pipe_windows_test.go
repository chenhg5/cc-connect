//go:build windows

package pi

import (
	"fmt"
	"io"
	"syscall"
	"testing"
)

func TestIsBrokenPipe(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"broken pipe", syscall.ERROR_BROKEN_PIPE, true},
		{"no data", syscall.Errno(232), true},
		{"wrapped broken pipe", fmt.Errorf("write stdin: %w", syscall.ERROR_BROKEN_PIPE), true},
		{"wrapped no data", fmt.Errorf("write stdin: %w", syscall.Errno(232)), true},
		{"EOF", io.EOF, true},
		{"unrelated", syscall.ERROR_ACCESS_DENIED, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBrokenPipe(tt.err); got != tt.want {
				t.Fatalf("isBrokenPipe(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
