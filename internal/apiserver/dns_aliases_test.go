//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/vm"
)

// DNS.List carries the aliases a VM answers to, such as a compose
// service's name, which DNS.Resolve already resolves.
func TestDNSListCarriesAliases(t *testing.T) {
	e := newFaultEnv(t)
	ctx := context.Background()
	v, err := e.mgr.Create(ctx, vm.Config{ImagePath: "/tmp/a.img", Memory: "128M", Name: "web-1",
		NetworkName: faultNet, IPAddress: "10.100.0.5", NetworkAliases: []string{"web"}})
	require.NoError(t, err)
	require.NoError(t, e.mgr.Start(ctx, v.ID))

	out, rpcErr := e.s.handleDNSList(nil)
	require.Nil(t, rpcErr)
	recs, ok := out.([]api.DNSRecord)
	require.True(t, ok)
	require.Len(t, recs, 1)
	require.Equal(t, []string{"web"}, recs[0].Aliases)
}
