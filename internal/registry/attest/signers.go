package attest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/AitorConS/jerboa/internal/durable"
	"github.com/AitorConS/jerboa/internal/naming"
)

// Signers are the workflows a client remembers as the signers of
// repositories: after the first pull of a repository that verifies, later
// pulls require the same workflow, so neither a change of signer nor
// removing the signatures goes unnoticed (trust on first use, as SSH does
// with host keys). The file is ~/.jerboa/signers.json.
type Signers struct {
	path string
	m    map[string]string
}

type signersFile struct {
	Signers map[string]string `json:"signers"`
}

// SignerKey names a repository in the file: registry/namespace/repository,
// with the registry in its canonical spelling (naming.CanonicalRegistry).
func SignerKey(ref naming.ImageReference) string {
	return canonicalKey(ref.Registry + "/" + ref.Namespace + "/" + ref.Repository)
}

// canonicalKey respells the registry of key canonically. A key whose
// registry has no canonical spelling is kept as it is: no reference parses
// to it, so it is never looked up, and it can still be listed and forgotten.
func canonicalKey(key string) string {
	host, rest, ok := strings.Cut(key, "/")
	if !ok {
		return key
	}
	canon, err := naming.CanonicalRegistry(host)
	if err != nil {
		return key
	}
	return canon + "/" + rest
}

// LoadSigners reads the file at path; a missing file remembers nobody.
func LoadSigners(path string) (*Signers, error) {
	m, err := readSigners(path)
	if err != nil {
		return nil, err
	}
	return &Signers{path: path, m: m}, nil
}

// readSigners reads the file at path into a map by canonical key. A key that
// was written in another spelling of a registry (by a version that kept it)
// counts only when the canonical key is not in the file.
func readSigners(path string) (map[string]string, error) {
	m := map[string]string{}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, fmt.Errorf("signers: %w", err)
	}
	var f signersFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("signers: %s: %w", path, err)
	}
	keys := make([]string, 0, len(f.Signers))
	for k, v := range f.Signers {
		if _, err := ParseIdentity(v); err != nil {
			return nil, fmt.Errorf("signers: %s: %s: %w", path, k, err)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if canonicalKey(k) == k {
			m[k] = f.Signers[k]
		}
	}
	for _, k := range keys {
		if c := canonicalKey(k); c != k {
			if _, ok := m[c]; !ok {
				m[c] = f.Signers[k]
			}
		}
	}
	return m, nil
}

// Get returns the signer remembered for the repository ref names.
func (s *Signers) Get(ref naming.ImageReference) (Identity, bool) {
	v, ok := s.m[SignerKey(ref)]
	if !ok {
		return Identity{}, false
	}
	id, err := ParseIdentity(v)
	return id, err == nil
}

// Remember records id, without its ref, as the signer of the repository ref
// names, and saves the file.
//
// A repository whose file entry already names another signer is not
// changed: another pull remembered that one first, and replacing it would
// let whichever pull finished last choose the signer. The error is
// ErrSignerRemembered; a publisher that changed on purpose is forgotten
// first (Forget). Remembering the signer already there changes nothing.
func (s *Signers) Remember(ref naming.ImageReference, id Identity) error {
	id.Ref = ""
	key, value := SignerKey(ref), id.String()
	var held string
	_, err := s.update(func(m map[string]string) bool {
		if cur, ok := m[key]; ok {
			held = cur
			return false
		}
		m[key] = value
		return true
	})
	if err != nil {
		return err
	}
	if held != "" && held != value {
		return fmt.Errorf("%w: %s is remembered as signed by %s, not %s; if its publisher changed on purpose, run: jerboa registry signers forget %s", ErrSignerRemembered, key, held, value, key)
	}
	return nil
}

// ErrSignerRemembered is the error of remembering a signer for a repository
// that already has another one remembered.
var ErrSignerRemembered = errors.New("another signer is remembered")

// Forget drops what is remembered for key (registry/namespace/repository),
// and reports whether there was anything.
func (s *Signers) Forget(key string) (bool, error) {
	key = canonicalKey(key)
	return s.update(func(m map[string]string) bool {
		if _, ok := m[key]; !ok {
			return false
		}
		delete(m, key)
		return true
	})
}

// update applies change to what the file holds now, not to the copy s read
// earlier, and saves the result if change reports a change. The read, change
// and write happen under the lock of signers.json.lock, so concurrent pulls,
// each in its own process, never drop a signer another one remembered in the
// meantime.
func (s *Signers) update(change func(map[string]string) bool) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return false, fmt.Errorf("signers: %w", err)
	}
	unlock, err := durable.Lock(s.path + ".lock")
	if err != nil {
		return false, fmt.Errorf("signers: %w", err)
	}
	defer unlock()
	m, err := readSigners(s.path)
	if err != nil {
		return false, err
	}
	if !change(m) {
		s.m = m
		return false, nil
	}
	s.m = m
	if err := save(s.path, m); err != nil {
		return false, err
	}
	return true, nil
}

// List returns the remembered repositories and their signers, sorted.
func (s *Signers) List() [][2]string {
	out := make([][2]string, 0, len(s.m))
	for k, v := range s.m {
		out = append(out, [2]string{k, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

func save(path string, m map[string]string) error {
	data, err := json.MarshalIndent(signersFile{Signers: m}, "", "  ")
	if err != nil {
		return fmt.Errorf("signers: %w", err)
	}
	// The file is what makes a change of signer visible: it is replaced
	// whole and flushed, so a crash or a power cut keeps every signer
	// remembered so far.
	if err := durable.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("signers: %w", err)
	}
	return nil
}
