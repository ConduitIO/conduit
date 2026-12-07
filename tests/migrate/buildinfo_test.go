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

package migrate

import (
	"os"
	"path/filepath"
	"runtime/debug"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/conduitio/conduit/tests/migrate/harness"
	"golang.org/x/mod/modfile"
)

// installGoModBuildInfo makes the in-process runner resolve built-in connector
// versions from go.mod, as a built conduit binary does from its embedded module
// list. A `go test` binary has no dependency list, so without this the
// in-process run reads every built-in connector as "(devel)", the Kafka mirror
// gate (emit.MinKafkaMirrorConnectorVersion) stays closed, and the run emits a
// different pipeline than TestMigrate_CLI against the same goldens (#3658). It
// returns the function that undoes the swap.
func installGoModBuildInfo() (func(), error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	root, err := harness.RepoRoot(wd)
	if err != nil {
		return nil, err
	}
	bi, err := goModBuildInfo(filepath.Join(root, "go.mod"))
	if err != nil {
		return nil, err
	}
	return migrate.SetBuildInfoReaderForTest(func() (*debug.BuildInfo, bool) { return bi, true }), nil
}

// goModBuildInfo returns a BuildInfo whose Deps are go.mod's requirements, with
// replace directives applied the way the toolchain records them.
func goModBuildInfo(path string) (*debug.BuildInfo, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := modfile.Parse(path, b, nil)
	if err != nil {
		return nil, cerrors.Errorf("parse %s: %w", path, err)
	}
	bi := &debug.BuildInfo{}
	for _, r := range f.Require {
		dep := &debug.Module{Path: r.Mod.Path, Version: r.Mod.Version}
		for _, rp := range f.Replace {
			if rp.Old.Path == r.Mod.Path && (rp.Old.Version == "" || rp.Old.Version == r.Mod.Version) {
				dep.Replace = &debug.Module{Path: rp.New.Path, Version: rp.New.Version}
			}
		}
		bi.Deps = append(bi.Deps, dep)
	}
	return bi, nil
}
