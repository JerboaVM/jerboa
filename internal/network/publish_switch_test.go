//go:build linux || (darwin && arm64) || (windows && amd64)

package network

import (
	"errors"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

// A published port another program holds is said in the user's terms, with
// what to do, on every platform the daemon's own switch runs on.
func TestPublishListenErrorPortInUse(t *testing.T) {
	held, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer held.Close()
	addr := held.Addr().String()
	_, lerr := net.Listen("tcp4", addr)
	require.Error(t, lerr)
	got := publishListenError(addr, "tcp", lerr)
	require.EqualError(t, got, "host port "+addr+"/tcp is already in use by another VM or program: publish the VM on another port (-p)")

	other := publishListenError("127.0.0.1:1", "udp", errors.New("permission denied"))
	require.EqualError(t, other, "listen on published udp address 127.0.0.1:1: permission denied")
}
