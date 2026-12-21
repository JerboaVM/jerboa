//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// A VM's console goes to a file in the private runtime dir rather than to a
// pipe to the daemon: the VMM writes it directly, and the daemon follows it
// into the VM's log (and the attached stream). A pipe ends with the daemon
// that holds its other end, and what the guest prints after that is lost; the
// file outlives a daemon that dies or restarts, and the daemon that takes the
// running VM over goes on following it, starting with what was printed while
// no daemon ran.

// consolePath is the file the console of VM id is written to while its VMM
// runs. VM IDs have a fixed length, so it names no other VM's file.
func consolePath(id string) string {
	return filepath.Join(runtimeDirPath(), "fc-"+id+"-console.log")
}

// Bounds of the console file. The VMM appends to it; once the daemon has
// read all of it and it holds more than consoleFileMax bytes, the daemon
// empties it, and the VMM's next write starts it again. What the daemon read
// is in the VM's log, which keeps the last vmLogMaxBytes. A daemon that
// takes a VM over reads at most the last vmLogMaxBytes of the file.
//
// While no daemon runs, Spark 0.3.1 and later bound the file themselves
// (16 MiB by default): when it is past the bound and nobody holds a lock on
// it, Spark rewrites it as a line "spark: console: dropped the oldest N
// bytes" followed by its last quarter. The daemon holds a shared lock on
// its own handle while it follows the file (shareConsole), so Spark leaves
// alone a file someone reads. Spark 0.3.0 does not bound it: a guest that
// prints without pause while no daemon runs grows it until a daemon starts
// again. Spark does not bound it on Windows either.
//
// Variables so tests can shorten them.
var (
	consoleFileMax  int64 = 8 << 20
	consolePollMin        = 10 * time.Millisecond
	consolePollMax        = 100 * time.Millisecond
	consoleReadSize       = 32 << 10
	consoleLockWait       = 5 * time.Second
	consoleNoteWait       = 2 * time.Second
)

// consoleLaunch is a console file opened for a VMM about to be launched.
type consoleLaunch struct {
	id   string
	path string
	w    *os.File // the VMM's stdout and stderr
	r    *os.File // the daemon's handle, read and emptied
}

// openConsole creates (or empties) the console file of VM id. The VMM's
// handle can be read as well as written: confined, Spark cannot open the
// path again, and reads the tail it keeps, when it bounds the file, through
// that handle.
func openConsole(id string) (*consoleLaunch, error) {
	path := consolePath(id)
	// The count of a log the file held before is not this one's.
	removeConsoleAnchor(id)
	w, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("console file: %w", err)
	}
	r, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		_ = w.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("console file: %w", err)
	}
	// No VMM has the file yet: nothing else holds a lock on it.
	if !shareConsole(r, 0) {
		slog.Debug("vm: console file not locked for reading", "path", path)
	}
	return &consoleLaunch{id: id, path: path, w: w, r: r}, nil
}

// abandon closes and removes a console whose VMM was not launched.
func (c *consoleLaunch) abandon() {
	_ = c.w.Close()
	_ = c.r.Close()
	_ = os.Remove(c.path)
	removeConsoleAnchor(c.id)
}

// launched starts following the console of v, whose VMM now holds the file,
// into out, which writes v's log. The daemon's copy of the VMM's handle is
// closed. The log's count starts a run that daemons taking the VM over go
// on with.
func (c *consoleLaunch) launched(v *VM, out io.Writer) {
	_ = c.w.Close()
	t := newConsoleTail(v.ID, c.r, c.path, 0, out)
	t.log = &v.logBuf
	t.anchor = consoleAnchor{Run: newConsoleRun()}
	v.logBuf.startRun(t.anchor.Run, 0)
	t.mark(0)
	v.setConsole(t)
	go t.run()
}

