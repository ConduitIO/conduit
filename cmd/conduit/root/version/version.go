// Copyright © 2024 Meroxa, Inc.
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

package version

import (
	"context"
	"fmt"
	"runtime"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/pkg/conduit"
	"github.com/conduitio/ecdysis"
)

var (
	_ cecdysis.CommandWithResult = (*VersionCommand)(nil)
	_ ecdysis.CommandWithDocs    = (*VersionCommand)(nil)
)

// VersionCommand prints the Conduit version. With --json it emits the shared
// Result envelope, command "version".
type VersionCommand struct{}

func (c *VersionCommand) Usage() string { return "version" }

// ResultCommand is the envelope's "command" discriminator.
func (c *VersionCommand) ResultCommand() string { return "version" }

// versionResult is the --json envelope's "result" payload. Version is the
// build's version (conduit.Version(false)); OS and Arch are the platform the
// binary was built for, the same two values the text output appends.
type versionResult struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
}

func (c *VersionCommand) ExecuteWithResult(_ context.Context) (cecdysis.Outcome, error) {
	return cecdysis.Outcome{
		OK: true,
		Result: versionResult{
			Version: conduit.Version(false),
			OS:      runtime.GOOS,
			Arch:    runtime.GOARCH,
		},
	}, nil
}

// Render prints "<version> <os>/<arch>", exactly what `conduit version` printed
// before it had --json.
func (c *VersionCommand) Render(outcome cecdysis.Outcome) string {
	res, ok := outcome.Result.(versionResult)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%s %s/%s\n", res.Version, res.OS, res.Arch)
}

func (c *VersionCommand) Docs() ecdysis.Docs {
	return ecdysis.Docs{
		Short: "Show the current version of Conduit.",
	}
}
