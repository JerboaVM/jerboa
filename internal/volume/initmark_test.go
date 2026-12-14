package volume

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestInitRecord(t *testing.T) {
	p := disk(t, make([]byte, 16384))
	_, ok, err := ReadInit(p)
	require.NoError(t, err)
	require.False(t, ok)

	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	require.NoError(t, WriteInit(p, InitRecord{Engine: "postgres", Applied: true, At: at}))
	rec, ok, err := ReadInit(p)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, InitRecord{Engine: "postgres", Applied: true, At: at}, rec)
	info, err := os.Stat(filepath.Join(filepath.Dir(p), initFile))
	require.NoError(t, err)
	if runtime.GOOS != "windows" { // Windows has no Unix permission bits
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	// A record that does not parse is an error, not "never initialized".
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(p), initFile), []byte("{"), 0o600))
	_, _, err = ReadInit(p)
	require.Error(t, err)
}

// Whatever replaces a volume's content takes its record with it: the data
// it described is gone.
func TestInitRecordGoesWithTheContent(t *testing.T) {
	ctx := context.Background()
	mark := func(p string) {
		require.NoError(t, WriteInit(p, InitRecord{Engine: "mysql", Applied: true, At: time.Now()}))
	}
	gone := func(p string) {
		t.Helper()
		_, ok, err := ReadInit(p)
		require.NoError(t, err)
		require.False(t, ok)
	}

	p := disk(t, make([]byte, 16384))
	mark(p)
	require.NoError(t, FormatBurrow(ctx, p, "data", fakeMkfs))
	gone(p)

	from := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(from, "data.txt"), []byte("seeded"), 0o644))
	mark(p)
	require.NoError(t, SeedBurrow(ctx, p, "data", from, 16384, fakeSeed))
	gone(p)

	snap := snapshotBytes()
	d, src, sum := replaceFixture(t, []byte("old"), snap)
	mark(d)
	staged, err := StageDisk(ctx, d, src, int64(len(snap)), sum)
	require.NoError(t, err)
	_, ok, err := ReadInit(d)
	require.NoError(t, err)
	require.True(t, ok, "staging alone changes nothing")
	require.NoError(t, staged.Commit())
	gone(d)
}
