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
	"pgregory.net/rapid"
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

func TestOpenIntegrityRowDelistsAtOnce(t *testing.T) {
	is := is.New(t)
	e := entry("snowflake")
	l1 := one(t, nil, t0, e, OutcomePass, 11, nil)
	is.True(l1.Connectors[0].Listed)

	reg := Register{{Connector: e.Repo, ID: "snowflake-sd-1", Class: ClassLoss, Source: "audit", Summary: "drops a field", Status: StatusOpen}}
	l2 := one(t, &l1, t0.Add(24*time.Hour), e, OutcomePass, 12, reg) // a clean pass, and the gap opens
	c := l2.Connectors[0]
	is.True(!c.Listed)
	is.Equal(c.Outcome, OutcomeIntegrity)
	is.True(c.Conformance == nil)
	is.Equal(l2.Counts[OutcomeIntegrity], 1)
	is.Equal(len(l2.Delisted), 1)
	is.Equal(l2.Delisted[0].Reason, DelistIntegrity)
	is.Equal(l2.Delisted[0].GapIDs, []string{"snowflake-sd-1"})
	is.Equal(Verify(l2, reg), []string(nil))

	// Never re-listed while the row is open, however many clean passes follow.
	l3 := one(t, &l2, t0.Add(48*time.Hour), e, OutcomePass, 13, reg)
	is.True(!l3.Connectors[0].Listed)
	// A closed row alone does not re-list: a fresh pass does.
	closed := Register{{
		Connector: e.Repo, ID: "snowflake-sd-1", Class: ClassLoss, Source: "audit", Summary: "drops a field", Status: StatusFixed,
		FixedIn: "https://github.com/ConduitIO/x/pull/1", RegressionTest: "TestX",
	}}
	l4, _ := Publish(input(&l3, t0.Add(49*time.Hour), nil, closed, e))
	is.True(!l4.Connectors[0].Listed)
	l5 := one(t, &l4, t0.Add(72*time.Hour), e, OutcomePass, 14, closed)
	is.True(l5.Connectors[0].Listed)
}

func TestDelistingWaitsForThreeConsecutiveNonPass(t *testing.T) {
	is := is.New(t)
	e := entry("neo4j")
	l := one(t, nil, t0, e, OutcomePass, 1, nil)
	is.True(l.Connectors[0].Listed)
	for i, want := range []bool{true, true, false} {
		l = one(t, &l, t0.Add(time.Duration(i+1)*24*time.Hour), e, OutcomeFail, int64(10+i), nil)
		is.Equal(l.Connectors[0].Listed, want) // regression waited out twice, then gone
		is.Equal(l.Connectors[0].NonPassStreak, i+1)
	}
	is.Equal(len(l.Delisted), 1)
	is.Equal(l.Delisted[0].Reason, DelistRegressed)
	is.Equal(len(l.Delisted[0].RunURLs), 3)
	is.True(l.Connectors[0].Conformance == nil)

	// A pass in between resets the streak.
	l2 := one(t, nil, t0, e, OutcomePass, 1, nil)
	l2 = one(t, &l2, t0.Add(24*time.Hour), e, OutcomeFail, 2, nil)
	l2 = one(t, &l2, t0.Add(48*time.Hour), e, OutcomeFail, 3, nil)
	l2 = one(t, &l2, t0.Add(72*time.Hour), e, OutcomePass, 4, nil)
	l2 = one(t, &l2, t0.Add(96*time.Hour), e, OutcomeFail, 5, nil)
	is.True(l2.Connectors[0].Listed)
	is.Equal(l2.Connectors[0].NonPassStreak, 1)
}

func TestRerunOfTheSameRunIsNotACountedTwice(t *testing.T) {
	is := is.New(t)
	e := entry("neo4j")
	l := one(t, nil, t0, e, OutcomePass, 1, nil)
	l = one(t, &l, t0.Add(time.Hour), e, OutcomeFail, 2, nil)
	for i := 0; i < 5; i++ {
		l = one(t, &l, t0.Add(2*time.Hour), e, OutcomeFail, 2, nil) // the same run, fetched again
	}
	is.True(l.Connectors[0].Listed)
	is.Equal(l.Connectors[0].NonPassStreak, 1)
}

