//go:build windows

package apiserver

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestPeerUID_WindowsSameUser(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "peer.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	accepted := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- c
	}()

	client, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial unix: %v", err)
	}
	defer func() { _ = client.Close() }()

	var server net.Conn
	select {
	case err := <-acceptErr:
		t.Fatalf("accept: %v", err)
	case server = <-accepted:
		defer func() { _ = server.Close() }()
	}

	unixConn, ok := server.(*net.UnixConn)
	if !ok {
		t.Fatalf("expected *net.UnixConn, got %T", server)
	}
	uid, ok := peerUID(unixConn)
	if !ok {
		t.Fatal("peerUID returned false for a same-user Windows AF_UNIX client")
	}
	if want := uint32(os.Getuid()); uid != want { //nolint:gosec // sentinel matches checkHostSharePath
		t.Fatalf("peerUID = %#x, want %#x", uid, want)
	}

	shareDir := t.TempDir()
	got, err := checkHostSharePath(withPeer(context.Background(), server), shareDir)
	if err != nil {
		t.Fatalf("checkHostSharePath rejected same-user dir: %v", err)
	}
	wantDir, err := filepath.EvalSymlinks(shareDir)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if got != wantDir {
		t.Fatalf("checkHostSharePath = %q, want %q", got, wantDir)
	}
}

func TestProcessMatchesCurrentUser_AllowAndDeny(t *testing.T) {
	if !processMatchesCurrentUser(uint32(os.Getpid())) { //nolint:gosec // Windows PIDs fit in uint32
		t.Fatal("current process PID should match current user")
	}
	if processMatchesCurrentUser(0) {
		t.Fatal("PID 0 (System Idle Process) must be denied")
	}
	// Windows PIDs are multiples of 4; 0xFFFFFFFC is not an openable process.
	if processMatchesCurrentUser(0xFFFFFFFC) {
		t.Fatal("unopenable PID must be denied")
	}
}

func TestSIDMatchesCurrentUser_DifferentUserDenied(t *testing.T) {
	if sidMatchesCurrentUser(nil) {
		t.Fatal("nil SID must be denied")
	}
	worldSID, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid(WinWorldSid): %v", err)
	}
	if sidMatchesCurrentUser(worldSID) {
		t.Fatal("distinct SID (Everyone / WinWorldSid) must not match current user")
	}
	systemSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatalf("CreateWellKnownSid(WinLocalSystemSid): %v", err)
	}
	// Only assert denial if the test runner itself isn't LocalSystem.
	selfUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err == nil && selfUser != nil && selfUser.User.Sid != nil && !selfUser.User.Sid.Equals(systemSID) {
		if sidMatchesCurrentUser(systemSID) {
			t.Fatal("LocalSystem SID must not match non-SYSTEM user")
		}
	}
}
