// Copyright © 2025 Meroxa, Inc.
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
	"bytes"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/testutils"
	"github.com/conduitio/conduit/pkg/conduit"
	"github.com/conduitio/ecdysis"
	json "github.com/goccy/go-json"
	"github.com/matryer/is"
)

// runVersion runs `conduit version` with args, built with the decorator
// cmd/conduit/cli.Run wires for cecdysis.CommandWithResult.
func runVersion(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	e := ecdysis.New(ecdysis.WithDecorators(cecdysis.CommandWithResultDecorator{}))
	cmd := e.MustBuildCobraCommand(&VersionCommand{})
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.Execute()
	return out.String(), err
}

func TestVersionCommandExecute(t *testing.T) {
	is := is.New(t)

	out, err := runVersion(t)
	is.NoErr(err)

	// Unchanged from before --json: "<version> <os>/<arch>" and a newline.
	is.Equal(out, fmt.Sprintf("(devel) %s/%s\n", runtime.GOOS, runtime.GOARCH))
}

// TestVersionCommandJSON: `conduit version --json` is accepted (before this it
// failed with "unknown flag: --json") and emits the shared envelope.
func TestVersionCommandJSON(t *testing.T) {
	is := is.New(t)

	out, err := runVersion(t, "--json")
	is.NoErr(err)
	is.NoErr(testutils.ValidateEnvelope([]byte(out)))

	var got struct {
		Command string `json:"command"`
		OK      bool   `json:"ok"`
		Result  struct {
			Version string `json:"version"`
			OS      string `json:"os"`
			Arch    string `json:"arch"`
		} `json:"result"`
	}
	is.NoErr(json.Unmarshal([]byte(out), &got))
	is.Equal(got.Command, "version")
	is.True(got.OK)
	is.Equal(got.Result.Version, conduit.Version(false))
	is.Equal(got.Result.OS, runtime.GOOS)
	is.Equal(got.Result.Arch, runtime.GOARCH)

	// The text output is the JSON's three fields joined, so they cannot drift.
	text, err := runVersion(t)
	is.NoErr(err)
	is.Equal(strings.TrimSpace(text), fmt.Sprintf("%s %s/%s", got.Result.Version, got.Result.OS, got.Result.Arch))
}
