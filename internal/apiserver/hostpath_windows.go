//go:build windows

package apiserver

import (
	"io/fs"
	"net"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sioAfUnixGetPeerPID is SIO_AF_UNIX_GETPEERPID from <afunix.h>
// (IOC_OUT | IOC_VENDOR | 256). Windows returns the peer's PID as a uint32
// (ULONG) on an accepted AF_UNIX socket.
const sioAfUnixGetPeerPID = 0x58000100

func fileOwner(fs.FileInfo) (uint32, bool) { return 0, false }

// peerUID checks whether a Windows AF_UNIX client belongs to the same user
// SID as this daemon. When it does, it returns the daemon's own uid sentinel
// (uint32(os.Getuid()) == 0xFFFFFFFF on Windows) so checkHostSharePath and
// checkHostImagePath accept local host paths; connections from another user
// or over TCP return false.
//
// Trust model: jerboad on Windows runs unprivileged as the logged-in user, so
// a same-SID local peer already holds the same filesystem access rights as the
// daemon. Returning uint32(os.Getuid()) intentionally matches the Unix
// `uid == os.Getuid()` branch (accepting any directory or image readable by
// that user without per-file ACL inspection), while cross-user and TCP clients
// are refused.
//
// PID lookup caveat: SIO_AF_UNIX_GETPEERPID returns a PID that is resolved to
// a token in a separate OpenProcess call. The window is narrow because the
// query runs synchronously while the accepted socket is open; if the peer
// exited and Windows recycled its PID before OpenProcess, a cross-user process
// still fails OpenProcess or the SID comparison, and a same-user process holds
// the same user SID.
func peerUID(conn *net.UnixConn) (uint32, bool) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, false
	}
	var pid uint32
	var gotPID bool
	ctrlErr := raw.Control(func(fd uintptr) {
		var out uint32
		var n uint32
		// Note: Windows afunix.sys writes the ULONG peer PID into out and
		// returns err == nil, but leaves lpcbBytesReturned (n) at 0 on
		// Windows 11, so check err == nil && out != 0 rather than n.
		err := windows.WSAIoctl(
			windows.Handle(fd),
			sioAfUnixGetPeerPID,
			nil, 0,
			(*byte)(unsafe.Pointer(&out)), uint32(unsafe.Sizeof(out)),
			&n, nil, 0,
		)
		if err == nil && out != 0 {
			pid = out
			gotPID = true
		}
	})
	if ctrlErr != nil || !gotPID {
		return 0, false
	}
	if !processMatchesCurrentUser(pid) {
		return 0, false
	}
	return uint32(os.Getuid()), true //nolint:gosec // daemon-user sentinel matching checkHostSharePath / checkHostImagePath
}

func processMatchesCurrentUser(pid uint32) bool {
	if pid == 0 {
		return false
	}
	if pid == uint32(os.Getpid()) { //nolint:gosec // Windows PIDs fit in uint32
		return true
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(proc) }()

	var tok windows.Token
	if err := windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &tok); err != nil {
		return false
	}
	defer func() { _ = tok.Close() }()

	peerUser, err := tok.GetTokenUser()
	if err != nil || peerUser == nil || peerUser.User.Sid == nil {
		return false
	}
	return sidMatchesCurrentUser(peerUser.User.Sid)
}

func sidMatchesCurrentUser(peerSID *windows.SID) bool {
	if peerSID == nil {
		return false
	}
	selfUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || selfUser == nil || selfUser.User.Sid == nil {
		return false
	}
	return peerSID.Equals(selfUser.User.Sid)
}
