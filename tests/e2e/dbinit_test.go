//go:build e2e

package e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql" // the MySQL protocol, as a client of the guest
	_ "github.com/lib/pq"              // the PostgreSQL protocol, as a client of the guest
	"github.com/stretchr/testify/require"
)

// dbInitTimeout is the daemon's bound on a first run's initialization
// (internal/apiserver/dbinit.go).
const dbInitTimeout = 3 * time.Minute

// dbFakeInit makes the fsprobe image an image with [init]: its program
// plays the server (FSPROBE_PG) or exits (FSPROBE_EXIT), so the daemon's
// initialization can be driven into its failure paths without a database.
const dbFakeInit = `[init]
engine = "postgres"
data = "/data"
port = 5432
user = "postgres"
password = "postgres"
database = "postgres"
`

// volumeDisk returns the disk of a volume.
func (e *env) volumeDisk(name string) string {
	e.t.Helper()
	var v struct {
		DiskPath string `json:"disk_path"`
	}
	out := e.ok("volume", "inspect", name)
	require.NoErrorf(e.t, json.Unmarshal([]byte(out), &v), "jerboa volume inspect %s printed:\n%s", name, out)
	require.NotEmpty(e.t, v.DiskPath)
	return v.DiskPath
}

// initRecord reports whether the daemon recorded the volume as initialized.
func (e *env) initRecord(volume string) bool {
	e.t.Helper()
	_, err := os.Stat(filepath.Join(filepath.Dir(e.volumeDisk(volume)), "jerboa-init.json"))
	if os.IsNotExist(err) {
		return false
	}
	require.NoError(e.t, err)
	return true
}

// requireNoInitLeftovers fails if a failed initialization left a VM, a
// configuration volume, or a record.
func (e *env) requireNoInitLeftovers(volume string) {
	e.t.Helper()
	require.Empty(e.t, e.ps(), "a failed initialization left a VM")
	require.Empty(e.t, e.configVolumeDirs(), "a failed initialization left a configuration volume")
	require.False(e.t, e.initRecord(volume), "a failed initialization recorded the volume as initialized")
}

// TestDBInitFailures drives the initialization of a first run into its
// failures with a stand-in for the server: each fails the run with an error
// that says what happened, records nothing and leaves nothing behind.
func TestDBInitFailures(t *testing.T) {
	e := newEnv(t)
	e.buildFSProbe("dbfake", dbFakeInit)
	netName, _ := e.network()
	e.ok("volume", "create", "pgfake", "--size", "64M")
	secret := newSecret(t)
	run := func(extra ...string) result {
		args := append([]string{"run", "dbfake", "--network", netName, "--name", "db", "-p", fmt.Sprintf("127.0.0.1:%d:8080", freePort(t)),
			"-v", "pgfake:/data", "-e", "POSTGRES_PASSWORD=" + secret}, extra...)
		return e.runFor(dbInitTimeout+2*time.Minute, args...)
	}

	t.Run("without a volume on the data directory the run is refused", func(t *testing.T) {
		out := e.fails("run", "dbfake", "--network", netName, "-e", "POSTGRES_PASSWORD="+secret)
		require.Contains(t, out, "POSTGRES_PASSWORD")
		require.Contains(t, out, "/data", "the error says where the volume goes")
		require.NotContains(t, out, secret)
		require.Empty(t, e.ps())
	})

	t.Run("a server that stops while starting", func(t *testing.T) {
		start := time.Now()
		res := run("-e", "FSPROBE_EXIT=1")
		require.Equalf(t, 1, res.code, "the run must fail:\n%s", res.all())
		out := res.all()
		require.Contains(t, out, "initialize the postgres database on volume pgfake")
		require.Contains(t, out, "seeded", "the error suggests the likely cause")
		require.NotContains(t, out, secret, "the error holds the password")
		require.Less(t, time.Since(start), time.Minute, "a server that stopped is not waited for")
		e.requireNoInitLeftovers("pgfake")
	})

	t.Run("md5 authentication is refused", func(t *testing.T) {
		start := time.Now()
		res := run("-e", "FSPROBE_PG=md5")
		require.Equalf(t, 1, res.code, "the run must fail:\n%s", res.all())
		out := res.all()
		require.Contains(t, out, "md5")
		require.Contains(t, out, "scram-sha-256", "the error says what to use instead")
		require.NotContains(t, out, secret)
		require.Less(t, time.Since(start), time.Minute, "an md5 server is refused at once, not retried until the deadline")
		e.requireNoInitLeftovers("pgfake")
		require.NotContains(t, e.daemonLog(), secret)
	})

	t.Run("the initialization is bounded, and holds the daemon's runs meanwhile", func(t *testing.T) {
		slow(t)
		e.buildFSProbe("fsprobe-plain", "")
		// A server that takes the connection and never answers.
		const started = "database initialization: started"
		before := strings.Count(e.daemonLog(), started)
		start := time.Now()
		var res result
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); res = run("-e", "FSPROBE_PG=silent") }()
		// A second run, without initialization, waits for the first.
		require.Eventually(t, func() bool { return strings.Count(e.daemonLog(), started) > before },
			2*time.Minute, 100*time.Millisecond, "the initialization never started")
		otherRes := e.runFor(dbInitTimeout+2*time.Minute, "run", "fsprobe-plain", "--network", netName, "--name", "other")
		otherDone := time.Now()
		require.Zerof(t, otherRes.code, "the run that waited failed:\n%s", otherRes.all())
		wg.Wait()
		took := time.Since(start)
		require.Equalf(t, 1, res.code, "the run must fail:\n%s", res.all())
		require.Contains(t, res.all(), "not ready")
		require.GreaterOrEqual(t, took, dbInitTimeout-5*time.Second, "the initialization gave up before its bound")
		require.Less(t, took, dbInitTimeout+90*time.Second, "the initialization went on past its bound")
		require.GreaterOrEqual(t, otherDone.Sub(start), dbInitTimeout-5*time.Second, "another run went ahead during the initialization")
		e.stopAndRemove("other")
		e.requireNoInitLeftovers("pgfake")
	})
}

