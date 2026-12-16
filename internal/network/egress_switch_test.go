//go:build (darwin && arm64) || (windows && amd64)

package network

import (
	"fmt"
	"github.com/stretchr/testify/require"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func TestEgressQuotasAndSourceTeardown(t *testing.T) {
	p := newEgressPool()
	require.Nil(t, p.reserve("unknown"))
	var all []*nativeFlow
	for source := range 4 {
		ip := fmt.Sprint(source)
		p.activateSource(ip)
		for range 64 {
			f := p.reserve(ip)
			require.NotNil(t, f)
			all = append(all, f)
		}
		require.Nil(t, p.reserve(ip))
	}
	p.activateSource("extra")
	require.Nil(t, p.reserve("extra"))
	a, b := net.Pipe()
	defer b.Close()
	require.True(t, all[0].add(a))
	p.closeSource("0")
	require.Nil(t, p.reserve("0"))
	require.NotNil(t, p.reserve("extra"))
	b.SetReadDeadline(time.Now().Add(time.Second))
	var buf [1]byte
	_, err := b.Read(buf[:])
	require.Error(t, err)
	require.Len(t, p.flows, 193)
	p.closeSource("")
	require.Empty(t, p.flows)
	require.Empty(t, p.counts)
	require.Nil(t, p.reserve("extra"))
	c, d := net.Pipe()
	defer d.Close()
	require.False(t, all[0].add(c))
}
func TestEgressConcurrentReservationAndClose(t *testing.T) {
	p := newEgressPool()
	p.activateSource("vm")
	var wg sync.WaitGroup
	for range 100 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if f := p.reserve("vm"); f != nil {
				f.close()
			}
		}()
	}
	p.closeSource("vm")
	wg.Wait()
	require.Empty(t, p.flows)
	require.Empty(t, p.counts)
}

func TestPublishedFlowsHaveIndependentCapacity(t *testing.T) {
	p := newEgressPool()
	p.activateSource("vm")
	var published []*nativeFlow
	for range maxPublishedFlowsPerVM {
		f := p.reserveTagged("vm", "tcp/127.0.0.1:6379", "")
		require.NotNil(t, f)
		published = append(published, f)
	}
	require.Nil(t, p.reserveTagged("vm", "tcp/127.0.0.1:6379", ""))

	// wrk uses 100 concurrent connections; Redis can briefly overlap old and
	// new sets of 50 connections while moving to the next command.
	for range maxEgressFlowsPerVM {
		require.NotNil(t, p.reserve("vm"))
	}
	require.Nil(t, p.reserve("vm"))

	for _, f := range published {
		f.close()
	}
	require.Empty(t, p.publishedCounts)
	require.Zero(t, p.publishedTotal)
	require.NotNil(t, p.reserveTagged("vm", "tcp/127.0.0.1:6379", ""))
	p.closeSource("vm")
	require.Empty(t, p.flows)
	require.Empty(t, p.counts)
	require.Empty(t, p.publishedCounts)
}

func TestPublishedFlowsAreBudgetedPerClient(t *testing.T) {
	p := newEgressPool()
	p.activateSource("vm1")
	p.activateSource("vm2")
	var held []*nativeFlow
	for range maxPublishedFlowsPerClient {
		f := p.reserveTagged("vm1", "tcp/0.0.0.0:80", "203.0.113.7")
		require.NotNil(t, f)
		held = append(held, f)
	}
	// The busy client is refused on every port of the network...
	require.Nil(t, p.reserveTagged("vm1", "tcp/0.0.0.0:80", "203.0.113.7"))
	require.Nil(t, p.reserveTagged("vm2", "udp/0.0.0.0:53", "203.0.113.7"))
	// ...while other clients keep being served by both VMs.
	require.NotNil(t, p.reserveTagged("vm1", "tcp/0.0.0.0:80", "198.51.100.9"))
	require.NotNil(t, p.reserveTagged("vm2", "udp/0.0.0.0:53", "198.51.100.9"))
	// Loopback clients only meet the per-VM and network-wide limits.
	require.Empty(t, publishedClient(net.ParseIP("127.0.0.1")))
	require.Equal(t, "203.0.113.7", publishedClient(net.ParseIP("203.0.113.7")))
	require.Equal(t, "203.0.113.7", publishedClient(net.ParseIP("::ffff:203.0.113.7")))

	held[0].close()
	require.NotNil(t, p.reserveTagged("vm1", "tcp/0.0.0.0:80", "203.0.113.7"))
	p.closeSource("")
	require.Empty(t, p.publishedClients)
	require.Zero(t, p.publishedTotal)
}

// IPv6 clients count by their /64: addresses of one prefix share one share.
func TestPublishedFlowsGroupIPv6ClientsByPrefix(t *testing.T) {
	p := newEgressPool()
	p.activateSource("vm")
	a := publishedClient(net.ParseIP("2001:db8:1:2::1"))
	b := publishedClient(net.ParseIP("2001:db8:1:2:dead:beef:0:9"))
	require.Equal(t, a, b)
	require.NotEqual(t, a, publishedClient(net.ParseIP("2001:db8:1:3::1")))
	for i := range maxPublishedFlowsPerClient {
		client := a
		if i%2 == 1 {
			client = b
		}
		require.NotNil(t, p.reserveTagged("vm", "tcp/[::]:80", client))
	}
	require.Nil(t, p.reserveTagged("vm", "tcp/[::]:80", b), "the prefix's share is used up")
	require.NotNil(t, p.reserveTagged("vm", "tcp/[::]:80", publishedClient(net.ParseIP("2001:db8:1:3::1"))))
	p.closeSource("")
}

