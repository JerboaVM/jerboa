package peercred

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// Requests on one kept-alive connection share a single owner lookup.
func TestConnContext_OneLookupPerConnection(t *testing.T) {
	var lookups atomic.Int64
	prev := lookupOwner
	lookupOwner = func(_, _ *net.TCPAddr) (uint32, bool) { lookups.Add(1); return 1000, true }
	t.Cleanup(func() { lookupOwner = prev })

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, HTTPLoopbackOwner(r))
	}))
	srv.Config.ConnContext = ConnContext
	srv.Start()
	defer srv.Close()

	client := srv.Client()
	for range 3 {
		resp, err := client.Get(srv.URL) //nolint:noctx // test client
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		_ = resp.Body.Close()
		require.Equal(t, "uid:1000", string(body))
	}
	require.Equal(t, int64(1), lookups.Load())
}

// A failed lookup is kept for the connection: its requests stay unknown.
func TestConnContext_FailedLookupIsKept(t *testing.T) {
	var lookups atomic.Int64
	prev := lookupOwner
	lookupOwner = func(_, _ *net.TCPAddr) (uint32, bool) { lookups.Add(1); return 0, false }
	t.Cleanup(func() { lookupOwner = prev })
	c := &connOwner{local: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}}
	require.Empty(t, c.get())
	require.Empty(t, c.get())
	require.Equal(t, int64(1), lookups.Load())
}
