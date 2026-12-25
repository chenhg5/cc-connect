package core

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// observedSession is a session file watched by an observer, with the messages
// the observer forwarded so far.
type observedSession struct {
	t         *testing.T
	path      string
	observer  *sessionObserver
	forwarded []string
	onForward func()
}

func newObservedSession(t *testing.T) *observedSession {
	t.Helper()
	s := &observedSession{t: t, path: filepath.Join(t.TempDir(), "session.jsonl")}
	s.write(s.path, "")
	s.observer = newSessionObserver(filepath.Dir(s.path), &mockObserverTargetCapture{
		fn: func(_ context.Context, _, text string) error {
			s.forwarded = append(s.forwarded, strings.TrimPrefix(text, "user: "))
			if s.onForward != nil {
				s.onForward()
			}
			return nil
		},
	}, "C123")
	s.observer.initOffsets()
	return s
}

func (s *observedSession) write(path, content string) {
	s.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *observedSession) append(content string) {
	s.t.Helper()
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(content); err != nil {
		s.t.Fatal(err)
	}
}

// replace puts a new file in place of the session file.
func (s *observedSession) replace(content string) {
	s.t.Helper()
	s.write(s.path+".tmp", content)
	if err := os.Rename(s.path+".tmp", s.path); err != nil {
		s.t.Fatal(err)
	}
}

// pollWant polls a few times and checks everything forwarded since the start,
// so a record that is lost or sent again fails the test.
func (s *observedSession) pollWant(want ...string) {
	s.t.Helper()
	for range 3 {
		s.observer.poll(context.Background())
	}
	if !slices.Equal(s.forwarded, want) {
		s.t.Fatalf("forwarded %q, want %q", s.forwarded, want)
	}
}

func userRecord(text string) string {
	return `{"type":"user","message":{"role":"user","content":"` + text + `"},"entrypoint":"cli"}` + "\n"
}

// oversizeText is longer than the 1 MiB cap on one record.
var oversizeText = strings.Repeat("x", 1<<20)

func TestSessionObserverOversizeRecordKeepsLaterRecords(t *testing.T) {
	s := newObservedSession(t)
	s.append(userRecord("before") + userRecord(oversizeText) + userRecord("after"))
	s.pollWant("before", "after")
	s.append(userRecord("next"))
	s.pollWant("before", "after", "next")
}

func TestSessionObserverRecordSplitAcrossPolls(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []string
	}{
		{"normal", "split", []string{"before", "split", "after"}},
		{"oversize", oversizeText, []string{"before", "after"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newObservedSession(t)
			record := userRecord(tt.text)
			s.append(userRecord("before") + record[:len(record)-20])
			s.pollWant("before")
			s.append(record[len(record)-20:] + userRecord("after"))
			s.pollWant(tt.want...)
		})
	}
}

func TestSessionObserverStartsWhileRecordIsWritten(t *testing.T) {
	s := newObservedSession(t)
	record := userRecord("split")
	s.append(userRecord("before") + record[:len(record)-20])
	s.observer.initOffsets()
	s.append(record[len(record)-20:])
	s.pollWant("split")
}

func TestSessionObserverTruncatedFileIsReadFromStart(t *testing.T) {
	s := newObservedSession(t)
	s.append(userRecord("first") + userRecord("second"))
	s.pollWant("first", "second")
	s.write(s.path, userRecord("short"))
	s.pollWant("first", "second", "short")
}

func TestSessionObserverReplacedFileIsReadFromStart(t *testing.T) {
	s := newObservedSession(t)
	s.append(userRecord("old"))
	s.pollWant("old")
	s.replace(userRecord("new one") + userRecord("new two"))
	s.pollWant("old", "new one", "new two")
}

// A session file can lose a record and keep the rest. Its history must not be
// sent to the channel again.
func TestSessionObserverRewrittenSessionIsNotReplayed(t *testing.T) {
	history := userRecord("first") + userRecord("second")
	tests := []struct {
		name    string
		rewrite func(*observedSession, string)
	}{
		{"in place", func(s *observedSession, content string) { s.write(s.path, content) }},
		{"in place, polled while empty", func(s *observedSession, content string) {
			s.write(s.path, "")
			s.observer.poll(context.Background())
			s.write(s.path, content)
		}},
		{"new file", (*observedSession).replace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newObservedSession(t)
			s.append(history + userRecord("withdrawn"))
			s.pollWant("first", "second", "withdrawn")
			tt.rewrite(s, history)
			s.pollWant("first", "second", "withdrawn")
			s.append(userRecord("next"))
			s.pollWant("first", "second", "withdrawn", "next")
		})
	}
}

func TestSessionObserverFileGrowsWhileForwarding(t *testing.T) {
	s := newObservedSession(t)
	s.onForward = func() {
		s.onForward = nil
		s.append(userRecord("second"))
	}
	s.append(userRecord("first"))
	s.pollWant("first", "second")
}
