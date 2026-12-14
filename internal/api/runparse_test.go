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
		"./site:/srv:copy":         {Source: "./site", Guest: "/srv", Copy: true},
		"/abs/site:/srv:ro,copy":   {Source: "/abs/site", Guest: "/srv", ReadOnly: true, Copy: true},
		"~/site:/srv:copy":         {Source: "~/site", Guest: "/srv", Copy: true},
		`C:\site:/srv:copy`:        {Source: `C:\site`, Guest: "/srv", Copy: true},
		"site/public:/srv:copy,ro": {Source: "site/public", Guest: "/srv", ReadOnly: true, Copy: true},
	} {
		got, err := ParseRunVolume(spec)
		require.NoError(t, err, spec)
		require.Equal(t, want, got, spec)
	}
	for spec, msg := range map[string]string{
		"./site:/srv":      "host folders are not shared with a VM yet",
		"/abs:/srv:ro":     "./abs:/srv:copy",
		"data:/srv:copy":   "copy takes a host folder",
		"./site:/srv:rw":   "mode must be",
		"./site:srv:copy":  "expected name:/guestpath",
		"data:/a:ro:extra": "expected name:/guestpath",
	} {
		_, err := ParseRunVolume(spec)
		require.ErrorContains(t, err, strings.TrimPrefix(msg, "."), spec)
	}
}