// adoptConsole follows the console of v, a running VM a previous daemon
// launched: what its file holds (its last vmLogMaxBytes) is copied into the
// log at once, then note, then what the VMM goes on writing. False when it
// has none (a VMM launched by a version that piped its console to the
// daemon).
//
// The note goes between two lines of the guest's: when the guest was in the
// middle of one, it follows the end of that line, once the guest prints it.
// A guest that leaves the line unfinished for consoleNoteWait (a prompt, or
// one that went quiet) gets the note on a line of its own after what it
// printed so far, and the rest of its line after the note.
func adoptConsole(v *VM, note string) bool {
	r, offset, ok := openConsoleTail(v.ID)
	if !ok {
		return false
	}
	t := newConsoleTail(v.ID, r, consolePath(v.ID), offset, &v.logBuf)
	t.countFrom(&v.logBuf, offset)
	t.drain(make([]byte, consoleReadSize))
	if t.last == 0 || t.last == '\n' {
		_, _ = io.WriteString(&v.logBuf, note)
	} else if note != "" {
		t.note, t.noteBy = note, time.Now().Add(consoleNoteWait)
	}
	t.mark(t.offset)
	v.setConsole(t)
	go t.run()
	return true
}

// recoverConsole copies into v's log what is left in the console file of a
// VM whose VMM ended while no daemon ran, and removes the file.
func recoverConsole(v *VM) {
	r, offset, ok := openConsoleTail(v.ID)
	if !ok {
		return
	}
	t := newConsoleTail(v.ID, r, consolePath(v.ID), offset, &v.logBuf)
	t.countFrom(&v.logBuf, offset)
	t.drain(make([]byte, consoleReadSize))
	t.close()
}

// consoleNoteRoom is what openConsoleTail leaves of the log for the note
// of the restart, so that the note does not push the first line of what
// was read out of the log.
const consoleNoteRoom = 1024

// openConsoleTail opens VM id's console file for reading from its last
// vmLogMaxBytes (less consoleNoteRoom), and returns where that is. When that
// cuts a line, the tail starts after it: the log begins with a whole line.
func openConsoleTail(id string) (*os.File, int64, bool) {
	path := consolePath(id)
	r, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("vm: console file of a VM from before the daemon restarted cannot be read", "vm_id", id, "err", err)
		}
		return nil, 0, false
	}
	// Before its size is taken: a Spark that is rewriting the file to bound
	// it holds it until it is done.
	if !shareConsole(r, consoleLockWait) {
		slog.Debug("vm: console file not locked for reading", "vm_id", id, "path", path)
	}
	fi, err := r.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = r.Close()
		slog.Warn("vm: console file of a VM from before the daemon restarted is not a regular file", "vm_id", id, "err", err)
		return nil, 0, false
	}
	limit := vmLogMaxBytes.Load()
	if limit > 2*consoleNoteRoom {
		limit -= consoleNoteRoom
	}
	offset := max(0, fi.Size()-limit)
	if offset > 0 {
		offset = lineStart(r, offset, fi.Size())
	}
	if _, err := r.Seek(offset, io.SeekStart); err != nil {
		_ = r.Close()
		return nil, 0, false
	}
	return r, offset, true
}

// lineStart returns where the first line that starts at or after offset
// begins in f, of size bytes: offset itself when a newline precedes it, and
// offset as well when the only newline that follows ends the file (one line
// longer than the tail, which is shown cut rather than not at all).
func lineStart(f *os.File, offset, size int64) int64 {
	buf := make([]byte, consoleReadSize)
	for pos := offset - 1; pos < size; {
		n, err := f.ReadAt(buf, pos)
		if i := bytes.IndexByte(buf[:n], '\n'); i >= 0 {
			if start := pos + int64(i) + 1; start < size {
				return start
			}
			break
		}
		if err != nil {
			break
		}
		pos += int64(n)
	}
	return offset
}

// consoleTail follows a console file into out until finished.
type consoleTail struct {
	vmID   string
	f      *os.File
	path   string
	offset int64 // what has been read of the file
	// max is consoleFileMax when the tail was made: a tail reads only its
	// own copy, so a test that lowers the limit races no other VM's tail.
	max  int64
	last byte // the last byte copied, 0 before any
	out  io.Writer
	// note waits for the end of the guest's line to be written after it,
	// until noteBy (adoptConsole). Only run's goroutine touches them once
	// it has started.
	note   string
	noteBy time.Time
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
	// log is the VM's log out writes to, and anchor where the console
	// file was in it when last recorded (console_anchor.go). Without a
	// log nothing is recorded.
	log      *safeBuffer
	anchor   consoleAnchor
	anchored bool
}

func newConsoleTail(vmID string, f *os.File, path string, offset int64, out io.Writer) *consoleTail {
	return &consoleTail{vmID: vmID, f: f, path: path, offset: offset, max: consoleFileMax, out: out, stop: make(chan struct{}), done: make(chan struct{})}
}

