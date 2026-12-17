//go:build linux

package network

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
)

// hostNetworkConflict names the first address of the host's interfaces, or
// route of its table, that overlaps ipNet. A guest network's subnet is
// on-link for its guests, so one that overlaps the host's LAN, docker0 or a
// VPN's routes would keep the guests from reaching those addresses through
// the host. The default route is ignored: it overlaps everything.
func hostNetworkConflict(ipNet *net.IPNet) string {
	if c := addrConflict(hostAddrs(), ipNet); c != "" {
		return c
	}
	f, err := os.Open("/proc/net/route")
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	return routeConflict(f, ipNet)
}

// hostAddr is an IPv4 address of a host interface, with its prefix.
type hostAddr struct {
	iface string
	net   *net.IPNet
}

func hostAddrs() []hostAddr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []hostAddr
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				out = append(out, hostAddr{iface: iface.Name, net: n})
			}
		}
	}
	return out
}

// addrConflict names the first of addrs whose network overlaps ipNet.
func addrConflict(addrs []hostAddr, ipNet *net.IPNet) string {
	for _, a := range addrs {
		if subnetsOverlap(ipNet, a.net) {
			return fmt.Sprintf("address %s on %s", a.net, a.iface)
		}
	}
	return ""
}

// routeConflict reads a /proc/net/route table and names the first route
// other than a default one that overlaps ipNet.
func routeConflict(r io.Reader, ipNet *net.IPNet) string {
	sc := bufio.NewScanner(r)
	sc.Scan() // header
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 8 {
			continue
		}
		dst, ok1 := routeAddr(f[1])
		mask, ok2 := routeAddr(f[7])
		if !ok1 || !ok2 {
			continue
		}
		route := &net.IPNet{IP: dst, Mask: net.IPMask(mask)}
		if ones, bits := route.Mask.Size(); bits == 0 || ones == 0 {
			continue
		}
		if subnetsOverlap(ipNet, route) {
			return fmt.Sprintf("route %s on %s", route, f[0])
		}
	}
	return ""
}

// routeAddr decodes a /proc/net/route address: 8 hex digits in host (little
// endian) byte order.
func routeAddr(s string) (net.IP, bool) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 4 {
		return nil, false
	}
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, binary.LittleEndian.Uint32(b))
	return ip, true
}
