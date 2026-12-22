package image

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func FuzzCleanTarRel(f *testing.F) {
	f.Add("etc/passwd")
	f.Add("./etc/passwd")
	f.Add("/etc/passwd")
	f.Add("../escape")
	f.Add("a/../../escape")
	f.Add("a\\b")
	f.Add("a\x00b")
	f.Add(".")
	f.Add("/")
	f.Fuzz(func(t *testing.T, name string) {
		rel, ok, err := cleanTarRel(name)
		if err != nil {
			return
		}
		if !ok {
			if rel != "" {
				t.Fatalf("cleanTarRel(%q) returned ok=false with non-empty rel %q", name, rel)
			}
			return
		}
		if strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, 0) || strings.ContainsRune(rel, '\\') {
			t.Fatalf("cleanTarRel(%q) returned unsafe rel %q", name, rel)
		}
		for _, part := range strings.Split(rel, "/") {
			if part == ".." {
				t.Fatalf("cleanTarRel(%q) returned traversal rel %q", name, rel)
			}
		}
	})
}

func FuzzSnapshotAndIndexTar(f *testing.F) {
	f.Add([]byte{})
	f.Add(make([]byte, 1024))
	f.Add([]byte("not a tar archive"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		p := filepath.Join(t.TempDir(), "fuzz.tar")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_, _ = SnapshotTar(p)
		idx, err := IndexTar(p)
		if err == nil && idx != nil {
			_, _, _ = idx.Resolve("/etc/passwd")
			_, _ = idx.ResolveParent("/lib/test.so")
			_ = idx.DefaultHome()
		}
	})
}

func FuzzKernelManifestJSON(f *testing.F) {
	f.Add([]byte(`{"program":"/usr/bin/app","args":["-a"],"env":["K=V"],"cwd":"/app","user":{"uid":999,"gid":998},"fork":16}`))
	f.Add([]byte(`{"program":null,"args":[],"env":[],"cwd":null,"user":null,"fork":null}`))
	f.Add([]byte(`{"program":"../rel","fork":1}`))
	f.Add([]byte(`{`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		var km KernelManifest
		if err := json.Unmarshal(raw, &km); err != nil {
			return
		}
		if err := km.Validate(); err != nil {
			return
		}
		if _, err := km.EnvMap(); err != nil {
			t.Fatalf("validated KernelManifest failed EnvMap: %v", err)
		}
		if err := km.Process().Validate(); err != nil {
			t.Fatalf("validated KernelManifest failed Process.Validate: %v", err)
		}
	})
}

func FuzzResolveInRoot(f *testing.F) {
	root := f.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "a", "b"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "a", "b", "c"), []byte("x"), 0o644)
	absRoot, _ := filepath.Abs(root)

	f.Add("/a/b/c")
	f.Add("/../../../../etc/passwd")
	f.Add("/a/./b/../b/c")
	f.Add("")
	f.Fuzz(func(t *testing.T, guest string) {
		host, _, err := ResolveInRoot(root, guest)
		if err != nil {
			return
		}
		rel, err := filepath.Rel(absRoot, host)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Fatalf("ResolveInRoot(%q) escaped root: %q", guest, host)
		}
	})
}

func fuzzSeedTar(entries []struct {
	name     string
	typeflag byte
	data     string
	linkname string
}) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: e.typeflag,
			Mode:     0o644,
			Size:     int64(len(e.data)),
			Linkname: e.linkname,
			Format:   tar.FormatPAX,
		}
		if e.typeflag == tar.TypeDir {
			hdr.Mode = 0o755
			hdr.Size = 0
		}
		_ = tw.WriteHeader(hdr)
		if e.typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(e.data))
		}
	}
	_ = tw.Close()
	return buf.Bytes()
}

func FuzzSubtreeTar(f *testing.F) {
	f.Add([]byte{}, "/")
	f.Add(make([]byte, 1024), "/var/lib")
	f.Add([]byte("not a tar"), "../escape")
	// Valid tar with hard link whose target lies outside the subtree (exercises spooling).
	f.Add(fuzzSeedTar([]struct {
		name     string
		typeflag byte
		data     string
		linkname string
	}{
		{"outside.txt", tar.TypeReg, "shared-data", ""},
		{"var/", tar.TypeDir, "", ""},
		{"var/data/", tar.TypeDir, "", ""},
		{"var/data/link1.txt", tar.TypeLink, "", "outside.txt"},
		{"var/data/link2.txt", tar.TypeLink, "", "outside.txt"},
	}), "/var/data")
	// Valid tar with symlinked --src directory.
	f.Add(fuzzSeedTar([]struct {
		name     string
		typeflag byte
		data     string
		linkname string
	}{
		{"real/", tar.TypeDir, "", ""},
		{"real/file.txt", tar.TypeReg, "hello", ""},
		{"alias", tar.TypeSymlink, "", "real"},
	}), "/alias")
	// Valid tar with hard-link chain crossing subtree boundary.
	f.Add(fuzzSeedTar([]struct {
		name     string
		typeflag byte
		data     string
		linkname string
	}{
		{"a.txt", tar.TypeReg, "chain", ""},
		{"b.txt", tar.TypeLink, "", "a.txt"},
		{"sub/", tar.TypeDir, "", ""},
		{"sub/c.txt", tar.TypeLink, "", "b.txt"},
	}), "/sub")

	f.Fuzz(func(t *testing.T, raw []byte, subtree string) {
		dir := t.TempDir()
		src := filepath.Join(dir, "in.tar")
		dst := filepath.Join(dir, "out.tar")
		if err := os.WriteFile(src, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := SubtreeTar(src, subtree, dst)
		if err != nil {
			if _, serr := os.Stat(dst); !os.IsNotExist(serr) {
				t.Fatalf("SubtreeTar failed (%v) but left %s behind", err, dst)
			}
			return
		}
		if _, err := IndexTar(dst); err != nil {
			t.Fatalf("SubtreeTar produced unreadable tar: %v", err)
		}
		of, err := os.Open(dst)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = of.Close() }()
		tr := tar.NewReader(of)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("read output tar: %v", err)
			}
			if strings.HasPrefix(hdr.Name, "/") {
				t.Fatalf("SubtreeTar emitted absolute entry %q", hdr.Name)
			}
			for _, seg := range strings.Split(filepath.ToSlash(hdr.Name), "/") {
				if seg == ".." {
					t.Fatalf("SubtreeTar emitted traversal entry %q", hdr.Name)
				}
			}
			if hdr.Typeflag == tar.TypeLink {
				if strings.HasPrefix(hdr.Linkname, "/") {
					t.Fatalf("SubtreeTar emitted absolute hardlink %q -> %q", hdr.Name, hdr.Linkname)
				}
				for _, seg := range strings.Split(filepath.ToSlash(hdr.Linkname), "/") {
					if seg == ".." {
						t.Fatalf("SubtreeTar emitted traversal hardlink %q -> %q", hdr.Name, hdr.Linkname)
					}
				}
			}
		}
	})
}
