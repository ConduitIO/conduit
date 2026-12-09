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
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/matryer/is"
)

var (
	t0   = time.Date(2026, 12, 9, 3, 0, 0, 0, time.UTC)
	hexC = strings.Repeat("a", 40)
)

func entry(name string) ManifestEntry {
	return ManifestEntry{Repo: "conduitio-labs/conduit-connector-" + name, Commit: hexC, Suite: "v1", System: "real", Services: "compose"}
}

// bundle builds a matrix and API run description that bind for entry e, with the
// outcome and run id given. Tests then break one property at a time.
func bundle(e ManifestEntry, mSHA, outcome string, id int64, ran time.Time) RunBundle {
	url := fmt.Sprintf("https://github.com/ConduitIO/labs-acceptance/actions/runs/%d", id)
	row := MatrixRow{Repo: e.Repo, Commit: e.Commit, Suite: e.Suite, Outcome: outcome, Reason: "reason"}
	row.Result = &struct {
		RunURL          string `json:"run_url"`
		RanAt           string `json:"ran_at"`
		SDKVersion      string `json:"sdk_version"`
		GoToolchain     string `json:"go_toolchain"`
		AcceptanceSuite struct {
			Level    string `json:"level"`
			Revision string `json:"revision"`
		} `json:"acceptance_suite"`
	}{RunURL: url, RanAt: ran.UTC().Format(time.RFC3339), SDKVersion: "v0.14.1", GoToolchain: "go1.26.11"}
	row.Result.AcceptanceSuite.Level, row.Result.AcceptanceSuite.Revision = "v1", "sdk@v0.14.1"
	m := MatrixFile{
		SchemaVersion: 1, ManifestSHA256: mSHA, RunURL: url, Entry: e.Repo,
		PublishBlockers: []string{
			"integrity gate (catalog/integrity-gaps.yaml) is not implemented; a pass is evidence of a run, not of safety",
			"run-to-entry binding is not verified by a consumer yet; results are not proven to come from the run dedicated to this connector",
		},
		Entries: []MatrixRow{row},
	}
	r := RunInfo{
		ID: id, Path: ".github/workflows/entry-" + e.Name() + ".yml", Event: "schedule", HeadBranch: "main", HeadSHA: hexC,
		Status: "completed", Conclusion: "success", HTMLURL: url, CreatedAt: ran, ManifestSHA256: mSHA, OnMain: true,
	}
	r.HeadRepository.FullName = "ConduitIO/labs-acceptance"
	return RunBundle{Matrix: m, Run: r}
}

func input(prev *Listing, now time.Time, bundles map[string]RunBundle, reg Register, entries ...ManifestEntry) Input {
	return Input{Manifest: entries, ManifestBytes: []byte("manifest"), Bundles: bundles, Register: reg, Prev: prev, Now: now}
}

var msha = ManifestSHA([]byte("manifest"))

func one(t *testing.T, prev *Listing, now time.Time, e ManifestEntry, outcome string, id int64, reg Register) Listing {
	t.Helper()
	l, _ := Publish(input(prev, now, map[string]RunBundle{e.Repo: bundle(e, msha, outcome, id, now.Add(-time.Hour))}, reg, e))
	return l
}

func TestPassIsListedWithConformance(t *testing.T) {
	is := is.New(t)
	e := entry("rabbitmq")
	l := one(t, nil, t0, e, OutcomePass, 11, nil)
	c := l.Connectors[0]
	is.True(c.Listed)
	is.Equal(l.Listed, 1)
	is.Equal(l.Counts[OutcomePass], 1)
	is.Equal(*c.Conformance, Conformance{Suite: "v1", SuiteRevision: "sdk@v0.14.1", Commit: hexC, CheckedAt: "2026-12-09T02:00:00Z", RunURL: "https://github.com/ConduitIO/labs-acceptance/actions/runs/11"})
	is.Equal(Verify(l, nil), []string(nil))
}

