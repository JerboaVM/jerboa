//go:build linux || (darwin && arm64)

package apiserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/dbinit"
	"github.com/AitorConS/jerboa/internal/imageconfig"
	"github.com/AitorConS/jerboa/internal/netconst"
	"github.com/AitorConS/jerboa/internal/vm"
	"github.com/AitorConS/jerboa/internal/volume"
)

const dbSecret = "s3cret-Tr0ub4dor"

// dbEnv is a daemon with a database image whose [init] has engine, and a
// volume "data" for its data directory.
func dbEnv(t *testing.T, engine string) (*faultEnv, string) {
	t.Helper()
	joinDefaultNetwork(t, false)
	e := newFaultEnv(t)
	e.s.burrow = treeBurrow
	e.s.paths.DataDir = t.TempDir()
	init := &imageconfig.Init{Engine: engine, Data: "/var/lib/db", Port: 5432, User: "postgres", Password: "postgres", Database: "postgres"}
	vars := map[string]imageconfig.Var{}
	for _, n := range imageconfig.EngineVars(init) {
		vars[n] = imageconfig.Var{Secret: strings.Contains(n, "PASSWORD")}
	}
	disk := templatedImage(t, &imageconfig.Spec{Version: imageconfig.SpecVersion, Vars: vars, Init: init}, nil)
	_, err := e.vols.Create("data", 4<<20)
	require.NoError(t, err)
	return e, disk
}

func dataVolume() []api.VolumeMountSpec {
	return []api.VolumeMountSpec{{Name: "data", GuestPath: "/var/lib/db"}}
}

// initCall is what the initialization saw.
type initCall struct {
	addr    string
	vm      vm.Config
	initSQL string
}

// recordInit makes the daemon's initialization record its call and answer
// res, err.
func recordInit(e *faultEnv, res dbinit.Result, err error) *[]initCall {
	var calls []initCall
	e.s.initDatabase = func(_ context.Context, _ *dbinit.Plan, addr string, alive func() bool) (dbinit.Result, error) {
		c := initCall{addr: addr}
		for _, v := range e.mgr.List() {
			if v.Cfg.Name == "" && alive() {
				c.vm = v.Cfg
			}
		}
		for _, m := range c.vm.Volumes {
			if data, rerr := os.ReadFile(filepath.Join(m.DiskPath+".d", ".init.sql")); rerr == nil {
				c.initSQL = string(data)
			}
		}
		calls = append(calls, c)
		return res, err
	}
	return &calls
}

func dataDisk(t *testing.T, e *faultEnv) string {
	t.Helper()
	v, err := e.vols.Get("data")
	require.NoError(t, err)
	return v.DiskPath
}

// The first run with POSTGRES_PASSWORD boots the image once on its own,
// reachable only on 127.0.0.1, initializes it, and records it on the
// volume; the run's VM then starts without the secret anywhere.
func TestDBInit_PostgresFirstRun(t *testing.T) {
	e, disk := dbEnv(t, imageconfig.EnginePostgres)
	calls := recordInit(e, dbinit.Result{Applied: true}, nil)
	info, rpcErr := e.run(api.RunParams{Name: "db", ImagePath: disk, Volumes: dataVolume(),
		Env: []string{"POSTGRES_PASSWORD=" + dbSecret, "POSTGRES_USER=app"}})
	require.Nil(t, rpcErr)

	require.Len(t, *calls, 1)
	c := (*calls)[0]
	require.True(t, strings.HasPrefix(c.addr, "127.0.0.1:"), c.addr)
	require.Len(t, c.vm.PortMaps, 1)
	require.Equal(t, "127.0.0.1", c.vm.PortMaps[0].BindAddr)
	require.Equal(t, uint16(5432), c.vm.PortMaps[0].GuestPort)
	require.Contains(t, info.Notices, "initialized the postgres database on volume data from POSTGRES_PASSWORD, POSTGRES_USER")

	// Only the run's VM is left, with one configuration volume.
	vms := e.mgr.List()
	require.Len(t, vms, 1)
	require.Equal(t, "db", vms[0].Cfg.Name)
	require.Len(t, configVolumes(t, e.s), 1)
	rec, ok, err := volume.ReadInit(dataDisk(t, e))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, imageconfig.EnginePostgres, rec.Engine)
	require.True(t, rec.Applied)

	shown, err := json.Marshal(info)
	require.NoError(t, err)
	require.NotContains(t, string(shown), dbSecret)
	record, err := json.Marshal(vms[0].Cfg)
	require.NoError(t, err)
	require.NotContains(t, string(record), dbSecret)

	// The next run on the volume does not initialize it again.
	require.NoError(t, e.mgr.Stop(context.Background(), info.ID))
	require.NoError(t, e.s.removeVM(context.Background(), info.ID))
	info, rpcErr = e.run(api.RunParams{Name: "db", ImagePath: disk, Volumes: dataVolume(),
		Env: []string{"POSTGRES_PASSWORD=other"}})
	require.Nil(t, rpcErr)
	require.Len(t, *calls, 1)
	require.Len(t, info.Notices, 1)
	require.Contains(t, info.Notices[0], "POSTGRES_PASSWORD not applied: the database on volume data was initialized on")
}

