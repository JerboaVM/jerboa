//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func withHostAddrs(t *testing.T, list func() ([]net.Addr, error)) {
	t.Helper()
	prev := interfaceAddrs
	interfaceAddrs = list
	hostAddresses = hostAddrCache{}
	t.Cleanup(func() { interfaceAddrs = prev; hostAddresses = hostAddrCache{} })
}

func cidrAddr(t *testing.T, s string) net.Addr {
	t.Helper()
	ip, n, err := net.ParseCIDR(s)
	require.NoError(t, err)
	n.IP = ip
	return n
}

func TestPublicEgressAddress_SpecialRanges(t *testing.T) {
	withHostAddrs(t, func() ([]net.Addr, error) { return nil, nil })
	for address, want := range map[string]bool{
		"93.184.216.34": true, "1.1.1.1": true, "8.8.8.8": true,
		"0.1.2.3": false, "100.64.0.1": false, "192.0.0.8": false, "192.0.2.1": false,
		"192.88.99.1": false, "198.18.0.1": false, "198.19.255.254": false, "198.51.100.7": false,
		"203.0.113.9": false, "224.0.0.1": false, "240.0.0.1": false, "255.255.255.255": false,
		"::1": false, "2001:db8::1": false,
	} {
		require.Equal(t, want, publicEgressAddress(address), address)
	}
}

func TestPublicEgressAddress_HostAddressesAreNotPublic(t *testing.T) {
	addrs := []net.Addr{cidrAddr(t, "127.0.0.1/8"), cidrAddr(t, "93.184.216.10/24"), cidrAddr(t, "2001:db8::5/64")}
	withHostAddrs(t, func() ([]net.Addr, error) { return addrs, nil })
	require.False(t, publicEgressAddress("93.184.216.10"), "the host's own public address")
	require.False(t, publicEgressAddress("93.184.216.255"), "the broadcast address of the host's subnet")
	require.True(t, publicEgressAddress("93.184.216.34"), "another host on the same subnet")

	// An address the host gains is refused once the cached list expires.
	addrs = append(addrs, &net.IPAddr{IP: net.ParseIP("1.1.1.1")})
	hostAddresses.mu.Lock()
	hostAddresses.at = time.Now().Add(-hostAddrTTL)
	hostAddresses.mu.Unlock()
	require.False(t, publicEgressAddress("1.1.1.1"))
}

func TestPublicEgressAddress_FailsClosedWithoutInterfaces(t *testing.T) {
	calls := 0
	withHostAddrs(t, func() ([]net.Addr, error) { calls++; return nil, errors.New("no interfaces") })
	require.False(t, publicEgressAddress("1.1.1.1"))
	require.False(t, publicEgressAddress("8.8.8.8"))
	require.Equal(t, 1, calls, "a failed listing is reused, not retried on every connection")

	// Once the failure expires the interfaces are listed again.
	hostAddresses.mu.Lock()
	hostAddresses.at = time.Now().Add(-hostAddrTTL)
	hostAddresses.mu.Unlock()
	require.False(t, publicEgressAddress("1.1.1.1"))
	require.Equal(t, 2, calls)
}