func (t *consoleTail) run() {
	defer close(t.done)
	defer recoverGoroutine("console tail", t.vmID)
	buf := make([]byte, consoleReadSize)
	wait := consolePollMin
	for {
		if t.drain(buf) > 0 {
			wait = consolePollMin
		} else {
			wait = min(2*wait, consolePollMax)
		}
		if t.note != "" && !time.Now().Before(t.noteBy) {
			t.writeNote()
		}
		t.trim()
		// After a note, or the file emptied: the next daemon counts from here.
		t.mark(t.offset)
		select {
		case <-t.stop:
			// The VMM has exited: everything it wrote is in the file.
			t.drain(buf)
			if t.note != "" {
				t.writeNote()
			}
			return
		case <-time.After(wait):
		}
	}
}

// drain copies the file from where it was read to its end, and returns how
// much it copied. A file shorter than what was read of it was rewritten by
// Spark to bound it, which happens only while the daemon holds no lock on
// it: it is read again from its start, the line saying what Spark dropped
// first. A rewrite that leaves the file longer than what was read cannot be
// told from new output: a part of it is skipped, but nothing is shown twice.
func (t *consoleTail) drain(buf []byte) int64 {
	if fi, err := t.f.Stat(); err == nil && fi.Size() < t.offset {
		if _, err := t.f.Seek(0, io.SeekStart); err != nil {
			slog.Debug("vm: rewind rewritten console file", "path", t.path, "err", err)
			return 0
		}
		t.offset = 0
	}
	var total int64
	for {
		n, err := t.f.Read(buf)
		if n > 0 {
			t.copyOut(buf[:n])
			t.last = buf[n-1]
			t.offset += int64(n)
			total += int64(n)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				slog.Debug("vm: read console file", "path", t.path, "err", err)
			}
			return total
		}
	}
}

// copyOut writes p, read from the file, to out, and a waiting note after
// the first line break in it.
func (t *consoleTail) copyOut(p []byte) {
	at := t.offset
	if t.note != "" {
		if i := bytes.IndexByte(p, '\n'); i >= 0 {
			t.mark(at)
			// The log and the attach pipe never block and never fail.
			_, _ = t.out.Write(p[:i+1])
			_, _ = io.WriteString(t.out, t.note)
			t.note = ""
			p = p[i+1:]
			at += int64(i + 1)
		}
	}
	if len(p) > 0 {
		t.mark(at)
		_, _ = t.out.Write(p)
	}
}

// writeNote writes the waiting note on a line of its own, the line the
// guest left unfinished cut before it.
func (t *consoleTail) writeNote() {
	note := t.note
	if t.last != '\n' {
		note = "\n" + note
	}
	_, _ = io.WriteString(t.out, note)
	t.note = ""
}

// trim empties the file once it is all read and holds more than
// consoleFileMax bytes. What the VMM appends between the check and the
// truncation is lost: a guest that never pauses its output can lose a
// little of it at that point, once per consoleFileMax bytes.
func (t *consoleTail) trim() {
	if t.offset < t.max {
		return
	}
	fi, err := t.f.Stat()
	if err != nil || fi.Size() != t.offset {
		return
	}
	if err := t.f.Truncate(0); err != nil {
		slog.Debug("vm: empty console file", "path", t.path, "err", err)
		return
	}
	if _, err := t.f.Seek(0, io.SeekStart); err != nil {
		slog.Debug("vm: rewind console file", "path", t.path, "err", err)
		return
	}
	t.offset = 0
}

// finish copies what is left once the VMM has exited, and what the processes
// it started wrote before they let go of the file, then closes and removes
// the file.
func (t *consoleTail) finish() {
	awaitConsoleReleased(t.f)
	t.once.Do(func() { close(t.stop) })
	<-t.done
	t.close()
}

func (t *consoleTail) close() {
	_ = t.f.Close()
	_ = os.Remove(t.path)
	removeConsoleAnchor(t.vmID)
}

// setConsole records the console v's VMM writes to.
func (v *VM) setConsole(t *consoleTail) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.console = t
}

// finishConsole copies the rest of the console of v's VMM, which has exited,
// into its log and the attached stream, and lets the file go. Nothing when
// the daemon follows no console file for v.
func (v *VM) finishConsole() {
	v.mu.Lock()
	t := v.console
	v.console = nil
	v.mu.Unlock()
	if t != nil {
		t.finish()
	}
}
