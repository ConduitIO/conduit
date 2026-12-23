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

package chaos

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/matryer/is"
)

// TestMain intercepts the "am I a chaos child?" case before any actual Go
// test runs. See child.go/isChildInvocation and harness.go/spawnChild for the
// re-exec protocol.
func TestMain(m *testing.M) {
	if isChildInvocation() {
		if os.Getenv(envLCMode) == envValueTrue {
			runChildLifecycle() // never returns; always os.Exit's - see recovery_child.go
		}
		if os.Getenv(envSigtermMode) == envValueTrue {
			runChildSigterm() // never returns; always os.Exit's - see sigterm_test.go
		}
		if os.Getenv(envFanoutMode) == envValueTrue {
			runChildFanout() // never returns; always os.Exit's - see fanout_child.go
		}
		if os.Getenv(envFanoutDeepMode) == envValueTrue {
			runChildFanoutDeep() // never returns; always os.Exit's - see fanout_deepclone_child.go
		}
		if os.Getenv(envNSourceH2Mode) == envValueTrue {
			runChildNSourceH2() // never returns; always os.Exit's - see nsource_h2_child.go
		}
		if os.Getenv(envNSourceMode) == envValueTrue {
			runChildNSource() // never returns; always os.Exit's - see nsource_child.go
		}
		if os.Getenv(envOnCreatedMode) == envValueTrue {
			runChildOnCreated() // never returns; always os.Exit's - see oncreated_child.go
		}
		if os.Getenv(envProvMode) == envValueTrue {
			runChildProvenance() // never returns; always os.Exit's - see provenance_child.go
		}
		if os.Getenv(envByteCapMode) == envValueTrue {
			runChildByteCap() // never returns; always os.Exit's - see ack_bytecap_child.go
		}
		runChild() // never returns; always os.Exit's
	}
	code := m.Run()
	for _, f := range afterTests {
		f()
	}
	os.Exit(code)
}

// afterTests runs once after every test in the binary has finished, for
// resources shared across tests that t.Cleanup would remove too early (for
// example the binaries standalone_batch_sigterm_test.go builds once per test
// binary). Append only from test code, never from a child invocation.
var afterTests []func()

// sigkillCase drives a single SIGKILL scenario. Every case brackets its kill
// point with one observed LOWER bound and one STRUCTURAL upper bound (the
// #2835 pattern), so where exactly inside the bracket the kill lands never
// affects the verdict - the tunables affect only how much production happened
// before the kill, never whether the case passes:
//
//   - mid-snapshot keys off READ progress (killAfterReads): waiting for N
//     records to be read off the stream at paceMS each guarantees at least
//     N*paceMS of genuine elapsed time (childProcess.waitForReadCount's
//     guarantee - see its doc comment), and persistDelayMS makes the
//     "nothing durably persisted at kill time" precondition structural
//     rather than inferred from that arithmetic.
//   - mid-stream keys off the child's DURABLE upstream commit watermark
//     (killAfterCommitted, via waitForUpstreamCommittedAtLeast): the
//     watermark only moves when a persister flush lands, so the kill is
//     gated on flushed progress itself rather than on a parent-side
//     observation of a child that keeps running while the parent is
//     descheduled. holdAt is the structural ceiling on how far that child
//     can ever produce, ack, or commit.
//
// Both gate kinds deliberately avoid ACK progress (see waitForReadCount's
// doc for why): under the sev-0 fix (Approach A, docs/design-documents/
// 20260723-source-ack-persist-ordering-fix.md), the plugin's ack visibility
// is deliberately deferred behind connector.Persister's debounce, so "N acks
// observed" no longer tracks wall-clock-since-start at fine grain for a fast
// burst - a stale, ack-keyed version of this table drove the mid-snapshot
// case's entire read+ack loop to completion before the debounce's first
// flush ever fired, which starved chaosPlugin.produceLoop (nothing left to
// read after a full resume) and hung the second child indefinitely.
type sigkillCase struct {
	name           string
	paceMS         int
	killAfterReads int
	total          uint64
	// persistDelayMS overrides the child's persister debounce (0 = default).
	// See childConfig.persistDelayMS.
	persistDelayMS int
	// killAfterCommitted gates the kill on the child's DURABLE upstream
	// commit watermark reaching at least this value
	// (waitForUpstreamCommittedAtLeast), instead of on observed READ
	// progress. 0 = gate on killAfterReads instead. See the struct doc.
	killAfterCommitted uint64
	// holdAt caps the FIRST (killed) child's production (see
	// childConfig.holdAt): the structural upper bound on where the kill can
	// land, and the guarantee that the child stays alive until SIGKILLed.
	// 0 = no cap. See the struct doc.
	holdAt uint64
}

