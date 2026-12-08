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

// Package chaos is the repo's chaos-testing harness. It started (v0.19
// Workstream 7, DBZ-1) deliberately minimal — sized for one scenario family
// (a SIGKILL crash-safety test on the source connector's offset↔position
// bridge), not a generalized chaos framework; DBZ-1's own doc comment said
// that if a second scenario ever needed one, it should generalize from this
// package rather than build a speculative skeleton ahead of need.
//
// DBZ-2 Phase 1a (docs/design-documents/20260726-dbz2-cdc-correctness-suite.md)
// is that second scenario: it generalizes chaosPlugin (upstream.go) two ways
// — a two-phase snapshot/stream producer with a HANDOFF marker
// (snapshotK/snapshotPaceMS) and a multi-key partition producer
// (numKeys/ACK_ORDER) — both opt-in via zero-valued fields, so DBZ-1's
// original single-phase, single-key scenarios (sigkill_test.go) are
// unchanged. It adds three properties, still scoped to CDC correctness (not
// a general fault-injection framework — see the design doc's Non-goals):
//
//   - Property 1 (handoff_test.go): snapshot->stream continuity, a no-crash
//     smoke test. Deliberately NOT evidence that handoff is atomic — the
//     engine stores one opaque monotone position with no persisted boundary
//     state, so a clean run is near-tautological. Real handoff atomicity is
//     a connector property, deferred to DBZ-3 and the DBZ-2 contract.
//   - Property 2 (property2_test.go): at-least-once under SIGKILL at three
//     producer-timing points (mid-snapshot, mid-handoff, mid-position-write),
//     against both upstream prune classes. The engine exposes exactly two
//     post-crash resume states (empty, valid-stale) — mid-handoff is a
//     producer-pacing variant that collapses into one of those two, not a
//     fictional third "boundary" state; see resumeShape's doc comment.
//   - Property 3 (ordering_test.go): per-partition ack-delivery ordering.
//     Unlike Properties 1/2 this never crashes or restarts — it asserts
//     pkg/connector/source.go's onPersistFlushed delivers acks to the
//     plugin in strict Source.Ack call order, one Ack-call at a time, via a
//     real per-key delivery ledger (not just a max-position counter).
//
// DBZ-2 Phase 1b (per DeVaris's sign-off, 2026-07-26, PR #2692) adds the two
// cases Phase 1a deferred — both pulled forward because the AI-pipeline
// record-path work depends on the engine-side no-silent-drop gate:
//
//   - Property 4 transport half (property4_test.go, invariant 6): the one
//     property in this package that is not near-verbatim harness reuse. The
//     direct child.go read/ack loop (runReadAckLoop) deliberately bypasses
//     the funnel, DLQ, and any destination by calling src.Read/src.Ack
//     directly — so there was previously no routing path in this package to
//     assert invariant 6 against. property4_test.go stands up a real
//     pkg/lifecycle-poc/funnel.Worker (SourceTask wrapping the same real
//     *connector.Source Properties 1-3 use, via buildChild) with a small
//     transport-level drift-detection Task and a synthetic destination
//     behind a real funnel.DLQ, and drives a record carrying chaosPlugin's
//     synthetic drift/poison marker (metadataDriftKey, upstream.go) through
//     it under two funnel.DLQ configurations: always-route (the "DLQ"
//     policy) and never-route (the "halt" policy, DLQ effectively disabled —
//     see newFunnelHarness's doc for the exact dlqWindow semantics that
//     produce each). It is deliberately NOT a crash-safety scenario (no
//     SIGKILL, no cross-process re-exec) — it is a routing/ack/position
//     correctness property. Per the design doc's Q1 boundary, this is a
//     transport-level marker check, never a real schema/DDL engine; real
//     drift-policy application against a real database is DBZ-3's job.
//   - SIGTERM/invariant-7 (sigterm_test.go): the graceful-path complement to
//     Property 2's SIGKILL cases. It mirrors the cross-process child pattern
//     (runChildSigterm, child.go) but sends SIGTERM instead of SIGKILL,
//     asserting Source.Teardown's flush-and-wait-then-stopStream ordering
//     (source.go:249-326) actually drains the ack that was still deferred at
//     the moment the signal landed — no restart required, unlike the SIGKILL
//     cases' "eventually safe after a restart" guarantee. Because
//     runChildSigterm has no funnel.Worker serializing its read/ack loop
//     against Teardown, it reconstructs that same discipline directly
//     (processingMu, mirroring worker.go's processingLock) — see its doc
//     comment for why Source.Teardown's own doc explicitly delegates that
//     guarantee to the caller.
//
// arch-v2 recovery-loop chaos (recovery_test.go, recovery_child.go, PR-3 of
// the arch-v2 recovery epic, feat/archv2-recovery-port) is a different layer
// than every scenario above: instead of driving pkg/connector.Source
// directly (or, for Property 4, a funnel.Worker without the pkg/lifecycle-poc
// Service on top), it builds a REAL pkg/lifecycle-poc.Service around a real
// funnel.Worker, so a SIGKILL exercises the error-recovery loop itself
// (Service.recoverPipeline / StartWithBackoff / runPipeline's recovery arm,
// pkg/lifecycle-poc/service.go) - composed ON TOP OF, not instead of, the
// connector/persister durability boundary the SIGKILL cases above already
// prove gap-free. It targets two crash windows pkg/lifecycle-poc/
// service_test.go's in-process TestServiceLifecycle_Recovery_* tests cannot
// reach (the process never actually dies in those tests): parked in the
// recovery backoff wait (StartWithBackoff's time.After select), and mid the
// recovered run (after Recovering -> Running again, while the second run is
// actively processing). Its own two synthetic plugins
// (recoverySourcePlugin/recoveryDestinationPlugin, recovery_child.go) are a
// separate pair from chaosPlugin/upstream.go's - kept deliberately isolated
// from Properties 1-4's shared producer rather than extending it, since this
// scenario needed a capability (injecting a transient stream error partway
// through a run, to drive the recovery loop) chaosPlugin never needed and a
// durable destination-side delivery ledger (deliveryLog) no earlier scenario
// needed either. See recovery_test.go's own package-level doc comment for
// the exact invariant assertions and an honest statement of what this
// scenario does and does not prove about a hard crash.
//
// Batched-source chaos (batched_source_test.go) runs the real conduit binary on
// both pipeline engines with the built-in file source at its SDK v0.18 default
// (sdk.batch.size 100, sdk.batch.delay 0) and checks invariants 1, 3 and 7 for
// default source batching: SIGKILL while the SDK holds read-ahead, SIGKILL after
// destination writes but before the position persists (replay bounded by the
// persister window), a SIGKILL timed just after the persister's first flush
// with a slow destination (a position persisted ahead of the write would lose
// records), and SIGTERM mid-stream with a no-loss, no-duplicate resume. Each
// test asserts the resolved batch mode from the SDK's startup log line.
//
// # What this package tests, and why the real Debezium wrapper isn't here
//
// The workstream's motivating question is about
// ConduitIO/conduit-kafka-connect-wrapper (a real Debezium Postgres connector
// running inside Conduit): does its ack->commit ordering survive a `kill -9`
// mid-snapshot or mid-stream without losing or duplicating records? That
// wrapper is a separate JVM repo with a real Postgres dependency, and is not
// checked out in this repository's module — it cannot be driven from a Go
// test here.
//
// What CAN be tested here, with full fidelity, is the Go engine code the
// wrapper (and every other v1-protocol, out-of-process connector) depends on:
// pkg/connector.Source.Ack and pkg/connector.Persister. Reading
// pkg/connector/source.go:207-238 shows the exact sequence a crash can land
// in the middle of:
//
//  1. Source.Ack sends the ack to the plugin (source.go:218) — for the
//     wrapper, this is what drives Debezium's task.commitRecord/task.commit,
//     which durably (and, critically, IRREVERSIBLY from Conduit's point of
//     view) advances Postgres's replication-slot confirmed LSN.
//  2. ONLY AFTER that send succeeds does Source.Ack update its own state and
//     call persister.Persist (source.go:223-235) — and Persister.Persist
//     (persister.go:137-170) does NOT write through: it batches the change
//     and flushes asynchronously after DefaultPersisterDelayThreshold (1s) or
//     DefaultPersisterBundleCountThreshold (10k items), whichever comes
//     first.
//
// So there is a real, ~1-second (or 10k-record) window after Conduit tells a
// plugin "you may durably commit this" during which Conduit's OWN record of
// "where we are" has not yet reached durable storage. A `kill -9` inside that
// window is exactly what this package's tests target — with a plain
// wall-clock delay, not a deterministic kill-hook, because the window is wide
// enough (~1s) that timing it precisely isn't necessary.
//
// # Why "gap or duplicate" depends on the plugin, and this package tests both
//
// Whether that crash window is merely wasteful (Conduit re-delivers a few
// already-committed records as harmless duplicates — fine, at-least-once) or
// actually loses data (an unrecoverable GAP) depends entirely on whether the
// plugin's backing system can still supply data from BEFORE its own most
// recent commit. A Kafka-like log can. A Postgres replication slot, whose WAL
// segments are eligible for recycling once the slot's confirmed_flush_lsn
// advances past them, may not be able to — and real Postgres surfaces that
// as a hard error ("requested WAL segment ... has already been removed"),
// not a silent skip.
//
// Since the real wrapper+Postgres isn't available here, sigkill_test.go
// drives BOTH assumptions against the identical engine code path, via a
// synthetic upstreamStore (upstream.go) with a `prune` flag:
//
//   - prune=false (durable/Kafka-like upstream): the crash window must
//     produce, at most, harmless duplicate re-delivery. No gap, ever.
//   - prune=true (Postgres-replication-slot-like upstream): the SAME crash
//     window, in the SAME engine code, is shown to make a GAP structurally
//     reachable — Source.Open, on restart, is asked to resume from a
//     position the upstream has already discarded.
//
// The verdict this package's tests establish is therefore conditional and
// precise, not a blanket "crash-safe" or "not crash-safe" claim: Conduit's own
// ack-before-persist ordering provides no protection on its own — safety
// depends entirely on the connected plugin's ability to redeliver behind its
// last commit, which for a real Debezium-Postgres connector is not
// guaranteed. See the PR description's failure-mode analysis for the full
// walk of the ack->commit->persist sequence and what each crash point does.
//
// Store fault injection (storefault_test.go, store_fault.go, #2925): the
// child can wrap its badger DB so connector-state writes start failing after
// a set number (childConfig.storeFailAfter). That covers the one failure the
// crash scenarios above cannot: a position write that fails while the
// process stays up. The acks for that write must be withheld, so a SIGKILL
// and restart afterwards still finds no gap against a pruning upstream.
//
// Standalone SIGTERM (standalone_batch_sigterm_test.go, #3092): the one
// scenario that runs the real cmd/conduit binary with a real standalone
// plugin (testdata/standalonelog, the log connector built against this
// module's connector SDK pin), because the bug it guards lived in the SDK's
// destination adapter behind the plugin's Stop RPC. A drained pipeline with
// SDK batching must exit promptly on SIGTERM with no stop error (invariant 7)
// and with every record written (invariant 3). Bumping the SDK pin re-runs
// it, since go.mod is on the chaos workflow's data-path list.
//
// Source failure racing a graceful stop (sigterm_source_failure_test.go,
// #2977): the lifecycle child from recovery_child.go, run on the default
// engine (pkg/lifecycle) instead of arch-v2. Its source fails while the
// destination still holds acks, so the failed source node is still draining
// when SIGTERM arrives and runs the runtime's own shutdown (StopAll, then
// Wait). The process must exit within a bound and a restart must replay what
// was not acked (invariants 3 and 7). This is the end-to-end form of #2969,
// which hung exactly there.
//
// Fan-out deep clone (fanout_deepclone_sigkill_test.go,
// fanout_deepclone_child.go, #3151): the whole engine (conduit.Runtime, classic
// and arch-v2) with one file source fanned out to three file destinations, two
// of them with a custom.javascript processor that edits nested arrays, maps and
// bytes of its record in place, SIGKILLed mid-stream and restarted on the same
// database. Every destination file is compared record by record with the exact
// value that destination must hold, so an opencdc.Record.Clone that shares
// nested data between branches shows as one branch writing another's edit,
// and the persisted source position (invariant 1) and the restarted run's
// coverage (invariant 3) are checked as in the cases above.
//
// Fan-out sibling nack (fanout_nack_order_sigkill_test.go, fanout_child.go,
// #3323): arch-v2 funnel.Worker fanned out to a batching destination (size 50)
// and a destination that fails every 5th position, with a DLQ that accepts
// every nack and a 5ms persister debounce. SIGKILLed while the batching
// destination holds a partial buffer, then restarted on the same state. The
// batching destination must hold every position, and every position must be in
// the other destination or the DLQ (invariants 1 and 3). Before the fix the
// sibling's nack acked the source past the buffer and the restart resumed after
// it: positions 101-120 were lost on 5 of 5 runs.
//
// Batch processor (batch_processor_sigkill_test.go, batch_processor_child.go,
// #3016): the arch-v2 lifecycle scenario of recovery_child.go with one processor
// that has the batch surface (sdk.BatchProcessor) between a source that sends 8
// records per response and the destination. The processor holds each
// ProcessBatch call for 150ms and the child is SIGKILLed with the third batch
// inside it, then restarted on the same state. Nothing the upstream ledger
// committed at the kill may be missing from the destination (invariant 1), every
// position 1..total must reach the destination at least once after the restart
// (invariant 3), each run's destination writes must be in strictly increasing
// position order (invariant 4), and the engine must have called ProcessBatch,
// never the Process fallback.
package chaos
