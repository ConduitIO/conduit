// Copyright © 2024 Meroxa, Inc.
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

package funnel

import (
	"context"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/plugin"
)

// wideIntegerRefuser is implemented by a destination whose plugin protocol
// (v1 or v2) cannot carry an integer outside +-(2^53-1) exactly (#3668). It is
// optional: a destination that does not implement it never refuses.
type wideIntegerRefuser interface {
	// RefusesWideIntegers reports whether a write was refused for such an
	// integer on the current plugin.
	RefusesWideIntegers() bool
	// RefuseRecord returns the coded refusal of rec, or nil. It only checks
	// once RefusesWideIntegers is true.
	RefuseRecord(rec opencdc.Record) error
}

// The production destination must satisfy the interface: if a method were
// renamed, the per-record route would silently turn back into a fatal halt.
var _ wideIntegerRefuser = (*connector.Destination)(nil)

// errReplan is returned by write when the destination refused the chunk for the
// first time. Nothing was sent. The caller re-plans the same records, and now
// RefuseRecord attributes the refusal to the records that cause it, which are
// nacked one by one like an oversize record.
var errReplan = cerrors.New("destination refused a wide integer; re-planning the chunk per record")

// refusal returns the coded refusal of rec, or nil.
func (t *DestinationTask) refusal(rec opencdc.Record) error {
	if r, ok := t.destination.(wideIntegerRefuser); ok {
		return r.RefuseRecord(rec)
	}
	return nil
}

// cutAtRefusal returns the end of the chunk records[from:end] shortened to stop
// before the first record after from that the destination refuses, so a
// refused record is never sent inside a chunk.
func (t *DestinationTask) cutAtRefusal(records []opencdc.Record, from, end int) int {
	r, ok := t.destination.(wideIntegerRefuser)
	if !ok || !r.RefusesWideIntegers() {
		return end
	}
	for i := from + 1; i < end; i++ {
		if r.RefuseRecord(records[i]) != nil {
			return i
		}
	}
	return end
}

// write is destination.Write, except that the first refusal of a wide integer
// returns errReplan instead of failing the run. Invariant 6: the destination
// refuses before anything is sent (nothing is rounded or acked), and the
// refused records are then nacked so the DLQ policy decides. A refusal that
// RefuseRecord does not explain (the destination already attributes refusals,
// or the record no longer validates) stays the fatal error Write returned, so
// the record replays and is never acked (invariants 1 and 3).
func (t *DestinationTask) write(ctx context.Context, recs []opencdc.Record) error {
	r, ok := t.destination.(wideIntegerRefuser)
	known := ok && r.RefusesWideIntegers()
	err := t.destination.Write(ctx, recs)
	if err != nil && ok && !known && r.RefusesWideIntegers() && isIntegerRefusal(err) {
		return errReplan
	}
	return err
}

func isIntegerRefusal(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code == plugin.CodeIntegerNotRepresentable
}