func TestOnlyPassIsListed(t *testing.T) {
	for _, o := range []string{OutcomePassWaived, OutcomeAtMostOnce, OutcomeFail, OutcomeSkipped, OutcomeNoTest, OutcomeFake, OutcomeFlaky, OutcomeTimeout, OutcomeBuildFail, OutcomeInfraFail, OutcomePending} {
		l := one(t, nil, t0, entry("x"), o, 11, nil)
		if l.Connectors[0].Listed || l.Connectors[0].Conformance != nil || l.Listed != 0 {
			t.Errorf("%s was listed", o)
		}
		if len(l.Connectors[0].Blockers) == 0 {
			t.Errorf("%s: no reason given", o)
		}
	}
}

func TestFakeSystemIsNeverListed(t *testing.T) {
	e := entry("redis")
	e.System = "fake"
	l := one(t, nil, t0, e, OutcomePass, 11, nil) // even a forged pass
	if l.Connectors[0].Listed {
		t.Fatal("a fake-backed entry was listed")
	}
}

func TestCredentialBoundEntryIsNeedsSecretsAndNeverRuns(t *testing.T) {
	is := is.New(t)
	e := entry("snowflake")
	e.Services = "secrets"
	// A bundle for it is ignored: the matrix never runs such an entry.
	l, _ := Publish(input(nil, t0, map[string]RunBundle{e.Repo: bundle(e, msha, OutcomePass, 11, t0)}, nil, e))
	is.Equal(l.Connectors[0].Outcome, OutcomeNeeds)
	is.True(!l.Connectors[0].Listed)
	is.Equal(l.Connectors[0].RunURL, "")
}

func TestBindRefusesAnythingButTheEntrysOwnScheduledRun(t *testing.T) {
	e := entry("rabbitmq")
	good := bundle(e, msha, OutcomePass, 11, t0)
	mut := map[string]func(*RunBundle){
		"workflow of another entry":     func(b *RunBundle) { b.Run.Path = ".github/workflows/entry-nats-pubsub.yml" },
		"pull request run":              func(b *RunBundle) { b.Run.Event = "pull_request" },
		"dispatch of a commit off main": func(b *RunBundle) { b.Run.Event, b.Run.OnMain = "workflow_dispatch", false },
		"push run":                      func(b *RunBundle) { b.Run.Event = "push" },
		"feature branch":                func(b *RunBundle) { b.Run.HeadBranch = "feat/x" },
		"fork":                          func(b *RunBundle) { b.Run.HeadRepository.FullName = "evil/labs-acceptance" },
		"not completed":                 func(b *RunBundle) { b.Run.Status = "in_progress" },
		"cancelled":                     func(b *RunBundle) { b.Run.Conclusion = "cancelled" },
		"run id differs from url":       func(b *RunBundle) { b.Run.ID = 12 },
		"url of another repo":           func(b *RunBundle) { b.Matrix.RunURL = "https://github.com/evil/labs-acceptance/actions/runs/11" },
		"manifest differs":              func(b *RunBundle) { b.Matrix.ManifestSHA256 = strings.Repeat("0", 64) },
		"no manifest digest":            func(b *RunBundle) { b.Run.ManifestSHA256 = "" },
		"other entry":                   func(b *RunBundle) { b.Matrix.Entry = "conduitio-labs/conduit-connector-sftp" },
		"unknown blocker":               func(b *RunBundle) { b.Matrix.PublishBlockers = append(b.Matrix.PublishBlockers, "a new upstream gate") },
		"row for another repo":          func(b *RunBundle) { b.Matrix.Entries[0].Repo = "conduitio-labs/conduit-connector-sftp" },
		"row at another commit":         func(b *RunBundle) { b.Matrix.Entries[0].Commit = strings.Repeat("b", 40) },
		"row suite differs":             func(b *RunBundle) { b.Matrix.Entries[0].Suite = "v2" },
		"claims integrity outcome":      func(b *RunBundle) { b.Matrix.Entries[0].Outcome = OutcomeIntegrity },
		"claims an invented one":        func(b *RunBundle) { b.Matrix.Entries[0].Outcome = "passed" },
		"result from another run": func(b *RunBundle) {
			b.Matrix.Entries[0].Result.RunURL = "https://github.com/ConduitIO/labs-acceptance/actions/runs/99"
		},
		"two rows":       func(b *RunBundle) { b.Matrix.Entries = append(b.Matrix.Entries, b.Matrix.Entries[0]) },
		"schema version": func(b *RunBundle) { b.Matrix.SchemaVersion = 2 },
	}
	for name, f := range mut {
		b := good
		b.Matrix.Entries = append([]MatrixRow(nil), good.Matrix.Entries...)
		r := *good.Matrix.Entries[0].Result
		b.Matrix.Entries[0].Result = &r
		f(&b)
		l, notes := Publish(input(nil, t0, map[string]RunBundle{e.Repo: b}, nil, e))
		if l.Connectors[0].Listed || len(l.Connectors[0].Observations) != 0 || len(notes) == 0 {
			t.Errorf("%s: an unbound result was accepted (listed=%v obs=%d)", name, l.Connectors[0].Listed, len(l.Connectors[0].Observations))
		}
	}
	if p := Bind(e, good.Matrix, good.Run); len(p) != 0 {
		t.Fatalf("the good bundle does not bind: %v", p)
	}
}

