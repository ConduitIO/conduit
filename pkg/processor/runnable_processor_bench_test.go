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

package processor

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
)

type benchPlain struct{ sdk.UnimplementedProcessor }

func (benchPlain) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	return benchEcho(recs)
}

type benchBatch struct{ benchPlain }

func (b benchBatch) ProcessBatch(_ context.Context, recs []opencdc.Record) ([]sdk.ProcessedRecord, error) {
	return benchEcho(recs), nil
}

func benchEcho(recs []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, len(recs))
	for i, r := range recs {
		out[i] = sdk.SingleRecord(r)
	}
	return out
}

// BenchmarkRunnableProcessor_Process measures what RunnableProcessor adds around
// a processor: the input deep copy, the dispatch and the result checks. The
// processors do no work of their own, so the numbers are the engine's overhead per
// call, for a processor without the batch surface (the path every existing
// processor takes) and one with it. It is an overhead regression signal, not a
// throughput claim: a processor that gains from batching gains inside its own
// ProcessBatch, which a no-op processor cannot show.
func BenchmarkRunnableProcessor_Process(b *testing.B) {
	for _, size := range []int{1, 64, 1024} {
		recs := make([]opencdc.Record, size)
		for i := range recs {
			recs[i] = opencdc.Record{
				Position: opencdc.Position(strconv.Itoa(i)),
				Metadata: opencdc.Metadata{"idx": strconv.Itoa(i)},
				Payload:  opencdc.Change{After: opencdc.RawData("payload")},
			}
		}
		for _, tc := range []struct {
			name string
			proc sdk.Processor
		}{{"plain", benchPlain{}}, {"batch", benchBatch{}}} {
			rp := newRunnableProcessor(tc.proc, nil, newTestInstance())
			b.Run(fmt.Sprintf("%s/%d", tc.name, size), func(b *testing.B) {
				ctx := context.Background()
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if out := rp.Process(ctx, recs); len(out) != size {
						b.Fatalf("got %d results for %d records", len(out), size)
					}
				}
			})
		}
	}
}
