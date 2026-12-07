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
	"context"
	"os"
	"path/filepath"
	"strings"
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

// runJSON runs the real cobra command with --json and a fake provider.
func runJSON(t *testing.T, prompt, reply string) (string, *fakeProvider, error) {
	t.Helper()
	isolateEnv(t)
	t.Chdir(t.TempDir())
	fake := &fakeProvider{reply: reply}
	c := &Command{
		newProvider: func(string, string, func(string) string) (provider.Provider, error) { return fake, nil },
		probe:       func(string) bool { return false },
	}
	e := ecdysis.New(ecdysis.WithDecorators(cecdysis.CommandWithResultDecorator{}))
	cmd := e.MustBuildCobraCommand(c)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{prompt, "--provider", provider.NameAnthropic, "--out", filepath.Join(t.TempDir(), "out.yaml"), "--json"})
	_, err := cmd.ExecuteC()
	return out.String(), fake, err
}

// A chunk of only dropped characters (a lone apostrophe) used to panic in the
// normaliser, so --json callers got a stack trace instead of an envelope.
func TestGenerate_LoneApostropheReturnsACodedJSONError(t *testing.T) {
	for _, prompt := range []string{
		"read from postgres ' to kafka",
		"read from postgres and write to kafka ' mask",
		"read from postgres \u200b to kafka",
	} {
		is := is.New(t)
		out, fake, err := runJSON(t, prompt, validPostgresToKafkaPipeline)
		if strings.Contains(prompt, "mask") {
			is.True(err != nil)
			var env struct {
				OK    bool `json:"ok"`
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			is.NoErr(json.Unmarshal([]byte(out), &env))
			is.True(!env.OK)
			is.Equal(env.Error.Code, gen.CodeSensitiveIntentUnsupported.String())
			is.Equal(len(fake.seen), 0)
			continue
		}
		// The stray character is harmless: the prompt is a plain request.
		is.NoErr(err)
		is.Equal(len(fake.seen), 1)
	}
}

// Every successful run says what happened to the records, in the --json
// result and in the text output.
func TestGenerate_SuccessStatesRecordsAreUnchanged(t *testing.T) {
	is := is.New(t)
	out, _, err := runJSON(t, "read from postgres and write to kafka", validPostgresToKafkaPipeline)
	is.NoErr(err)
	var env struct {
		Result struct {
			RecordsUnchanged *bool  `json:"recordsUnchanged"`
			Notice           string `json:"notice"`
		} `json:"result"`
	}
	is.NoErr(json.Unmarshal([]byte(out), &env))
	is.True(env.Result.RecordsUnchanged != nil && *env.Result.RecordsUnchanged)
	is.True(strings.Contains(env.Result.Notice, "Every record is copied unchanged"))
	is.True(strings.Contains(env.Result.Notice, "No masking, filtering or transformation was applied"))

	cmd, _ := newTestCommand(t, "read from postgres and write to kafka", Flags{Out: filepath.Join(t.TempDir(), "o.yaml"), MaxRetries: 1}, validPostgresToKafkaPipeline)
	outcome, err := cmd.ExecuteWithResult(context.Background())
	is.NoErr(err)
	text := cmd.Render(outcome)
	is.True(strings.Contains(text, "Every record is copied unchanged"))
}

// recordNotice never claims "unchanged" for a pipeline the backstop cannot vouch for.
func TestRecordNotice_NeverClaimsUnchangedWhenUnverifiable(t *testing.T) {
	is := is.New(t)
	unchanged, notice := recordNotice(nil, []string{"the connector setting builtin:log sdk.record.format"})
	is.True(!unchanged)
	is.True(!strings.Contains(notice, "copied unchanged"))
	is.True(strings.Contains(notice, "could not confirm"))

	unchanged, notice = recordNotice(nil, nil)
	is.True(unchanged)
	is.True(strings.Contains(notice, "Every record is copied unchanged"))
}
