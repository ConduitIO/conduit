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

package unwrap

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// TestDebeziumProcessor_NilMetadata is the regression test for #3468: a valid
// record with nil Metadata must have the debezium fields written into a new
// metadata map, not panic. It covers each write site in unwrapMetadata
// (ts_ms, source and any other top-level field).
func TestDebeziumProcessor_NilMetadata(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	proc := NewDebeziumProcessor(log.Nop())
	is.NoErr(proc.Configure(ctx, config.Config{"field": ".Payload.After"}))

	got := proc.Process(ctx, []opencdc.Record{{
		Payload: opencdc.Change{After: opencdc.StructuredData{
			"payload": map[string]any{
				"after":       map[string]any{"id": 27},
				"before":      nil,
				"op":          "c",
				"ts_ms":       float64(1674061777225),
				"source":      map[string]any{"db": "mydb"},
				"transaction": map[string]any{"id": "tx1"},
			},
		}},
	}})

	is.Equal(len(got), 1)
	rec, ok := got[0].(sdk.SingleRecord)
	is.True(ok) // expected a single record, got an error record
	is.Equal(rec.Metadata["db"], "mydb")
	is.Equal(rec.Metadata["debezium.transaction.id"], "tx1")
	readAt, err := rec.Metadata.GetReadAt()
	is.NoErr(err)
	is.Equal(readAt.UnixMilli(), int64(1674061777225))
}
