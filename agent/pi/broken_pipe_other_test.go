//go:build !windows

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
		{"EPIPE", syscall.EPIPE, true},
		{"wrapped EPIPE", fmt.Errorf("write stdin: %w", syscall.EPIPE), true},
		{"EOF", io.EOF, true},
		{"unrelated", syscall.EACCES, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBrokenPipe(tt.err); got != tt.want {
				t.Fatalf("isBrokenPipe(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
