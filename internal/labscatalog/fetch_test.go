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

package labscatalog

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

// A stand-in for gh in which a tag named main (on an unreviewed commit, sha
// "tag...") and the branch refs/heads/main (sha aaaa...) both exist. The
// compare endpoint answers "identical" for anything compared with the bare name
// main, which is what the tag would produce, and tells the truth for shas: the
// run's commit is not an ancestor of the branch. The fetch script must resolve
// the branch to its sha and compare against that.
const fakeGH = `#!/usr/bin/env bash
args="$*"
case "$args" in
  *"git/ref/heads/main"*) echo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ;;
  *"commits/main"*) echo bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb ;;
  *"compare/"*"...main"*) echo identical ;;
  *"compare/"*"...aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"*) echo diverged ;;
  *"contents/.github/workflows"*) echo entry-rabbitmq.yml ;;
  *"contents/manifest.yaml"*) echo "manifest" ;;
  *"run list"*) echo '[{"databaseId":7,"createdAt":"2026-12-09T00:00:00Z"}]' ;;
  *"actions/runs/7"*) echo '{"id":7,"path":".github/workflows/entry-rabbitmq.yml","event":"workflow_dispatch","head_branch":"main","head_sha":"deadbeefdeadbeefdeadbeefdeadbeefdeadbeef","status":"completed","conclusion":"success","html_url":"https://github.com/ConduitIO/labs-acceptance/actions/runs/7","created_at":"2026-12-09T00:00:00Z","head_repository":{"full_name":"ConduitIO/labs-acceptance"}}' ;;
  *"run download"*) ;;
  *) echo "unexpected gh call: $args" >&2; exit 9 ;;
esac
`

// TestFetchResolvesMainToABranchShaBeforeComparing: a run of a commit that is not
// on the branch must not be reported on_main just because a tag named main exists.
func TestFetchResolvesMainToABranchShaBeforeComparing(t *testing.T) {
	is := is.New(t)
	for _, tool := range []string{"bash", "jq", "shasum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	bin := t.TempDir()
	is.NoErr(os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeGH), 0o755))
	out := t.TempDir()
	cmd := exec.CommandContext(context.Background(), "bash", "../../scripts/labs-acceptance-fetch.sh", out)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fetch failed: %v\n%s", err, b)
	}
	data, err := os.ReadFile(filepath.Join(out, "runs.json"))
	is.NoErr(err)
	var runs []RunInfo
	is.NoErr(json.Unmarshal(data, &runs))
	is.Equal(len(runs), 1)
	is.True(!runs[0].OnMain) // not reachable from the branch, whatever a tag called main says

	// And so the dispatch run does not bind.
	e := entry("rabbitmq")
	b := bundle(e, msha, OutcomePass, 7, t0)
	b.Run = runs[0]
	b.Run.ManifestSHA256 = msha
	b.Run.HTMLURL = "https://github.com/ConduitIO/labs-acceptance/actions/runs/7"
	is.True(len(Bind(e, b.Matrix, b.Run)) > 0)
	is.True(strings.Contains(strings.Join(Bind(e, b.Matrix, b.Run), ";"), "reachable"))
}
