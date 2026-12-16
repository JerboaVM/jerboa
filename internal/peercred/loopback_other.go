//go:build !linux

package peercred

import "net"

// LoopbackOwner reports no owner where loopback sockets cannot be looked up.
func LoopbackOwner(_, _ *net.TCPAddr) (uint32, bool) { return 0, false }
