package peercred

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHTTPLoopbackOwner(t *testing.T) {
	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got <- HTTPLoopbackOwner(r)
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL) //nolint:noctx // test client
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, "uid:"+strconv.Itoa(os.Getuid()), <-got)
}

func TestHTTPLoopbackOwner_NotLoopback(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	require.Empty(t, HTTPLoopbackOwner(r))
	r.RemoteAddr = "127.0.0.1:1234" // no local address in the context
	require.Empty(t, HTTPLoopbackOwner(r))
}
