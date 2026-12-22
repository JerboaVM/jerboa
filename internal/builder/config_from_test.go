package builder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfig_FromAndCopyValid(t *testing.T) {
	dir := t.TempDir()
	toml := `
from = "jerboa/python:3.12"

[build]
lang = "python"
entrypoint = "main.py"

[[copy]]
src = "config.json"
dst = "/etc/miapp/config.json"

[[copy]]
src = "assets"
dst = "/srv/assets"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ConfigFileName), []byte(toml), 0o644))
	cfg, err := LoadConfig(dir)
	require.NoError(t, err)
	require.Equal(t, "jerboa/python:3.12", cfg.From)
	require.Len(t, cfg.Copy, 2)
	require.Equal(t, CopyConfig{Src: "config.json", Dst: "/etc/miapp/config.json"}, cfg.Copy[0])
	require.Equal(t, CopyConfig{Src: "assets", Dst: "/srv/assets"}, cfg.Copy[1])

	// Local name, digest, and [program] override with from (no lang) are all valid.
	for _, from := range []string{
		"mybase",
		"mybase:v1",
		"jerboa/python:3.12",
		"sha256:" + strings.Repeat("a", 64),
	} {
		d := t.TempDir()
		content := "from = \"" + from + "\"\n\n[program]\npath = \"/usr/bin/custom\"\nargs = [\"--ok\"]\n"
		require.NoError(t, os.WriteFile(filepath.Join(d, ConfigFileName), []byte(content), 0o644))
		c, err := LoadConfig(d)
		require.NoError(t, err, "from=%q", from)
		require.Equal(t, from, c.From)
		require.Equal(t, "/usr/bin/custom", c.Program.Path)
	}
}

func TestConfig_FromAndCopyInvalid(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "bad digest",
			toml: `from = "sha256:short"`,
			want: "from:",
		},
		{
			name: "empty tag",
			toml: `from = "mybase:"`,
			want: "from:",
		},
		{
			name: "copy empty src",
			toml: "[[copy]]\nsrc = \"\"\ndst = \"/a\"\n",
			want: "src is required",
		},
		{
			name: "copy absolute src",
			toml: "[[copy]]\nsrc = \"/etc/passwd\"\ndst = \"/a\"\n",
			want: "relative to the project root",
		},
		{
			name: "copy windows drive src",
			toml: "[[copy]]\nsrc = \"C:secret.txt\"\ndst = \"/a\"\n",
			want: "relative to the project root",
		},
		{
			name: "copy parent escape src",
			toml: "[[copy]]\nsrc = \"../secret.txt\"\ndst = \"/a\"\n",
			want: "must not escape",
		},
		{
			name: "copy relative dst",
			toml: "[[copy]]\nsrc = \"a\"\ndst = \"etc/a\"\n",
			want: "absolute path",
		},
		{
			name: "copy traversal dst",
			toml: "[[copy]]\nsrc = \"a\"\ndst = \"/etc/../a\"\n",
			want: "must not contain",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(d, ConfigFileName), []byte(tc.toml), 0o644))
			_, err := LoadConfig(d)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func FuzzValidateFromRef(f *testing.F) {
	f.Add("jerboa/python:3.12")
	f.Add("mybase:v1")
	f.Add("sha256:" + strings.Repeat("0", 64))
	f.Add("../bad")
	f.Add("mybase:")
	f.Add("")
	f.Fuzz(func(_ *testing.T, ref string) {
		_ = validateFromRef(ref)
	})
}

func FuzzValidateCopy(f *testing.F) {
	f.Add("config.json", "/etc/app/config.json")
	f.Add("../escape", "/etc/escape")
	f.Add("/abs/src", "/etc/a")
	f.Add("C:win", "/etc/a")
	f.Add("a", "/etc/../a")
	f.Add("a\x00b", "/a")
	f.Fuzz(func(t *testing.T, src, dst string) {
		if err := validateCopy(CopyConfig{Src: src, Dst: dst}); err != nil {
			return
		}
		for _, part := range strings.Split(strings.ReplaceAll(src, `\`, "/"), "/") {
			if part == ".." {
				t.Fatalf("validateCopy accepted src traversal: src=%q", src)
			}
		}
		for _, part := range strings.Split(filepath.ToSlash(dst), "/") {
			if part == ".." {
				t.Fatalf("validateCopy accepted dst traversal: dst=%q", dst)
			}
		}
		if !strings.HasPrefix(filepath.ToSlash(dst), "/") {
			t.Fatalf("validateCopy accepted non-absolute dst=%q", dst)
		}
	})
}

func TestValidateProgramNameAndVersion(t *testing.T) {
	good := []string{
		"[build]\nlang = \"raw\"\n[program]\nname = \"python\"\nversion = \"3.12.16\"\npath = \"/usr/local/bin/python3\"\n",
		"[build]\nlang = \"raw\"\n[program]\nname = \"go-httpbin\"\nversion = \"2.26.0+rc1\"\npath = \"go-httpbin\"\n",
	}
	for _, src := range good {
		d := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(d, ConfigFileName), []byte(src), 0o644))
		cfg, err := LoadConfig(d)
		require.NoError(t, err)
		require.NotEmpty(t, cfg.Program.Name)
		require.NotEmpty(t, cfg.Program.Version)
	}
	bad := []struct {
		name string
		toml string
		want string
	}{
		{"query in version", "[build]\nlang = \"raw\"\n[program]\nversion = \"1.0?x=1\"\n", "program.version"},
		{"hash in version", "[build]\nlang = \"raw\"\n[program]\nversion = \"1.0#frag\"\n", "program.version"},
		{"at in name", "[build]\nlang = \"raw\"\n[program]\nname = \"foo@bar\"\n", "program.name"},
		{"slash in name", "[build]\nlang = \"raw\"\n[program]\nname = \"a/b\"\n", "program.name"},
		{"leading dot", "[build]\nlang = \"raw\"\n[program]\nversion = \".1\"\n", "program.version"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			d := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(d, ConfigFileName), []byte(tc.toml), 0o644))
			_, err := LoadConfig(d)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