func TestNoBoundRunKeepsStandingAndGoesStale(t *testing.T) {
	is := is.New(t)
	e := entry("sqs")
	l := one(t, nil, t0, e, OutcomePass, 1, nil)
	l2, notes := Publish(input(&l, t0.Add(24*time.Hour), nil, nil, e)) // nothing fetched
	is.True(l2.Connectors[0].Listed)                                   // an outage does not de-list
	is.True(!l2.Connectors[0].Stale)
	is.True(len(notes) > 0)
	l3, _ := Publish(input(&l2, t0.Add(5*24*time.Hour), nil, nil, e))
	is.True(l3.Connectors[0].Stale)
	is.True(l3.Connectors[0].Listed) // staleness raises an alarm; it is not a de-listing rule
	is.Equal(len(l3.Delisted), 0)
	// Nothing was learned, so nothing is newly listed.
	l4, _ := Publish(input(nil, t0, nil, nil, e))
	is.True(!l4.Connectors[0].Listed)
	is.Equal(l4.Connectors[0].Outcome, OutcomeInfraFail)
}

func TestRemovedFromManifestIsDelistedWithRecord(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	l := one(t, nil, t0, e, OutcomePass, 1, nil)
	l2, _ := Publish(input(&l, t0.Add(time.Hour), nil, nil))
	is.Equal(len(l2.Connectors), 0)
	is.Equal(l2.Listed, 0)
	is.Equal(l2.Delisted[0].Reason, DelistRemoved)
	is.Equal(Ratchet(l, l2, true), []string(nil))
}

