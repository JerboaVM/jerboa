// Package dbinit initializes the database of an image from the environment
// of its first run, as the official Docker images' entry points do with
// POSTGRES_PASSWORD, MYSQL_ROOT_PASSWORD and the like. A unikernel has no
// entry point: the daemon does it, once, the first time a volume holds the
// database's data (see docs/design/image-config-env.md).
package dbinit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/imageconfig"
)

// Plan is the initialization one run asks for.
type Plan struct {
	Init imageconfig.Init
	// Vars are the engine's variables the run gave, by name, for the
	// notices; never their values.
	Vars []string

	user, password, database string
	rootPassword             string
}

// NewPlan returns what the run's values ask of the database described by
// init. given says which variables the run set itself (not defaults): with
// none of the engine's, there is nothing to initialize and NewPlan returns
// nil. A combination the official images refuse is refused the same way.
// Errors name variables, never values.
func NewPlan(init *imageconfig.Init, given map[string]bool, values imageconfig.Values) (*Plan, error) {
	if init == nil {
		return nil, nil
	}
	var asked []string
	for _, n := range imageconfig.EngineVars(init) {
		if given[n] {
			asked = append(asked, n)
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	p := &Plan{Init: *init, Vars: asked}
	switch init.Engine {
	case imageconfig.EnginePostgres:
		p.password = values["POSTGRES_PASSWORD"]
		if p.password == "" {
			return nil, fmt.Errorf("POSTGRES_PASSWORD is required to initialize the database (POSTGRES_USER and POSTGRES_DB need it)")
		}
		p.user = orDefault(values["POSTGRES_USER"], init.User)
		p.database = orDefault(values["POSTGRES_DB"], p.user)
	case imageconfig.EngineMySQL:
		p.rootPassword = values["MYSQL_ROOT_PASSWORD"]
		if p.rootPassword == "" {
			return nil, fmt.Errorf("MYSQL_ROOT_PASSWORD is required to initialize the database")
		}
		p.user, p.password, p.database = values["MYSQL_USER"], values["MYSQL_PASSWORD"], values["MYSQL_DATABASE"]
		if p.user == "root" {
			return nil, fmt.Errorf("MYSQL_USER cannot be root: MYSQL_ROOT_PASSWORD sets root's password")
		}
		if (p.user == "") != (p.password == "") {
			return nil, fmt.Errorf("MYSQL_USER and MYSQL_PASSWORD go together")
		}
	default:
		return nil, fmt.Errorf("init: unknown engine %q", init.Engine)
	}
	return p, nil
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// InitSQL is what a MySQL server runs before it listens (its init_file):
// root's password, the database, the user. Nil for another engine.
func (p *Plan) InitSQL() []byte {
	if p.Init.Engine != imageconfig.EngineMySQL {
		return nil
	}
	var b strings.Builder
	for _, host := range []string{"%", "localhost"} {
		fmt.Fprintf(&b, "ALTER USER IF EXISTS 'root'@%s IDENTIFIED BY %s;\n", mysqlString(host), mysqlString(p.rootPassword))
	}
	if p.database != "" {
		fmt.Fprintf(&b, "CREATE DATABASE IF NOT EXISTS %s;\n", mysqlIdent(p.database))
	}
	if p.user != "" {
		fmt.Fprintf(&b, "CREATE USER IF NOT EXISTS %s@'%%' IDENTIFIED BY %s;\n", mysqlString(p.user), mysqlString(p.password))
		if p.database != "" {
			fmt.Fprintf(&b, "GRANT ALL ON %s.* TO %s@'%%';\n", mysqlIdent(p.database), mysqlString(p.user))
		}
	}
	return []byte(b.String())
}

// mysqlString quotes s as a MySQL string literal, for the default SQL mode
// (backslash escapes on).
func mysqlString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`, "\n", `\n`, "\r", `\r`, "\x1a", `\Z`)
	return "'" + r.Replace(s) + "'"
}

func mysqlIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

func pgIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// pgString quotes s as a PostgreSQL string literal, with
// standard_conforming_strings on (the default since 9.1).
func pgString(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// Result is what a Run did.
type Result struct {
	// Applied is false when the database had been initialized before, by
	// hand or by an earlier Jerboa: nothing was changed.
	Applied bool
}

// Run initializes the database whose server listens at addr. alive tells
// whether the server's VM still runs. A MySQL server has already run
// InitSQL when it listens: Run waits for it. A PostgreSQL server is logged
// into with the account its data directory was made with and given the
// statements; the password goes as a SCRAM-SHA-256 verifier made here, so
// it never reaches the server. When that account no longer logs in, the
// database was initialized before, and Run changes nothing.
func (p *Plan) Run(ctx context.Context, addr string, alive func() bool) (Result, error) {
	switch p.Init.Engine {
	case imageconfig.EngineMySQL:
		if err := dialRetry(ctx, alive, func(ctx context.Context) error { return mysqlHandshake(ctx, addr) }); err != nil {
			return Result{}, fmt.Errorf("mysql: %w", err)
		}
		return Result{Applied: true}, nil
	case imageconfig.EnginePostgres:
		return p.runPostgres(ctx, addr, alive)
	}
	return Result{}, fmt.Errorf("init: unknown engine %q", p.Init.Engine)
}

func (p *Plan) runPostgres(ctx context.Context, addr string, alive func() bool) (Result, error) {
	var conn *pgConn
	err := dialRetry(ctx, alive, func(ctx context.Context) error {
		c, err := pgConnect(ctx, addr, p.Init.User, p.Init.Password, p.Init.Database)
		if err != nil {
			return err
		}
		conn = c
		return nil
	})
	// A rejected password for the account the data directory was made with
	// means someone changed it: initialized before. Any other refusal (no
	// pg_hba.conf entry, say) is the image's [init] not matching its data,
	// and nothing to record.
	var pe *PgError
	if errors.As(err, &pe) && pe.Code == invalidPassword {
		return Result{}, nil
	}
	if err != nil {
		return Result{}, fmt.Errorf("postgres: log in as %s, the account [init] names: %w", p.Init.User, err)
	}
	defer func() { _ = conn.Close() }()
	conn.bound(ctx)
	verifier, err := ScramVerifier(p.password)
	if err != nil {
		return Result{}, err
	}
	if p.user == p.Init.User {
		if err := conn.Exec("ALTER ROLE " + pgIdent(p.user) + " WITH PASSWORD " + pgString(verifier)); err != nil {
			return Result{}, fmt.Errorf("postgres: set the password of %s: %w", p.user, err)
		}
	} else {
		err := conn.Exec("CREATE ROLE " + pgIdent(p.user) + " WITH LOGIN SUPERUSER PASSWORD " + pgString(verifier))
		if errors.As(err, &pe) && pe.Code == "42710" { // duplicate_object: the role is there
			err = conn.Exec("ALTER ROLE " + pgIdent(p.user) + " WITH LOGIN SUPERUSER PASSWORD " + pgString(verifier))
		}
		if err != nil {
			return Result{}, fmt.Errorf("postgres: create the role %s: %w", p.user, err)
		}
	}
	if p.database != p.Init.Database {
		err := conn.Exec("CREATE DATABASE " + pgIdent(p.database) + " OWNER " + pgIdent(p.user))
		if err != nil && (!errors.As(err, &pe) || pe.Code != "42P04") { // duplicate_database
			return Result{}, fmt.Errorf("postgres: create the database %s: %w", p.database, err)
		}
	}
	// The new account must work before the one the data directory was made
	// with is closed: otherwise nobody could log in.
	check, err := pgConnect(ctx, addr, p.user, p.password, p.database)
	if err != nil {
		return Result{}, fmt.Errorf("postgres: log in as %s after initializing: %w", p.user, err)
	}
	_ = check.Close()
	if p.user != p.Init.User {
		// The package's account keeps its published password otherwise.
		if err := conn.Exec("ALTER ROLE " + pgIdent(p.Init.User) + " WITH PASSWORD NULL"); err != nil {
			return Result{}, fmt.Errorf("postgres: close the account %s: %w", p.Init.User, err)
		}
	}
	return Result{Applied: true}, nil
}

// mysqlHandshake connects to addr and reads the server's first packet: a
// MySQL server sends its handshake once it accepts connections, which is
// after it has run its init_file.
func mysqlHandshake(ctx context.Context, addr string) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	var head [5]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return fmt.Errorf("read the handshake: %w", err)
	}
	switch head[4] {
	case 0x0a: // protocol version 10: the handshake
		return nil
	case 0xff:
		return fmt.Errorf("the server refused the connection")
	}
	return fmt.Errorf("not a MySQL handshake")
}
