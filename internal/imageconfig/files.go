package imageconfig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// hostPath is guest path g under the host directory root.
func hostPath(root, g string) string {
	return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(g, "/")))
}

// Stage turns the tree an image is made from, at root, into one whose
// templates are those of s: each template file F moves to TemplatesDir/F,
// F becomes a link to ConfigDir/F, ConfigDir/F holds F rendered with the
// defaults (unless a variable is required), and SpecPath holds s. A file
// that is missing, is not a regular file or is too large is an error, as is
// a tree that has Dir already. It returns warnings for whoever built the
// image: variables no template uses.
func Stage(root string, s *Spec) ([]string, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(hostPath(root, Dir)); err == nil {
		return nil, fmt.Errorf("templates: the image has %s already, which Jerboa keeps for itself", Dir)
	}
	defaults, rendered := s.Defaults()
	used := map[string]bool{}
	for _, f := range s.Files {
		src := hostPath(root, f)
		info, err := os.Lstat(src)
		if err != nil {
			return nil, fmt.Errorf("templates: %s is not in the image: %w", f, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("templates: %s is not a regular file", f)
		}
		if info.Size() > MaxTemplateSize {
			return nil, fmt.Errorf("templates: %s is larger than %d bytes", f, MaxTemplateSize)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return nil, fmt.Errorf("templates: read %s: %w", f, err)
		}
		for _, n := range Refs(data) {
			used[n] = true
		}
		mode := info.Mode().Perm()
		if err := writeFile(hostPath(root, TemplatesDir+f), data, mode); err != nil {
			return nil, err
		}
		if rendered {
			out, err := Render(data, defaults)
			if err != nil {
				return nil, fmt.Errorf("templates: %s: %w", f, err)
			}
			if err := writeFile(hostPath(root, ConfigDir+f), out, mode); err != nil {
				return nil, err
			}
		}
		if err := os.Remove(src); err != nil {
			return nil, fmt.Errorf("templates: replace %s: %w", f, err)
		}
		// Absolute: the guest resolves it from its own root, across the
		// volume a run mounts on ConfigDir.
		if err := guestSymlink(ConfigDir+f, src); err != nil {
			return nil, fmt.Errorf("templates: link %s: %w", f, err)
		}
	}
	// A MySQL image's init_file names this file, which must be there when
	// nothing is to be initialized.
	if s.Init != nil && s.Init.Engine == EngineMySQL {
		if err := writeFile(hostPath(root, ConfigDir+InitSQLFile), nil, 0o644); err != nil {
			return nil, err
		}
	}
	for _, n := range EngineVars(s.Init) {
		used[n] = true
	}
	spec, err := s.Marshal()
	if err != nil {
		return nil, err
	}
	if err := writeFile(hostPath(root, SpecPath), spec, 0o644); err != nil {
		return nil, err
	}
	var warnings []string
	for _, n := range s.Names() {
		if !used[n] {
			warnings = append(warnings, fmt.Sprintf("templates: no template uses ${%s}", n))
		}
	}
	return warnings, nil
}

func writeFile(p string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("templates: %w", err)
	}
	if err := os.WriteFile(p, data, mode); err != nil {
		return fmt.Errorf("templates: %w", err)
	}
	// The umask may have taken bits the file must keep.
	if err := os.Chmod(p, mode); err != nil {
		return fmt.Errorf("templates: %w", err)
	}
	return nil
}

// ErrNotFound is what a ReadFunc returns for a path the image does not
// have.
var ErrNotFound = errors.New("not in the image")

// ReadFunc reads the file at guest path p of an image, at most max bytes;
// a larger file is an error. A missing file is ErrNotFound.
type ReadFunc func(ctx context.Context, p string, max int64) ([]byte, error)

// Image is what an image says of its templates: its Spec and the source of
// each template.
type Image struct {
	Spec    *Spec
	Sources map[string][]byte
}