func TestRatchet(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	base := one(t, nil, t0, e, OutcomePass, 1, nil)
	reg := Register{{Connector: e.Repo, ID: "a-1", Class: ClassLoss, Source: "x", Summary: "y", Status: StatusOpen}}
	head := one(t, &base, t0.Add(time.Hour), e, OutcomePass, 2, reg)
	is.True(len(Ratchet(base, head, false)) > 0) // the same drop by hand
	is.Equal(Ratchet(base, head, true), []string(nil))

	forged := head
	forged.Delisted = base.Delisted // the record is missing
	is.True(len(Ratchet(base, forged, true)) > 0)
	truncated := Listing{SchemaVersion: 1, Connectors: head.Connectors, Delisted: []DelistRecord{}}
	withLog := base
	withLog.Delisted = []DelistRecord{{Connector: "x", At: "a", Reason: "b"}}
	is.True(len(Ratchet(withLog, truncated, true)) > 0) // the log is append-only
	// Raising the count needs no record.
	e2 := entry("zeromq")
	bigger, _ := Publish(input(&base, t0.Add(time.Hour), map[string]RunBundle{e.Repo: bundle(e, msha, OutcomePass, 3, t0), e2.Repo: bundle(e2, msha, OutcomePass, 4, t0)}, nil, e, e2))
	is.Equal(bigger.Listed, 2)
	is.Equal(Ratchet(base, bigger, false), []string(nil))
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

// TestPublishProperty drives a connector through a random history of outcomes
// and register changes and checks the invariants after every night: never listed
// with an open gap, never listed after DelistAfter consecutive non-passes, listed
// only when verified consistent, and a pass with nothing blocking is listed.
func TestPublishProperty(t *testing.T) {
	e := entry("p")
	rapid.Check(t, func(t *rapid.T) {
		var prev *Listing
		gapOpen := false
		nights := rapid.IntRange(1, 30).Draw(t, "nights")
		for i := 0; i < nights; i++ {
			outcome := rapid.SampledFrom([]string{OutcomePass, OutcomePass, OutcomeFail, OutcomeSkipped, OutcomeFlaky, OutcomeTimeout, OutcomeAtMostOnce}).Draw(t, "outcome")
			if rapid.Bool().Draw(t, "toggleGap") {
				gapOpen = !gapOpen
			}
			var reg Register
			status := StatusFixed
			if gapOpen {
				status = StatusOpen
			}
			g := Gap{Connector: e.Repo, ID: "g-1", Class: ClassLoss, Source: "s", Summary: "y", Status: status}
			if status == StatusFixed {
				g.FixedIn, g.RegressionTest = "https://github.com/ConduitIO/x/pull/1", "TestX"
			}
			reg = Register{g}
			now := t0.Add(time.Duration(i) * 24 * time.Hour)
			skip := rapid.Bool().Draw(t, "noRun")
			bundles := map[string]RunBundle{}
			if !skip {
				bundles[e.Repo] = bundle(e, msha, outcome, int64(1000+i), now.Add(-time.Hour))
			}
			l, _ := Publish(input(prev, now, bundles, reg, e))
			c := l.Connectors[0]
			if c.Listed && gapOpen {
				t.Fatalf("night %d: listed with an open gap", i)
			}
			if c.Listed && c.NonPassStreak >= DelistAfter {
				t.Fatalf("night %d: listed after %d consecutive non-pass", i, c.NonPassStreak)
			}
			if !skip && !gapOpen && outcome == OutcomePass && !c.Listed {
				t.Fatalf("night %d: a clean pass with no gap was not listed", i)
			}
			if !skip && outcome != OutcomePass && prev == nil && c.Listed {
				t.Fatalf("night %d: a first non-pass was listed", i)
			}
			if p := Verify(l, reg); len(p) > 0 {
				t.Fatalf("night %d: inconsistent listing: %v", i, p)
			}
			prev = &l
		}
	})
}

// A row that is not listed is listed only by a fresh, bound pass: carried-over
// evidence (a hand-edited previous file, an old pass) never lists a connector
// on a night with no run.
func TestCarriedPassDoesNotList(t *testing.T) {
	e := entry("sftp")
	prev := one(t, nil, t0, e, OutcomePass, 1, nil)
	prev.Connectors[0].Listed, prev.Connectors[0].Conformance, prev.Listed = false, nil, 0
	l, _ := Publish(input(&prev, t0.Add(time.Hour), nil, nil, e))
	if l.Connectors[0].Listed {
		t.Fatal("a pass carried over from the previous file listed the connector without a fresh run")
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

// A moved manifest pin must not leave a connector listed on evidence for the old
// commit: it is de-listed with a record until a scheduled run at the new pin passes.
func TestPinMoveUnlistsUntilARunAtTheNewPin(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	l := one(t, nil, t0, e, OutcomePass, 1, nil)
	is.True(l.Connectors[0].Listed)

	moved := e
	moved.Commit = strings.Repeat("b", 40)
	// No run at the new pin yet (nothing fetched), and a stale run at the old pin (refused by Bind).
	for name, bundles := range map[string]map[string]RunBundle{
		"nothing fetched":    nil,
		"run at the old pin": {e.Repo: bundle(e, msha, OutcomePass, 2, t0)},
	} {
		l2, _ := Publish(input(&l, t0.Add(time.Hour), bundles, nil, moved))
		c := l2.Connectors[0]
		if c.Listed || c.Conformance != nil || c.Commit != moved.Commit {
			t.Errorf("%s: listed=%v conformance=%v after a pin move", name, c.Listed, c.Conformance)
		}
		is.Equal(len(l2.Delisted), 1)
		is.Equal(l2.Delisted[0].Reason, DelistPinMoved)
		is.Equal(Verify(l2, nil), []string(nil))
	}
	// A scheduled run at the new pin that passes lists it again, with the new commit.
	l3, _ := Publish(input(&l, t0.Add(time.Hour), map[string]RunBundle{moved.Repo: bundle(moved, msha, OutcomePass, 3, t0)}, nil, moved))
	is.True(l3.Connectors[0].Listed)
	is.Equal(l3.Connectors[0].Conformance.Commit, moved.Commit)

	// And Verify refuses a listing that is listed with a conformance commit that is not the row's.
	bad := l
	bad.Connectors = []Connector{l.Connectors[0]}
	bad.Connectors[0].Commit = moved.Commit
	if len(Verify(bad, nil)) == 0 {
		t.Error("Verify accepted listed=true with a conformance commit that differs from the row")
	}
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
