package dbinit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/imageconfig"
)

// RFC 7677, section 3: the exchange of user "user", password "pencil".
func TestScramClient_RFC7677(t *testing.T) {
	s := &scramClient{password: "pencil", nonce: "rOprNGfwEbeRWgbNEkqO", clientFirst: "n=user,r=rOprNGfwEbeRWgbNEkqO"}
	final, err := s.final("r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096")
	require.NoError(t, err)
	require.Equal(t, "c=biws,r=rOprNGfwEbeRWgbNEkqO%hvYDpWUa2RaTCAfuxFIlj)hNlF$k0,p=dHzbZapWIk4jUhN+Ute9ytag9zjfMHgsqmmiz7AndVQ=", final)
	require.True(t, s.verify("v=6rriTRBi23WpRR/wtup+mMhUZUn/dB5nLTJRsjl95G4="))
	require.False(t, s.verify("v=AAAA"))

	_, err = s.final("r=someone-elses-nonce,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=4096")
	require.ErrorContains(t, err, "nonce")
	_, err = s.final("r=rOprNGfwEbeRWgbNEkqOx,s=W22ZaJ0SNY7soEsUEjb6gQ==,i=0")
	require.ErrorContains(t, err, "iterations")
}

// The verifier is the one the RFC's exchange proves: its stored and server
// keys are those of the password and salt.
func TestScramVerifier(t *testing.T) {
	salt, err := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	require.NoError(t, err)
	v, err := scramVerifier("pencil", salt, 4096)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(v, "SCRAM-SHA-256$4096:W22ZaJ0SNY7soEsUEjb6gQ==$"))
	require.NotContains(t, v, "pencil")

	a, err := ScramVerifier("pencil")
	require.NoError(t, err)
	b, err := ScramVerifier("pencil")
	require.NoError(t, err)
	require.NotEqual(t, a, b, "each verifier has a salt of its own")
}

var pgInit = &imageconfig.Init{Engine: imageconfig.EnginePostgres, Data: "/var/lib/postgresql/data", Port: 5432, User: "postgres", Password: "postgres", Database: "postgres"}

var myInit = &imageconfig.Init{Engine: imageconfig.EngineMySQL, Data: "/var/lib/mysql", Port: 3306}

func TestNewPlan(t *testing.T) {
	p, err := NewPlan(pgInit, map[string]bool{"OTHER": true}, imageconfig.Values{"POSTGRES_PASSWORD": ""})
	require.NoError(t, err)
	require.Nil(t, p, "no engine variable: nothing to do")

	p, err = NewPlan(pgInit, map[string]bool{"POSTGRES_PASSWORD": true}, imageconfig.Values{"POSTGRES_PASSWORD": "pw"})
	require.NoError(t, err)
	require.Equal(t, "postgres", p.user)
	require.Equal(t, "postgres", p.database)

	p, err = NewPlan(pgInit, map[string]bool{"POSTGRES_PASSWORD": true, "POSTGRES_USER": true}, imageconfig.Values{"POSTGRES_PASSWORD": "pw", "POSTGRES_USER": "app"})
	require.NoError(t, err)
	require.Equal(t, "app", p.database, "POSTGRES_DB defaults to the user, as in Docker")

	for _, tc := range []struct {
		init   *imageconfig.Init
		values imageconfig.Values
		msg    string
	}{
		{pgInit, imageconfig.Values{"POSTGRES_USER": "app"}, "POSTGRES_PASSWORD is required"},
		{myInit, imageconfig.Values{"MYSQL_DATABASE": "app"}, "MYSQL_ROOT_PASSWORD is required"},
		{myInit, imageconfig.Values{"MYSQL_ROOT_PASSWORD": "r", "MYSQL_USER": "root", "MYSQL_PASSWORD": "x"}, "cannot be root"},
		{myInit, imageconfig.Values{"MYSQL_ROOT_PASSWORD": "r", "MYSQL_USER": "app"}, "go together"},
	} {
		given := map[string]bool{}
		for k := range tc.values {
			given[k] = true
		}
		_, err := NewPlan(tc.init, given, tc.values)
		require.ErrorContains(t, err, tc.msg)
	}
}

