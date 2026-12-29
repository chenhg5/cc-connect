// Package logbuf provides a race-safe in-memory writer for test log captures.
package logbuf

import (
	"bytes"
	"sync"
)

// Buffer can be used as a slog handler writer while a test inspects its output.
// Its zero value is ready to use. Read methods return snapshots and never
// expose the underlying bytes.Buffer to callers.
type Buffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *Buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *Buffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

func (b *Buffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}
