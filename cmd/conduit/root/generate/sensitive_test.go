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

package generate

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	gen "github.com/conduitio/conduit/cmd/conduit/internal/generate"
	"github.com/conduitio/conduit/cmd/conduit/internal/generate/provider"
	"github.com/conduitio/conduit/pkg/conduit/exitcode"
	"github.com/conduitio/ecdysis"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

// A request to mask or remove data exits 2 with a stable code in the --json
// envelope, calls no provider and writes no file. Before the guard this exited
// 0 and wrote a pipeline that still carried the field.
func TestGenerate_SensitiveIntent_JSONEnvelopeAndNoFile(t *testing.T) {
	is := is.New(t)
	isolateEnv(t)
	t.Chdir(t.TempDir())

	fake := &fakeProvider{reply: validPipeline}
	c := &Command{
		newProvider: func(string, string, func(string) string) (provider.Provider, error) {
			return fake, nil
		},
		probe: func(string) bool { return false },
	}
	e := ecdysis.New(ecdysis.WithDecorators(cecdysis.CommandWithResultDecorator{}))
	cmd := e.MustBuildCobraCommand(c)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	outPath := filepath.Join(t.TempDir(), "out.yaml")
	cmd.SetArgs([]string{
		"read from postgres and write to kafka, removing the ssn field",
		"--provider", provider.NameAnthropic, "--out", outPath, "--json",
	})
	_, err := cmd.ExecuteC()

	is.True(err != nil)
	is.Equal(exitcode.ExitCode(err), exitcode.Validation)
	is.Equal(len(fake.seen), 0)
	_, statErr := os.Stat(outPath)
	is.True(os.IsNotExist(statErr))

	var env struct {
		OK    bool `json:"ok"`
		Error struct {
			Code       string `json:"code"`
			Suggestion string `json:"suggestion"`
		} `json:"error"`
	}
	is.NoErr(json.Unmarshal(out.Bytes(), &env))
	is.True(!env.OK)
	is.Equal(env.Error.Code, gen.CodeSensitiveIntentUnsupported.String())
	is.True(env.Error.Suggestion != "")
}
