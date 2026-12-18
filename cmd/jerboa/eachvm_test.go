package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// stop and rm take several VMs, as Docker's do: a failure does not stop the
// others, each is reported, and the command fails when any did.
func TestStopAndRmTakeSeveralVMs(t *testing.T) {
	for _, tc := range []struct{ cmd, method string }{{"stop", "VM.Stop"}, {"rm", "VM.Remove"}} {
		t.Run(tc.cmd, func(t *testing.T) {
			d := fdNew(t)
			var ids []string
			d.on(tc.method, func(_ int, req api.Request) fdReply {
				var p api.IDParams
				_ = json.Unmarshal(req.Params, &p)
				ids = append(ids, p.ID)
				if p.ID == "bad" {
					return fdReply{rpcErr: &api.RPCError{Code: -32000, Message: "vm bad not found"}}
				}
				return fdReply{result: map[string]any{}}
			})
			res := fdRun(t, d.endpoint, tc.cmd, "a", "bad", "c")
			require.Error(t, res.err)
			require.Contains(t, res.err.Error(), "1 of 3 VMs failed")
			require.Equal(t, []string{"a", "bad", "c"}, ids)
			require.Equal(t, "a\nc\n", res.stdout)
			require.Contains(t, res.stderr, tc.cmd+" bad: vm bad not found")

			res = fdRun(t, d.endpoint, tc.cmd, "a")
			require.NoError(t, res.err)
			require.Empty(t, res.stdout, "one VM prints nothing, as before")
		})
	}
}

// network rm and volume rm take several names too: a failure does not stop
// the others, each is reported, and the command fails when any did.
func TestNetworkAndVolumeRmTakeSeveralNames(t *testing.T) {
	for _, tc := range []struct {
		args                 []string
		method, plural, done string
	}{
		{[]string{"network", "rm"}, "Network.Remove", "networks", "removed "},
		{[]string{"volume", "rm"}, "Volume.Remove", "volumes", ""},
	} {
		t.Run(tc.method, func(t *testing.T) {
			d := fdNew(t)
			var names []string
			d.on(tc.method, func(_ int, req api.Request) fdReply {
				var p struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(req.Params, &p)
				names = append(names, p.Name)
				if p.Name == "bad" {
					return fdReply{rpcErr: &api.RPCError{Code: -32000, Message: "bad is in use"}}
				}
				return fdReply{result: map[string]any{}}
			})
			res := fdRun(t, d.endpoint, append(tc.args, "a", "bad", "c")...)
			require.Error(t, res.err)
			require.Contains(t, res.err.Error(), "1 of 3 "+tc.plural+" failed")
			require.Equal(t, []string{"a", "bad", "c"}, names)
			require.Equal(t, tc.done+"a\n"+tc.done+"c\n", res.stdout)
			require.Contains(t, res.stderr, strings.Join(tc.args, " ")+" bad: bad is in use")

			res = fdRun(t, d.endpoint, append(tc.args, "a")...)
			require.NoError(t, res.err)
			require.Equal(t, tc.done+"a\n", res.stdout, "one name prints what it did, as before")
		})
	}
}
