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
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/generate/provider"
	"github.com/conduitio/ecdysis"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

// runSensitive runs the real cobra command with --json on a request that
// mentions a sensitive noun, answered with a pipeline that has no processor.
func runSensitive(t *testing.T, args ...string) (string, error) {
	t.Helper()
	isolateEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv(provider.EnvAnthropicKey, "sk-ant")

	c := &Command{
		newProvider: func(string, string, func(string) string) (provider.Provider, error) {
			return &fakeProvider{reply: sensitiveBase}, nil
		},
		probe: func(string) bool { return false },
	}
	e := ecdysis.New(ecdysis.WithDecorators(cecdysis.CommandWithResultDecorator{}))
	cmd := e.MustBuildCobraCommand(c)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{
		"copy postgres users to s3 including emails",
		"--out", filepath.Join(t.TempDir(), "users.yaml"),
		"--json",
	}, args...))
	_, err := cmd.ExecuteC()
	return out.String(), err
}

// With --json the refusal is a machine-readable envelope: the stable code, the
// config path, and a suggestion that names both ways out.
func TestSensitiveNoun_JSONError(t *testing.T) {
	is := is.New(t)

	out, err := runSensitive(t)

	is.True(err != nil)
	var env struct {
		OK    bool `json:"ok"`
		Error struct {
			Code       string `json:"code"`
			Message    string `json:"message"`
			ConfigPath string `json:"configPath"`
			Suggestion string `json:"suggestion"`
		} `json:"error"`
	}
	is.NoErr(json.Unmarshal([]byte(out), &env))
	is.True(!env.OK)
	is.Equal(env.Error.Code, "generate.sensitive_intent_unverified")
	is.Equal(env.Error.ConfigPath, "/pipelines/0/processors")
	is.True(strings.Contains(env.Error.Message, "email"))
	is.True(strings.Contains(env.Error.Suggestion, "field.exclude"))
	is.True(strings.Contains(env.Error.Suggestion, "--allow-sensitive-passthrough"))
}

// With the opt-in, --json reports the passthrough in the intent block.
func TestSensitiveNoun_JSONPassthrough(t *testing.T) {
	is := is.New(t)

	out, err := runSensitive(t, "--allow-sensitive-passthrough")

	is.NoErr(err)
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			Intent struct {
				SensitiveRequest     bool     `json:"sensitiveRequest"`
				SensitiveNouns       []string `json:"sensitiveNouns"`
				SensitivePassthrough bool     `json:"sensitivePassthrough"`
			} `json:"intent"`
		} `json:"result"`
	}
	is.NoErr(json.Unmarshal([]byte(out), &env))
	is.True(env.OK)
	is.True(env.Result.Intent.SensitiveRequest)
	is.Equal(env.Result.Intent.SensitiveNouns, []string{"email"})
	is.True(env.Result.Intent.SensitivePassthrough)
}
