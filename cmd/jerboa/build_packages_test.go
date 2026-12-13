package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	pkg "github.com/AitorConS/jerboa/internal/package"
)

func TestSameRuntimeFamily(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"python", "python", true},
		{"python", "python3", true},
		{"python3", "python", true},
		{"node", "node20", true},
		{"node", "node-exporter", false}, // shared prefix, not a version suffix
		{"python3", "python2", false},    // different versions
		{"node", "deno", false},
		{"go", "golang", false},
	}
	for _, tt := range tests {
		if got := sameRuntimeFamily(tt.a, tt.b); got != tt.want {
			t.Errorf("sameRuntimeFamily(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestFilterCoveredAutoPkgsKeepsUnrelated(t *testing.T) {
	auto := []string{"node"}
	user := []string{"node-exporter"}
	got := filterCoveredAutoPkgs(auto, user)
	if len(got) != 1 || got[0] != "node" {
		t.Fatalf("expected node runtime kept, got %v", got)
	}
}

func TestMergePkgRefs(t *testing.T) {
	tests := []struct {
		name       string
		fromConfig []string
		fromFlags  []string
		want       []string
	}{
		{"config only", []string{"eyberg/mysql:5.7.29"}, nil, []string{"eyberg/mysql:5.7.29"}},
		{"flags only", nil, []string{"node:20"}, []string{"node:20"}},
		{"config first then flags", []string{"a"}, []string{"b"}, []string{"a", "b"}},
		{"exact duplicates dropped", []string{"a", "b"}, []string{"b", "a", "c"}, []string{"a", "b", "c"}},
		{"empty refs dropped", []string{""}, []string{"a", ""}, []string{"a"}},
		{"both empty", nil, nil, nil},
	}
	for _, tt := range tests {
		got := mergePkgRefs(tt.fromConfig, tt.fromFlags)
		if len(got) != len(tt.want) {
			t.Errorf("%s: mergePkgRefs = %v, want %v", tt.name, got, tt.want)
			continue
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Errorf("%s: mergePkgRefs = %v, want %v", tt.name, got, tt.want)
				break
			}
		}
	}
}

// The program and arguments of ops packages from the review of 0.1.0, as ops
// runs them: Program is executed and Args is the whole argv. Taking Args[0]
// as the program failed 11 builds (filed, surreal, opensearch...) and ran
// the JVM packages from the stray /java copy at the package top, whose
// $ORIGIN/../lib has no libjli.so of its own.
func TestOpsProgramFollowsOps(t *testing.T) {
	root := t.TempDir()
	put := func(guest, content string) pkg.File {
		host := filepath.Join(root, filepath.FromSlash(guest))
		require.NoError(t, os.MkdirAll(filepath.Dir(host), 0o755))
		require.NoError(t, os.WriteFile(host, []byte(content), 0o755))
		return pkg.File{HostPath: host, GuestPath: guest}
	}
	files := []pkg.File{
		put("filed", "filed elf"),
		put("java", "java launcher"),
		put("usr/lib/jvm/jdk-20.0.1/bin/java", "java launcher"),
		put("lib/x86_64-linux-gnu/libjli.so", "an older libjli"),
		put("postgres", "postgres elf"),
		put("usr/local/pgsql/bin/postgres", "postgres elf"),
		put("python3.4", "python elf"),
		put("python3", "dependencies of a virtualenv, not ELF"),
	}
	for _, tc := range []struct {
		name      string
		manifest  pkg.OpsPackageManifestConfig
		wantGuest string
		wantArgs  []string
	}{{
		name:      "Args starts with an argument",
		manifest:  pkg.OpsPackageManifestConfig{Program: "filed_1.22.0/filed", Args: []string{"-b", "0.0.0.0", "-p", "8080"}},
		wantGuest: "filed", wantArgs: []string{"0.0.0.0", "-p", "8080"},
	}, {
		name:      "absolute Program inside sysroot",
		manifest:  pkg.OpsPackageManifestConfig{Program: "/usr/lib/jvm/jdk-20.0.1/bin/java", Args: []string{"java", "-jar", "start.jar"}},
		wantGuest: "usr/lib/jvm/jdk-20.0.1/bin/java", wantArgs: []string{"-jar", "start.jar"},
	}, {
		name:      "argv0 is the path of the same binary",
		manifest:  pkg.OpsPackageManifestConfig{Program: "postgresql_11.3.0/postgres", Args: []string{"/usr/local/pgsql/bin/postgres", "-D", "db"}},
		wantGuest: "usr/local/pgsql/bin/postgres", wantArgs: []string{"-D", "db"},
	}, {
		name:      "argv0 is another file",
		manifest:  pkg.OpsPackageManifestConfig{Program: "mario_0.0.1/python3.4", Args: []string{"/python3", "-m", "http.server", "8080"}},
		wantGuest: "python3.4", wantArgs: []string{"-m", "http.server", "8080"},
	}, {
		name:      "no Args",
		manifest:  pkg.OpsPackageManifestConfig{Program: "filed_1.22.0/filed"},
		wantGuest: "filed",
	}, {
		name:      "no Program",
		manifest:  pkg.OpsPackageManifestConfig{Args: []string{"/usr/local/pgsql/bin/postgres", "-D", "db"}},
		wantGuest: "usr/local/pgsql/bin/postgres", wantArgs: []string{"-D", "db"},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			prog := opsProgramOf(&tc.manifest)
			host, guest, err := opsProgramFile(files, prog)
			require.NoError(t, err)
			require.Equal(t, tc.wantGuest, guest)
			require.Equal(t, filepath.Join(root, filepath.FromSlash(tc.wantGuest)), host)
			if tc.wantArgs == nil {
				require.Empty(t, prog.Args)
			} else {
				require.Equal(t, tc.wantArgs, prog.Args)
			}
		})
	}
}
