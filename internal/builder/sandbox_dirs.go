package builder

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// dirPins records the directories confined steps of one build write to, by
// real path and identity, so that every step of the build writes to the
// same directories as the first: the confinement names a directory by its
// real path, and a path that came to resolve somewhere else would make that
// place writable instead.
type dirPins struct {
	mu  sync.Mutex
	ids map[string]string // real path -> identity
	// project is the project's absolute path as the build was given it,
	// and projectReal where it led when the build started.
	project, projectReal string
}

// PinProject returns s with the project directory at dir recorded: each
// confined step of the build then checks that the project and the other
// directories it writes to are still the directories the build started
// with, and fails if one was replaced.
func (s Sandbox) PinProject(dir string) (Sandbox, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return s, fmt.Errorf("sandbox: %w", err)
	}
	real, id, err := realDir(abs)
	if err != nil {
		return s, fmt.Errorf("sandbox: %w", err)
	}
	s.pins = &dirPins{ids: map[string]string{real: id}, project: abs, projectReal: real}
	return s, nil
}

// check resolves a directory a step will write to, checks that it is still
// what the build recorded for it (anything new is recorded) and returns the
// real path the confinement names. Without pins it only resolves and checks
// that the path leads to a directory.
func (p *dirPins) check(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	real, id, err := realDir(abs)
	if err != nil {
		return "", err
	}
	if p == nil {
		return real, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if abs == p.project && real != p.projectReal {
		return "", fmt.Errorf("the project directory %s now leads to %s instead of %s: did a build step replace it?", abs, real, p.projectReal)
	}
	if prev, ok := p.ids[real]; ok && prev != id {
		return "", fmt.Errorf("%s is no longer the directory the build started with: did a build step replace it?", real)
	}
	p.ids[real] = id
	return real, nil
}

// realDir resolves p and checks that it leads to a directory. It returns
// the real path and the directory's identity.
func realDir(p string) (string, string, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", "", fmt.Errorf("resolve %s: %w", p, err)
	}
	info, err := os.Lstat(real)
	if err != nil {
		return "", "", fmt.Errorf("resolve %s: %w", p, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("%s is not a directory", p)
	}
	return real, dirIdentity(real), nil
}

// mkdirUnder creates root/names... one level at a time without following a
// link below root: each level must be a directory of its own, so a link a
// step left in a cache's place is refused instead of being written through.
func mkdirUnder(root string, names ...string) (string, error) {
	p := root
	for _, n := range names {
		p = filepath.Join(p, n)
		if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("create %s: %w", p, err)
		}
		info, err := os.Lstat(p)
		if err != nil {
			return "", fmt.Errorf("create %s: %w", p, err)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%s is not a directory (a link or a file is in its place): remove it and build again", p)
		}
	}
	return p, nil
}
