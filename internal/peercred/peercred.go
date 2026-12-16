package peercred

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync"
)

// lookupOwner is LoopbackOwner; tests count its calls.
var lookupOwner = LoopbackOwner

type connKey struct{}

// connOwner is the owner of one connection's client socket, looked up the
// first time a request on the connection asks for it and kept for the
// connection's life, a failed lookup included.
type connOwner struct {
	once          sync.Once
	local, remote *net.TCPAddr
	owner         string
}

func (c *connOwner) get() string {
	c.once.Do(func() { c.owner = ownerOf(c.local, c.remote) })
	return c.owner
}

// ConnContext is for http.Server.ConnContext: it lets the requests of a
// loopback connection share one owner lookup instead of one each.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	remote, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok || !remote.IP.IsLoopback() {
		return ctx
	}
	local, ok := c.LocalAddr().(*net.TCPAddr)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, connKey{}, &connOwner{local: local, remote: remote})
}

// HTTPLoopbackOwner returns "uid:<n>" for a request that reached a server over
// loopback TCP from a socket whose owner can be found, and "" otherwise. On a
// server using ConnContext the lookup is made once per connection.
func HTTPLoopbackOwner(r *http.Request) string {
	if c, ok := r.Context().Value(connKey{}).(*connOwner); ok {
		return c.get()
	}
	remote, err := net.ResolveTCPAddr("tcp", r.RemoteAddr)
	if err != nil || !remote.IP.IsLoopback() {
		return ""
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if !ok || local == nil {
		return ""
	}
	return ownerOf(local, remote)
}

func ownerOf(local, remote *net.TCPAddr) string {
	if uid, ok := lookupOwner(local, remote); ok {
		return "uid:" + strconv.FormatUint(uint64(uid), 10)
	}
	return ""
}
