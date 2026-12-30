package logbuf

import (
	"sync"
	"testing"
)

func TestBufferBytesReturnsCopy(t *testing.T) {
	var buf Buffer
	if _, err := buf.Write([]byte("before")); err != nil {
		t.Fatal(err)
	}
	snapshot := buf.Bytes()
	snapshot[0] = 'X'
	if got := buf.String(); got != "before" {
		t.Fatalf("buffer changed through snapshot: %q", got)
	}
	if _, err := buf.Write([]byte(" after")); err != nil {
		t.Fatal(err)
	}
	if got := string(snapshot); got != "Xefore" {
		t.Fatalf("snapshot changed after a write: %q", got)
	}
}

func TestBufferConcurrentReadWrite(t *testing.T) {
	var buf Buffer
	const writers, writesPerWriter = 8, 100
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range writesPerWriter {
				_, _ = buf.Write([]byte("x"))
			}
		}()
	}
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range writesPerWriter {
				_ = buf.String()
				_ = buf.Bytes()
				_ = buf.Len()
			}
		}()
	}
	wg.Wait()
	if got := buf.Len(); got != writers*writesPerWriter {
		t.Fatalf("length = %d, want %d", got, writers*writesPerWriter)
	}
}
