package sbom

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGenerate_WithBaseImage(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	data, err := Generate(Input{
		Platform:    "linux/arm64",
		ProgramPath: "/usr/bin/python3",
		Base: &BaseImage{
			Ref:        "jerboa/python:3.12",
			DiskDigest: digest,
		},
		Tool: "0.1.0",
	})
	require.NoError(t, err)
	require.NoError(t, Check(data))

	var bom BOM
	require.NoError(t, json.Unmarshal(data, &bom))
	require.Equal(t, "python3", bom.Metadata.Component.Name)
	require.Len(t, bom.Components, 1)
	base := bom.Components[0]
	require.Equal(t, "container", base.Type)
	require.Equal(t, "jerboa/python", base.Name)
	require.Equal(t, "3.12", base.Version)
	require.Equal(t, "base:"+digest, base.BOMRef)
	require.Len(t, base.Hashes, 1)
	require.Equal(t, "SHA-256", base.Hashes[0].Alg)
	require.Equal(t, strings.Repeat("ab", 32), base.Hashes[0].Content)
}

func TestGenerate_WithProgramVersion(t *testing.T) {
	data, err := Generate(Input{
		Platform:       "linux/amd64",
		ProgramPath:    "/usr/local/bin/python3",
		ProgramName:    "python",
		ProgramVersion: "3.12.16",
		Tool:           "0.1.0",
	})
	require.NoError(t, err)
	require.NoError(t, Check(data))

	var bom BOM
	require.NoError(t, json.Unmarshal(data, &bom))
	require.Equal(t, "python", bom.Metadata.Component.Name)
	require.Equal(t, "3.12.16", bom.Metadata.Component.Version)
	require.Len(t, bom.Components, 1)
	comp := bom.Components[0]
	require.Equal(t, "python", comp.Name)
	require.Equal(t, "3.12.16", comp.Version)
	require.Equal(t, "pkg:generic/python@3.12.16?platform=linux%2Famd64", comp.PURL)
}