func TestVerifyCatchesHandEdits(t *testing.T) {
	e := entry("sftp")
	good := one(t, nil, t0, e, OutcomePass, 1, nil)
	reg := Register{{Connector: e.Repo, ID: "a-1", Class: ClassLoss, Source: "x", Summary: "y", Status: StatusOpen}}
	for name, f := range map[string]func(*Listing){
		"listed with an open gap in the register": func(l *Listing) {},
		"conformance dropped":                     func(l *Listing) { l.Connectors[0].Conformance = nil },
		"count inflated":                          func(l *Listing) { l.Listed = 2 },
		"outcome count off":                       func(l *Listing) { l.Counts[OutcomePass] = 5 },
		"conformance on an unlisted row":          func(l *Listing) { l.Connectors[0].Listed = false; l.Listed = 0 },
		"commit disagrees":                        func(l *Listing) { l.Connectors[0].Conformance.Commit = strings.Repeat("c", 40) },
	} {
		l := good
		l.Connectors = []Connector{good.Connectors[0]}
		cf := *good.Connectors[0].Conformance
		l.Connectors[0].Conformance = &cf
		l.Counts = map[string]int{OutcomePass: 1}
		f(&l)
		r := Register(nil)
		if strings.HasPrefix(name, "listed with") {
			r = reg
		}
		if len(Verify(l, r)) == 0 {
			t.Errorf("%s: not detected", name)
		}
	}
}

func TestOutputIsDeterministicAndSafe(t *testing.T) {
	is := is.New(t)
	e := entry("x")
	b := bundle(e, msha, OutcomeFail, 5, t0)
	b.Matrix.Entries[0].Reason = "boom | `rm -rf` <script>alert(1)</script> [x](http://evil) é"
	b.Matrix.Entries[0].DeliveryNote = "<img src=x onerror=1>"
	in := input(nil, t0, map[string]RunBundle{e.Repo: b}, nil, e)
	l1, _ := Publish(in)
	l2, _ := Publish(in)
	j1, err := MarshalListing(l1)
	is.NoErr(err)
	j2, _ := MarshalListing(l2)
	is.Equal(string(j1), string(j2))
	md := RenderMarkdown(l1)
	is.Equal(md, RenderMarkdown(l2))
	for _, bad := range []string{"<script>", "<img", "](http://evil)", "`rm -rf`", "é"} {
		is.True(!strings.Contains(md, bad)) // untrusted text never reaches the page raw
	}
	back, err := DecodeListing(strings.NewReader(string(j1)))
	is.NoErr(err)
	is.Equal(RenderMarkdown(back), md) // the page is a function of the JSON
	_, err = DecodeListing(strings.NewReader(strings.Replace(string(j1), `"listed": 0`, `"listed": 0, "extra": 1`, 1)))
	is.True(err != nil)
}

