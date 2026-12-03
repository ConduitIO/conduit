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

package doctor_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/testutils"
	"github.com/conduitio/conduit/cmd/conduit/root/doctor/doctorcheck"
	json "github.com/goccy/go-json"
	"github.com/matryer/is"
)

// classicEngineFinding runs doctor with --json and returns the
// engine.classic_deprecated finding (nil if the check did not run), the raw
// output and the process exit code.
func classicEngineFinding(t *testing.T, args []string) (finding map[string]any, out string, code int) {
	t.Helper()
	is := is.New(t)
	t.Setenv("CONDUIT_PREVIEW_PIPELINE_ARCH_V2", "")
	t.Setenv("CONDUIT_CONFIG_PATH", "")
	args = append(args, "--json")
	out, leaf, err := runDoctor(t, args...)
	is.NoErr(err)
	is.NoErr(testutils.ValidateEnvelope([]byte(out)))
	code, _ = cecdysis.ResultExitCode(leaf)

	var got cecdysis.Result
	is.NoErr(json.Unmarshal([]byte(out), &got))
	result, _ := got.Result.(map[string]any)
	checks, _ := result["checks"].([]any)
	for _, c := range checks {
		f, _ := c.(map[string]any)
		if f["name"] == doctorcheck.NameEngineClassicDeprecated {
			finding = f
		}
	}
	return finding, out, code
}

func TestDoctor_ClassicEngineDeprecated(t *testing.T) {
	t.Run("default warns with the code and never fails doctor", func(t *testing.T) {
		is := is.New(t)
		args, _ := tempConfigArgs(t)
		f, _, code := classicEngineFinding(t, args)
		is.True(f != nil)
		is.Equal(f["status"], "warn")
		is.Equal(f["code"], "conduit.classic_engine_deprecated")
		is.Equal(f["configPath"], "preview.pipeline-arch-v2")
		msg, _ := f["message"].(string)
		is.True(strings.Contains(msg, "arch-v2 becomes the default in v0.24"))
		is.True(strings.Contains(msg, "removed in v0.25"))
		is.True(strings.Contains(msg, "source=default"))
		is.True(strings.Contains(msg, "docs/operations/classic-engine-deprecated.md"))
		is.True(f["suggestion"] != "")
		is.Equal(code, 0)
	})
	t.Run("explicit false in the config file is reported as explicit", func(t *testing.T) {
		is := is.New(t)
		args, dir := tempConfigArgs(t)
		is.NoErr(os.WriteFile(filepath.Join(dir, "conduit.yaml"), []byte("preview:\n  pipeline-arch-v2: false\n"), 0o600))
		f, _, code := classicEngineFinding(t, args)
		is.True(f != nil)
		is.Equal(f["status"], "warn")
		msg, _ := f["message"].(string)
		is.True(strings.Contains(msg, "source=explicit"))
		is.Equal(code, 0)
	})
	t.Run("arch-v2 never reports it", func(t *testing.T) {
		is := is.New(t)
		args, _ := tempConfigArgs(t)
		args = append(args, "--preview.pipeline-arch-v2")
		f, out, _ := classicEngineFinding(t, args)
		is.True(f == nil)
		is.True(!strings.Contains(out, "classic_engine_deprecated"))
	})
}
