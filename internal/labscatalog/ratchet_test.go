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
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/matryer/is"
)

// TestListingRatchetAgainstBase is the PR-time gate, run in the required test
// job: the committed listing may not unlist a connector that the base commit
// lists, unless the de-listing automation wrote it. A hand edit that unlists a
// connector and re-renders the page passes every consistency check, so the
// ratchet is the only thing that stops it.
//
// The drop is allowed only when LABSCATALOG_ALLOW_DELIST=true, which test.yml
// sets for a pull request opened by github-actions[bot] that carries the label
// delist-bot, and then each drop still needs a new de-listing record. It fails
// closed: an unreadable base fails the test, except a base without the file.
// Locally set LABSCATALOG_BASE=origin/main when not on a merge commit.
func TestListingRatchetAgainstBase(t *testing.T) {
	ref := os.Getenv("LABSCATALOG_BASE")
	if ref == "" {
		ref = "HEAD^1"
	}
	data, err := baseFile("../..", ref, "docs/catalog/labs-acceptance.json")
	if cerrors.Is(err, errNoBaseRegister) {
		t.Log("the base commit has no listing yet; nothing to compare")
		return
	}
	if err != nil {
		t.Fatalf("cannot read the base listing (set LABSCATALOG_BASE=origin/main when not on a merge commit): %v", err)
	}
	base, err := DecodeListing(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("base listing does not decode: %v", err)
	}
	f, err := os.Open("../../docs/catalog/labs-acceptance.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	head, err := DecodeListing(f)
	if err != nil {
		t.Fatal(err)
	}
	if p := Ratchet(base, head, os.Getenv("LABSCATALOG_ALLOW_DELIST") == "true"); len(p) > 0 {
		t.Fatalf("the listing drops connectors without being the de-listing automation's change: %v", p)
	}
}

// TestHandUnlistingFailsTheRatchet: unlisting a connector by editing the JSON,
// even with the page re-rendered and every consistency check green, fails the
// ratchet, and a de-listing record alone does not help without the bot's flag.
func TestHandUnlistingFailsTheRatchet(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	base := one(t, nil, t0, e, OutcomePass, 1, nil)
	is.True(base.Connectors[0].Listed)

	hand := base
	hand.Connectors = []Connector{base.Connectors[0]}
	hand.Connectors[0].Listed, hand.Connectors[0].Conformance, hand.Listed = false, nil, 0
	hand.Connectors[0].Outcome = OutcomeFail
	hand.Counts = map[string]int{OutcomeFail: 1}
	is.Equal(Verify(hand, nil), []string(nil)) // consistent, as a careful hand edit would be
	is.True(len(Ratchet(base, hand, false)) > 0)
	hand.Delisted = append(append([]DelistRecord(nil), base.Delisted...), DelistRecord{Connector: e.Repo, At: "2026-12-10T00:00:00Z", Reason: DelistRegressed})
	is.True(len(Ratchet(base, hand, false)) > 0) // a record without the bot's flag still fails
	is.Equal(Ratchet(base, hand, true), []string(nil))
}

// Three nights are counted from the runs themselves, not from stored state and
// not from merged pull requests: the pull job fetches the last runs of each entry
// and publish rebuilds the observations from the ones that bind.
func TestNightsCountFromRunsNotFromMerges(t *testing.T) {
	is := is.New(t)
	e := entry("neo4j")
	committed := one(t, nil, t0, e, OutcomePass, 1, nil) // main: night 1, listed; no bot PR merged since
	is.True(committed.Connectors[0].Listed)

	runs := func(outcomes ...string) Input {
		in := input(&committed, t0.Add(100*time.Hour), nil, nil, e)
		in.Earlier = map[string][]RunBundle{}
		for i, o := range outcomes {
			b := bundle(e, msha, o, int64(10+i), t0.Add(time.Duration(i+1)*24*time.Hour))
			if i == len(outcomes)-1 {
				in.Bundles = map[string]RunBundle{e.Repo: b}
			} else {
				in.Earlier[e.Repo] = append(in.Earlier[e.Repo], b)
			}
		}
		return in
	}
	l, _ := Publish(runs(OutcomeFail, OutcomeFail)) // two non-pass nights
	is.True(l.Connectors[0].Listed)
	is.Equal(l.Connectors[0].NonPassStreak, 2)
	l, _ = Publish(runs(OutcomeFail, OutcomeFail, OutcomeFail)) // the third
	is.True(!l.Connectors[0].Listed)
	is.Equal(l.Delisted[len(l.Delisted)-1].Reason, DelistRegressed)
	is.Equal(len(l.Connectors[0].Observations), 4)
	// A pass in the middle resets it, whatever order the runs were fetched in.
	in := runs(OutcomeFail, OutcomePass, OutcomeFail)
	in.Earlier[e.Repo][0], in.Earlier[e.Repo][1] = in.Earlier[e.Repo][1], in.Earlier[e.Repo][0]
	l, _ = Publish(in)
	is.True(l.Connectors[0].Listed)
	is.Equal(l.Connectors[0].NonPassStreak, 1)
	is.Equal(l.Connectors[0].Outcome, OutcomeFail) // the newest run is the evidence shown
}

// An integrity row de-lists on the next publish whether or not any earlier bot
// pull request was merged: it reads the register on main and the runs, nothing else.
func TestIntegrityDelistsWithoutAMerge(t *testing.T) {
	is := is.New(t)
	e := entry("snowflake")
	committed := one(t, nil, t0, e, OutcomePass, 1, nil)
	reg := Register{{Connector: e.Repo, ID: "snowflake-sd-1", Class: ClassLoss, Source: "a", Summary: "b", Status: StatusOpen}}
	l := one(t, &committed, t0.Add(48*time.Hour), e, OutcomePass, 3, reg)
	is.True(!l.Connectors[0].Listed)
	is.Equal(l.Connectors[0].Outcome, OutcomeIntegrity)
	is.Equal(l.Delisted[len(l.Delisted)-1].Reason, DelistIntegrity)
}

// A previous listing that lies (listed, a clean streak of passes, a conformance
// block for a run that never happened) cannot keep a connector listed against
// the runs, cannot hide a gap, and cannot list one that is not passing: listing
// status is recomputed from bound runs and the register each night.
func TestForgedPreviousListingCannotListOrBlock(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	forged := one(t, nil, t0, e, OutcomePass, 1, nil)
	c := &forged.Connectors[0]
	for i := 0; i < 8; i++ { // a long fabricated streak of passes
		c.Observations = append(c.Observations, Observation{RunURL: "https://github.com/ConduitIO/labs-acceptance/actions/runs/" + strings.Repeat("9", i+1), RanAt: "2026-12-0" + string(rune('1'+i%8)) + "T00:00:00Z", Outcome: OutcomePass})
	}

	// Three real non-pass runs de-list it despite the fabricated passes before them.
	in := input(&forged, t0.Add(100*time.Hour), nil, nil, e)
	in.Earlier = map[string][]RunBundle{e.Repo: {
		bundle(e, msha, OutcomeFail, 20, t0.Add(48*time.Hour)),
		bundle(e, msha, OutcomeFail, 21, t0.Add(72*time.Hour)),
	}}
	in.Bundles = map[string]RunBundle{e.Repo: bundle(e, msha, OutcomeFail, 22, t0.Add(96*time.Hour))}
	l, _ := Publish(in)
	is.True(!l.Connectors[0].Listed)

	// An open integrity row de-lists it whatever the previous listing claims.
	reg := Register{{Connector: e.Repo, ID: "x-1", Class: ClassLoss, Source: "a", Summary: "b", Status: StatusOpen}}
	l2 := one(t, &forged, t0.Add(100*time.Hour), e, OutcomePass, 30, reg)
	is.True(!l2.Connectors[0].Listed)

	// A forged listed=true for a connector that was never listed does not list it when its run does not pass.
	never := one(t, nil, t0, e, OutcomeFail, 1, nil)
	never.Connectors[0].Listed, never.Listed = true, 1
	l3 := one(t, &never, t0.Add(100*time.Hour), e, OutcomeFail, 31, nil)
	is.True(l3.Connectors[0].Conformance == nil)
	is.Equal(Verify(l3, nil), []string(nil))
}

// delistAllowedFiles are the only paths a de-listing pull request may change.
var delistAllowedFiles = map[string]bool{
	"docs/catalog/labs-acceptance.json": true,
	"docs/catalog/labs-acceptance.md":   true,
}

// delistDiffProblems returns the files a de-listing PR may not touch.
func delistDiffProblems(files []string) []string {
	var p []string
	for _, f := range files {
		if f != "" && !delistAllowedFiles[f] {
			p = append(p, f)
		}
	}
	return p
}

// TestDelistPRTouchesOnlyTheListing: the bot's permission to lower the listed
// count is for a pull request that changes the two generated files and nothing
// else. Anyone with write access can push onto the bot's branch, so a label and
// an author are not enough: a push that adds code, a workflow or a register
// edit to that branch makes the allowance void, and the test job fails.
func TestDelistPRTouchesOnlyTheListing(t *testing.T) {
	if os.Getenv("LABSCATALOG_ALLOW_DELIST") != "true" {
		t.Skip("not a de-listing pull request")
	}
	ref := os.Getenv("LABSCATALOG_BASE")
	if ref == "" {
		ref = "HEAD^1"
	}
	cmd := exec.CommandContext(context.Background(), "git", "diff", "--name-only", ref, "HEAD")
	cmd.Dir = "../.."
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cannot list the files this pull request changes: %v", err)
	}
	if p := delistDiffProblems(strings.Fields(string(out))); len(p) > 0 {
		t.Fatalf("a de-listing pull request may change only the generated listing files, but also changes: %v", p)
	}
}

func TestDelistDiffProblems(t *testing.T) {
	is := is.New(t)
	is.Equal(delistDiffProblems([]string{"docs/catalog/labs-acceptance.json", "docs/catalog/labs-acceptance.md"}), []string(nil))
	is.Equal(delistDiffProblems(nil), []string(nil))
	for _, extra := range []string{".github/workflows/test.yml", "catalog/integrity-gaps.yaml", "internal/labscatalog/publish.go", "docs/catalog/other.md", "docs/catalog/labs-acceptance.json/../../../x"} {
		is.True(len(delistDiffProblems([]string{"docs/catalog/labs-acceptance.json", extra})) > 0)
	}
}