var sigkillCases = []sigkillCase{
	{
		// Mid-snapshot: an initial, fast burst (minimal pacing, mirroring
		// Debezium's initial full-table snapshot dumping many rows quickly).
		// The precondition is that Conduit has persisted NO position at all
		// when the kill lands - the highest-stakes edge case in the design
		// doc: a crash before the snapshot watermark is durably recorded.
		//
		// That used to be inferred from arithmetic ("30 reads x 1ms = ~30ms,
		// well under the 1s flush"). On a loaded CI box those 30 reads can
		// take longer than a second, the debounce fires, a position IS
		// persisted, and the case silently stops testing what it claims to -
		// failing for a scheduling reason rather than a correctness one.
		// Observed twice in CI (issue #2534) and never reproducible locally.
		//
		// persistDelayMS makes the precondition deterministic: with a 10-minute
		// debounce the first automatic flush cannot fire before the kill no
		// matter how slow the machine is. The assertion itself is unchanged and
		// exactly as strict - this removes a race in the SETUP, not a check.
		name:           "mid-snapshot",
		paceMS:         1,
		killAfterReads: 30,
		total:          500,
		persistDelayMS: 600_000,
	},
	{
		// Mid-stream: steady-state pacing slow enough to cross the
		// persister's ~1s debounce, so the kill lands with a valid, non-zero
		// checkpoint - the other edge case named in the design doc (a crash
		// with a checkpoint durably persisted and records in flight past
		// it), unlike mid-snapshot's "nothing at all".
		//
		// The kill point is bounded on both sides, and neither bound is a
		// race (the #2835/#2840 pattern):
		//   - LOWER bound (observed): the kill is gated on the child's
		//     DURABLE upstream commit watermark reaching killAfterCommitted=70
		//     (waitForUpstreamCommittedAtLeast) - a flush has provably
		//     landed, so the resume position is provably non-zero. The
		//     watermark only moves when a flush lands, so the gate can never
		//     fire before the case's precondition holds, however long the
		//     parent is stalled.
		//   - UPPER bound (structural): holdAt=100 caps what the first child
		//     may ever produce. Nothing past it is ever produced, so nothing
		//     past it can ever be acked or committed, and the durable
		//     watermark can never exceed it however long the parent is
		//     descheduled between deciding to kill and the signal landing. A
		//     capped child also never reaches total, so its read loop blocks
		//     forever and the kill can never miss an exited process.
		//
		// Every value in [70, 100] yields the identical verdict: the
		// checkpoint equals the watermark at the kill instant (stale behind
		// total=400), with the in-flight window [watermark, produced] sized
		// by the ack plumbing, never by how long the parent was
		// descheduled. That is exactly the crash shape this case exists to
		// test - the old timing (killAfterReads=95, "one flush landed, a
		// second pending") merely estimated it with arithmetic that a
		// descheduled parent blew through silently (issue #2841).
		name:               "mid-stream",
		paceMS:             15,
		killAfterCommitted: 70,
		holdAt:             100,
		total:              400,
	},
}

// TestSIGKILL_PruningUpstream_NoGap is the sev-0 fix's central regression
// gate. It supersedes PR #2677's TestSIGKILL_PruningUpstream_ProducesGap,
// which demonstrated (and was designed to demonstrate) a genuine, structural
// gap in this exact crash window against a pruning upstream - see
// docs/postmortems/20260723-source-ack-persist-ordering.md for that finding.
// With the fix (docs/design-documents/20260723-source-ack-persist-ordering-fix.md,
// Approach A: the plugin ack is deferred until the resulting position is
// durably flushed, per-connector FIFO order preserved via source.go's
// pendingAcks/onPersistFlushed), the identical crash window - identical
// engine code, identical kill timing, identical pruning upstream that cannot
// redeliver behind its own last commit - must no longer be able to produce
// that gap: restarting must always resume from a position at or ahead of
// whatever the upstream has committed, never behind it.
//
// This test is verified to FAIL without the fix: temporarily reverting
// Source.Ack's ordering (moving the plugin ack back before persister.Persist)
// reproduces the exact OPEN_GAP_ERROR this test now asserts never happens -
// see the fix PR's description for that run's output.
func TestSIGKILL_PruningUpstream_NoGap(t *testing.T) {
	for _, tc := range sigkillCases {
		t.Run(tc.name, func(t *testing.T) {
			assertSigkillIsGapFree(t, tc, true)
		})
	}
}

