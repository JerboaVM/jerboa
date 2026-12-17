//go:build linux || (darwin && arm64) || (windows && amd64)

package tracing

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
)

// The daemon's resource must merge with the SDK's default one whatever
// semantic-conventions version the SDK tags it with.
func TestNewResourceMergesWithSDKDefault(t *testing.T) {
	res, err := newResource("1.2.3")
	require.NoError(t, err)
	require.Equal(t, resource.Default().SchemaURL(), res.SchemaURL())
	got := map[attribute.Key]string{}
	for _, kv := range res.Attributes() {
		got[kv.Key] = kv.Value.String()
	}
	require.Equal(t, "jerboad", got["service.name"])
	require.Equal(t, "1.2.3", got["service.version"])
}

// A collector that does not answer must not keep the daemon from starting.
func TestNewProviderWithUnresponsiveCollector(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := NewProvider(ctx, addr, "test")
	require.NoError(t, err)
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	_ = p.Shutdown(shutCtx) // nothing to flush; a dial error on shutdown is expected
}
