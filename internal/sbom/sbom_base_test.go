package sbom

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pkg "github.com/AitorConS/jerboa/internal/package"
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

	// ProgramName without ProgramVersion updates metadata.component.name only (no PURL component).
	dataNameOnly, err := Generate(Input{
		Platform:    "linux/amd64",
		ProgramPath: "/usr/local/bin/python3",
		ProgramName: "python",
		Tool:        "0.1.0",
	})
	require.NoError(t, err)
	var bomNameOnly BOM
	require.NoError(t, json.Unmarshal(dataNameOnly, &bomNameOnly))
	require.Equal(t, "python", bomNameOnly.Metadata.Component.Name)
	require.Empty(t, bomNameOnly.Metadata.Component.Version)
	require.Empty(t, bomNameOnly.Components)

	// With real binary file + duplicate package reference, hash is carried and PURL dedupes to 1 entry.
	bin := filepath.Join(t.TempDir(), "python3")
	require.NoError(t, os.WriteFile(bin, []byte("fake-binary"), 0o755))
	dataDedup, err := Generate(Input{
		Platform:       "linux/amd64",
		Program:        bin,
		ProgramPath:    "/usr/local/bin/python3",
		ProgramName:    "python",
		ProgramVersion: "3.12.16",
		Packages: []pkg.Reference{{
			Source:   "jerboa",
			Name:     "python",
			Version:  "3.12.16",
			Platform: "linux/amd64",
		}},
		Tool: "0.1.0",
	})
	require.NoError(t, err)
	var bomDedup BOM
	require.NoError(t, json.Unmarshal(dataDedup, &bomDedup))
	require.Len(t, bomDedup.Components, 1)
	require.Len(t, bomDedup.Components[0].Hashes, 1)
}
