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
	"testing"
	"time"

	"github.com/matryer/is"
)

// TestSIGKILL_AckParkedOnBytes SIGKILLs a source whose Ack is parked on the
// ack backlog's byte bound, after flush-on-wait made the backlog durable and
// while the plugin has stopped taking acks (see ack_bytecap_child.go). The
// restart must hold the sev-0 invariants the other SIGKILL cases hold:
//
//   - Invariant 1: the persisted resume position is never behind what the
//     plugin was told to commit (the upstream watermark at kill time). The
//     plugin received exactly stallAfter positions, and they were acked only
//     after their own write was durable.
//   - Invariant 2: no torn or corrupted position on restart.
//   - Invariant 3: the run completes through total, no gap marker, every
//     position committed (duplicates would be fine, gaps are not).
//
// It runs against a pruning and a durable upstream, like the DBZ-1 cases.
func TestSIGKILL_AckParkedOnBytes(t *testing.T) {
	for _, prune := range []bool{true, false} {
		name := "durable upstream"
		if prune {
			name = "pruning upstream"
		}
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			dir := t.TempDir()
			const (
				pad        = 256 << 10 // 512 positions fill the 128 MiB cap
				stallAfter = 5
				total      = 2000
			)
			cfg := childConfig{
				dbDir:       dir + "/db",
				upstreamDir: dir + "/upstream",
				prune:       prune,
				total:       total,
			}
			firstCfg := cfg
			firstCfg.persistDelayMS = 600_000 // only flush-on-wait can make anything durable

			first := spawnChildWithEnv(t, append(firstCfg.env(),
				envByteCapMode+"="+envValueTrue,
				envByteCapPad+"="+strconv.Itoa(pad),
				envByteCapStallAt+"="+strconv.Itoa(stallAfter),
			))
			first.waitForMarker(t, markerByteParked, 90*time.Second)
			waitForUpstreamCommittedAtLeast(t, first, cfg.upstreamDir, stallAfter, 30*time.Second)
			first.sigkill(t)

			up, err := openUpstreamStore(cfg.upstreamDir, cfg.prune)
			is.NoErr(err)
			watermarkAtKill, err := up.Committed()
			is.NoErr(err)
			// Structural: the plugin stopped receiving after stallAfter positions,
			// so nothing past it was ever acked or committed.
			is.Equal(watermarkAtKill, uint64(stallAfter))

			second := spawnChild(t, cfg)
			second.waitExit(t, parentWaitExit)

			resumeLine, ok := second.line("RESUME_POSITION")
			is.True(ok)
			resumePos := parseResumePosition(t, resumeLine)
			is.True(resumePos >= watermarkAtKill) // invariant 1
			// The kill came after the flush-on-wait write landed (the marker needs
			// a non-zero persisted position), so the resume is not a fresh start.
			is.True(resumePos > watermarkAtKill)

			if _, gap := second.line(markerOpenGap); gap {
				t.Fatalf("SEV-0 REGRESSION: the plugin reported a gap after a SIGKILL with an Ack parked on bytes\n%s", second.diagnostics())
			}
			_, corrupt := second.line(markerCorruptPo)
			is.True(!corrupt) // invariant 2
			_, done := second.line(markerDone)
			is.True(done) // invariant 3

			final, err := openUpstreamStore(cfg.upstreamDir, cfg.prune)
			is.NoErr(err)
			committed, err := final.Committed()
			is.NoErr(err)
			is.Equal(committed, uint64(total))
		})
	}
}
