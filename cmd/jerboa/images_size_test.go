package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AitorConS/jerboa/internal/api"
)

// The size shown for an image is what it occupies, not the length of its
// sparse disk; a daemon that does not report it still gets a size.
func TestImageSize(t *testing.T) {
	require.Equal(t, "6.4MB", imageSize(api.ImageManifestResult{DiskSize: 74448896, StoredSize: 6710886}))
	require.Equal(t, "71.0MB", imageSize(api.ImageManifestResult{DiskSize: 74448896}))
}
