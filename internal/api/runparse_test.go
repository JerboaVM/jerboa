package api

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseRunVolume(t *testing.T) {
	for spec, want := range map[string]RunVolume{
		"data:/var/lib":            {Source: "data", Guest: "/var/lib"},
		"data:/var/lib:RO":         {Source: "data", Guest: "/var/lib", ReadOnly: true},
		"./site:/srv:copy":         {Source: "./site", Guest: "/srv", Host: true, Copy: true},
		"/abs/site:/srv:ro,copy":   {Source: "/abs/site", Guest: "/srv", ReadOnly: true, Host: true, Copy: true},
		"~/site:/srv:copy":         {Source: "~/site", Guest: "/srv", Host: true, Copy: true},
		`C:\site:/srv:copy`:        {Source: `C:\site`, Guest: "/srv", Host: true, Copy: true},
		"site/public:/srv:copy,ro": {Source: "site/public", Guest: "/srv", ReadOnly: true, Host: true, Copy: true},
		"./site:/srv":              {Source: "./site", Guest: "/srv", Host: true},
		"/abs:/srv:ro":             {Source: "/abs", Guest: "/srv", ReadOnly: true, Host: true},
		`C:\site:/srv:ro`:          {Source: `C:\site`, Guest: "/srv", ReadOnly: true, Host: true},
	} {
		got, err := ParseRunVolume(spec)
		require.NoError(t, err, spec)
		require.Equal(t, want, got, spec)
	}
	for spec, msg := range map[string]string{
		"data:/srv:copy":   "copy takes a host folder",
		"./site:/srv:rw":   "mode must be",
		"./site:srv:copy":  "expected name:/guestpath",
		"data:/a:ro:extra": "expected name:/guestpath",
	} {
		_, err := ParseRunVolume(spec)
		require.ErrorContains(t, err, strings.TrimPrefix(msg, "."), spec)
	}
}

func TestParseSharedFolder(t *testing.T) {
	got, err := ParseSharedFolder("./site:/srv:ro")
	require.NoError(t, err)
	require.Equal(t, SharedFolderSpec{HostPath: "./site", GuestPath: "/srv", ReadOnly: true}, got)
	_, err = ParseSharedFolder("./site:/srv:copy")
	require.ErrorContains(t, err, "copy is for jerboa run")
	_, err = ParseSharedFolder("data:/srv")
	require.ErrorContains(t, err, "not a host folder")
}