func TestMySQLInitSQL(t *testing.T) {
	values := imageconfig.Values{"MYSQL_ROOT_PASSWORD": `r'o\ot`, "MYSQL_DATABASE": "a`pp", "MYSQL_USER": "u'ser", "MYSQL_PASSWORD": "p"}
	given := map[string]bool{"MYSQL_ROOT_PASSWORD": true, "MYSQL_DATABASE": true, "MYSQL_USER": true, "MYSQL_PASSWORD": true}
	p, err := NewPlan(myInit, given, values)
	require.NoError(t, err)
	require.Equal(t, `ALTER USER IF EXISTS 'root'@'%' IDENTIFIED BY 'r\'o\\ot';
ALTER USER IF EXISTS 'root'@'localhost' IDENTIFIED BY 'r\'o\\ot';
CREATE DATABASE IF NOT EXISTS `+"`a``pp`"+`;
CREATE USER IF NOT EXISTS 'u\'ser'@'%' IDENTIFIED BY 'p';
GRANT ALL ON `+"`a``pp`"+`.* TO 'u\'ser'@'%';
`, string(p.InitSQL()))

	only, err := NewPlan(myInit, map[string]bool{"MYSQL_ROOT_PASSWORD": true}, imageconfig.Values{"MYSQL_ROOT_PASSWORD": "r"})
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(only.InitSQL()), "\n"), "root's password only")
}

// fakePostgres is a server that takes the password pw for any user in
// cleartext, answers every query and records them.
type fakePostgres struct {
	addr    string
	mu      sync.Mutex
	queries []string
	logins  []string
	// passwords by user; a user missing here is refused, with SQLSTATE
	// refusal.
	passwords map[string]string
	refusal   string
	// delay is how long each statement takes.
	delay time.Duration
	// auth is the authentication request the server sends: 3 (cleartext)
	// when zero.
	auth uint32
}

func startFakePostgres(t *testing.T, passwords map[string]string) *fakePostgres {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	f := &fakePostgres{addr: ln.Addr().String(), passwords: passwords, refusal: "28P01"}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakePostgres) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	r := bufio.NewReader(c)
	var n uint32
	if binary.Read(r, binary.BigEndian, &n) != nil {
		return
	}
	startup := make([]byte, n-4)
	if _, err := io.ReadFull(r, startup); err != nil {
		return
	}
	parts := strings.Split(string(startup[4:]), "\x00")
	user := ""
	for i := 0; i+1 < len(parts); i += 2 {
		if parts[i] == "user" {
			user = parts[i+1]
		}
	}
	send := func(typ byte, body []byte) {
		msg := append([]byte{typ}, binary.BigEndian.AppendUint32(nil, uint32(4+len(body)))...)
		_, _ = c.Write(append(msg, body...))
	}
	if f.auth != 0 && f.auth != 3 {
		send('R', append(binary.BigEndian.AppendUint32(nil, f.auth), 1, 2, 3, 4))
		_, _ = io.Copy(io.Discard, r)
		return
	}
	send('R', binary.BigEndian.AppendUint32(nil, 3))
	typ, _ := r.ReadByte()
	_ = binary.Read(r, binary.BigEndian, &n)
	body := make([]byte, n-4)
	_, _ = io.ReadFull(r, body)
	f.mu.Lock()
	want, ok := f.passwords[user]
	f.mu.Unlock()
	if typ != 'p' || !ok || strings.TrimRight(string(body), "\x00") != want {
		send('E', []byte("SFATAL\x00C"+f.refusal+"\x00Mauthentication failed\x00\x00"))
		return
	}
	f.mu.Lock()
	f.logins = append(f.logins, user)
	f.mu.Unlock()
	send('R', binary.BigEndian.AppendUint32(nil, 0))
	send('Z', []byte{'I'})
	for {
		typ, err := r.ReadByte()
		if err != nil || typ == 'X' {
			return
		}
		_ = binary.Read(r, binary.BigEndian, &n)
		body := make([]byte, n-4)
		_, _ = io.ReadFull(r, body)
		q := strings.TrimRight(string(body), "\x00")
		time.Sleep(f.delay)
		f.mu.Lock()
		f.queries = append(f.queries, q)
		// A new role logs in with the verifier's password as the fake
		// cannot check it: it stores what the test says.
		f.mu.Unlock()
		send('C', []byte("OK\x00"))
		send('Z', []byte{'I'})
	}
}

