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
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/lifecycle-poc/funnel"
	"github.com/matryer/is"
)

// The funnel-level flush-count test for the ack backlog's byte bound
// (docs/design-documents/20261130-bounded-source-ack-backlog.md, "Amendment: a
// byte bound"). Flush-on-wait's no-storm and no-lost-request arguments assume
// that acks on one source are serialized across every caller the funnel has:
// inline acks, sub-batch acks, ackBehind (deferOrdered), the run-completion
// ledger of a fan-out, and a batching destination's ack queue. The
// connector.Source-level tests cannot show that; this one runs a real
// connector.Source, with a real persister over badger, behind a real
// funnel.Worker for each of those shapes.
//
// What it asserts, per shape:
//   - No lost request: the pipeline reaches the end although the persister's
//     timer is 10 minutes, so only flush-on-wait can make the byte-capped
//     backlog durable. A request that is lost leaves the Ack parked and the
//     test times out.
//   - No storm: the connector-state writes stay within the argued bound,
//     registered bytes / (cap - largest Ack), plus the writes a source makes
//     outside the ack path. A flush per registration would be in the hundreds.
//   - Invariants 1 and 3 end to end: after a graceful stop the persisted
//     position and the upstream watermark are both the last position.

// countingStateDB counts connector-state writes, one per persister flush that
// carries this source.
type countingStateDB struct {
	database.DB
	writes atomic.Int64
}

func (d *countingStateDB) Set(ctx context.Context, key string, value []byte) error {
	if strings.HasPrefix(key, connectorKeyPrefix) {
		d.writes.Add(1)
	}
	return d.DB.Set(ctx, key, value)
}

// countDest is a funnel.Destination that counts records and retains no
// positions: with padded positions, retaining them would hold gigabytes.
type countDest struct {
	id        string
	delivered atomic.Int64
	mu        sync.Mutex
	pending   []connector.DestinationAck
}

func (d *countDest) ID() string                     { return d.id }
func (d *countDest) Open(context.Context) error     { return nil }
func (d *countDest) Teardown(context.Context) error { return nil }
func (d *countDest) Errors() <-chan error           { return make(chan error) }

func (d *countDest) Write(_ context.Context, recs []opencdc.Record) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.delivered.Add(int64(len(recs)))
	for _, r := range recs {
		d.pending = append(d.pending, connector.DestinationAck{Position: r.Position})
	}
	return nil
}

func (d *countDest) Ack(context.Context) ([]connector.DestinationAck, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	acks := d.pending
	d.pending = nil
	return acks, nil
}

// nackEveryNth nacks every nth record. The DLQ window is disabled, so each is
// routed to the DLQ and the batch is split into sub-batches, which are acked
// piecewise (Worker.Nack's source Ack of the successfully handled prefix, then
// the sub-batch acks).
type nackEveryNth struct {
	id string
	n  int
}

func (t *nackEveryNth) ID() string                  { return t.id }
func (t *nackEveryNth) Open(context.Context) error  { return nil }
func (t *nackEveryNth) Close(context.Context) error { return nil }

func (t *nackEveryNth) Do(_ context.Context, b *funnel.Batch) error {
	for i, r := range b.ActiveRecords() {
		if pos, _ := decodePosition(r.Position); pos%uint64(t.n) == 0 {
			b.Nack(i, cerrors.New("chaos: nacked to split the batch"))
		}
	}
	return nil
}

