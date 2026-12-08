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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/matryer/is"
)

// TestSIGKILL_BatchProcessor_CrashMidBatch proves the processor batch API
// (docs/design-documents/20261016-processor-batch-api.md) keeps invariants 1, 3
// and 4 across a hard crash. A processor with the batch surface sits between the
// source and the destination, and the child is SIGKILLed while a batch is inside
// its ProcessBatch call: the source has handed those records over, nothing
// downstream has seen them, and nothing is acked for them.
//
//   - Invariant 1 at the kill (assertRecoveryInvariantsAtKill): every position the
//     upstream ledger had committed at the kill was already durably delivered, so
//     the processor stage acked nothing early.
//   - Invariant 3 after the restart (assertRecoveryInvariantsAfterRestart): the
//     upstream ledger reaches exactly total and the destination's delivery ledger
//     covers every position 1..total at least once. Records of the batch that was
//     in the processor are redelivered, never lost.
//   - Invariant 4: within each run the destination writes positions in strictly
//     increasing order, so a batch call did not reorder records.
//
// The engine must take ProcessBatch, not the Process fallback; both runs assert
// the fallback was never reached.
func TestSIGKILL_BatchProcessor_CrashMidBatch(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	cfg := lcChildConfig{
		dbDir:            dir + "/db",
		upstreamDir:      dir + "/upstream",
		mainDir:          dir + "/main-delivered",
		dlqDir:           dir + "/dlq-delivered",
		total:            64,
		paceMS:           2,
		srcBatch:         8,  // the source sends 8 records per response, so the processor sees batches
		holdAt:           48, // hard ceiling on this process's production; see lcChildConfig.holdAt
		minDelayMS:       20,
		maxDelayMS:       20,
		batchProcessorMS: 150, // each ProcessBatch call holds its batch for 150ms: a wide window for the kill
		graceful:         false,
	}

	first := spawnLCChild(t, cfg)
	// Three calls have started: at least two batches went through the processor
	// and the third is inside ProcessBatch right now (it holds for 150ms).
	waitForBatchCalls(t, first, 3, 20*time.Second)
	first.sigkill(t)
	t.Logf("batch calls before the kill (sizes): %v", first.linesWithPrefix(markerLCBatchEnter+" "))

	committedAtKill := assertRecoveryInvariantsAtKill(t, cfg)
	is.True(committedAtKill < cfg.total)
	assertBatchPathAndOrder(t, first)

	second := spawnLCChild(t, batchProcessorRestart(cfg))
	second.waitExit(t, parentWaitExit)
	_, done := second.line(markerLCDone)
	is.True(done)

	assertRecoveryInvariantsAfterRestart(t, cfg)
	assertBatchPathAndOrder(t, second)
	_, calledBatch := second.line(markerLCBatchEnter)
	is.True(calledBatch) // the restart went through the batch surface too
}

// waitForBatchCalls blocks until the child has started n ProcessBatch calls.
func waitForBatchCalls(t *testing.T, cp *childProcess, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cp.progressCount(markerLCBatchEnter+" ") >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d ProcessBatch calls (saw %d)\n%s", n, cp.progressCount(markerLCBatchEnter+" "), cp.diagnostics())
}

// assertBatchPathAndOrder checks one run of the child: the Process fallback was
// never called, and the destination wrote positions in strictly increasing order.
func assertBatchPathAndOrder(t *testing.T, cp *childProcess) {
	t.Helper()
	if l, ok := cp.line("LC_BATCH_FALLBACK"); ok {
		t.Fatalf("the engine called Process on a processor with the batch surface: %q\n%s", l, cp.diagnostics())
	}
	var prev uint64
	for _, l := range cp.linesWithPrefix(markerLCDestWrite + " ") {
		pos, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(l, markerLCDestWrite+" ")), 10, 64)
		if err != nil {
			t.Fatalf("destination write line %q does not carry a position: %v", l, err)
		}
		if pos <= prev {
			t.Fatalf("invariant 4: the destination wrote position %d after %d: the batch call reordered records\n%s", pos, prev, cp.diagnostics())
		}
		prev = pos
	}
}

// batchProcessorRestart is the graceful restart of a crashed batch-processor
// child: same directories and total, run to completion with a short hold.
func batchProcessorRestart(cfg lcChildConfig) lcChildConfig {
	return lcChildConfig{
		dbDir:            cfg.dbDir,
		upstreamDir:      cfg.upstreamDir,
		mainDir:          cfg.mainDir,
		dlqDir:           cfg.dlqDir,
		total:            cfg.total,
		paceMS:           cfg.paceMS,
		srcBatch:         cfg.srcBatch,
		minDelayMS:       10,
		maxDelayMS:       10,
		batchProcessorMS: 5,
		graceful:         true,
	}
}