// TestSIGKILL_DurableUpstream_NoGap is the counterfactual control for
// TestSIGKILL_PruningUpstream_NoGap: the IDENTICAL crash window, against the
// IDENTICAL engine code (pkg/connector.Source.Ack / Persister), but against
// an upstream that CAN redeliver behind its last commit (modeling a durable,
// replayable log such as Kafka). This upstream class was never able to
// produce a structural gap even before the fix (see the superseded PR
// #2677's TestSIGKILL_DurableUpstream_ProducesDuplicateNotGap) - keeping it
// here, with the fix applied, proves the fix didn't regress the
// already-safe case while closing the pruning-upstream one: both classes are
// now gap-free by the identical assertion, not by a different one per class.
func TestSIGKILL_DurableUpstream_NoGap(t *testing.T) {
	for _, tc := range sigkillCases {
		t.Run(tc.name, func(t *testing.T) {
			assertSigkillIsGapFree(t, tc, false)
		})
	}
}

// assertSigkillIsGapFree drives one SIGKILL scenario against an upstream of
// the given prune class and asserts the sev-0 invariants (1, 2, 3) all hold:
// no gap ever gets reported on resume (invariant 1: the plugin was never
// told to commit ahead of what's durable), no torn/corrupted position is
// ever read back (invariant 2), and the run still completes end-to-end
// despite the kill, committing every position exactly through total
// (invariant 3, at-least-once - duplicates are fine, gaps are not).
func assertSigkillIsGapFree(t *testing.T, tc sigkillCase, prune bool) {
	t.Helper()
	is := is.New(t)
	dir := t.TempDir()
	cfg := childConfig{
		dbDir:       dir + "/db",
		upstreamDir: dir + "/upstream",
		prune:       prune,
		paceMS:      tc.paceMS,
		total:       tc.total,
	}

	// The structural knobs apply ONLY to the first (killed) child. Their job
	// is to guarantee this case's precondition: persistDelayMS (mid-snapshot)
	// makes "no position persisted at kill time" structural, and holdAt
	// (mid-stream) bounds the kill point from above. The RESUMED child must
	// run with the real default debounce and no cap, or it would never flush
	// or run to completion either — which is not the scenario under test,
	// and would make the resume assertion vacuous.
	firstCfg := cfg
	firstCfg.persistDelayMS = tc.persistDelayMS
	firstCfg.holdAt = tc.holdAt

	first := spawnChild(t, firstCfg)
	if tc.killAfterCommitted > 0 {
		// Gate the kill on durable, flushed progress rather than a lagging
		// parent-side read count (the #2840 pattern). This wait can never
		// overshoot: firstCfg.holdAt caps what this child can ever produce
		// or commit, so the watermark is provably in [killAfterCommitted,
		// holdAt] when the kill lands.
		waitForUpstreamCommittedAtLeast(t, first, cfg.upstreamDir, tc.killAfterCommitted, 30*time.Second)
	} else {
		first.waitForReadCount(t, tc.killAfterReads, 30*time.Second)
	}
	first.sigkill(t)

	committedAtKill, err := openUpstreamStore(cfg.upstreamDir, cfg.prune)
	is.NoErr(err)
	watermarkAtKill, err := committedAtKill.Committed()
	is.NoErr(err)

	// Make this case's PRECONDITION explicit and self-diagnosing. mid-snapshot
	// exists to test a crash before Conduit persisted any position at all; if a
	// persister flush somehow landed before the kill, the run is no longer
	// exercising that scenario and any pass/fail below is meaningless.
	//
	// persistDelayMS should make that impossible, but this asserts it rather
	// than trusting it: if the premise is ever violated again, the failure says
	// so directly instead of surfacing as a confusing downstream mismatch. That
	// matters because this case has flaked twice in CI (#2534) and was never
	// reproducible locally — the next occurrence should identify itself.
	if tc.persistDelayMS > 0 && watermarkAtKill != 0 {
		t.Fatalf("precondition violated: mid-snapshot requires NO persisted position "+
			"at kill time, but the upstream watermark was already %d. A persister "+
			"flush beat the kill despite a %dms debounce, so this run did not test "+
			"the crash-before-first-checkpoint scenario at all.",
			watermarkAtKill, tc.persistDelayMS)
	}

	// mid-stream's precondition, stated the same way (the #2840 pattern): the
	// kill must land after at least one durable flush AND with nothing
	// committed past the production ceiling. The gate and the cap should make
	// both structural, but assert them rather than trusting them - a run that
	// lands outside the [killAfterCommitted, holdAt] bracket tests nothing,
	// and a future violation should identify itself instead of passing
	// vacuously.
	if tc.killAfterCommitted > 0 {
		if watermarkAtKill < tc.killAfterCommitted {
			t.Fatalf("precondition violated: mid-stream requires the kill to land after at "+
				"least one durable flush (watermark >= %d), but the watermark at kill time "+
				"was %d - the kill gate did not do what it claims.\n%s",
				tc.killAfterCommitted, watermarkAtKill, first.diagnostics())
		}
		if watermarkAtKill > tc.holdAt {
			t.Fatalf("precondition violated: mid-stream: the upstream watermark at kill time "+
				"(%d) exceeded the production ceiling holdAt (%d) - the child produced past "+
				"its cap, so the upper bound this case rests on is not in effect.\n%s",
				watermarkAtKill, tc.holdAt, first.diagnostics())
		}
	}

	second := spawnChild(t, cfg)
	second.waitExit(t, parentWaitExit)

	resumeLine, ok := second.line("RESUME_POSITION")
	is.True(ok)
	resumePos := parseResumePosition(t, resumeLine)

	// The core verdict, and this workstream's whole point: Conduit's own
	// durably-persisted resume position must never be behind what it already
	// told the plugin (and, for a pruning upstream, therefore the plugin's
	// own irreversible commit) it could consider committed. Before the fix,
	// this could go either way depending on the upstream's prune behavior;
	// after it, it must hold unconditionally - see assertSigkillIsGapFree's
	// doc and the two callers for why the same assertion now covers both
	// upstream classes.
	is.True(resumePos >= watermarkAtKill)

	// The structural form of the mid-stream case's "stale checkpoint" claim:
	// nothing past the ceiling was ever produced, so nothing past it was ever
	// flushed, so the resume position can never be past it either. This is a
	// SOFT cap-removal detector (under load the gate can fire with the
	// watermark as low as just over killAfterCommitted) - the DETERMINISTIC
	// detector is #2840's TestChild_HoldAt_CapsProductionBelowTotal
	// (property2_test.go, same seam, merged on main), whose HELD-marker wait
	// an uncapped child fails outright on any machine.
	if tc.holdAt > 0 && resumePos > tc.holdAt {
		t.Fatalf(
			"mid-stream (prune=%v): expected RESUME_POSITION (%d) to be at or behind the "+
				"production ceiling (holdAt %d) - a checkpoint that caught up past the ceiling "+
				"means the upper bound this case rests on is not in effect\n%s",
			prune, resumePos, tc.holdAt, second.diagnostics(),
		)
	}

	_, foundGap := second.line(markerOpenGap)
	if foundGap {
		gapLine, _ := second.line(markerOpenGap)
		t.Fatalf(
			"SEV-0 REGRESSION: chaosPlugin.Open reported a gap (resume position %d, "+
				"upstream committed watermark at kill time %d, prune=%v) - the "+
				"ack-follows-durable-flush ordering in pkg/connector/source.go (Approach A) "+
				"should make this structurally unreachable; re-verify Source.Ack/onPersistFlushed "+
				"before assuming this is safe.\n%s\n%s",
			resumePos, watermarkAtKill, prune, gapLine, second.diagnostics(),
		)
	}

	_, corrupt := second.line(markerCorruptPo)
	is.True(!corrupt) // invariant 2: no torn/corrupted position on restart

	_, done := second.line(markerDone)
	is.True(done) // invariant 3: at-least-once delivery completed through `total` despite the kill

	finalWatermark, err := openUpstreamStore(cfg.upstreamDir, cfg.prune)
	is.NoErr(err)
	committed, err := finalWatermark.Committed()
	is.NoErr(err)
	is.Equal(committed, tc.total) // every position 1..total was durably committed exactly once by the end
}

// parseResumePosition extracts the integer position from a "RESUME_POSITION
// <pos>" line (or 0 for "RESUME_POSITION" with an empty position, i.e. a
// genuinely fresh start with no persisted state at all).
func parseResumePosition(t *testing.T, line string) uint64 {
	t.Helper()
	fields := strings.Fields(line)
	// opencdc.Position.String() prints the literal "<nil>" for a nil
	// position (see conduit-commons/opencdc/position.go) - i.e. a genuinely
	// fresh start with nothing persisted yet.
	if len(fields) < 2 || fields[1] == "<nil>" {
		return 0
	}
	n, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		t.Fatalf("unparseable RESUME_POSITION line %q: %v", line, err)
	}
	return n
}