func TestFunnel_ByteWaitFlushCount(t *testing.T) {
	const (
		pad       = 256 << 10 // 512 positions fill the 128 MiB cap
		perBatch  = 8
		total     = 1200
		batchSize = 16
	)
	capBytes := int64(connector.DefaultSourceAckBacklogBytes)
	oneAck := int64(perBatch * pad)
	// Registered bytes / (cap - largest Ack), plus: the first request, the
	// final partial window, the teardown flush and the source's lifecycle
	// persist.
	bound := int64(total)*int64(pad)/(capBytes-oneAck) + 4

	type shape struct {
		name  string
		build func(logger log.CtxLogger, dests []*countDest) *funnel.TaskNode // returns the first task's Next
		dests int
		// wantDelivered is what every destination must have written.
		wantDelivered int64
	}
	shapes := []shape{
		{
			name: "inline acks", dests: 1, wantDelivered: total,
			build: func(l log.CtxLogger, d []*countDest) *funnel.TaskNode {
				return &funnel.TaskNode{Task: funnel.NewDestinationTask("dest", d[0], l, funnel.NoOpConnectorMetrics{})}
			},
		},
		{
			name: "sub-batch acks", dests: 1, wantDelivered: total - total/4,
			build: func(l log.CtxLogger, d []*countDest) *funnel.TaskNode {
				dest := &funnel.TaskNode{Task: funnel.NewDestinationTask("dest", d[0], l, funnel.NoOpConnectorMetrics{})}
				return &funnel.TaskNode{Task: &nackEveryNth{id: "nack", n: 4}, Next: []*funnel.TaskNode{dest}}
			},
		},
		{
			name: "batching destination, ackBehind", dests: 1, wantDelivered: total,
			build: func(l log.CtxLogger, d []*countDest) *funnel.TaskNode {
				return &funnel.TaskNode{Task: funnel.NewBatchingDestinationTask("dest", d[0], l, funnel.NoOpConnectorMetrics{}, batchSize, 20*time.Millisecond)}
			},
		},
		{
			name: "fan-out, run ledger", dests: 2, wantDelivered: total,
			build: func(l log.CtxLogger, d []*countDest) *funnel.TaskNode {
				a := &funnel.TaskNode{Task: funnel.NewDestinationTask("dest-a", d[0], l, funnel.NoOpConnectorMetrics{})}
				b := &funnel.TaskNode{Task: funnel.NewBatchingDestinationTask("dest-b", d[1], l, funnel.NoOpConnectorMetrics{}, batchSize, 20*time.Millisecond)}
				return &funnel.TaskNode{Task: &nackEveryNth{id: "pass", n: 1 << 40}, Next: []*funnel.TaskNode{a, b}}
			},
		},
	}

	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			is := is.New(t)
			// atomic: a previous subtest's producer goroutine can still be reading it
			positionPadBytes.Store(int64(pad))
			t.Cleanup(func() { positionPadBytes.Store(0) })
			dir := t.TempDir()

			counting := &countingStateDB{}
			cfg := childEnv{
				dbDir:          dir + "/db",
				upstreamDir:    dir + "/upstream",
				total:          total,
				persistDelayMS: 600_000, // only flush-on-wait can make the backlog durable
				dbWrap: func(db database.DB) database.DB {
					counting.DB = db
					return counting
				},
			}
			built, err := buildChild(context.Background(), cfg)
			is.NoErr(err)
			built.plugin.batchSize = perBatch

			logger := log.Nop()
			dests := make([]*countDest, sh.dests)
			for i := range dests {
				dests[i] = &countDest{id: "dest"}
			}
			next := sh.build(logger, dests)
			srcTask := funnel.NewSourceTask("source", built.src, logger, funnel.NoOpConnectorMetrics{})
			srcNode := &funnel.TaskNode{Task: srcTask, Next: []*funnel.TaskNode{next}}
			dlq := funnel.NewDLQ("dlq", &countDest{id: "dlq"}, logger, funnel.NoOpConnectorMetrics{}, 0, 0)
			worker, err := funnel.NewWorker(srcNode, dlq, logger, noop.Timer{})
			is.NoErr(err)
			is.NoErr(worker.Open(context.Background()))

			doErr := make(chan error, 1)
			go func() { doErr <- worker.Do(context.Background()) }()

			deadline := time.Now().Add(90 * time.Second)
			for {
				done := true
				for _, d := range dests {
					done = done && d.delivered.Load() >= sh.wantDelivered
				}
				if done {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("lost request: the pipeline did not finish (delivered %d of %d) although only flush-on-wait can make the byte-capped backlog durable",
						dests[0].delivered.Load(), sh.wantDelivered)
				}
				time.Sleep(5 * time.Millisecond)
			}

			// Before the graceful stop: the writes made by flush-on-wait alone.
			writes := counting.writes.Load()
			t.Logf("%s: %d connector-state writes for %d positions (bound %d)", sh.name, writes, total, bound)
			if writes > bound {
				t.Fatalf("%d connector-state writes exceed the argued bound %d: flush-on-wait is storming through the funnel", writes, bound)
			}

			is.NoErr(worker.Stop(context.Background()))
			select {
			case err := <-doErr:
				is.NoErr(err)
			case <-time.After(30 * time.Second):
				t.Fatal("worker.Do did not return after Stop")
			}
			is.NoErr(worker.Close(context.Background()))

			// Invariants 1 and 3 end to end: the stop's drain made everything
			// durable and acked, and nothing past what was delivered. The plugin
			// commits asynchronously after the stop's final ack send, so poll for
			// the exact value (as funnelHarness.waitUpstreamCommitted does).
			waitPosition := func(get func() uint64) {
				t.Helper()
				for end := time.Now().Add(15 * time.Second); get() != uint64(total); {
					if time.Now().After(end) {
						t.Fatalf("after a graceful stop the position is %d, want %d (invariants 1 and 3)", get(), total)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			waitPosition(func() uint64 { c, _ := built.upstream.Committed(); return c })
			waitPosition(func() uint64 { return readPersistedPosition(context.Background(), built.store) })
		})
	}
}
