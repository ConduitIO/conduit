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
	"testing"
	"time"

	"github.com/matryer/is"
)

// TestSIGKILL_WriteAhead_CrashWithAcksWithheld is the crash case of the
// write-ahead (#2990, docs/design-documents/
// 20261202-archv2-withheld-acks-and-bounded-shutdown.md). The destination models
// a connector that buffers: it durably records every record at once and
// acknowledges only whole groups of 16. With one source batch per record and no
// engine batching, the engine can only make progress by writing ahead of the
// acks: on a version that waits for each write's acks the destination holds
// record 1 forever, never sees record 2, and this test times out waiting for
// records beyond the first group.
//
// The child is SIGKILLed while records past the last complete group are durable
// at the destination and unacked, that is, in the middle of the write-ahead.
// Invariant 1 at the kill: nothing may be committed upstream beyond the last
// group the destination acknowledged (32), however many records it holds
// durably. Invariant 3 after a restart against a normal destination: every
// position through the total is delivered at least once and the upstream
// reaches the total: the unacked tail replays, nothing is lost.
func TestSIGKILL_WriteAhead_CrashWithAcksWithheld(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	const (
		group = 16
		// The destination acks 16 and 32; the producer stops at 40 so the kill
		// window (36 or more recorded, at most 32 acked) is bounded by
		// construction, as holdAt documents.
		recordedAtKill = 36
		lastAckedGroup = 32
	)
	cfg := lcChildConfig{
		dbDir:        dir + "/db",
		upstreamDir:  dir + "/upstream",
		mainDir:      dir + "/main-delivered",
		dlqDir:       dir + "/dlq-delivered",
		total:        64,
		paceMS:       3,
		holdAt:       40,
		destAckEvery: group,
		minDelayMS:   20,
		maxDelayMS:   20,
		graceful:     false,
	}

	first := spawnLCChild(t, cfg)
	waitForDelivered(t, first, cfg.mainDir, recordedAtKill, 15*time.Second)
	first.sigkill(t)

	committedAtKill := assertRecoveryInvariantsAtKill(t, cfg)
	is.True(committedAtKill <= lastAckedGroup) // invariant 1: nothing past the destination's last ack
	is.True(committedAtKill < cfg.total)

	restart := lcChildConfig{
		dbDir: cfg.dbDir, upstreamDir: cfg.upstreamDir, mainDir: cfg.mainDir, dlqDir: cfg.dlqDir,
		total: cfg.total, paceMS: cfg.paceMS, failAt: 0,
		minDelayMS: 10, maxDelayMS: 10, graceful: true,
	}
	second := spawnLCChild(t, restart)
	second.waitExit(t, parentWaitExit)
	_, done := second.line(markerLCDone)
	is.True(done)

	assertRecoveryInvariantsAfterRestart(t, cfg)
}

// waitForDelivered waits until the destination's delivery log holds at least
// want distinct positions.
func waitForDelivered(t *testing.T, cp *childProcess, mainDir string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := 0
	for time.Now().Before(deadline) {
		log, err := openDeliveryLog(mainDir)
		if err != nil {
			t.Fatalf("open delivery log %s: %v", mainDir, err)
		}
		positions, err := log.Positions()
		if err != nil {
			t.Fatalf("read delivery log: %v\n%s", err, cp.diagnostics())
		}
		if last = len(positions); last >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for the destination to record %d records (saw %d): the engine is not writing ahead of the withheld acks\n%s",
		want, last, cp.diagnostics())
}
