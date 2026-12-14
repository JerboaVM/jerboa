package dbinit

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// This is the part of PostgreSQL's frontend/backend protocol (version 3)
// initialization needs: start a session with password or
// SCRAM-SHA-256 authentication (md5, a weak hash of the password, is
// refused), run simple queries, and end. It replaces a
// driver: a few statements do not need one, and nothing else in Jerboa
// talks to PostgreSQL.

// maxMessage bounds a message from the server: initialization's answers
// are a few hundred bytes.
const maxMessage = 1 << 20

// ErrAuth is a server that refused the account: SQLSTATE class 28.
var ErrAuth = errors.New("authentication failed")

// PgError is an error the server reported.
type PgError struct {
	Code    string
	Message string
}

const invalidPassword = "28P01"

func (e *PgError) Error() string { return e.Message + " (SQLSTATE " + e.Code + ")" }

// Is makes an invalid authorization (class 28) match ErrAuth.
// invalidPassword (28P01) is the one that says the account exists, or might,
// and its password is another.
func (e *PgError) Is(target error) bool {
	return target == ErrAuth && strings.HasPrefix(e.Code, "28")
}

// pgConn is a session with a server.
type pgConn struct {
	c net.Conn
	r *bufio.Reader
}

// pgConnect starts a session at addr as user, on database, with password.
func pgConnect(ctx context.Context, addr, user, password, database string) (*pgConn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	p := &pgConn{c: c, r: bufio.NewReader(c)}
	if err := p.startup(user, password, database); err != nil {
		_ = c.Close()
		return nil, err
	}
	return p, nil
}

func (p *pgConn) Close() error {
	// Terminate; the server closes its side.
	_, _ = p.c.Write([]byte{'X', 0, 0, 0, 4})
	if err := p.c.Close(); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	return nil
}

func (p *pgConn) send(typ byte, body []byte) error {
	msg := make([]byte, 0, 5+len(body))
	if typ != 0 {
		msg = append(msg, typ)
	}
	msg = binary.BigEndian.AppendUint32(msg, uint32(4+len(body))) //nolint:gosec // G115: bodies are small.
	msg = append(msg, body...)
	if _, err := p.c.Write(msg); err != nil {
		return fmt.Errorf("send: %w", err)
	}
	return nil
}

func (p *pgConn) receive() (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(p.r, head[:]); err != nil {
		return 0, nil, fmt.Errorf("receive: %w", err)
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n < 4 || n > maxMessage {
		return 0, nil, fmt.Errorf("receive: a message of %d bytes", n)
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(p.r, body); err != nil {
		return 0, nil, fmt.Errorf("receive: %w", err)
	}
	return head[0], body, nil
}

func cstrings(parts ...string) []byte {
	var b []byte
	for _, s := range parts {
		b = append(b, s...)
		b = append(b, 0)
	}
	return b
}

// pgErr decodes an ErrorResponse.
func pgErr(body []byte) error {
	e := &PgError{}
	for len(body) > 1 {
		field := body[0]
		end := strings.IndexByte(string(body[1:]), 0)
		if end < 0 {
			break
		}
		value := string(body[1 : 1+end])
		switch field {
		case 'C':
			e.Code = value
		case 'M':
			e.Message = value
		}
		body = body[2+end:]
	}
	return e
}

func (p *pgConn) startup(user, password, database string) error {
	body := binary.BigEndian.AppendUint32(nil, 196608) // protocol 3.0
	body = append(body, cstrings("user", user, "database", database, "")...)
	if err := p.send(0, body); err != nil {
		return err
	}
	var scram *scramClient
	for {
		typ, body, err := p.receive()
		if err != nil {
			return err
		}
		switch typ {
		case 'E':
			return pgErr(body)
		case 'R':
			if len(body) < 4 {
				return fmt.Errorf("startup: a short authentication message")
			}
			code, data := binary.BigEndian.Uint32(body), body[4:]
			switch code {
			case 0: // AuthenticationOk
			case 3: // cleartext
				if err := p.send('p', cstrings(password)); err != nil {
					return err
				}
			case 5: // md5
				return authMethodError("startup: the server asks for md5 authentication; use scram-sha-256 in pg_hba.conf")
			case 10: // SASL
				if !strings.Contains(string(data), "SCRAM-SHA-256\x00") {
					return authMethodError("startup: the server offers no SCRAM-SHA-256")
				}
				scram, err = newScramClient(password)
				if err != nil {
					return err
				}
				first := scram.first()
				msg := append(cstrings("SCRAM-SHA-256"), binary.BigEndian.AppendUint32(nil, uint32(len(first)))...) //nolint:gosec // G115: short.
				if err := p.send('p', append(msg, first...)); err != nil {
					return err
				}
			case 11: // SASLContinue
				if scram == nil {
					return fmt.Errorf("startup: SCRAM out of order")
				}
				final, err := scram.final(string(data))
				if err != nil {
					return err
				}
				if err := p.send('p', []byte(final)); err != nil {
					return err
				}
			case 12: // SASLFinal
				if scram == nil || !scram.verify(string(data)) {
					return authMethodError("startup: the server did not prove it knows the password")
				}
			default:
				return authMethodError(fmt.Sprintf("startup: authentication method %d is not supported", code))
			}
		case 'Z':
			return nil
		case 'S', 'K', 'N':
			// Parameter status, key data, notices.
		default:
			return fmt.Errorf("startup: unexpected message %q", typ)
		}
	}
}

// authMethodError is a server that authenticates in a way this client does
// not take: md5, a method it does not know, or a SCRAM exchange that does
// not prove the server knows the password. The server answers the same
// however often it is asked, so dialRetry does not ask again.
type authMethodError string

func (e authMethodError) Error() string { return string(e) }

// Exec runs one statement with the simple query protocol.
func (p *pgConn) Exec(query string) error {
	if err := p.send('Q', cstrings(query)); err != nil {
		return err
	}
	var failed error
	for {
		typ, body, err := p.receive()
		if err != nil {
			return err
		}
		switch typ {
		case 'E':
			failed = pgErr(body)
		case 'Z':
			return failed
		}
	}
}

// scramClient is the client side of SCRAM-SHA-256 (RFC 5802, RFC 7677),
// without channel binding, as PostgreSQL uses it.
type scramClient struct {
	password    string
	nonce       string
	clientFirst string
	authMessage string
	serverKey   []byte
}

func newScramClient(password string) (*scramClient, error) {
	var b [18]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("scram nonce: %w", err)
	}
	nonce := base64.StdEncoding.EncodeToString(b[:])
	// PostgreSQL takes the user from the startup message.
	return &scramClient{password: password, nonce: nonce, clientFirst: "n=,r=" + nonce}, nil
}

func (s *scramClient) first() []byte { return []byte("n,," + s.clientFirst) }

func (s *scramClient) final(serverFirst string) (string, error) {
	var nonce, salt string
	iter := 0
	for _, kv := range strings.Split(serverFirst, ",") {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "r":
			nonce = v
		case "s":
			salt = v
		case "i":
			iter, _ = strconv.Atoi(v)
		}
	}
	if !strings.HasPrefix(nonce, s.nonce) || len(nonce) == len(s.nonce) {
		return "", fmt.Errorf("scram: the server's nonce does not extend ours")
	}
	if iter < 1 || iter > 1<<20 {
		return "", fmt.Errorf("scram: %d iterations", iter)
	}
	saltBytes, err := base64.StdEncoding.DecodeString(salt)
	if err != nil {
		return "", fmt.Errorf("scram: salt: %w", err)
	}
	salted, err := pbkdf2.Key(sha256.New, s.password, saltBytes, iter, sha256.Size)
	if err != nil {
		return "", fmt.Errorf("scram: %w", err)
	}
	clientKey := hmacSHA256(salted, "Client Key")
	storedKey := sha256.Sum256(clientKey)
	withoutProof := "c=biws,r=" + nonce
	s.authMessage = s.clientFirst + "," + serverFirst + "," + withoutProof
	signature := hmacSHA256(storedKey[:], s.authMessage)
	proof := make([]byte, len(clientKey))
	for i := range clientKey {
		proof[i] = clientKey[i] ^ signature[i]
	}
	s.serverKey = hmacSHA256(salted, "Server Key")
	return withoutProof + ",p=" + base64.StdEncoding.EncodeToString(proof), nil
}

