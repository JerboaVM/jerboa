// fsprobe is the guest of the end-to-end tests of what a run puts in the
// VM's file system: configuration rendered from templates, folders copied
// into a volume, and folders shared live with the host. It answers on :8080
// with the files at any path, writes, links and lists them on request, and
// reports its environment. With FSPROBE_PG set it also plays a PostgreSQL
// server on :5432 that answers a login the way FSPROBE_PG says, so the
// daemon's database initialization can be driven into its failure paths
// without a real server.
//
// It prints its environment on the console at boot: a variable that should
// never reach the guest (a secret) would show in `jerboa logs`.
package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// configFile is the template the image renders, in the guest.
const configFile = "/etc/fsprobe/app.conf"

func main() {
	if code := os.Getenv("FSPROBE_EXIT"); code != "" {
		n, _ := strconv.Atoi(code)
		fmt.Printf("FSPROBE_EXIT %d\n", n)
		os.Exit(n)
	}
	env := os.Environ()
	sort.Strings(env)
	for _, kv := range env {
		fmt.Printf("FSPROBE_ENV %s\n", kv)
	}
	if mode := os.Getenv("FSPROBE_PG"); mode != "" {
		go fakePostgres(mode)
	}

	// boot tells one start of the program from the next.
	boot := strconv.FormatInt(time.Now().UnixNano(), 36)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		data, err := os.ReadFile(configFile)
		writeJSON(w, map[string]any{"config": string(data), "boot": boot, "error": errString(err)})
	})
	mux.HandleFunc("/env", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"env": os.Environ()})
	})
	mux.HandleFunc("/cat", func(w http.ResponseWriter, r *http.Request) {
		data, err := os.ReadFile(r.URL.Query().Get("path"))
		writeJSON(w, result{OK: err == nil, Data: string(data), Error: errString(err)})
	})
	mux.HandleFunc("/put", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		err := writeSynced(q.Get("path"), []byte(q.Get("data")))
		writeJSON(w, result{OK: err == nil, Error: errString(err)})
	})
	mux.HandleFunc("/mkdir", func(w http.ResponseWriter, r *http.Request) {
		err := os.Mkdir(r.URL.Query().Get("path"), 0o755)
		writeJSON(w, result{OK: err == nil, Error: errString(err)})
	})
	mux.HandleFunc("/symlink", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		err := os.Symlink(q.Get("target"), q.Get("link"))
		writeJSON(w, result{OK: err == nil, Error: errString(err)})
	})
	mux.HandleFunc("/rm", func(w http.ResponseWriter, r *http.Request) {
		err := os.Remove(r.URL.Query().Get("path"))
		writeJSON(w, result{OK: err == nil, Error: errString(err)})
	})
	mux.HandleFunc("/ls", func(w http.ResponseWriter, r *http.Request) {
		entries, err := os.ReadDir(r.URL.Query().Get("path"))
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		writeJSON(w, map[string]any{"ok": err == nil, "names": names, "error": errString(err)})
	})

	// /exit ends the program, for a restart policy to start it again.
	mux.HandleFunc("/exit", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("code"))
		writeJSON(w, result{OK: true})
		go func() { time.Sleep(200 * time.Millisecond); os.Exit(n) }()
	})

	ln, err := net.Listen("tcp", ":8080")
	if err != nil {
		fmt.Println("FSPROBE_FATAL listen:", err)
		os.Exit(3)
	}
	fmt.Println("FSPROBE_READY")
	if err := http.Serve(ln, mux); err != nil {
		fmt.Println("FSPROBE_FATAL serve:", err)
		os.Exit(3)
	}
}

type result struct {
	OK    bool   `json:"ok"`
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func writeSynced(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// fakePostgres listens on :5432 and answers every startup message as mode
// says: "md5" asks for an MD5 password, "silent" reads the startup message
// and never answers.
func fakePostgres(mode string) {
	ln, err := net.Listen("tcp", ":5432")
	if err != nil {
		fmt.Println("FSPROBE_FATAL pg listen:", err)
		return
	}
	fmt.Println("FSPROBE_PG", mode)
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Minute))
			// The startup message: its length, then the rest. An SSLRequest
			// (code 80877103) is answered "no" and followed by the real one.
			for {
				var head [8]byte
				if _, err := io.ReadFull(c, head[:]); err != nil {
					return
				}
				n := binary.BigEndian.Uint32(head[:4])
				if n < 8 || n > 1<<16 {
					return
				}
				if _, err := io.CopyN(io.Discard, c, int64(n-8)); err != nil {
					return
				}
				if binary.BigEndian.Uint32(head[4:]) == 80877103 {
					_, _ = c.Write([]byte("N"))
					continue
				}
				break
			}
			fmt.Println("FSPROBE_PG startup")
			switch mode {
			case "md5":
				// AuthenticationMD5Password with a salt.
				msg := []byte{'R', 0, 0, 0, 12, 0, 0, 0, 5, 1, 2, 3, 4}
				_, _ = c.Write(msg)
				_, _ = io.Copy(io.Discard, c)
			default:
				_, _ = io.Copy(io.Discard, c)
			}
		}(conn)
	}
}