// Load reads the templates of an image with read. An image without SpecPath
// has none: Load returns nil and no error.
func Load(ctx context.Context, read ReadFunc) (*Image, error) {
	data, err := read(ctx, SpecPath, MaxSpecSize)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("templates: read %s: %w", SpecPath, err)
	}
	s, err := Parse(data)
	if err != nil {
		return nil, err
	}
	img := &Image{Spec: s, Sources: map[string][]byte{}}
	for _, f := range s.Files {
		src, err := read(ctx, TemplatesDir+f, MaxTemplateSize)
		if err != nil {
			return nil, fmt.Errorf("templates: read the source of %s: %w", f, err)
		}
		img.Sources[f] = src
	}
	return img, nil
}

// WriteTree renders every template of img with values into root, the
// directory a volume mounted on ConfigDir is made from: template F at
// root/F. A MySQL image also gets InitSQLFile, holding initSQL (empty
// except on the first start of its data). It returns the bytes written.
// root is made, empty, even when there is nothing to write in it.
func (img *Image) WriteTree(root string, values Values, initSQL []byte) (int64, error) {
	if err := os.Mkdir(root, 0o700); err != nil {
		return 0, fmt.Errorf("templates: %w", err)
	}
	var total int64
	if img.Spec.Init != nil && img.Spec.Init.Engine == EngineMySQL {
		// Read by root only: it may hold passwords; mysqld runs as root.
		if err := writeFile(hostPath(root, InitSQLFile), initSQL, 0o600); err != nil {
			return 0, err
		}
		total += int64(len(initSQL))
	}
	for _, f := range img.Spec.Files {
		out, err := Render(img.Sources[f], values)
		if err != nil {
			return 0, fmt.Errorf("templates: %s: %w", f, err)
		}
		total += int64(len(out))
		if total > MaxRenderedSize {
			return 0, fmt.Errorf("templates: rendered files add up to more than %d bytes", MaxRenderedSize)
		}
		// Readable by the program whatever user it runs as; the volume is
		// the VM's own and read-only.
		if err := writeFile(hostPath(root, f), out, 0o644); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// readAll reads at most max bytes of r; more is an error.
func readAll(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("larger than %d bytes", max)
	}
	return data, nil
}

// BurrowReader is a ReadFunc of the Burrow image at img, read with the
// burrow tool (`burrow cat IMG PATH`), which command runs.
func BurrowReader(command func(ctx context.Context, args ...string) *exec.Cmd, img string) ReadFunc {
	return func(ctx context.Context, p string, max int64) ([]byte, error) {
		cmd := command(ctx, "cat", img, p)
		stderr := &limitedBuffer{max: 4 << 10}
		cmd.Stderr = stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, fmt.Errorf("burrow cat: %w", err)
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("burrow cat: %w", err)
		}
		data, readErr := readAll(stdout, max)
		if readErr != nil {
			// Stop the tool: what is left is not read.
			_ = cmd.Process.Kill()
		}
		waitErr := cmd.Wait()
		if readErr != nil {
			return nil, fmt.Errorf("%s: %w", p, readErr)
		}
		if waitErr != nil {
			said := strings.TrimSpace(stderr.String())
			if strings.HasSuffix(said, "no such file or directory") {
				return nil, ErrNotFound
			}
			if said != "" {
				return nil, fmt.Errorf("burrow cat %s: %s: %w", p, said, waitErr)
			}
			return nil, fmt.Errorf("burrow cat %s: %w", p, waitErr)
		}
		return data, nil
	}
}

// limitedBuffer keeps the first max bytes written to it.
type limitedBuffer struct {
	buf strings.Builder
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

// EngineVars are the variables an engine's initialization reads, as the
// official Docker images name them; none for a nil Init.
func EngineVars(i *Init) []string {
	if i == nil {
		return nil
	}
	switch i.Engine {
	case EnginePostgres:
		return []string{"POSTGRES_PASSWORD", "POSTGRES_USER", "POSTGRES_DB"}
	case EngineMySQL:
		return []string{"MYSQL_ROOT_PASSWORD", "MYSQL_DATABASE", "MYSQL_USER", "MYSQL_PASSWORD"}
	}
	return nil
}