func (s *scramClient) verify(serverFinal string) bool {
	v, ok := strings.CutPrefix(serverFinal, "v=")
	if !ok || s.serverKey == nil {
		return false
	}
	got, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return false
	}
	return hmac.Equal(got, hmacSHA256(s.serverKey, s.authMessage))
}

func hmacSHA256(key []byte, msg string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(msg))
	return h.Sum(nil)
}

// scramIterations is what PostgreSQL itself uses (scram_iterations).
const scramIterations = 4096

// ScramVerifier is the SCRAM-SHA-256 verifier PostgreSQL stores for
// password: what `ALTER ROLE ... PASSWORD` is given instead of the password,
// so the password never reaches the server.
func ScramVerifier(password string) (string, error) {
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", fmt.Errorf("scram salt: %w", err)
	}
	return scramVerifier(password, salt[:], scramIterations)
}

func scramVerifier(password string, salt []byte, iter int) (string, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, iter, sha256.Size)
	if err != nil {
		return "", fmt.Errorf("scram verifier: %w", err)
	}
	stored := sha256.Sum256(hmacSHA256(salted, "Client Key"))
	server := hmacSHA256(salted, "Server Key")
	enc := base64.StdEncoding.EncodeToString
	return "SCRAM-SHA-256$" + strconv.Itoa(iter) + ":" + enc(salt) + "$" + enc(stored[:]) + ":" + enc(server), nil
}

// attemptTimeout bounds one connection attempt to a starting server.
var attemptTimeout = 10 * time.Second

// bound gives the session ctx's deadline, or none: the deadline of the
// attempt that opened it was for the attempt only.
func (p *pgConn) bound(ctx context.Context) {
	dl, _ := ctx.Deadline()
	_ = p.c.SetDeadline(dl) // a closed connection fails at its next use
}

// dialRetry calls try until it succeeds, ctx ends or alive says the server
// is gone, waiting a moment between tries: the server is starting.
func dialRetry(ctx context.Context, alive func() bool, try func(context.Context) error) error {
	var last error
	for {
		attempt, cancel := context.WithTimeout(ctx, attemptTimeout)
		err := try(attempt)
		cancel()
		var method authMethodError
		if err == nil || errors.Is(err, ErrAuth) || errors.As(err, &method) {
			return err
		}
		var pe *PgError
		if errors.As(err, &pe) && pe.Code != "57P03" { // 57P03: the database system is starting up
			return err
		}
		last = err
		if alive != nil && !alive() {
			return fmt.Errorf("the server stopped while starting: %w", last)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the server was not ready: %w", last)
		case <-time.After(500 * time.Millisecond):
		}
	}
}
