//go:build !windows

package core

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// apiSocketTestDir is a short data dir: a socket path has to fit sun_path.
func apiSocketTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ccapi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// otherGroup is a group this process belongs to other than its own primary
// group, so handing the socket to it is visible in the socket's gid.
func otherGroup(t *testing.T) (string, int) {
	t.Helper()
	groups, err := os.Getgroups()
	if err != nil {
		t.Skipf("getgroups: %v", err)
	}
	for _, gid := range groups {
		if gid == os.Getegid() {
			continue
		}
		group, err := user.LookupGroupId(strconv.Itoa(gid))
		if err != nil {
			continue
		}
		return group.Name, gid
	}
	t.Skip("this process belongs to no supplementary group")
	return "", 0
}

func socketOwnership(t *testing.T, srv *APIServer) (os.FileMode, int) {
	t.Helper()
	info, err := os.Lstat(srv.SocketPath())
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("%s is not a socket", srv.SocketPath())
	}
	return info.Mode().Perm(), int(info.Sys().(*syscall.Stat_t).Gid)
}

func TestAPISocketIsPrivateByDefault(t *testing.T) {
	srv, err := NewAPIServer(apiSocketTestDir(t))
	if err != nil {
		t.Fatalf("NewAPIServer: %v", err)
	}
	defer srv.Stop()
	if mode, gid := socketOwnership(t, srv); mode != 0o600 || gid != os.Getegid() {
		t.Fatalf("socket mode %#o gid %d, want 0600 and the process's own group", mode, gid)
	}
}

func TestAPISocketOpensToItsGroupOnly(t *testing.T) {
	name, gid := otherGroup(t)
	srv, err := NewAPIServerWithOptions(apiSocketTestDir(t), APISocketOptions{Group: name, Mode: 0o660})
	if err != nil {
		t.Fatalf("NewAPIServerWithOptions: %v", err)
	}
	defer srv.Stop()
	if mode, got := socketOwnership(t, srv); mode != 0o660 || got != gid {
		t.Fatalf("socket mode %#o gid %d, want 0660 and group %s (%d)", mode, got, name, gid)
	}
}

func TestAPISocketGroupAloneKeepsItPrivate(t *testing.T) {
	name, gid := otherGroup(t)
	srv, err := NewAPIServerWithOptions(apiSocketTestDir(t), APISocketOptions{Group: name})
	if err != nil {
		t.Fatalf("NewAPIServerWithOptions: %v", err)
	}
	defer srv.Stop()
	if mode, got := socketOwnership(t, srv); mode != 0o600 || got != gid {
		t.Fatalf("socket mode %#o gid %d, want 0600 and group %d", mode, got, gid)
	}
}

func TestAPISocketRefusesAccessItCannotGive(t *testing.T) {
	cases := []struct {
		name string
		opts APISocketOptions
		want string
	}{
		{name: "unknown group", opts: APISocketOptions{Group: "cc-connect-no-such-group", Mode: 0o660}, want: "api socket group"},
		{name: "group mode without a group", opts: APISocketOptions{Mode: 0o660}, want: "needs a socket group"},
		{name: "open to others", opts: APISocketOptions{Mode: 0o666}, want: "only 0600 or 0660"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := apiSocketTestDir(t)
			srv, err := NewAPIServerWithOptions(dir, tc.opts)
			if err == nil {
				srv.Stop()
				t.Fatal("NewAPIServerWithOptions succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want it to mention %q", err, tc.want)
			}
			// Nothing is left listening behind the refusal.
			if _, statErr := os.Lstat(filepath.Join(dir, "run", "api.sock")); !os.IsNotExist(statErr) {
				t.Fatalf("socket left behind: %v", statErr)
			}
		})
	}
}
