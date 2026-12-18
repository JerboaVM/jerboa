package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// --discard-volume-changes reaches the daemon as discard_volume_changes;
// without it the request is the one earlier versions sent, so a daemon
// refuses a volume that changed.
func TestSnapshotRestoreDiscardVolumeChanges(t *testing.T) {
	d := fdNew(t).
		on("VM.Inspect", fdOK(api.VMDetail{ID: "vm-1", State: "stopped"})).
		on("Snapshot.Inspect", fdOK(api.SnapshotInfo{Name: "snap", VMID: "vm-1"})).
		on("VM.SnapshotRestore", fdOK(api.VMInfo{ID: "vm-1"}))

	res := fdRun(t, d.endpoint, "snapshot", "restore", "vm-1", "snap")
	require.NoError(t, res.err)
	var raw map[string]json.RawMessage
	d.params("VM.SnapshotRestore", 0, &raw)
	require.NotContains(t, raw, "discard_volume_changes")

	res = fdRun(t, d.endpoint, "snapshot", "restore", "vm-1", "snap", "--discard-volume-changes")
	require.NoError(t, res.err)
	var p api.SnapshotParams
	d.params("VM.SnapshotRestore", 1, &p)
	require.Equal(t, api.SnapshotParams{ID: "vm-1", Name: "snap", DiscardVolumeChanges: true}, p)
}

// snapshot ls shows sizes as other listings do and the VM by its name when
// it has one.
func TestSnapshotListIsReadable(t *testing.T) {
	d := fdNew(t).on("Snapshot.List", fdOK([]api.SnapshotInfo{
		{Name: "s1", VMID: "0123456789ab", VMName: "web", SizeBytes: 3 << 20},
		{Name: "s2", VMID: "ba9876543210", SizeBytes: 512},
	}))
	res := fdRun(t, d.endpoint, "snapshot", "ls")
	require.NoError(t, res.err)
	require.Regexp(t, `s1\s+web\s+.*3\.0M`, res.stdout)
	require.Regexp(t, `s2\s+ba9876543210\s+`, res.stdout)
	require.NotContains(t, res.stdout, "3145728")
}

// snapshot create says it is capturing only once the capture can start: a
// bad name or a VM that is not running is refused first.
func TestSnapshotCreateChecksBeforeCapturing(t *testing.T) {
	notFound := fdFail(-32000, "snapshot snap not found")
	d := fdNew(t).
		on("VM.Inspect", fdOK(api.VMDetail{ID: "vm-1", State: "stopped", Network: "net"})).
		on("Snapshot.Inspect", notFound).
		on("VM.SnapshotCreate", fdOK(api.SnapshotInfo{Name: "snap"}))
	res := fdRun(t, d.endpoint, "snapshot", "create", "vm-1", "Bad Name")
	fdRequireCleanFailure(t, res, "invalid")
	require.NotContains(t, res.stderr, "Capturing")
	res = fdRun(t, d.endpoint, "snapshot", "create", "vm-1", "snap")
	fdRequireCleanFailure(t, res, "VM vm-1 is stopped")
	require.NotContains(t, res.stderr, "Capturing")
	require.Zero(t, d.count("VM.SnapshotCreate"))

	// What the daemon would refuse for what inspect shows is refused before
	// the capture is announced: a name already taken, a VM with no Jerboa
	// network, a VM sharing host folders live.
	for _, c := range []struct {
		name    string
		detail  api.VMDetail
		inspect fdHandler
		msg     string
	}{
		{"name taken", api.VMDetail{ID: "vm-1", State: "running", Network: "net"}, fdOK(api.SnapshotInfo{Name: "snap"}), "snapshot snap already exists"},
		{"no network", api.VMDetail{ID: "vm-1", State: "running"}, notFound, "named Jerboa network"},
		{"shared folder", api.VMDetail{ID: "vm-1", State: "running", Network: "net", SharedFolders: []api.SharedFolderSpec{{GuestPath: "/data"}}}, notFound, "shares host folders"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := fdNew(t).on("VM.Inspect", fdOK(c.detail)).on("Snapshot.Inspect", c.inspect).
				on("VM.SnapshotCreate", fdOK(api.SnapshotInfo{Name: "snap"}))
			res := fdRun(t, d.endpoint, "snapshot", "create", "vm-1", "snap")
			fdRequireCleanFailure(t, res, c.msg)
			require.NotContains(t, res.stderr, "Capturing")
			require.Zero(t, d.count("VM.SnapshotCreate"))
		})
	}

	for _, detail := range []api.VMDetail{
		{ID: "vm-1", State: "running", Network: "net"},
		{ID: "vm-1", State: "running", IPAddress: "10.100.0.5"}, // a daemon from before the network field
	} {
		d = fdNew(t).
			on("VM.Inspect", fdOK(detail)).
			on("Snapshot.Inspect", notFound).
			on("VM.SnapshotCreate", fdOK(api.SnapshotInfo{Name: "snap", VMID: "vm-1", SizeBytes: 2 << 20}))
		res = fdRun(t, d.endpoint, "snapshot", "create", "vm-1", "snap")
		require.NoError(t, res.err)
		require.Contains(t, res.stderr, "Capturing snapshot snap")
		require.Contains(t, res.stdout, "created snap (2.0M) from VM vm-1")
	}
}

// snapshot restore says it is restoring only once the restore can start: a
// VM that is not stopped or a snapshot that does not exist is refused first.
func TestSnapshotRestoreChecksBeforeRestoring(t *testing.T) {
	notFound := fdFail(-32000, "snapshot snap not found")
	for _, c := range []struct {
		name    string
		state   string
		inspect fdHandler
		msg     string
	}{
		{"running", "running", fdOK(api.SnapshotInfo{Name: "snap", VMID: "vm-1"}), "VM vm-1 is running; restore is in place and requires a stopped VM"},
		{"no snapshot", "stopped", notFound, "snapshot snap not found"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := fdNew(t).
				on("VM.Inspect", fdOK(api.VMDetail{ID: "vm-1", State: c.state})).
				on("Snapshot.Inspect", c.inspect).
				on("VM.SnapshotRestore", fdOK(api.VMInfo{ID: "vm-1"}))
			res := fdRun(t, d.endpoint, "snapshot", "restore", "vm-1", "snap")
			fdRequireCleanFailure(t, res, c.msg)
			require.NotContains(t, res.stderr, "Restoring")
			require.Zero(t, d.count("VM.SnapshotRestore"))
		})
	}
}
