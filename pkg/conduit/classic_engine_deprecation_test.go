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

package conduit

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

// startRuntimeLogs builds a runtime (which selects the lifecycle engine) and
// returns what it logged at warn level and above.
func startRuntimeLogs(t *testing.T, cfg Config) string {
	t.Helper()
	var buf bytes.Buffer
	r, err := NewRuntime(cfg, WithLogger(log.New(zerolog.New(&buf).Level(zerolog.WarnLevel))))
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = r.DB.Close() })
	return buf.String()
}

func classicEngineConfig(t *testing.T) Config {
	t.Helper()
	cfg := newMetricsRuntimeConfig(t)
	cfg.API.Enabled = false
	cfg.ConduitCfg.Path = filepath.Join(t.TempDir(), "conduit.yaml")
	t.Setenv(archV2EnvName, "")
	t.Setenv("CONDUIT_CONFIG_PATH", "")
	return cfg
}

// Classic by default: one warning with the registered code and
// source=default, naming the schedule and the runbook. Engine selection is
// not touched.
func TestClassicEngineWarning_Default(t *testing.T) {
	is := is.New(t)
	logged := startRuntimeLogs(t, classicEngineConfig(t))

	is.Equal(strings.Count(logged, `"code":"conduit.classic_engine_deprecated"`), 1)
	is.True(strings.Contains(logged, `"source":"default"`))
	is.True(strings.Contains(logged, `"engine":"classic"`))
	is.True(strings.Contains(logged, `"flip_version":"v0.24"`))
	is.True(strings.Contains(logged, `"removal_version":"v0.25"`))
	is.True(strings.Contains(logged, `"flag_removal_version":"v0.26"`))
	is.True(strings.Contains(logged, ClassicEngineDoc))
	is.True(strings.Contains(logged, "--preview.pipeline-arch-v2"))
	// The suggestion promises only what ships: doctor does not list the differences.
	is.True(!strings.Contains(ClassicEngineSuggestion, "doctor"))
	is.True(strings.Contains(ClassicEngineSuggestion, ClassicEngineDoc))
	_, registered := conduiterr.LookupCode("conduit.classic_engine_deprecated")
	is.True(registered)
}

// Classic selected on purpose (config file, environment): source=explicit.
func TestClassicEngineWarning_Explicit(t *testing.T) {
	t.Run("config file", func(t *testing.T) {
		is := is.New(t)
		cfg := classicEngineConfig(t)
		is.NoErr(os.WriteFile(cfg.ConduitCfg.Path, []byte("preview:\n  pipeline-arch-v2: false\n"), 0o600))
		logged := startRuntimeLogs(t, cfg)

		is.Equal(strings.Count(logged, `"code":"conduit.classic_engine_deprecated"`), 1)
		is.True(strings.Contains(logged, `"source":"explicit"`))
	})
	t.Run("environment", func(t *testing.T) {
		is := is.New(t)
		cfg := classicEngineConfig(t)
		t.Setenv(archV2EnvName, "false")
		logged := startRuntimeLogs(t, cfg)

		is.Equal(strings.Count(logged, `"code":"conduit.classic_engine_deprecated"`), 1)
		is.True(strings.Contains(logged, `"source":"explicit"`))
	})
}

// The warning is the classic engine's: arch-v2 must never log it, however it
// was selected.
func TestClassicEngineWarning_NeverOnArchV2(t *testing.T) {
	is := is.New(t)
	cfg := classicEngineConfig(t)
	cfg.Preview.PipelineArchV2 = true
	logged := startRuntimeLogs(t, cfg)

	is.True(!strings.Contains(logged, "classic_engine_deprecated"))
	is.True(!strings.Contains(logged, "classic pipeline engine"))
}

func TestClassicEngineSource(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	noEnv := func(string) (string, bool) { return "", false }

	tests := []struct {
		name string
		path string
		env  func(string) (string, bool)
		args []string
		want string
	}{
		{"nothing set", filepath.Join(dir, "missing.yaml"), noEnv, nil, "default"},
		{"flag", "", noEnv, []string{"run", "--preview.pipeline-arch-v2=false"}, "explicit"},
		{"flag, separate value", "", noEnv, []string{"--preview.pipeline-arch-v2", "false"}, "explicit"},
		{"sibling flag only", "", noEnv, []string{"--preview.pipeline-arch-v2-disable-metrics"}, "default"},
		{"flag after --", "", noEnv, []string{"--", "--preview.pipeline-arch-v2"}, "default"},
		{"env", "", func(k string) (string, bool) { return "false", k == archV2EnvName }, nil, "explicit"},
		{"config file key", write("a.yaml", "preview:\n  pipeline-arch-v2: false\n"), noEnv, nil, "explicit"},
		{"config file other preview key", write("b.yaml", "preview:\n  pipeline-arch-v2-disable-metrics: true\n"), noEnv, nil, "default"},
		{"config file unrelated", write("c.yaml", "log:\n  level: debug\n"), noEnv, nil, "default"},
		{"config file unparsable", write("d.yaml", "preview: [\n"), noEnv, nil, "default"},
		{
			"CONDUIT_CONFIG_PATH wins", filepath.Join(dir, "missing.yaml"),
			func(k string) (string, bool) {
				return write("e.yaml", "preview:\n  pipeline-arch-v2: false\n"), k == "CONDUIT_CONFIG_PATH"
			},
			nil, "explicit",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			is.Equal(classicEngineSource(tc.path, tc.env, tc.args), tc.want)
		})
	}
}
