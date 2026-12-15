//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/AitorConS/jerboa/internal/network"
)

type nativeNetworkState map[string]*nativeNetworkGroup

type nativeNetworkGroup struct {
	network       *network.NativeNetwork
	refs          int
	cidr, gateway string
	members       map[string]bool
}

// nonPublicEgress lists the IPv4 ranges that are not the public Internet:
// this network, private, shared, loopback and link-local space, the IANA
// special-purpose blocks (IETF protocol assignments, documentation,
// benchmarking, the retired 6to4 relay), multicast, the reserved 240/4 and
// the limited broadcast address.
var nonPublicEgress = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3",
	} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// publicEgressAddress reports whether address is a public IPv4 address that
// is not one of the host's own: an address assigned to a host interface, or
// the broadcast address of its subnet, reaches the host itself.
func publicEgressAddress(address string) bool {
	ip := net.ParseIP(address).To4()
	if ip == nil {
		return false
	}
	for _, n := range nonPublicEgress {
		if n.Contains(ip) {
			return false
		}
	}
	return !hostAddresses.contains(ip)
}

// hostAddrTTL bounds how long the host's interface addresses are reused
// before they are listed again, so an address the host gains is refused
// within that time without listing the interfaces on every connection.
const hostAddrTTL = time.Second

// interfaceAddrs lists the host's interface addresses; tests swap it.
var interfaceAddrs = net.InterfaceAddrs

type hostAddrCache struct {
	mu    sync.Mutex
	at    time.Time
	addrs map[[4]byte]bool
	ok    bool
}

var hostAddresses hostAddrCache

// contains reports whether ip is assigned to a host interface or is the
// broadcast address of one of its IPv4 subnets. When the interfaces cannot
// be listed every address counts as the host's, so egress fails closed; a
// failed listing is reused for hostAddrTTL like a successful one.
func (c *hostAddrCache) contains(ip net.IP) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := time.Now(); c.at.IsZero() || now.Sub(c.at) >= hostAddrTTL || now.Before(c.at) {
		c.refreshLocked(now)
	}
	if !c.ok {
		return true
	}
	return c.addrs[[4]byte(ip.To4())]
}

func (c *hostAddrCache) refreshLocked(now time.Time) {
	addrs, err := interfaceAddrs()
	if err != nil {
		c.addrs, c.at, c.ok = nil, now, false
		return
	}
	set := map[[4]byte]bool{}
	for _, a := range addrs {
		var ip net.IP
		var mask net.IPMask
		switch v := a.(type) {
		case *net.IPNet:
			ip, mask = v.IP, v.Mask
		case *net.IPAddr:
			ip = v.IP
		default:
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil {
			continue
		}
		set[[4]byte(ip4)] = true
		if len(mask) == net.IPv6len {
			mask = mask[12:]
		}
		if ones, bits := mask.Size(); bits == 32 && ones < 31 {
			var b [4]byte
			for i := range b {
				b[i] = ip4[i] | ^mask[i]
			}
			set[b] = true
		}
	}
	c.addrs, c.at, c.ok = set, now, true
}

func (m *nativeNetworkHost) prepareHostVM(v *VM) (func(), error) {
	key := v.Cfg.NetworkName
	ip, gateway, mask := v.Cfg.IPAddress, v.Cfg.GatewayIP, v.Cfg.SubnetMask
	if key == "" {
		key = "vm:" + v.ID
		ip = "10.0.2.15"
		gateway = "10.0.2.2"
		mask = "24"
	}
	if mask == "" {
		mask = "24"
	}
	_, subnet, err := net.ParseCIDR(ip + "/" + mask)
	if err != nil {
		return nil, fmt.Errorf("native network: %w", err)
	}
	if !subnet.Contains(net.ParseIP(gateway)) {
		return nil, fmt.Errorf("gateway %s is outside %s", gateway, subnet)
	}
	g, err := m.acquireNativeNetwork(key, subnet.String(), gateway)
	if err != nil {
		return nil, err
	}
	m.nativeMu.Lock()
	if g.members == nil {
		g.members = map[string]bool{}
	}
	if g.members[ip] {
		g.refs--
		m.nativeMu.Unlock()
		return nil, fmt.Errorf("guest IP %s is already attached", ip)
	}
	g.members[ip] = true
	m.nativeMu.Unlock()
	var ports []network.PortForward
	var link *network.NativeLink
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			if link != nil {
				link.Close()
			}
			for _, p := range ports {
				proto := p.Protocol
				if proto == "" {
					proto = "tcp"
				}
				_ = g.network.Unexpose(proto, net.JoinHostPort(p.BindAddr, fmt.Sprint(p.HostPort)))
			}
			m.nativeMu.Lock()
			defer m.nativeMu.Unlock()
			delete(g.members, ip)
			g.refs--
			if g.refs == 0 {
				g.network.Close()
				delete(m.nativeState, key)
			}
		})
	}
	// Setup owns a reference until success or rollback.
	failed := func(err error) (func(), error) { cleanup(); return nil, err }
	for _, p := range toNetworkPortForwards(v.Cfg.PortMaps) {
		if p.BindAddr == "" {
			p.BindAddr = "0.0.0.0"
		}
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		if err := g.network.Expose(proto, net.JoinHostPort(p.BindAddr, fmt.Sprint(p.HostPort)), net.JoinHostPort(ip, fmt.Sprint(p.GuestPort))); err != nil {
			return failed(fmt.Errorf("publish ports: %w", err))
		}
		ports = append(ports, p)
	}
	// The config is written under the VM's lock: a second Start of the same
	// VM, on its way to losing the transition, reads it.
	nativeSocket := filepath.Join(runtimeDirPath(), "net-"+v.ID+".sock")
	sum := sha256.Sum256([]byte(v.ID))
	nativeMAC := fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", sum[0], sum[1], sum[2], sum[3], sum[4])
	_ = os.Remove(nativeSocket)
	link, err = g.network.ListenVM(nativeSocket, ip, nativeMAC)
	if err != nil {
		return failed(err)
	}
	nativeControl := ""
	if link.Peering() {
		nativeControl = network.PeerControlPath(nativeSocket)
	}
	v.mu.Lock()
	v.Cfg.nativeSocket = nativeSocket
	v.Cfg.nativeMAC = nativeMAC
	v.Cfg.nativeControl = nativeControl
	v.mu.Unlock()
	v.mu.Lock()
	v.hostCleanup = cleanup
	v.healthAddress = ip
	v.healthDial = g.network.DialContext
	v.networkStats = link.Stats
	v.mu.Unlock()
	return cleanup, nil
}

func (m *nativeNetworkHost) acquireNativeNetwork(key, cidr, gateway string) (*nativeNetworkGroup, error) {
	m.nativeMu.Lock()
	defer m.nativeMu.Unlock()
	if m.nativeState == nil {
		m.nativeState = make(nativeNetworkState)
	}
	g := m.nativeState[key]
	if g == nil {
		n, err := network.NewNativeNetworkWithPolicy(cidr, gateway, m.guestDNS, m.nativeEgress)
		if err != nil {
			return nil, err
		}
		g = &nativeNetworkGroup{network: n, cidr: cidr, gateway: gateway}
		m.nativeState[key] = g
	} else if g.cidr != cidr || g.gateway != gateway {
		return nil, fmt.Errorf("inconsistent configuration for network %s", key)
	}
	g.refs++
	return g, nil
}
