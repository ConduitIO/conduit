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
	"strings"
	"testing"
	"time"

	"github.com/matryer/is"
	"pgregory.net/rapid"
)

// night is one run of an entry: its outcome, its event and when it ran.
type night struct {
	outcome string
	event   string
	at      time.Time
}

// window builds an Input whose runs are the given ones (any order), each bound as
// the API would describe it. prev is main's committed file: diff-only.
func window(prev *Listing, now time.Time, reg Register, e ManifestEntry, runs ...night) Input {
	in := input(prev, now, nil, reg, e)
	in.Earlier = map[string][]RunBundle{}
	for i, r := range runs {
		b := bundle(e, msha, r.outcome, int64(100+i), r.at)
		if r.event != "" {
			b.Run.Event = r.event
		}
		if i == len(runs)-1 {
			in.Bundles = map[string]RunBundle{e.Repo: b}
		} else {
			in.Earlier[e.Repo] = append(in.Earlier[e.Repo], b)
		}
	}
	return in
}

func sched(outcome string, daysAgo int) night {
	return night{outcome: outcome, event: "schedule", at: t0.Add(-time.Duration(daysAgo) * 24 * time.Hour)}
}

func manual(outcome string, daysAgo int) night {
	return night{outcome: outcome, event: "workflow_dispatch", at: t0.Add(-time.Duration(daysAgo)*24*time.Hour + time.Hour)}
}

func publish(in Input) Listing { l, _ := Publish(in); return l }

func TestOpenIntegrityRowDelistsAtOnce(t *testing.T) {
	is := is.New(t)
	e := entry("snowflake")
	l1 := publish(window(nil, t0, nil, e, sched(OutcomePass, 0)))
	is.True(l1.Connectors[0].Listed)

	reg := Register{{Connector: e.Repo, ID: "snowflake-sd-1", Class: ClassLoss, Source: "audit", Summary: "drops a field", Status: StatusOpen}}
	l2 := publish(window(&l1, t0.Add(24*time.Hour), reg, e, sched(OutcomePass, 1), sched(OutcomePass, 0))) // clean passes, and the gap opens
	c := l2.Connectors[0]
	is.True(!c.Listed)
	is.Equal(c.Outcome, OutcomeIntegrity)
	is.True(c.Conformance == nil)
	is.Equal(l2.Delisted[len(l2.Delisted)-1].Reason, DelistIntegrity)
	is.Equal(l2.Delisted[len(l2.Delisted)-1].GapIDs, []string{"snowflake-sd-1"})
	is.Equal(Verify(l2, reg), []string(nil))

	// Re-listed only when the row is closed and a pass is in the window.
	closed := Register{{
		Connector: e.Repo, ID: "snowflake-sd-1", Class: ClassLoss, Source: "audit", Summary: "drops a field", Status: StatusFixed,
		FixedIn: "https://github.com/ConduitIO/x/pull/1", RegressionTest: "TestX",
	}}
	l3 := publish(window(&l2, t0.Add(48*time.Hour), closed, e, sched(OutcomePass, 0)))
	is.True(l3.Connectors[0].Listed)
}

func TestDelistingWaitsForThreeConsecutiveScheduledNonPass(t *testing.T) {
	is := is.New(t)
	e := entry("neo4j")
	for _, tc := range []struct {
		name   string
		runs   []night
		listed bool
		streak int
	}{
		{"pass then two failures", []night{sched(OutcomePass, 3), sched(OutcomeFail, 1), sched(OutcomeFail, 0)}, true, 2},
		{"pass then three failures", []night{sched(OutcomePass, 3), sched(OutcomeFail, 2), sched(OutcomeFail, 1), sched(OutcomeFail, 0)}, false, 3},
		{"a pass in the middle resets", []night{sched(OutcomeFail, 3), sched(OutcomeFail, 2), sched(OutcomePass, 1), sched(OutcomeFail, 0)}, true, 1},
		{"no pass in the window", []night{sched(OutcomeFail, 1), sched(OutcomeFail, 0)}, false, 2},
		// A writer who dispatches runs cannot add failing nights or push them out.
		{"manual failures are not counted", []night{sched(OutcomePass, 3), sched(OutcomeFail, 2), manual(OutcomeFail, 2), manual(OutcomeFail, 1), manual(OutcomeFail, 0)}, true, 1},
		{"manual pass does not hide three scheduled failures", []night{sched(OutcomePass, 4), sched(OutcomeFail, 3), sched(OutcomeFail, 2), sched(OutcomeFail, 1), manual(OutcomePass, 0)}, false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := publish(window(nil, t0, nil, e, tc.runs...))
			c := l.Connectors[0]
			if tc.name == "manual pass does not hide three scheduled failures" {
				// The manual pass is a real pass of the pinned commit, but three scheduled nights failed.
				is.Equal(c.NonPassStreak, 3)
			}
			is.Equal(c.NonPassStreak, tc.streak)
			is.Equal(c.Listed, tc.listed)
			is.Equal(Verify(l, nil), []string(nil))
		})
	}
}

