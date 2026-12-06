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

//go:build linux || darwin

package chaos

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// SMT halting chaos (A4 of docs/design-documents/20261110-kafka-connect-smt-pack.md).
//
// `conduit migrate kafka-connect` emits an `error` processor with
// `code: smt.record_rejected` for a record Kafka Connect itself fails (a
// ValueToKey on a null value, for one). Kafka Connect's reference behaviour is
// errors.tolerance=none: the task stops. Under Conduit's DEFAULT dead-letter
// queue (window 1, threshold 0) a processor error is a refused nack, and before
// the code was on the engine-fatal list both engines went Recovering and read
// the same record again without end (#2997).
//
// These tests run the real conduit binary with the built-in file source and
// destination, no DLQ settings, and `--pipelines.exit-on-degraded` so that the
// process exits when the pipeline degrades. They assert, on both engines:
//
//   - the pipeline ends Degraded with smt.record_rejected: the process exits
//     with an error naming the code, and never logs Recovering (the loop);
//   - the failing record is never delivered, and the persisted position never
//     covers it (invariants 1 and 3): after the failure is remediated (the
//     processor removed, as the runbook says) a restart over the same state
//     delivers every record, so nothing before or after the failing one was
//     lost.
//
// Without the code on the engine-fatal list the first test never sees the
// process exit: the pipeline sits in Recovering and the test fails on its
// bound. Removing the `code` setting from the error processor makes the test's
// config fail at start.

const (
	smtHaltTotal  = 600
	smtHaltRecord = 300
	// smtHaltBound is generous: a degrade takes a second or two; the recovery
	// loop it replaces never ends.
	smtHaltBound = 60 * time.Second
)

// smtHaltingDir is batchedDir plus an error processor on the pipeline that
// fails the record numbered smtHaltRecord with the SMT code, the shape migrate
// emits (a condition on the record, a fixed message naming the alias).
func smtHaltingDir(t *testing.T) string {
	t.Helper()
	dir := batchedDir(t, batchedOpts{lines: smtHaltTotal})
	path := filepath.Join(dir, "pipelines", "p.yaml")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	proc := `    processors:
      - id: smt-reject
        plugin: error
        condition: '{{ eq (printf "%s" .Payload.After) "` + itoa(smtHaltRecord) + `" }}'
        settings:
          code: smt.record_rejected
          message: "transform valueToKey: record rejected, as Kafka Connect rejects it"
`
	if err := os.WriteFile(path, append(b, proc...), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestSMTRecordRejected_DefaultDLQ_DegradesWithCode(t *testing.T) {
	conduitBin, _ := buildStandaloneBinaries(t)
	for _, eng := range batchedEngines {
		t.Run(eng.name, func(t *testing.T) {
			dir := smtHaltingDir(t)

			first := startConduit(t, conduitBin, dir, "never",
				append([]string{"--pipelines.exit-on-degraded=true"}, eng.flags...)...)
			select {
			case <-first.exited:
			case <-time.After(smtHaltBound):
				t.Fatalf("the pipeline did not degrade within %s: it is replaying the rejected record (the recovery loop of #2997)\n%s",
					smtHaltBound, first.output())
			}
			out := first.output()
			if first.err == nil {
				t.Fatalf("conduit exited cleanly; want an exit because the pipeline degraded\n%s", out)
			}
			if !strings.Contains(out, "smt.record_rejected") {
				t.Fatalf("the degraded status does not carry the code smt.record_rejected\n%s", out)
			}
			if strings.Contains(out, "Recovering") || strings.Contains(out, "recovering") {
				t.Fatalf("the pipeline went Recovering before it degraded: a deterministic failure must not replay\n%s", out)
			}

			// Invariants 1 and 3: the rejected record was not delivered, so it
			// cannot have been acked.
			trimTornTail(t, dir)
			delivered := countsOf(sequence(t, dir))
			if delivered[smtHaltRecord] != 0 {
				t.Fatalf("the rejected record %d was delivered", smtHaltRecord)
			}
			past := 0
			for n := range delivered {
				if n > smtHaltRecord {
					past++
				}
			}
			t.Logf("delivered %d distinct records before the degrade, %d of them past the rejected one", len(delivered), past)

			// Remediation per the runbook: remove the failing processor and
			// restart over the same state. Nothing may be missing afterwards.
			path := filepath.Join(dir, "pipelines", "p.yaml")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			cut := strings.Index(string(b), "    processors:\n")
			if cut < 0 {
				t.Fatal("pipeline file has no processors block to remove")
			}
			if err := os.WriteFile(path, b[:cut], 0o600); err != nil {
				t.Fatal(err)
			}
			second := startConduit(t, conduitBin, dir, "never", eng.flags...)
			waitComplete(t, second, dir, rangeOf(1, smtHaltTotal))
			second.sigterm(t)
			requireNoTornTail(t, dir)
		})
	}
}
