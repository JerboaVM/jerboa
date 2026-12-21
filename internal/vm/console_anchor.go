//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/AitorConS/jerboa/internal/durable"
)

// A VM's log counts what was written to it (safeBuffer: where what it keeps
// starts), and `jerboa logs -f` uses that count to print what follows what
// it printed, and nothing else. A daemon that restarts and takes the VM over
// makes its log anew from the console file: to go on with the count of the
// daemon before it, it needs to know where a place of the file was in that
// daemon's log. The daemon that follows the file keeps that next to it, in
// an anchor it rewrites whenever its log stops mirroring the file byte for
// byte (a note of its own between two of the guest's lines, the file
// emptied). Rewrites are rare: a few per restart and one per consoleFileMax
// bytes of output.
type consoleAnchor struct {
	// Run names the count. It is made when the VMM is launched and kept by
	// every daemon that takes the VM over while it runs.
	Run string `json:"run"`
	// Log is where byte File of the console file is in the log; what
	// follows it in the file follows it in the log.
	Log  int64 `json:"log"`
	File int64 `json:"file"`
	// Head is the line Spark wrote atop the file when it last rewrote it to
	// bound it (sparkDroppedLine), empty when it did not: a file with
	// another line atop was rewritten since, and its offsets are not those
	// of the anchor.
	Head string `json:"head,omitempty"`
}

// sparkDroppedLine starts the line Spark writes atop the console file when
// it rewrites it, while no daemon follows it, to keep it to its bound.
const sparkDroppedLine = "spark: console: dropped the oldest "

// consoleAnchorMax bounds what is read of an anchor file.
const consoleAnchorMax = 4 << 10

func consoleAnchorPath(id string) string {
	return filepath.Join(runtimeDirPath(), "fc-"+id+"-console.pos")
}

func newConsoleRun() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// writeConsoleAnchor records a. The log goes on without it when it cannot
// be written: a daemon that takes the VM over then counts its log anew.
func writeConsoleAnchor(id string, a consoleAnchor) {
	data, err := json.Marshal(a)
	if err == nil {
		err = durable.WriteFileNoSync(consoleAnchorPath(id), data, 0o600)
	}
	if err != nil {
		slog.Debug("vm: record where the console file is in the log", "vm_id", id, "err", err)
	}
}

// readConsoleAnchor returns the anchor a previous daemon left for VM id.
func readConsoleAnchor(id string) (consoleAnchor, bool) {
	f, err := os.Open(consoleAnchorPath(id))
	if err != nil {
		return consoleAnchor{}, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, consoleAnchorMax+1))
	if err != nil || len(data) > consoleAnchorMax {
		return consoleAnchor{}, false
	}
	var a consoleAnchor
	if json.Unmarshal(data, &a) != nil || a.Run == "" || a.File < 0 || a.Log < a.File {
		return consoleAnchor{}, false
	}
	return a, true
}

// removeConsoleAnchor removes the anchor of VM id, and what interrupted
// writes of it left.
func removeConsoleAnchor(id string) {
	path := consoleAnchorPath(id)
	_ = os.Remove(path)
	dir, base := filepath.Split(path)
	if temps, err := filepath.Glob(filepath.Join(dir, "."+base+".tmp-*")); err == nil {
		for _, p := range temps {
			_ = os.Remove(p)
		}
	}
}

// consoleHead returns the line atop f when it is the one Spark writes when
// it rewrites the file, and "" otherwise.
func consoleHead(f *os.File) string {
	buf := make([]byte, 128)
	n, _ := f.ReadAt(buf, 0) // a short or failed read leaves no whole line
	line := buf[:n]
	i := bytes.IndexByte(line, '\n')
	if i < 0 || !bytes.HasPrefix(line, []byte(sparkDroppedLine)) {
		return ""
	}
	return string(line[:i+1])
}

// countFrom makes t's log count as the anchor left by the daemon before
// says, when it still holds for the file read from offset: what the file
// holds after the anchor's place is where it was in that daemon's log. A
// log that cannot go on with that count starts a run of its own. Called
// before anything is read.
func (t *consoleTail) countFrom(log *safeBuffer, offset int64) {
	t.log = log
	if a, ok := readConsoleAnchor(t.vmID); ok && log.End() == 0 && t.anchorHolds(a, offset) {
		log.startRun(a.Run, a.Log-(a.File-offset))
		t.anchor, t.anchored = a, true
		return
	}
	t.anchor = consoleAnchor{Run: newConsoleRun()}
	log.startRun(t.anchor.Run, 0)
}

// anchorHolds reports whether the offsets of a are those of t's file: it
// is no shorter than where a is, Spark did not rewrite it since, and the
// count of what is read from offset does not start below 0. Before a,
// the file may hold less than the log did (the notes of a daemon are not
// in it): there the count is off by them. A follower is past a, which was
// recorded once the last note was written: what follows it, which is
// what the follower has not printed yet, is counted right.
func (t *consoleTail) anchorHolds(a consoleAnchor, offset int64) bool {
	fi, err := t.f.Stat()
	if err != nil || fi.Size() < a.File {
		return false
	}
	return consoleHead(t.f) == a.Head && a.Log-(a.File-offset) >= 0
}

// mark records, when the log no longer mirrors the file as the last anchor
// says, that byte at of the file goes at the end of the log: everything
// read before it is in the log already.
func (t *consoleTail) mark(at int64) {
	if t.log == nil {
		return
	}
	end := t.log.End()
	if t.anchored && end-t.anchor.Log == at-t.anchor.File {
		return
	}
	t.anchor = consoleAnchor{Run: t.anchor.Run, Log: end, File: at, Head: consoleHead(t.f)}
	t.anchored = true
	writeConsoleAnchor(t.vmID, t.anchor)
}
