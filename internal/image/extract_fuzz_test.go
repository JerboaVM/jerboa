package image

import (
	"encoding/json"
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

func FuzzSubtreeTar(f *testing.F) {
	f.Add([]byte{}, "/")
	f.Add(make([]byte, 1024), "/var/lib")
	f.Add([]byte("not a tar"), "../escape")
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
	})
}
