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
// sets for a pull request opened by the GitHub App conduit-catalog-bot that carries the label
// delist-bot, and then each drop still needs a new de-listing record. It fails
// closed: an unreadable base fails the test, except a base without the file.
// Locally set LABSCATALOG_BASE=origin/main when not on a merge commit.
func TestListingRatchetAgainstBase(t *testing.T) {
	skipUnlessPullRequest(t)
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

// delistAllowedFiles are the only paths the bot's pull request may change.
var delistAllowedFiles = map[string]bool{
	"docs/catalog/labs-acceptance.json": true,
	"docs/catalog/labs-acceptance.md":   true,
}

// delistDiffProblems returns the files a bot PR may not touch.
func delistDiffProblems(files []string) []string {
	var p []string
	for _, f := range files {
		if f != "" && !delistAllowedFiles[f] {
			p = append(p, f)
		}
	}
	return p
}

// listingChangeProblems is the PR-time rule for the generated listing: its JSON
// changes only in a pull request from the bot (the branch bot/labs-acceptance,
// authored by conduit-catalog-bot[bot]). A human pull request that edits it, to mark a
// failing connector listed with a matching conformance block or for any other
// reason, fails the required test job. The page may change alone: it must equal
// what the JSON renders to, which TestCommittedListingIsConsistent checks.
func listingChangeProblems(baseJSON, headJSON []byte, botPR bool) []string {
	if bytes.Equal(baseJSON, headJSON) || botPR {
		return nil
	}
	return []string{"docs/catalog/labs-acceptance.json changed in a pull request that is not the bot's (bot/labs-acceptance, authored by conduit-catalog-bot[bot]); the listing is generated from bound runs and only the nightly may change it"}
}

// TestListingJSONChangesComeFromTheBot runs in the required test job.
func TestListingJSONChangesComeFromTheBot(t *testing.T) {
	skipUnlessPullRequest(t)
	ref := os.Getenv("LABSCATALOG_BASE")
	if ref == "" {
		ref = "HEAD^1"
	}
	base, err := baseFile("../..", ref, "docs/catalog/labs-acceptance.json")
	if cerrors.Is(err, errNoBaseRegister) {
		t.Log("the base commit has no listing yet; nothing to compare")
		return
	}
	if err != nil {
		t.Fatalf("cannot read the base listing (set LABSCATALOG_BASE=origin/main when not on a merge commit): %v", err)
	}
	head, err := os.ReadFile("../../docs/catalog/labs-acceptance.json")
	if err != nil {
		t.Fatal(err)
	}
	if p := listingChangeProblems(base, head, os.Getenv("LABSCATALOG_BOT_PR") == "true"); len(p) > 0 {
		t.Fatal(p)
	}
}

// The reviewer's attack, PR side: a hand-written pull request marks a failing
// connector listed with a matching conformance block. It passes Verify and the
// ratchet (the count only rises), so only this rule stops it.
func TestHandWrittenListedRowFailsThePRRule(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	base := publish(window(nil, t0, nil, e, sched(OutcomeFail, 0)))
	hand := base
	hand.Connectors = []Connector{base.Connectors[0]}
	c := &hand.Connectors[0]
	c.Listed, c.Outcome = true, OutcomePass
	c.Observations = []Observation{{RunURL: "https://github.com/ConduitIO/labs-acceptance/actions/runs/1", RanAt: "2026-12-01T00:00:00Z", Outcome: OutcomePass, Event: "schedule"}}
	c.NonPassStreak = 0
	c.Conformance = &Conformance{Suite: "v1", SuiteRevision: "sdk@v0.14.1", Commit: e.Commit, CheckedAt: "2026-12-01T00:00:00Z", RunURL: c.Observations[0].RunURL}
	hand.Listed, hand.Counts = 1, map[string]int{OutcomePass: 1}
	is.Equal(Verify(hand, nil), []string(nil))          // consistent
	is.Equal(Ratchet(base, hand, false), []string(nil)) // the count rose: the ratchet is silent
	bj, _ := MarshalListing(base)
	hj, _ := MarshalListing(hand)
	is.True(len(listingChangeProblems(bj, hj, false)) > 0)
	is.Equal(listingChangeProblems(bj, hj, true), []string(nil))  // the bot may
	is.Equal(listingChangeProblems(bj, bj, false), []string(nil)) // no change, no problem
}

// TestBotPRTouchesOnlyTheListing: the bot's pull request changes the two
// generated files and nothing else. Anyone with write access can push onto the
// bot's branch, so a push that adds code, a workflow or a register edit makes
// the pull request fail the test job.
func TestBotPRTouchesOnlyTheListing(t *testing.T) {
	if os.Getenv("LABSCATALOG_BOT_PR") != "true" {
		t.Skip("not the bot's pull request")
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
		t.Fatalf("a bot pull request may change only the generated listing files, but also changes: %v", p)
	}
}

func TestBotPRDiffProblems(t *testing.T) {
	is := is.New(t)
	is.Equal(delistDiffProblems([]string{"docs/catalog/labs-acceptance.json", "docs/catalog/labs-acceptance.md"}), []string(nil))
	is.Equal(delistDiffProblems(nil), []string(nil))
	for _, extra := range []string{".github/workflows/test.yml", "catalog/integrity-gaps.yaml", "internal/labscatalog/publish.go", "docs/catalog/other.md", "docs/catalog/labs-acceptance.json/../../../x"} {
		is.True(len(delistDiffProblems([]string{"docs/catalog/labs-acceptance.json", extra})) > 0)
	}
}

// notPullRequest reports whether the tests that compare the listing with the base
// commit must be skipped, and why. They guard a pull request against its base. On
// a push to main the same comparison is the merge of an already-checked bot or
// human PR against the commit before it, where the bot flags (set only for a PR
// event) are false, so every merged bot PR would turn main red. Outside Actions
// (no GITHUB_EVENT_NAME) they run, as `go test` locally should.
func notPullRequest(event string) (bool, string) {
	if event == "" || event == "pull_request" {
		return false, ""
	}
	return true, "event " + event + " is not a pull_request: the listing is compared with its base only in a pull request, where the bot flags apply; the merge was checked when it was a PR"
}

func skipUnlessPullRequest(t *testing.T) {
	t.Helper()
	if skip, why := notPullRequest(os.Getenv("GITHUB_EVENT_NAME")); skip {
		t.Skip(why)
	}
}

func TestListingComparisonRunsOnlyInPullRequests(t *testing.T) {
	is := is.New(t)
	for _, ev := range []string{"push", "schedule", "workflow_dispatch", "merge_group"} {
		skip, why := notPullRequest(ev)
		is.True(skip)
		is.True(why != "")
	}
	for _, ev := range []string{"pull_request", ""} {
		skip, _ := notPullRequest(ev)
		is.True(!skip)
	}
}