// Where a VM publishes ports through a network (Linux), the initialization
// boot takes an address on the default network, and the daemon still
// reaches it through a port forwarded on 127.0.0.1: guest networks are
// switches inside the daemon, and the guest's address is not reachable from
// the host. The address and the network it created go with the boot.
func TestDBInit_ReachedOnLoopbackWhereVMsHaveANetwork(t *testing.T) {
	e, disk := dbEnv(t, imageconfig.EnginePostgres)
	joinDefaultNetwork(t, true)
	calls := recordInit(e, dbinit.Result{Applied: true}, nil)
	info, rpcErr := e.run(api.RunParams{Name: "db", ImagePath: disk, Volumes: dataVolume(),
		Env: []string{"POSTGRES_PASSWORD=" + dbSecret}})
	require.Nil(t, rpcErr)
	require.Len(t, *calls, 1)
	c := (*calls)[0]
	require.True(t, strings.HasPrefix(c.addr, "127.0.0.1:"), "the daemon dials %s, not a forward on the host's loopback", c.addr)
	require.Len(t, c.vm.PortMaps, 1)
	require.Equal(t, "127.0.0.1", c.vm.PortMaps[0].BindAddr)
	require.Equal(t, uint16(5432), c.vm.PortMaps[0].GuestPort)
	require.Equal(t, c.addr, "127.0.0.1:"+strconv.Itoa(int(c.vm.PortMaps[0].HostPort)))
	require.Equal(t, netconst.DefaultNetwork, c.vm.NetworkName, "the forward leads to an address on the default network")
	require.NotEmpty(t, c.vm.IPAddress)
	// The run's VM publishes nothing, so nothing else uses the default
	// network: it goes with the boot, and the boot's address with it.
	require.Empty(t, e.vmByID(info.ID).Cfg.IPAddress)
	_, err := e.nets.Get(netconst.DefaultNetwork)
	require.Error(t, err, "the default network the boot created outlived it")
}

// A data directory initialized before (its first account no longer logs
// in) is left as it was, and recorded so it is not tried again.
func TestDBInit_PostgresInitializedBefore(t *testing.T) {
	e, disk := dbEnv(t, imageconfig.EnginePostgres)
	recordInit(e, dbinit.Result{Applied: false}, nil)
	info, rpcErr := e.run(api.RunParams{ImagePath: disk, Volumes: dataVolume(), Env: []string{"POSTGRES_PASSWORD=" + dbSecret}})
	require.Nil(t, rpcErr)
	require.Contains(t, info.Notices[0], "not applied: the database on volume data was initialized before")
	rec, ok, err := volume.ReadInit(dataDisk(t, e))
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, rec.Applied)
}

