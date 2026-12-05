// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package template_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/scaffold/template"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

const (
	commonsModule       = "github.com/conduitio/conduit-commons"
	connectorSDKModule  = "github.com/conduitio/conduit-connector-sdk"
	processorSDKModule  = "github.com/conduitio/conduit-processor-sdk"
	archivedAvroModule  = "github.com/hamba/avro"
	repoGoMod           = "../../../go.mod"
	connectorGoModTmpl  = "connector/go.mod.tmpl"
	processorGoModTmpl  = "processor/go.mod.tmpl"
	connectorToolsTmpl  = "connector/tools/go.mod.tmpl"
	processorToolsTmpl  = "processor/tools/go.mod.tmpl"
	connectorGoSum      = "connector/go.sum"
	processorGoSum      = "processor/go.sum"
	connectorToolsGoSum = "connector/tools/go.sum"
	processorToolsGoSum = "processor/tools/go.sum"
)

func parseGoMod(t *testing.T, path string) *modfile.File {
	t.Helper()
	data, err := os.ReadFile(filepath.FromSlash(path))
	require.NoError(t, err)
	f, err := modfile.Parse(path, data, nil)
	require.NoError(t, err, "parsing %s", path)
	return f
}

func requiredVersion(f *modfile.File, module string) string {
	for _, r := range f.Require {
		if r.Mod.Path == module {
			return r.Mod.Version
		}
	}
	return ""
}

// TestPinnedVersions keeps the scaffold templates from drifting behind this
// repository. This repository's go.mod is the source of truth: it builds and
// tests against the Go version, the two SDKs and conduit-commons it names, so
// a scaffold that pins anything older ships a project that nobody here has
// run (the templates pinned go 1.25.0 and the archived hamba/avro long after
// the engine had moved on, #3504). When this test fails after a dependency
// bump here, re-pin the templates: set the versions in go.mod.tmpl and
// tools/go.mod.tmpl, run `go mod tidy` in an extracted copy, copy go.sum back,
// update ConnectorSDKVersion/ProcessorSDKVersion and refresh testdata/golden.
func TestPinnedVersions(t *testing.T) {
	repo := parseGoMod(t, repoGoMod)
	require.NotNil(t, repo.Go)
	wantGo := "v" + repo.Go.Version

	tests := []struct {
		name     string
		goMod    string
		toolsMod string
		sdk      string
		sdkConst string
	}{
		{"connector", connectorGoModTmpl, connectorToolsTmpl, connectorSDKModule, template.ConnectorSDKVersion},
		{"processor", processorGoModTmpl, processorToolsTmpl, processorSDKModule, template.ProcessorSDKVersion},
	}

	for _, tt := range tests {
		wantSDK := requiredVersion(repo, tt.sdk)
		require.NotEmpty(t, wantSDK, "repository go.mod does not require %s", tt.sdk)
		wantCommons := requiredVersion(repo, commonsModule)
		require.NotEmpty(t, wantCommons)

		for _, path := range []string{tt.goMod, tt.toolsMod} {
			t.Run(path, func(t *testing.T) {
				f := parseGoMod(t, path)
				require.NotNil(t, f.Go)

				assert.GreaterOrEqual(t, semver.Compare("v"+f.Go.Version, wantGo), 0,
					"%s pins go %s, below the repository's go %s", path, f.Go.Version, repo.Go.Version)

				for module, want := range map[string]string{tt.sdk: wantSDK, commonsModule: wantCommons} {
					got := requiredVersion(f, module)
					if got == "" {
						// A tools module that does not need the module at all
						// (the processor's tools do not need its SDK) cannot
						// pin it too low.
						continue
					}
					assert.GreaterOrEqual(t, semver.Compare(got, want), 0,
						"%s pins %s %s, below the repository's %s", path, module, got, want)
				}

				for _, r := range f.Require {
					assert.False(t, strings.HasPrefix(r.Mod.Path, archivedAvroModule),
						"%s requires the archived %s; the SDK brings iskorotkov/avro through conduit-commons", path, r.Mod.Path)
				}
			})
		}

		t.Run(tt.name+"/SDKVersion constant", func(t *testing.T) {
			f := parseGoMod(t, tt.goMod)
			assert.Equal(t, requiredVersion(f, tt.sdk), tt.sdkConst,
				"the exported SDK version constant must equal the version in %s", tt.goMod)
		})
	}
}

// TestNoArchivedAvroInGoSum covers the checksum files: go mod tidy removes
// modules nothing needs, so a hamba/avro line in go.sum means a stale file
// was copied over rather than regenerated.
func TestNoArchivedAvroInGoSum(t *testing.T) {
	for _, path := range []string{connectorGoSum, processorGoSum, connectorToolsGoSum, processorToolsGoSum} {
		data, err := os.ReadFile(filepath.FromSlash(path))
		require.NoError(t, err)
		assert.NotContains(t, string(data), archivedAvroModule, "%s mentions the archived hamba/avro", path)
	}
}