// The TCP accept loop charges each connection to the address it came from.
func TestPublishedTCPAcceptChargesTheRemoteClient(t *testing.T) {
	n, err := NewNativeNetworkWithPolicy("172.29.1.0/24", "172.29.1.1", nil, func(string, string, uint16, bool) bool { return false })
	require.NoError(t, err)
	defer n.Close()
	n.egress.activateSource("172.29.1.2")
	n.publishCountsLoopback = true
	// No guest answers 172.29.1.2: each flow holds its slot until its dial to
	// the guest gives up, so keep that past the test.
	defer func(d time.Duration) { publishedDialTimeout = d }(publishedDialTimeout)
	publishedDialTimeout = time.Minute
	require.NoError(t, n.Expose("tcp", "127.0.0.1:0", "172.29.1.2:8080"))
	pub := n.published["tcp/127.0.0.1:0"]
	addr := pub.listener.(net.Listener).Addr().String()
	held := func() int {
		n.egress.mu.Lock()
		defer n.egress.mu.Unlock()
		return n.egress.publishedClients["127.0.0.1"]
	}
	// Take all but one of the client's slots directly: 128 real connections
	// overflow the accept queue of a slow macOS host, which drops some before
	// they are accepted. The last slot goes to a connection through accept.
	for range maxPublishedFlowsPerClient - 1 {
		f := pub.reserve(net.ParseIP("127.0.0.1"))
		require.NotNil(t, f)
		defer f.close()
	}
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer c.Close()
	require.Eventually(t, func() bool { return held() == maxPublishedFlowsPerClient }, 10*time.Second, time.Millisecond)
	// One more from the same address is closed at once.
	extra, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer extra.Close()
	require.NoError(t, extra.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = extra.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
	require.Equal(t, maxPublishedFlowsPerClient, held())
}

func TestPublishedConnectionClosedWhenVMRemoved(t *testing.T) {
	n, err := NewNativeNetworkWithPolicy("172.29.0.0/24", "172.29.0.1", nil, func(string, string, uint16, bool) bool { return false })
	require.NoError(t, err)
	defer n.Close()
	n.egress.activateSource("172.29.0.2")
	require.NoError(t, n.Expose("tcp", "127.0.0.1:0", "172.29.0.2:8080"))
	listener := n.published["tcp/127.0.0.1:0"].listener.(net.Listener)
	host, err := net.Dial("tcp", listener.Addr().String())
	require.NoError(t, err)
	defer host.Close()
	require.Eventually(t, func() bool { n.egress.mu.Lock(); defer n.egress.mu.Unlock(); return len(n.egress.flows) == 1 }, time.Second, time.Millisecond)
	n.egress.closeSource("172.29.0.2")
	host.SetReadDeadline(time.Now().Add(time.Second))
	var buf [1]byte
	_, err = host.Read(buf[:])
	require.Error(t, err)
	if e, ok := err.(net.Error); ok {
		require.False(t, e.Timeout(), "accepted host connection leaked after VM removal")
	}
	require.NoError(t, n.Unexpose("tcp", "127.0.0.1:0"))
}

func TestOwnedTCPPreservesHalfClose(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	client, err := net.Dial("tcp4", ln.Addr().String())
	require.NoError(t, err)
	defer client.Close()
	left, err := ln.Accept()
	require.NoError(t, err)
	remote, err := net.Dial("tcp4", ln.Addr().String())
	require.NoError(t, err)
	defer remote.Close()
	right, err := ln.Accept()
	require.NoError(t, err)
	for _, c := range []net.Conn{client, left, remote, right} {
		require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
	}
	p := newEgressPool()
	p.activateSource("vm")
	f := p.reserve("vm")
	require.True(t, f.add(left))
	require.True(t, f.add(right))
	defer f.close()
	done := make(chan struct{})
	go func() { f.duplex(left, right); close(done) }()
	_, err = client.Write([]byte("request"))
	require.NoError(t, err)
	require.NoError(t, client.(*net.TCPConn).CloseWrite())
	request, err := io.ReadAll(remote)
	require.NoError(t, err)
	require.Equal(t, "request", string(request))
	_, err = remote.Write([]byte("final response"))
	require.NoError(t, err)
	require.NoError(t, remote.(*net.TCPConn).CloseWrite())
	reply, err := io.ReadAll(client)
	require.NoError(t, err)
	require.Equal(t, "final response", string(reply))
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("proxy did not release completed halves")
	}
}

func TestCopyStreamMovesEveryByte(t *testing.T) {
	src, srcPeer := net.Pipe()
	dst, dstPeer := net.Pipe()
	payload := make([]byte, 3<<20+17) // several pooled buffers and a tail
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	go func() {
		_, _ = srcPeer.Write(payload)
		srcPeer.Close()
	}()
	got := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(dstPeer)
		got <- b
	}()
	n, err := copyStream(dst, src)
	require.NoError(t, err)
	require.Equal(t, int64(len(payload)), n)
	dst.Close()
	require.Equal(t, payload, <-got)

	// A failed write reports a wrapped error.
	src, srcPeer = net.Pipe()
	dst, dstPeer = net.Pipe()
	dstPeer.Close()
	go func() { _, _ = srcPeer.Write([]byte("x")); srcPeer.Close() }()
	_, err = copyStream(dst, src)
	require.ErrorIs(t, err, io.ErrClosedPipe)
}
