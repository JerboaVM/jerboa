//go:build linux || (darwin && arm64) || (windows && amd64)

package network

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
)

// publishListenError says why a published port could not be listened on.
// A port another program or VM holds is said as the macOS daemon says it,
// with what to do; anything else keeps the system's reason.
func publishListenError(local, proto string, err error) error {
	if addrInUse(err) {
		return fmt.Errorf("host port %s/%s is already in use by another VM or program: publish the VM on another port (-p)", local, proto)
	}
	return fmt.Errorf("listen on published %s address %s: %w", proto, local, err)
}

// wsaeAddrInUse is Windows' WSAEADDRINUSE, which syscall does not map to
// syscall.EADDRINUSE.
const wsaeAddrInUse = 10048

func addrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	var errno syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &errno) && uintptr(errno) == wsaeAddrInUse
}

// publishedDialTimeout bounds the dial to the guest behind a published TCP
// connection; the flow and its client's slot are freed when it runs out.
var publishedDialTimeout = 5 * time.Second

type nativePublication struct {
	mu          sync.Mutex
	closed      bool
	listener    interface{ Close() error }
	pool        *nativeEgressPool
	source, tag string
	// countLoopback counts loopback clients per client too (tests).
	countLoopback bool
}

// reserve takes a published flow slot for a connection from client, the
// remote host address it arrived from; a nil client is not counted per
// client.
func (p *nativePublication) reserve(client net.IP) *nativeFlow {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	name := publishedClient(client)
	if name == "" && p.countLoopback && client != nil {
		name = client.String()
	}
	return p.pool.reserveTagged(p.source, p.tag, name)
}

// publishedClient names the remote client a published flow is counted
// against: an IPv4 address, or the /64 an IPv6 address lies in, so one host
// cannot count as many clients by rotating through its own prefix. Loopback
// clients are not counted per client.
func publishedClient(ip net.IP) string {
	if ip == nil || ip.IsLoopback() {
		return ""
	}
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}
func (p *nativePublication) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.listener.Close()
	p.mu.Unlock()
	p.pool.closeTag(p.tag)
}
func (n *NativeNetwork) exposeOwned(proto, local, remote string) error {
	n.publishMu.Lock()
	defer n.publishMu.Unlock()
	key := proto + "/" + local
	if n.published == nil {
		n.published = map[string]*nativePublication{}
	}
	if n.published[key] != nil {
		return fmt.Errorf("host port %s/%s is already published", local, proto)
	}
	ip, port, err := net.SplitHostPort(remote)
	if err != nil {
		return fmt.Errorf("parse published guest address %q: %w", remote, err)
	}
	p := &nativePublication{pool: n.egress, source: ip, tag: key, countLoopback: n.publishCountsLoopback}
	switch proto {
	case "tcp":
		listener, err := net.Listen("tcp4", local)
		if err != nil {
			return publishListenError(local, "tcp", err)
		}
		p.listener = listener
		dialTimeout := publishedDialTimeout
		go func() {
			for {
				host, err := listener.Accept()
				if err != nil {
					return
				}
				var client net.IP
				if a, ok := host.RemoteAddr().(*net.TCPAddr); ok {
					client = a.IP
				}
				f := p.reserve(client)
				if f == nil {
					host.Close()
					continue
				}
				if !f.add(host) {
					continue
				}
				go func() {
					ctx, cancel := context.WithTimeout(f.ctx, dialTimeout)
					defer cancel()
					guest, err := n.DialContext(ctx, "tcp", remote)
					if err != nil {
						f.close()
						return
					}
					if !f.add(guest) {
						return
					}
					f.duplex(guest, host)
				}()
			}
		}()
	case "udp":
		addr, err := net.ResolveUDPAddr("udp4", local)
		if err != nil {
			return fmt.Errorf("resolve published udp address %s: %w", local, err)
		}
		listener, err := net.ListenUDP("udp4", addr)
		if err != nil {
			return publishListenError(local, "udp", err)
		}
		p.listener = listener
		guestPort, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			listener.Close()
			return fmt.Errorf("parse published guest port %q: %w", port, err)
		}
		var mu sync.Mutex
		clients := map[string]net.Conn{}
		go func() {
			b := make([]byte, 65536)
			for {
				size, src, err := listener.ReadFromUDP(b)
				if err != nil {
					return
				}
				key := src.String()
				mu.Lock()
				guest := clients[key]
				mu.Unlock()
				if guest == nil {
					// A datagram's source address is not verified, so UDP
					// flows are not charged to it: a sender claiming another
					// client's address could use up that client's share.
					// They keep the per-VM and per-network limits.
					f := p.reserve(nil)
					if f == nil {
						continue
					}
					c, err := gonet.DialUDP(n.stack, nil, &tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4Slice(net.ParseIP(ip).To4()), Port: uint16(guestPort)}, ipv4.ProtocolNumber)
					if err != nil {
						f.close()
						continue
					}
					if !f.add(c) {
						continue
					}
					guest = c
					mu.Lock()
					clients[key] = guest
					mu.Unlock()
					go func(c net.Conn, src *net.UDPAddr) {
						defer f.close()
						defer func() { mu.Lock(); delete(clients, src.String()); mu.Unlock() }()
						reply := make([]byte, 65536)
						for {
							// A failed deadline surfaces as an error from the read that follows.
							_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
							size, err := c.Read(reply)
							if err != nil {
								return
							}
							if _, err := listener.WriteToUDP(reply[:size], src); err != nil {
								return
							}
						}
					}(guest, src)
				}
				// Best effort, like the datagram write it bounds.
				_ = guest.SetWriteDeadline(time.Now().Add(5 * time.Second))
				_, _ = guest.Write(b[:size])
			}
		}()
	default:
		return fmt.Errorf("unsupported published protocol %q", proto)
	}
	n.published[key] = p
	return nil
}
func (n *NativeNetwork) unexposeOwned(proto, local string) error {
	n.publishMu.Lock()
	p := n.published[proto+"/"+local]
	delete(n.published, proto+"/"+local)
	n.publishMu.Unlock()
	if p != nil {
		p.close()
	}
	return nil
}
