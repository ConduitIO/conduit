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
	"fmt"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/metrics"
	promreg "github.com/conduitio/conduit/pkg/foundation/metrics/prometheus"
	promclient "github.com/prometheus/client_golang/prometheus"
)

// The byte-bound SIGKILL case (docs/design-documents/
// 20261130-bounded-source-ack-backlog.md, "Amendment: a byte bound", Tests:
// tests/chaos). The child fills Source.Ack's byte cap and is parked in
// admitAck, on bytes, when the parent kills it:
//
//   - Positions are left-padded (positionPadBytes) so a few hundred of them
//     weigh DefaultSourceAckBacklogBytes. The cap is a constant, so this is
//     how the real engine path is driven to it.
//   - The persister's timer is set far past the test (persistDelayMS), so the
//     only thing that can make the backlog durable is flush-on-wait.
//   - The plugin stops receiving acks after stallAcksAfter positions
//     (chaosPlugin.stallAcksAfter), so delivery blocks and the held bytes can
//     never drain: the parked Ack stays parked.
//
// The child prints markerByteParked once an Ack is outstanding while the held
// bytes leave no room for it (the exact park condition of admitAck), and the
// persisted position is non-zero, i.e. the flush-on-wait write landed. The
// parent then SIGKILLs it.
const (
	envByteCapMode    = "CONDUIT_CHAOS_BYTECAP_MODE"
	envByteCapPad     = "CONDUIT_CHAOS_BYTECAP_PAD"
	envByteCapStallAt = "CONDUIT_CHAOS_BYTECAP_STALL_AFTER"
)

// byteCapMetricName is the held-bytes gauge the child polls: the production
// observable of the park, not a test-only accessor.
const byteCapMetricName = "conduit_source_ack_backlog_bytes"

func runChildByteCap() {
	ctx := context.Background()
	cfg := parseChildEnv()

	pad, err := strconv.Atoi(os.Getenv(envByteCapPad))
	if err != nil || pad <= 0 {
		fmt.Fprintf(os.Stderr, "%s: invalid %s\n", markerFatal, envByteCapPad)
		os.Exit(exitBadArgs)
	}
	stall, err := strconv.ParseUint(os.Getenv(envByteCapStallAt), 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: invalid %s\n", markerFatal, envByteCapStallAt)
		os.Exit(exitBadArgs)
	}
	positionPadBytes.Store(int64(pad))

	reg := promreg.NewRegistry(nil)
	metrics.Register(reg)
	gatherer := promclient.NewRegistry()
	gatherer.MustRegister(reg)

	built, err := buildChild(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", markerFatal, err)
		os.Exit(exitBadArgs)
	}
	built.plugin.stallAcksAfter = stall
	printResumePosition(built.instance)

	if err := built.src.Open(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "%s: source open failed: %v\n", markerFatal, err)
		os.Exit(exitOpenOtherError)
	}

	var ackOutstanding atomic.Bool
	go func() {
		for {
			time.Sleep(10 * time.Millisecond)
			if !ackOutstanding.Load() {
				continue
			}
			held := gaugeSum(gatherer, byteCapMetricName)
			// admitAck parks a call of b bytes when held+b > max(cap, 2b).
			if held+float64(pad) <= float64(connector.DefaultSourceAckBacklogBytes) {
				continue
			}
			// Parked, and the flush-on-wait write must have landed: nothing
			// else can flush (the timer is 10 minutes).
			if durable := durablePositionOrZero(ctx, built.store); durable > 0 {
				fmt.Printf("%s %d %d\n", markerByteParked, int64(held), durable)
				return
			}
		}
	}()

	for {
		recs, err := built.src.Read(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: read failed: %v\n", markerFatal, err)
			os.Exit(exitOpenOtherError)
		}
		positions := make([]opencdc.Position, len(recs))
		for i, r := range recs {
			positions[i] = r.Position
		}
		ackOutstanding.Store(true)
		if err := built.src.Ack(ctx, positions); err != nil {
			fmt.Fprintf(os.Stderr, "%s: ack failed: %v\n", markerFatal, err)
			os.Exit(exitOpenOtherError)
		}
		ackOutstanding.Store(false)
	}
}

// gaugeSum is the sum of a gauge family across its label values.
func gaugeSum(g promclient.Gatherer, name string) float64 {
	families, err := g.Gather()
	if err != nil {
		return 0
	}
	var sum float64
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			sum += m.GetGauge().GetValue()
		}
	}
	return sum
}

// durablePositionOrZero is readPersistedPosition that treats "nothing stored
// yet" as 0 instead of fatal: before the first flush the key does not exist.
func durablePositionOrZero(ctx context.Context, store *connector.Store) uint64 {
	instance, err := store.Get(ctx, instanceID)
	if err != nil {
		return 0
	}
	state, ok := instance.State.(connector.SourceState)
	if !ok {
		return 0
	}
	pos, err := decodePosition(state.Position)
	if err != nil {
		return 0
	}
	return pos
}
