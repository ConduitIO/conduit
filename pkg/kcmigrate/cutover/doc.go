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

// Package cutover is `conduit migrate kafka-connect --cutover` for a Debezium
// Postgres connector: it takes the lock, journals each step, checks the
// offset-independent preconditions, creates Conduit's publication and
// replication slot (the "fresh" slot strategy), and hands off from Debezium
// to Conduit with an overlap.
//
// The steps up to slot_created follow
// docs/design-documents/20261012-migrate-debezium-postgres-offset-import.md
// ("The CLI owns slot creation", "Mutual exclusion", "Crash-safe cutover").
// The steps after it follow
// docs/design-documents/20261204-debezium-postgres-cutover-overlap-handoff.md:
// [Prepared.Continue] waits until Debezium's committed lsn_commit and its
// slot are both at or past C (Conduit's slot's consistent point), checks at
// that pass that Debezium's task did not restart since Prepare and its config
// is unchanged and cannot skip records, then waits for Debezium to be stopped
// (by the CLI with --stop-connector, or by the operator), checks what it
// captures once more, and journals handed_off with its final offset. Writing
// and starting the pipeline from C are the next part.
//
// # Core types
//
//   - [Journal] is <pipeline>.cutover.json: written by temp file, fsync,
//     rename and directory fsync, mode 0600, and the only record of what this
//     cutover created.
//   - [Session] is one replication connection that holds the locks (temporary
//     physical replication slots, dropped by Postgres when the session ends)
//     and creates Conduit's slot.
//   - [Prepare] runs the steps and returns a [Prepared] that still holds the
//     session.
//
// # Invariants
//
// Invariant 3: nothing up to slot_created can lose a record, because Debezium
// keeps running. After it, Conduit's slot holds every change committed at or
// after C whatever Debezium does, and the pass proves Debezium delivered
// every change committed before C (it refuses settings under which Debezium
// can skip a record and move its offset, failure_skips_records, and a task
// restarted between Prepare and the pass, connector_changed). Changes between
// C and Debezium's last write arrive twice: at-least-once. Invariant 4: the
// handoff completes only once Debezium is STOPPED with no task and its slot
// has no walsender, and a connector running again after it is refused
// (connector_running). What this package must never do is let a later
// step believe a slot is Conduit's when it is not, or start a pipeline on a
// slot whose start it cannot prove. So a slot with Conduit's name and no
// journal is refused (slot_unowned), a journalled slot that moved is refused
// (slot_advanced), and an orphaned walsender is never terminated.
//
// Invariant 5: the journal is replaced atomically. A SIGKILL at any instant
// leaves the previous complete journal or the new complete one, never a torn
// file, and a leftover temporary file is ignored.
//
// Fail closed: every create error of a lock other than "held" is
// lock_unavailable; a journal that does not parse or does not match is
// journal_invalid; nothing is created before the lock and the preflight
// passed.
package cutover