func TestSameRunFetchedTwiceCountsOnce(t *testing.T) {
	is := is.New(t)
	e := entry("neo4j")
	in := window(nil, t0, nil, e, sched(OutcomePass, 2), sched(OutcomeFail, 1), sched(OutcomeFail, 0))
	in.Earlier[e.Repo] = append(in.Earlier[e.Repo], in.Earlier[e.Repo][1], in.Earlier[e.Repo][1]) // the failure again, twice
	l := publish(in)
	is.Equal(l.Connectors[0].NonPassStreak, 2)
	is.True(l.Connectors[0].Listed)
}

// An outage that leaves no run to bind is no evidence: the connector is not
// listed (and, if it was, a de-listing is recorded). Nothing carries a listing
// forward from the previous file.
func TestNoBoundRunIsNoListing(t *testing.T) {
	is := is.New(t)
	e := entry("sqs")
	l := publish(window(nil, t0, nil, e, sched(OutcomePass, 0)))
	is.True(l.Connectors[0].Listed)
	l2 := publish(input(&l, t0.Add(24*time.Hour), nil, nil, e))
	is.True(!l2.Connectors[0].Listed)
	is.True(l2.Connectors[0].Conformance == nil)
	is.Equal(l2.Delisted[len(l2.Delisted)-1].Reason, DelistNoEvidence)
	is.Equal(Verify(l2, nil), []string(nil))
	is.Equal(Ratchet(l, l2, false)[0] != "", true) // the drop needs the bot
}

// The reviewer's hand-PR attack, nightly side: a pull request marks a failing
// connector listed, with a matching conformance block. Nothing the next nights
// decide reads it: with no bound pass in the window, or after a failing night
// with none, it is not listed; and a real window decides every row afresh.
func TestHandWrittenListedRowIsNotCarriedForward(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	failing := publish(window(nil, t0, nil, e, sched(OutcomeFail, 0)))
	hand := failing
	hand.Connectors = []Connector{failing.Connectors[0]}
	hand.Connectors[0].Listed = true
	hand.Connectors[0].Commit = e.Commit
	hand.Connectors[0].Observations = []Observation{{RunURL: "https://github.com/ConduitIO/labs-acceptance/actions/runs/1", RanAt: "2026-12-01T00:00:00Z", Outcome: OutcomePass, Event: "schedule"}}
	hand.Connectors[0].Conformance = &Conformance{Suite: "v1", SuiteRevision: "sdk@v0.14.1", Commit: e.Commit, CheckedAt: "2026-12-01T00:00:00Z", RunURL: "https://github.com/ConduitIO/labs-acceptance/actions/runs/1"}
	hand.Listed = 1
	hand.Counts = map[string]int{OutcomeFail: 1}

	// Next night, no run bound at all.
	l := publish(input(&hand, t0.Add(24*time.Hour), nil, nil, e))
	is.True(!l.Connectors[0].Listed)
	// Next night, one failing run.
	l = publish(window(&hand, t0.Add(24*time.Hour), nil, e, sched(OutcomeFail, 0)))
	is.True(!l.Connectors[0].Listed)
	is.True(l.Connectors[0].Conformance == nil)
	// Three failing nights.
	l = publish(window(&hand, t0.Add(24*time.Hour), nil, e, sched(OutcomeFail, 2), sched(OutcomeFail, 1), sched(OutcomeFail, 0)))
	is.True(!l.Connectors[0].Listed)
	// A forged row cannot hide an open gap either.
	reg := Register{{Connector: e.Repo, ID: "x-1", Class: ClassLoss, Source: "a", Summary: "b", Status: StatusOpen}}
	l = publish(window(&hand, t0.Add(24*time.Hour), reg, e, sched(OutcomePass, 0)))
	is.True(!l.Connectors[0].Listed)
}

func TestPinMoveNeedsARunAtTheNewPin(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	l := publish(window(nil, t0, nil, e, sched(OutcomePass, 0)))
	moved := e
	moved.Commit = strings.Repeat("b", 40)

	// Only a run at the old pin exists: it does not bind to the moved entry, so it is unlisted with a record.
	oldPin := input(&l, t0.Add(time.Hour), map[string]RunBundle{e.Repo: bundle(e, msha, OutcomePass, 2, t0)}, nil, moved)
	l2 := publish(oldPin)
	is.True(!l2.Connectors[0].Listed)
	is.Equal(l2.Connectors[0].Commit, moved.Commit)
	is.Equal(l2.Delisted[len(l2.Delisted)-1].Reason, DelistPinMoved)
	is.Equal(Verify(l2, nil), []string(nil))

	// A scheduled run at the new pin that passes lists it, with the new commit.
	l3 := publish(window(&l, t0.Add(time.Hour), nil, moved, sched(OutcomePass, 0)))
	is.True(l3.Connectors[0].Listed)
	is.Equal(l3.Connectors[0].Conformance.Commit, moved.Commit)
}

