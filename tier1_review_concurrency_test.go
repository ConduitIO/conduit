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
	"os"
	"strings"
	"testing"

	"github.com/conduitio/yaml/v3"
)

// tier1-review is a REQUIRED status context, so a run that is cancelled before
// it posts leaves a head with no verdict and its PR cannot merge. These tests
// pin the concurrency block that decides which runs cancel which.
//
// The bug they guard: the group fell back to the literal `backfill` for every
// event without a PR number, and a `workflow_dispatch` with `pr` set has none.
// Each per-PR dispatch then cancelled every other dispatch and the nightly
// backfill (71 runs ended `cancelled` by 2026-12-06).

type tier1Concurrency struct {
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress string `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
}

func loadTier1Concurrency(t *testing.T) (group, cancel string) {
	t.Helper()
	b, err := os.ReadFile(".github/workflows/tier1-review.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w tier1Concurrency
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	return w.Concurrency.Group, w.Concurrency.CancelInProgress
}

// TestTier1ReviewDispatchForOnePRHasItsOwnConcurrencyGroup: the dispatch input
// must be part of the group, ahead of the `backfill` fallback, or a per-PR
// dispatch shares a group with the all-PRs backfill.
func TestTier1ReviewDispatchForOnePRHasItsOwnConcurrencyGroup(t *testing.T) {
	group, _ := loadTier1Concurrency(t)
	in := strings.Index(group, "inputs.pr")
	fb := strings.Index(group, "'backfill'")
	if fb < 0 {
		t.Fatalf("concurrency group %q has no `'backfill'` fallback for the all-PRs run", group)
	}
	if in < 0 || in > fb {
		t.Errorf("concurrency group %q does not put `inputs.pr` before the `'backfill'` fallback: "+
			"a `workflow_dispatch` for one PR would join the backfill group and cancel it, "+
			"and every other per-PR dispatch, leaving heads with no tier1-review status", group)
	}
}

// TestTier1ReviewBackfillQueuesInsteadOfCancelling: cancel-in-progress must not
// be a bare `true`. The all-PRs backfill (schedule, or dispatch with no `pr`)
// walks every open PR, so cancelling it part-way leaves the PRs it had not
// reached undecided.
func TestTier1ReviewBackfillQueuesInsteadOfCancelling(t *testing.T) {
	_, cancel := loadTier1Concurrency(t)
	if strings.TrimSpace(cancel) == "true" {
		t.Fatal("cancel-in-progress is a bare `true`: a second backfill, or a per-PR run in the " +
			"backfill group, cancels the running backfill part-way through the open PRs")
	}
	for _, want := range []string{"schedule", "workflow_dispatch", "inputs.pr"} {
		if !strings.Contains(cancel, want) {
			t.Errorf("cancel-in-progress %q does not mention %q, so it cannot tell the all-PRs "+
				"backfill (queue) from a per-PR run (cancel the older)", cancel, want)
		}
	}
}