// dbEngine is a real database image the suite initializes.
type dbEngine struct {
	name   string // image and testdata/images directory
	pkg    string // the package its data volume is seeded from
	data   string // where the data volume goes
	port   int
	driver string
	// dsn is how a client logs in.
	dsn func(addr, user, password, db string) string
}

var postgresEngine = dbEngine{
	name: "postgres", pkg: "postgresql:18.7", data: "/var/lib/postgresql/data", port: 5432, driver: "postgres",
	dsn: func(addr, user, password, db string) string {
		host, port, _ := strings.Cut(addr, ":")
		return fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable connect_timeout=10", host, port, user, password, db)
	},
}

var mysqlEngine = dbEngine{
	name: "mysql", pkg: "mysql:8.4.11", data: "/var/lib/mysql", port: 3306, driver: "mysql",
	dsn: func(addr, user, password, db string) string {
		// Without TLS the driver asks the server for its RSA key for the
		// full caching_sha2_password exchange.
		return fmt.Sprintf("%s:%s@tcp(%s)/%s?timeout=10s&readTimeout=30s", user, password, addr, db)
	},
}

// dbQuery logs in and returns the first column of the first row of q.
func dbQuery(e dbEngine, addr, user, password, db, q string) (string, error) {
	conn, err := sql.Open(e.driver, e.dsn(addr, user, password, db))
	if err != nil {
		return "", fmt.Errorf("open: %w", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var v string
	if err := conn.QueryRowContext(ctx, q).Scan(&v); err != nil {
		return "", err
	}
	return v, nil
}

func dbExec(e dbEngine, addr, user, password, db string, stmts ...string) error {
	conn, err := sql.Open(e.driver, e.dsn(addr, user, password, db))
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for _, s := range stmts {
		if _, err := conn.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("%s: %w", s, err)
		}
	}
	return nil
}

// dbServer is a database VM published on a loopback port.
type dbServer struct {
	id   string
	addr string
}

// requireDB skips a test of a real database unless JERBOA_E2E_DB=1: it
// downloads the packages from Jerboa's first-party index (the network) and
// boots servers of a GiB of memory.
func requireDB(t *testing.T) {
	t.Helper()
	if os.Getenv("JERBOA_E2E_DB") == "" {
		t.Skip("real databases: set JERBOA_E2E_DB=1 to run (downloads postgresql 18.7 and mysql 8.4.11 from the first-party package index)")
	}
}

// dbSetup builds the engine's image and returns the env it lives in.
func dbSetup(t *testing.T, eng dbEngine) (*env, string) {
	t.Helper()
	requireDB(t)
	// Packages come from the Internet; the guests still have no upstream.
	e := newEnv(t)
	dir := filepath.Join(e.root, "img-"+eng.name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	toml, err := os.ReadFile(filepath.Join("testdata", "images", eng.name, "unikernel.toml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "unikernel.toml"), toml, 0o600))
	e.runOK(20*time.Minute, buildArgs(dir, eng.name)...)
	netName, _ := e.network()
	return e, netName
}

// runOK is ok with a longer bound, for downloads and first runs.
func (e *env) runOK(timeout time.Duration, args ...string) string {
	e.t.Helper()
	res := e.runFor(timeout, args...)
	require.Zerof(e.t, res.code, "jerboa %s failed (exit %d)\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), res.code, res.stdout, res.stderr)
	return res.stdout
}

// seedVolume makes a volume holding the engine's data directory as its
// package made it.
func (e *env) seedVolume(eng dbEngine, name string) {
	e.t.Helper()
	args := []string{"volume", "create", name, "--size", "2G", "--seed-pkg", eng.pkg, "--pkg-source", "jerboa", "--src", eng.data}
	e.runOK(20*time.Minute, args...)
}

// startDB runs the engine's image on volume with env and waits until the
// server answers a login as user.
func (e *env) startDB(eng dbEngine, netName, name, volume string, env []string) (dbServer, result) {
	e.t.Helper()
	port := freePort(e.t)
	args := []string{"run", eng.name, "--network", netName, "--name", name,
		"-p", fmt.Sprintf("127.0.0.1:%d:%d", port, eng.port), "-v", volume + ":" + eng.data}
	for _, kv := range env {
		args = append(args, "-e", kv)
	}
	res := e.runFor(dbInitTimeout+3*time.Minute, args...)
	srv := dbServer{id: strings.TrimSpace(res.stdout), addr: fmt.Sprintf("127.0.0.1:%d", port)}
	if res.code == 0 {
		e.vmIDs[srv.id] = true
	}
	return srv, res
}

// waitLogin waits until user can log in to the server, and returns the
// last error otherwise.
func waitLogin(eng dbEngine, srv dbServer, user, password, db string, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		_, err := dbQuery(eng, srv.addr, user, password, db, "select 1")
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(time.Second)
	}
}

// TestDBInitPostgres initializes a real PostgreSQL from POSTGRES_* on its
// first run, and never again on that volume.
func TestDBInitPostgres(t *testing.T) {
	testDBInit(t, postgresEngine, dbCase{
		first: func(pw string) []string {
			return []string{"POSTGRES_PASSWORD=" + pw, "POSTGRES_USER=app", "POSTGRES_DB=shop"}
		},
		again:     func(pw string) []string { return []string{"POSTGRES_PASSWORD=" + pw} },
		user:      "app",
		db:        "shop",
		defUser:   "postgres",
		defPass:   "postgres",
		defDB:     "postgres",
		whoami:    "select current_user || '@' || current_database()",
		wantWho:   "app@shop",
		create:    []string{"create table made (v text)", "insert into made values ('by the first run')"},
		readBack:  "select v from made",
		secretEnv: []string{"POSTGRES_PASSWORD"},
	})
}

// TestDBInitMySQL initializes a real MySQL from MYSQL_* on its first run,
// and never again on that volume.
func TestDBInitMySQL(t *testing.T) {
	testDBInit(t, mysqlEngine, dbCase{
		first: func(pw string) []string {
			return []string{"MYSQL_ROOT_PASSWORD=" + pw, "MYSQL_DATABASE=shop", "MYSQL_USER=app", "MYSQL_PASSWORD=" + pw + "-app"}
		},
		again:      func(pw string) []string { return []string{"MYSQL_ROOT_PASSWORD=" + pw} },
		user:       "app",
		appSuffix:  "-app",
		rootUser:   "root",
		db:         "shop",
		defUser:    "root",
		defPass:    "root",
		defDB:      "mysql",
		whoami:     "select concat(current_user(), ' ', database())",
		wantWho:    "app@% shop",
		create:     []string{"create table made (v varchar(64))", "insert into made values ('by the first run')"},
		readBack:   "select v from made",
		secretEnv:  []string{"MYSQL_ROOT_PASSWORD", "MYSQL_PASSWORD"},
		mysqlStyle: true,
	})
}

type dbCase struct {
	first, again func(pw string) []string
	// user logs in to db with the first run's password (plus appSuffix);
	// rootUser, when set, logs in with the first password as it is.
	user, appSuffix, rootUser, db string
	// The account the package's data directory was made with.
	defUser, defPass, defDB string
	whoami, wantWho         string
	create                  []string
	readBack                string
	secretEnv               []string
	mysqlStyle              bool
}

func testDBInit(t *testing.T, eng dbEngine, c dbCase) {
	e, netName := dbSetup(t, eng)
	pw := newSecret(t)
	appPW := pw + c.appSuffix
	e.seedVolume(eng, "data1")

	var first dbServer
	t.Run("the first run initializes, and the package's account no longer logs in", func(t *testing.T) {
		start := time.Now()
		srv, res := e.startDB(eng, netName, "db", "data1", c.first(pw))
		require.Zerof(t, res.code, "the first run failed:\n%s\ndaemon log:\n%s", res.all(), tail(e.daemonLog(), 8<<10))
		t.Logf("first run with initialization: %s", time.Since(start).Round(time.Second))
		require.Contains(t, res.all(), "initialized the "+eng.name+" database on volume data1")
		require.NotContains(t, res.all(), pw)
		first = srv
		require.NoError(t, waitLogin(eng, srv, c.user, appPW, c.db, 2*time.Minute), "the new account does not log in")
		who, err := dbQuery(eng, srv.addr, c.user, appPW, c.db, c.whoami)
		require.NoError(t, err)
		require.Equal(t, c.wantWho, who)
		if c.rootUser != "" {
			_, err := dbQuery(eng, srv.addr, c.rootUser, pw, c.defDB, "select 1")
			require.NoError(t, err, "root does not log in with MYSQL_ROOT_PASSWORD")
		}
		_, err = dbQuery(eng, srv.addr, c.defUser, c.defPass, c.defDB, "select 1")
		require.Errorf(t, err, "%s/%s, the package's account, still logs in", c.defUser, c.defPass)
		require.True(t, e.initRecord("data1"))
		require.NoError(t, dbExec(eng, srv.addr, c.user, appPW, c.db, c.create...))

		// The passwords are nowhere the daemon shows or keeps.
		require.NotContains(t, e.ok("inspect", srv.id), pw)
		require.NotContains(t, e.logs(srv.id), pw)
		require.NotContains(t, e.daemonLog(), pw)
		for _, v := range c.secretEnv {
			require.NotContains(t, e.ok("inspect", srv.id), v+"=")
		}
		for _, hit := range filesHolding(t, e.home, pw) {
			// The data directory stores a hash, never the password; the
			// configuration volumes hold nothing of it for a database
			// image (the MySQL statements went with the boot that ran them).
			t.Errorf("the password is in %s", hit)
		}
		e.ok("stop", srv.id)
		e.waitState(srv.id, "stopped", 2*time.Minute)
		e.ok("rm", srv.id)
	})

	t.Run("a later run with another password changes nothing", func(t *testing.T) {
		if first.id == "" {
			t.Skip("needs the first run")
		}
		other := newSecret(t)
		srv, res := e.startDB(eng, netName, "db", "data1", c.again(other))
		require.Zerof(t, res.code, "the second run failed:\n%s", res.all())
		require.Contains(t, res.all(), "not applied", "the run says the variables were ignored")
		require.NoError(t, waitLogin(eng, srv, c.user, appPW, c.db, 3*time.Minute), "the first run's account no longer logs in")
		v, err := dbQuery(eng, srv.addr, c.user, appPW, c.db, c.readBack)
		require.NoError(t, err)
		require.Equal(t, "by the first run", v, "the data of the first run")
		login := c.user
		if c.rootUser != "" {
			login = c.rootUser
		}
		_, err = dbQuery(eng, srv.addr, login, other, c.defDB, "select 1")
		require.Error(t, err, "a second run changed the password")
		e.ok("stop", srv.id)
		e.waitState(srv.id, "stopped", 2*time.Minute)
		e.ok("rm", srv.id)
	})

	t.Run("two runs at once on new volumes are each initialized once", func(t *testing.T) {
		e.seedVolume(eng, "data2")
		e.seedVolume(eng, "data3")
		var wg sync.WaitGroup
		srvs := make([]dbServer, 2)
		ress := make([]result, 2)
		pws := []string{newSecret(t), newSecret(t)}
		for i, vol := range []string{"data2", "data3"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				srvs[i], ress[i] = e.startDB(eng, netName, "db-"+vol, vol, c.first(pws[i]))
			}()
		}
		wg.Wait()
		for i, vol := range []string{"data2", "data3"} {
			require.Zerof(t, ress[i].code, "run on %s failed:\n%s", vol, ress[i].all())
			require.Contains(t, ress[i].all(), "initialized the "+eng.name+" database on volume "+vol)
			require.NoError(t, waitLogin(eng, srvs[i], c.user, pws[i]+c.appSuffix, c.db, 3*time.Minute), "the account of the run on %s", vol)
			// Each volume has its own run's password, not the other's.
			_, err := dbQuery(eng, srvs[i].addr, c.user, pws[1-i]+c.appSuffix, c.db, "select 1")
			require.Error(t, err)
			require.True(t, e.initRecord(vol))
		}
		for _, s := range srvs {
			e.ok("stop", s.id)
			e.waitState(s.id, "stopped", 2*time.Minute)
			e.ok("rm", s.id)
		}
	})

	t.Run("two runs at once on the same new volume initialize it once", func(t *testing.T) {
		e.seedVolume(eng, "data4")
		var wg sync.WaitGroup
		srvs := make([]dbServer, 2)
		ress := make([]result, 2)
		pws := []string{newSecret(t), newSecret(t)}
		for i := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				srvs[i], ress[i] = e.startDB(eng, netName, fmt.Sprintf("same-%d", i), "data4", c.first(pws[i]))
			}()
		}
		wg.Wait()
		initialized := -1
		for i := range 2 {
			if strings.Contains(ress[i].all(), "initialized the "+eng.name+" database on volume data4") {
				require.Equal(t, -1, initialized, "both runs initialized the volume")
				initialized = i
			}
		}
		require.NotEqualf(t, -1, initialized, "no run initialized the volume:\n%s\n%s", ress[0].all(), ress[1].all())
		loser := 1 - initialized
		// The other run is refused (the volume is in use) or ran without
		// initializing: never a second initialization.
		if ress[loser].code == 0 {
			require.Contains(t, ress[loser].all(), "not applied")
		}
		srv := srvs[initialized]
		require.NoError(t, waitLogin(eng, srv, c.user, pws[initialized]+c.appSuffix, c.db, 3*time.Minute))
		_, err := dbQuery(eng, srv.addr, c.user, pws[loser]+c.appSuffix, c.db, "select 1")
		require.Error(t, err, "the run that did not initialize set the password")
		for i := range 2 {
			if ress[i].code == 0 {
				e.ok("stop", srvs[i].id)
				e.waitState(srvs[i].id, "stopped", 2*time.Minute)
				e.ok("rm", srvs[i].id)
			}
		}
	})

	t.Run("a volume the server cannot start on is not recorded", func(t *testing.T) {
		// An empty volume hides the package's data directory: the server
		// does not start, the run says why, and the volume stays
		// uninitialized for a run on a seeded one... of the same name.
		e.ok("volume", "create", "empty", "--size", "256M")
		start := time.Now()
		_, res := e.startDB(eng, netName, "db-empty", "empty", c.first(pw))
		require.Equalf(t, 1, res.code, "a run on an empty volume must fail:\n%s", res.all())
		require.Contains(t, res.all(), "initialize the "+eng.name+" database on volume empty")
		require.NotContains(t, res.all(), pw)
		require.Less(t, time.Since(start), dbInitTimeout+time.Minute)
		e.requireNoInitLeftovers("empty")
	})
}
