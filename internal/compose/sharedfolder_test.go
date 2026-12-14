package compose_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/compose"
)

// A service shares host folders live with DIR:/path[:ro]: no volume is
// declared for them, a relative one is the compose file's, and none is
// renamed into the project's scope.
func TestComposeSharedFolders(t *testing.T) {
	data := t.TempDir()
	f, err := compose.Parse([]byte(`
version: "1"
services:
  web:
    image: nginx:latest
    volumes:
      - ./site:/usr/share/nginx/html:ro
      - "` + filepath.ToSlash(data) + `:/data"
      - cache:/var/cache
volumes:
  cache: {}
`))
	require.NoError(t, err)
	require.NoError(t, compose.ScopeResources(&f, "proj"))
	dir := t.TempDir()
	compose.ResolveHostFolders(&f, dir)
	p, err := compose.ServiceRunParams("web", f.Services["web"])
	require.NoError(t, err)
	require.Equal(t, []api.SharedFolderSpec{
		{HostPath: filepath.Join(dir, "site"), GuestPath: "/usr/share/nginx/html", ReadOnly: true},
		{HostPath: filepath.ToSlash(data), GuestPath: "/data"},
	}, p.SharedFolders)
	require.Len(t, p.Volumes, 1)
	require.Equal(t, "/var/cache", p.Volumes[0].GuestPath)
	require.NotEqual(t, "cache", p.Volumes[0].Name, "the named volume is scoped")
}

func TestComposeSharedFoldersRefused(t *testing.T) {
	// copy reads the folder from the CLI, which compose does not.
	_, err := compose.Parse([]byte(`
version: "1"
services:
  web:
    image: nginx:latest
    volumes:
      - ./site:/srv:copy
`))
	require.ErrorContains(t, err, "copy is for jerboa run")

	// Without the compose file's directory a relative folder means nothing.
	f, err := compose.Parse([]byte(`
version: "1"
services:
  web:
    image: nginx:latest
    volumes:
      - ./site:/srv
`))
	require.NoError(t, err)
	compose.ResolveHostFolders(&f, "")
	_, err = compose.ServiceRunParams("web", f.Services["web"])
	require.ErrorContains(t, err, "relative to the compose file")
}