func TestManifestParse(t *testing.T) {
	good := "- repo: conduitio-labs/conduit-connector-a\n  commit: " + hexC + "\n  suite: v1\n  system: real\n  services: compose\n  compose_file: x\n"
	es, err := ParseManifest([]byte(good))
	if err != nil || len(es) != 1 || es[0].Name() != "a" || !es[0].Runnable() {
		t.Fatalf("%v %+v", err, es)
	}
	for name, doc := range map[string]string{
		"branch":   strings.Replace(good, hexC, "main", 1),
		"foreign":  strings.Replace(good, "conduitio-labs/", "evil/", 1),
		"twice":    good + good,
		"suite v3": strings.Replace(good, "v1", "v3", 1),
	} {
		if _, err := ParseManifest([]byte(doc)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// TestCommittedListingIsConsistent runs in the required test job: the committed
// listing must be canonical, consistent with the integrity-gap register (no
// listed connector with an open row, a conformance block exactly on listed
// rows) and its page must be what the JSON renders to. A hand edit that lists a
// connector, or edits the page alone, fails here.
func TestCommittedListingIsConsistent(t *testing.T) {
	is := is.New(t)
	data, err := os.ReadFile("../../docs/catalog/labs-acceptance.json")
	is.NoErr(err)
	l, err := DecodeListing(bytes.NewReader(data))
	is.NoErr(err)
	reg, err := LoadRegister("../../catalog/integrity-gaps.yaml")
	is.NoErr(err)
	is.Equal(Verify(l, reg), []string(nil))
	canon, err := MarshalListing(l)
	is.NoErr(err)
	is.Equal(string(data), string(canon))
	md, err := os.ReadFile("../../docs/catalog/labs-acceptance.md")
	is.NoErr(err)
	is.Equal(string(md), RenderMarkdown(l))
}

func TestDispatchBindsOnlyWhenOnMain(t *testing.T) {
	e := entry("rabbitmq")
	b := bundle(e, msha, OutcomePass, 11, t0)
	b.Run.Event = "workflow_dispatch"
	if p := Bind(e, b.Matrix, b.Run); len(p) != 0 {
		t.Fatalf("a dispatch of a commit on main does not bind: %v", p)
	}
	b.Run.OnMain = false // a tag named main on an unreviewed commit reports head_branch main
	if len(Bind(e, b.Matrix, b.Run)) == 0 {
		t.Fatal("a dispatch whose head_sha is not on main bound")
	}
	l, _ := Publish(input(nil, t0, map[string]RunBundle{e.Repo: b}, nil, e))
	if l.Connectors[0].Listed {
		t.Fatal("a forged dispatch listed the connector")
	}
}

// An unlisted entry shows the manifest's reason, runs nothing, and a matrix claiming a result for it is ignored.
func TestUnlistedEntryShowsItsReasonAndNeverLists(t *testing.T) {
	is := is.New(t)
	e := entry("db2")
	e.Unlisted = "needs vendor driver (IBM clidriver, not an apt package); Db2 CDC is routed to the Kafka Connect JAR host"
	l, _ := Publish(input(nil, t0, map[string]RunBundle{e.Repo: bundle(e, msha, OutcomePass, 11, t0)}, nil, e))
	c := l.Connectors[0]
	is.Equal(c.Outcome, OutcomeUnlisted)
	is.True(!c.Listed)
	is.True(strings.Contains(c.Reason, "clidriver"))
	is.True(strings.Contains(strings.Join(c.Blockers, ";"), "clidriver"))
	is.Equal(l.Counts[OutcomeUnlisted], 1)
	is.Equal(Verify(l, nil), []string(nil))
	// The page counts it and Verify checks the count: both iterate AllOutcomes.
	is.True(strings.Contains(RenderMarkdown(l), "| unlisted | 1 |"))
	bad := l
	bad.Counts = map[string]int{OutcomeUnlisted: 5}
	is.True(len(Verify(bad, nil)) > 0)
	// A matrix that claims the unlisted outcome for a runnable entry is refused as unknown.
	b := bundle(entry("x"), msha, OutcomeUnlisted, 12, t0)
	is.True(len(Bind(entry("x"), b.Matrix, b.Run)) > 0)
}