func TestRemovedFromManifestIsDelistedWithRecord(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	l := publish(window(nil, t0, nil, e, sched(OutcomePass, 0)))
	l2 := publish(input(&l, t0.Add(time.Hour), nil, nil))
	is.Equal(len(l2.Connectors), 0)
	is.Equal(l2.Delisted[0].Reason, DelistRemoved)
	is.Equal(Ratchet(l, l2, true), []string(nil))
}

func TestRatchet(t *testing.T) {
	is := is.New(t)
	e := entry("sftp")
	base := publish(window(nil, t0, nil, e, sched(OutcomePass, 0)))
	reg := Register{{Connector: e.Repo, ID: "a-1", Class: ClassLoss, Source: "x", Summary: "y", Status: StatusOpen}}
	head := publish(window(&base, t0.Add(time.Hour), reg, e, sched(OutcomePass, 0)))
	is.True(len(Ratchet(base, head, false)) > 0)
	is.Equal(Ratchet(base, head, true), []string(nil))
	forged := head
	forged.Delisted = base.Delisted
	is.True(len(Ratchet(base, forged, true)) > 0)
	truncated := Listing{SchemaVersion: 1, Connectors: head.Connectors, Delisted: []DelistRecord{}}
	withLog := base
	withLog.Delisted = []DelistRecord{{Connector: "x", At: "a", Reason: "b"}}
	is.True(len(Ratchet(withLog, truncated, true)) > 0)

	e2 := entry("zeromq")
	bigger := publish(Input{
		Manifest: []ManifestEntry{e, e2}, ManifestBytes: []byte("manifest"), Prev: &base, Now: t0.Add(time.Hour),
		Bundles: map[string]RunBundle{e.Repo: bundle(e, msha, OutcomePass, 3, t0), e2.Repo: bundle(e2, msha, OutcomePass, 4, t0)},
	})
	is.Equal(bigger.Listed, 2)
	is.Equal(Ratchet(base, bigger, false), []string(nil))
}

// TestPublishProperty drives a connector through random windows and register
// changes and checks, every night: never listed with an open gap, never listed
// without a bound pass in the window, never listed after DelistAfter scheduled
// non-passes in a row, always consistent, and the previous listing never matters.
func TestPublishProperty(t *testing.T) {
	e := entry("p")
	rapid.Check(t, func(t *rapid.T) {
		gapOpen := rapid.Bool().Draw(t, "gap")
		g := Gap{
			Connector: e.Repo, ID: "g-1", Class: ClassLoss, Source: "s", Summary: "y", Status: StatusFixed,
			FixedIn: "https://github.com/ConduitIO/x/pull/1", RegressionTest: "TestX",
		}
		if gapOpen {
			g = Gap{Connector: e.Repo, ID: "g-1", Class: ClassLoss, Source: "s", Summary: "y", Status: StatusOpen}
		}
		reg := Register{g}
		n := rapid.IntRange(0, 6).Draw(t, "runs")
		var runs []night
		for i := 0; i < n; i++ {
			o := rapid.SampledFrom([]string{OutcomePass, OutcomePass, OutcomeFail, OutcomeSkipped, OutcomeFlaky, OutcomeTimeout}).Draw(t, "outcome")
			ev := rapid.SampledFrom([]string{"schedule", "schedule", "workflow_dispatch"}).Draw(t, "event")
			runs = append(runs, night{outcome: o, event: ev, at: t0.Add(-time.Duration(n-i) * 24 * time.Hour)})
		}
		// A hostile previous listing: whatever it says, the result must not depend on it.
		var prev *Listing
		if rapid.Bool().Draw(t, "prev") {
			p := publish(window(nil, t0, nil, e, sched(OutcomePass, 0)))
			if rapid.Bool().Draw(t, "forgeListed") {
				p.Connectors[0].Listed = true
			}
			prev = &p
		}
		var l Listing
		if n == 0 {
			l = publish(input(prev, t0, nil, reg, e))
		} else {
			l = publish(window(prev, t0, reg, e, runs...))
		}
		c := l.Connectors[0]
		hasPass := false
		for _, r := range runs {
			hasPass = hasPass || r.outcome == OutcomePass
		}
		if c.Listed && gapOpen {
			t.Fatal("listed with an open gap")
		}
		if c.Listed && !hasPass {
			t.Fatal("listed without a bound pass in the window")
		}
		if c.Listed && c.NonPassStreak >= DelistAfter {
			t.Fatalf("listed after %d scheduled non-passes in a row", c.NonPassStreak)
		}
		if !gapOpen && hasPass && c.NonPassStreak < DelistAfter && !c.Listed {
			t.Fatal("a pass with nothing blocking was not listed")
		}
		if p := Verify(l, reg); len(p) > 0 {
			t.Fatalf("inconsistent listing: %v", p)
		}
	})
}
