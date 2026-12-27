//go:build unix

package piweb

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// listenPrivateSocket creates a 0600 Unix socket inside a 0700 temp dir and
// returns its path, mirroring how pi-web exposes its ACP socket.
func listenPrivateSocket(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	sock := filepath.Join(dir, "acp.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if err := os.Chmod(sock, 0o600); err != nil {
		t.Fatalf("chmod socket: %v", err)
	}
	return sock
}

func TestValidateUnixSocket_AcceptsPrivateSocket(t *testing.T) {
	if err := validateUnixSocket(listenPrivateSocket(t)); err != nil {
		t.Fatalf("validateUnixSocket(0600 socket in 0700 dir) = %v, want nil", err)
	}
}

func TestValidateUnixSocket_RejectsLooseSocketPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0o666, 0o644, 0o660, 0o604, 0o640, 0o606} {
		sock := listenPrivateSocket(t)
		if err := os.Chmod(sock, mode); err != nil {
			t.Fatalf("chmod %04o: %v", mode, err)
		}
		err := validateUnixSocket(sock)
		if err == nil {
			t.Fatalf("validateUnixSocket(mode %04o) = nil, want permission error", mode)
		}
		if !strings.Contains(err.Error(), "0600") {
			t.Errorf("mode %04o error should mention 0600, got: %v", mode, err)
		}
	}
}

func TestValidateUnixSocket_RejectsWritableParentDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	sock := filepath.Join(dir, "acp.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if err := os.Chmod(sock, 0o600); err != nil {
		t.Fatalf("chmod socket: %v", err)
	}
	for _, mode := range []os.FileMode{0o777, 0o755 | 0o020, 0o755 | 0o002} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatalf("chmod dir %04o: %v", mode, err)
		}
		err := validateUnixSocket(sock)
		if err == nil {
			t.Fatalf("validateUnixSocket(parent mode %04o) = nil, want parent-dir error", mode)
		}
		if !strings.Contains(err.Error(), "parent directory") {
			t.Errorf("parent mode %04o error should mention parent directory, got: %v", mode, err)
		}
	}
}

func TestValidateUnixSocket_RejectsNonSocketAndSymlink(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "not-a-socket")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateUnixSocket(regular); err == nil || !strings.Contains(err.Error(), "not a Unix socket") {
		t.Fatalf("validateUnixSocket(regular file) = %v, want not-a-socket error", err)
	}

	sock := listenPrivateSocket(t)
	link := filepath.Join(t.TempDir(), "link.sock")
	if err := os.Symlink(sock, link); err != nil {
		t.Fatal(err)
	}
	if err := validateUnixSocket(link); err == nil || !strings.Contains(err.Error(), "not a Unix socket") {
		t.Fatalf("validateUnixSocket(symlink) = %v, want not-a-socket error (Lstat must reject symlinks)", err)
	}
}

func TestStartSession_RefusesInsecureSocket(t *testing.T) {
	srv := startFakeAcpServer(t)
	sock := srv.listener.Addr().String()
	if err := os.Chmod(sock, 0o666); err != nil {
		t.Fatal(err)
	}
	a, err := New(map[string]any{"socket": sock, "work_dir": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.StartSession(t.Context(), "")
	if err == nil {
		t.Fatal("StartSession should refuse a 0666 socket")
	}
	if !strings.Contains(err.Error(), "0600") {
		t.Fatalf("error should mention 0600, got: %v", err)
	}
}