// MySQL runs the statements from its init_file: they are on the
// initialization VM's configuration volume, and on no other.
func TestDBInit_MySQLStatements(t *testing.T) {
	e, disk := dbEnv(t, imageconfig.EngineMySQL)
	calls := recordInit(e, dbinit.Result{Applied: true}, nil)
	info, rpcErr := e.run(api.RunParams{Name: "db", ImagePath: disk, Volumes: dataVolume(),
		Env: []string{"MYSQL_ROOT_PASSWORD=" + dbSecret, "MYSQL_DATABASE=shop"}})
	require.Nil(t, rpcErr)
	require.Len(t, *calls, 1)
	require.Contains(t, (*calls)[0].initSQL, dbSecret)
	require.Contains(t, (*calls)[0].initSQL, "CREATE DATABASE IF NOT EXISTS `shop`")

	v, err := e.mgr.Get(info.ID)
	require.NoError(t, err)
	mount, ok := e.s.configVolumeOf(v)
	require.True(t, ok)
	require.Empty(t, string(mustRead(t, filepath.Join(mount.DiskPath+".d", ".init.sql"))), "the run's VM gets no statements")
	require.Len(t, configVolumes(t, e.s), 1, "the initialization's volume is gone")
}

// A failed initialization leaves no VM, no configuration and no record,
// so the next run tries again; its error does not show the password.
func TestDBInit_FailureLeavesNothing(t *testing.T) {
	e, disk := dbEnv(t, imageconfig.EnginePostgres)
	recordInit(e, dbinit.Result{}, errInjected)
	_, rpcErr := e.run(api.RunParams{Name: "db", ImagePath: disk, Volumes: dataVolume(), Env: []string{"POSTGRES_PASSWORD=" + dbSecret}})
	require.NotNil(t, rpcErr)
	require.Contains(t, rpcErr.Message, "initialize the postgres database on volume data")
	require.NotContains(t, rpcErr.Message, dbSecret)
	require.Empty(t, e.mgr.List())
	require.Empty(t, configVolumes(t, e.s))
	_, ok, err := volume.ReadInit(dataDisk(t, e))
	require.NoError(t, err)
	require.False(t, ok)
}

func TestDBInit_Refusals(t *testing.T) {
	e, disk := dbEnv(t, imageconfig.EnginePostgres)
	calls := recordInit(e, dbinit.Result{Applied: true}, nil)

	// Without the engine's variables, nothing is initialized.
	_, rpcErr := e.run(api.RunParams{ImagePath: disk, Volumes: dataVolume()})
	require.Nil(t, rpcErr)

	_, rpcErr = e.run(api.RunParams{ImagePath: disk, Env: []string{"POSTGRES_PASSWORD=x"}})
	requireRPCError(t, rpcErr, -32602, "POSTGRES_PASSWORD initializes the database on its volume: mount one on /var/lib/db")
	_, rpcErr = e.run(api.RunParams{ImagePath: disk, Volumes: []api.VolumeMountSpec{{Name: "data", GuestPath: "/var/lib/db", ReadOnly: true}}, Env: []string{"POSTGRES_PASSWORD=x"}})
	requireRPCError(t, rpcErr, -32602, "read-only")
	_, rpcErr = e.run(api.RunParams{ImagePath: disk, Volumes: dataVolume(), Env: []string{"POSTGRES_USER=app"}})
	requireRPCError(t, rpcErr, -32602, "POSTGRES_PASSWORD is required")

	// A name in use is refused before the image boots.
	_, rpcErr = e.run(api.RunParams{Name: "db", ImagePath: disk})
	require.Nil(t, rpcErr)
	_, rpcErr = e.run(api.RunParams{Name: "db", ImagePath: disk, Volumes: dataVolume(), Env: []string{"POSTGRES_PASSWORD=x"}})
	requireRPCError(t, rpcErr, -32000, "already in use")
	require.Empty(t, *calls)
	require.Len(t, configVolumes(t, e.s), 2)
}
