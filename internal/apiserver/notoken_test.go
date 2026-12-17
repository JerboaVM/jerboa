//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/network"
	"github.com/AitorConS/jerboa/internal/vm"
)

// startNoTokenServer serves endpoint without a token and returns the address
// a client dials.
func startNoTokenServer(t *testing.T, endpoint string) string {
	t.Helper()
	netStore, err := network.NewStore(t.TempDir())
	require.NoError(t, err)
	s, err := NewServer(vm.NewMockManager(), netStore, endpoint, nil, "test")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = s.Serve(ctx) }()
	if s.listener.Addr().Network() == "tcp" {
		return "tcp://" + s.listener.Addr().String()
	}
	return endpoint
}

// A token in the client's environment, meant for another daemon, does not
// lock the user out of a daemon that serves a Unix socket without one: who
// may use the socket is decided by its permissions, not by a token. Over TCP,
// where the token is what keeps other local processes out, the client still
// refuses an endpoint that cannot prove it holds the token, and says what to
// do instead of naming a missing RPC method.
func TestDialWithAToken_DaemonWithoutOne(t *testing.T) {
	t.Run("unix socket", func(t *testing.T) {
		dir, err := os.MkdirTemp("/tmp", "jnt")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		endpoint := startNoTokenServer(t, "unix://"+filepath.Join(dir, "d.sock"))
		c, err := api.DialWithToken(endpoint, "a-token-for-another-daemon")
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		_, err = c.List(context.Background())
		require.NoError(t, err)
		ver, err := c.DaemonVersion(context.Background())
		require.NoError(t, err)
		require.Equal(t, "test", ver)
	})
	// A socket in a directory other users can write to (/tmp) may have been
	// bound by one of them: there the token still decides.
	t.Run("unix socket in a shared directory", func(t *testing.T) {
		dir, err := os.MkdirTemp("/tmp", "jnt")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		require.NoError(t, os.Chmod(dir, 0o1777))
		endpoint := startNoTokenServer(t, "unix://"+filepath.Join(dir, "d.sock"))
		_, err = api.DialWithToken(endpoint, "a-token-for-another-daemon")
		require.ErrorContains(t, err, "takes no token and its socket is in a directory other users can write to")
	})
	t.Run("tcp", func(t *testing.T) {
		endpoint := startNoTokenServer(t, "tcp://127.0.0.1:0")
		_, err := api.DialWithToken(endpoint, "a-token-for-another-daemon")
		require.Error(t, err)
		require.ErrorContains(t, err, "takes no token")
		require.ErrorContains(t, err, "JERBOA_AUTH_TOKEN")
		require.NotContains(t, err.Error(), "Auth.Challenge")
	})
}