func TestRunPostgres(t *testing.T) {
	f := startFakePostgres(t, map[string]string{"postgres": "postgres", "app": "s3cret"})
	given := map[string]bool{"POSTGRES_PASSWORD": true, "POSTGRES_USER": true, "POSTGRES_DB": true}
	p, err := NewPlan(pgInit, given, imageconfig.Values{"POSTGRES_PASSWORD": "s3cret", "POSTGRES_USER": "app", "POSTGRES_DB": "shop"})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := p.Run(ctx, f.addr, nil)
	require.NoError(t, err)
	require.True(t, res.Applied)

	require.Len(t, f.queries, 3)
	require.True(t, strings.HasPrefix(f.queries[0], `CREATE ROLE "app" WITH LOGIN SUPERUSER PASSWORD 'SCRAM-SHA-256$4096:`))
	require.Equal(t, `CREATE DATABASE "shop" OWNER "app"`, f.queries[1])
	require.Equal(t, `ALTER ROLE "postgres" WITH PASSWORD NULL`, f.queries[2])
	for _, q := range f.queries {
		require.NotContains(t, q, "s3cret", "the password never reaches the server")
	}
	require.Equal(t, []string{"postgres", "app"}, f.logins, "the new account is checked before the old one closes")
}

// A data directory initialized before (the package's account no longer
// logs in) is left as it is.
func TestRunPostgres_AlreadyInitialized(t *testing.T) {
	f := startFakePostgres(t, map[string]string{"postgres": "changed-by-hand"})
	p, err := NewPlan(pgInit, map[string]bool{"POSTGRES_PASSWORD": true}, imageconfig.Values{"POSTGRES_PASSWORD": "pw"})
	require.NoError(t, err)
	res, err := p.Run(context.Background(), f.addr, nil)
	require.NoError(t, err)
	require.False(t, res.Applied)
	require.Empty(t, f.queries)
}

// A refusal other than a wrong password (no pg_hba.conf entry) is the
// image's [init] not matching its data: an error, not "initialized before",
// which the daemon would record for good.
func TestRunPostgres_OtherRefusal(t *testing.T) {
	f := startFakePostgres(t, map[string]string{})
	f.refusal = "28000"
	p, err := NewPlan(pgInit, map[string]bool{"POSTGRES_PASSWORD": true}, imageconfig.Values{"POSTGRES_PASSWORD": "pw"})
	require.NoError(t, err)
	_, err = p.Run(context.Background(), f.addr, nil)
	require.ErrorContains(t, err, "log in as postgres, the account [init] names")
}

// A server that asks for an authentication this client does not do (md5,
// a hash of the password that is refused on purpose, or one it does not
// know) fails the initialization at once: trying again cannot change it,
// and the daemon holds its lock on runs while it waits.
func TestRunPostgres_UnsupportedAuthentication(t *testing.T) {
	for _, tc := range []struct {
		name string
		code uint32
		want string
	}{
		{"md5", 5, "md5"},
		{"kerberos", 2, "authentication method 2 is not supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakePostgres(t, map[string]string{"postgres": "postgres"})
			f.auth = tc.code
			p, err := NewPlan(pgInit, map[string]bool{"POSTGRES_PASSWORD": true}, imageconfig.Values{"POSTGRES_PASSWORD": "pw"})
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			start := time.Now()
			_, err = p.Run(ctx, f.addr, func() bool { return true })
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "not ready", "an authentication refusal is not a server still starting")
			require.Less(t, time.Since(start), 5*time.Second, "the refusal was retried until the deadline")
		})
	}
}

