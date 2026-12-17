//go:build linux

package network

import (
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func hostCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	ip, n, err := net.ParseCIDR(s)
	require.NoError(t, err)
	n.IP = ip.To4()
	return n
}

// The host of the v0.1.2 report: a LAN on eth0, docker0, a VPN route.
const procRoute = "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n" +
	"eth0\t00000000\t010CA8C0\t0003\t0\t0\t100\t00000000\t0\t0\t0\n" + // default via 192.168.12.1
	"eth0\t000CA8C0\t00000000\t0001\t0\t0\t100\t00FFFFFF\t0\t0\t0\n" + // 192.168.12.0/24
	"docker0\t000011AC\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n" + // 172.17.0.0/16
	"tun0\t0000140A\t00000000\t0001\t0\t0\t0\t0000FFFF\t0\t0\t0\n" // 10.20.0.0/16

func TestRouteConflict(t *testing.T) {
	for cidr, want := range map[string]string{
		"192.168.12.0/24":   "route 192.168.12.0/24 on eth0",
		"192.168.12.240/29": "route 192.168.12.0/24 on eth0",
		"192.168.0.0/16":    "route 192.168.12.0/24 on eth0",
		"172.17.0.0/16":     "route 172.17.0.0/16 on docker0",
		"172.17.5.0/24":     "route 172.17.0.0/16 on docker0",
		"10.20.3.0/24":      "route 10.20.0.0/16 on tun0",
		"192.168.13.0/24":   "", // the default route is not a conflict
		"10.100.0.0/24":     "",
	} {
		require.Equal(t, want, routeConflict(strings.NewReader(procRoute), hostCIDR(t, cidr)), cidr)
	}
	// A malformed table is no conflict and no panic.
	require.Empty(t, routeConflict(strings.NewReader("Iface\nbad line\neth0\tzz\t0\t0\t0\t0\t0\tzz\n"), hostCIDR(t, "10.0.0.0/16")))
}

func TestAddrConflict(t *testing.T) {
	addrs := []hostAddr{
		{iface: "eth0", net: hostCIDR(t, "192.168.12.240/24")},
		{iface: "docker0", net: hostCIDR(t, "172.17.0.1/16")},
	}
	require.Equal(t, "address 192.168.12.240/24 on eth0", addrConflict(addrs, hostCIDR(t, "192.168.12.240/29")))
	require.Equal(t, "address 172.17.0.1/16 on docker0", addrConflict(addrs, hostCIDR(t, "172.17.0.0/16")))
	require.Empty(t, addrConflict(addrs, hostCIDR(t, "10.100.0.0/24")))
}

// network create refuses a subnet on the host's networks with the reason,
// through checkSubnet.
func TestCreateRejectsHostLANAndDocker0(t *testing.T) {
	prev := hostConflict
	hostConflict = func(n *net.IPNet) string {
		return routeConflict(strings.NewReader(procRoute), n)
	}
	t.Cleanup(func() { hostConflict = prev })
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	_, err = s.Create("lan", "192.168.12.0/24")
	require.ErrorContains(t, err, "overlaps route 192.168.12.0/24 on eth0 on this host")
	_, err = s.Create("docker", "172.17.0.0/16")
	require.ErrorContains(t, err, "docker0")
	_, err = s.Create("ok", "10.100.7.0/24")
	require.NoError(t, err)
}