// The statements have the whole initialization's time, not what was left
// of the connection attempt that opened the session.
func TestRunPostgres_SlowStatements(t *testing.T) {
	prev := attemptTimeout
	attemptTimeout = 300 * time.Millisecond
	t.Cleanup(func() { attemptTimeout = prev })
	f := startFakePostgres(t, map[string]string{"postgres": "postgres", "app": "s3cret"})
	f.delay = 200 * time.Millisecond
	given := map[string]bool{"POSTGRES_PASSWORD": true, "POSTGRES_USER": true}
	p, err := NewPlan(pgInit, given, imageconfig.Values{"POSTGRES_PASSWORD": "s3cret", "POSTGRES_USER": "app"})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := p.Run(ctx, f.addr, nil)
	require.NoError(t, err)
	require.True(t, res.Applied)
}

// A server that never comes up, or whose VM stopped, is an error, not a
// wait without end.
func TestRun_ServerGone(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	p, err := NewPlan(pgInit, map[string]bool{"POSTGRES_PASSWORD": true}, imageconfig.Values{"POSTGRES_PASSWORD": "pw"})
	require.NoError(t, err)
	_, err = p.Run(context.Background(), addr, func() bool { return false })
	require.ErrorContains(t, err, "stopped while starting")

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, err = p.Run(ctx, addr, func() bool { return true })
	require.ErrorContains(t, err, "not ready")
}

func TestMySQLHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte{0x4a, 0, 0, 0, 0x0a, '8', '.', '4'})
			_ = c.Close()
		}
	}()
	p, err := NewPlan(myInit, map[string]bool{"MYSQL_ROOT_PASSWORD": true}, imageconfig.Values{"MYSQL_ROOT_PASSWORD": "r"})
	require.NoError(t, err)
	res, err := p.Run(context.Background(), ln.Addr().String(), nil)
	require.NoError(t, err)
	require.True(t, res.Applied)
}

func FuzzQuote(f *testing.F) {
	f.Add("o'brien\\")
	f.Fuzz(func(t *testing.T, s string) {
		// A quoted literal is one token: it ends where it began.
		q := pgString(s)
		require.Equal(t, s, strings.ReplaceAll(q[1:len(q)-1], "''", "'"))
		id := pgIdent(s)
		require.Equal(t, s, strings.ReplaceAll(id[1:len(id)-1], `""`, `"`))
		m := mysqlIdent(s)
		require.Equal(t, s, strings.ReplaceAll(m[1:len(m)-1], "``", "`"))
		ms := mysqlString(s)
		inner := ms[1 : len(ms)-1]
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' {
				i++
				continue
			}
			require.NotEqual(t, byte('\''), inner[i], "an unescaped quote in %q", ms)
		}
	})
}

// FuzzServerMessages feeds the client whatever a server (a guest) may send
// during the startup and a query: it ends with an answer or an error, never
// a panic or an allocation beyond maxMessage.
func FuzzServerMessages(f *testing.F) {
	msg := func(typ byte, body string) []byte {
		out := []byte{typ, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(out[1:], uint32(4+len(body)))
		return append(out, body...)
	}
	ok := append(msg('R', "\x00\x00\x00\x00"), msg('Z', "I")...)
	f.Add(ok)
	f.Add(append(msg('R', "\x00\x00\x00\x03"), ok...))
	f.Add(msg('R', "\x00\x00\x00\x0aSCRAM-SHA-256\x00\x00"))
	f.Add(msg('E', "SFATAL\x00C28P01\x00Mpassword authentication failed\x00\x00"))
	f.Add([]byte{'R', 0xff, 0xff, 0xff, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		client, server := net.Pipe()
		defer func() { _ = client.Close() }()
		go func() { _, _ = io.Copy(io.Discard, server) }()
		defer func() { _ = server.Close() }()
		p := &pgConn{c: client, r: bufio.NewReader(bytes.NewReader(data))}
		if err := p.startup("postgres", "postgres", "postgres"); err != nil {
			return
		}
		_ = p.Exec("SELECT 1")
	})
}
