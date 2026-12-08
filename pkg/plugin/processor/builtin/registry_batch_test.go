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

package builtin

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	schemaregistry "github.com/conduitio/conduit-schema-registry"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/ctxutil"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/matryer/is"
)

// plainBuiltin has no batch surface.
type plainBuiltin struct{ sdk.UnimplementedProcessor }

func (plainBuiltin) Specification() (sdk.Specification, error) {
	return sdk.Specification{Name: "plain-test", Version: "v0.1.0"}, nil
}

func (plainBuiltin) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, len(recs))
	for i, r := range recs {
		out[i] = sdk.SingleRecord(r)
	}
	return out
}

// batchBuiltin has the batch surface and reports the processor ID it was called
// with.
type batchBuiltin struct {
	sdk.UnimplementedProcessor
	gotID string
	err   error
}

func (*batchBuiltin) Specification() (sdk.Specification, error) {
	return sdk.Specification{Name: "batch-test", Version: "v0.1.0"}, nil
}

func (b *batchBuiltin) Process(ctx context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	out, _ := b.ProcessBatch(ctx, recs)
	return out
}

func (b *batchBuiltin) ProcessBatch(ctx context.Context, recs []opencdc.Record) ([]sdk.ProcessedRecord, error) {
	b.gotID = ctxutil.ProcessorIDFromContext(ctx)
	if b.err != nil {
		return nil, b.err
	}
	out := make([]sdk.ProcessedRecord, len(recs))
	for i, r := range recs {
		out[i] = sdk.SingleRecord(r)
	}
	return out, nil
}

func newBatchTestRegistry(t *testing.T, batch *batchBuiltin) *Registry {
	t.Helper()
	schemaRegistry, err := schemaregistry.NewSchemaRegistry(&inmemory.DB{})
	is.New(t).NoErr(err)
	return NewRegistry(log.Nop(), map[string]ProcessorPluginConstructor{
		"plain-test": func(log.CtxLogger) sdk.Processor { return plainBuiltin{} },
		"batch-test": func(log.CtxLogger) sdk.Processor { return batch },
	}, schemaRegistry)
}

// The engine takes the batch path for exactly the built-ins that have one. A
// wrapper that claimed the surface for every built-in would run the SDK
// schema-decode middleware's ProcessBatch, decoding the records in place, before
// finding nothing to call.
func TestRegistry_NewProcessor_BatchSurfaceOnlyWhenProcessorHasIt(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	reg := newBatchTestRegistry(t, &batchBuiltin{})

	plain, err := reg.NewProcessor(ctx, "builtin:plain-test", "p1", egress.Policy{})
	is.NoErr(err)
	_, isBatch := plain.(sdk.BatchProcessor)
	is.True(!isBatch)

	batch, err := reg.NewProcessor(ctx, "builtin:batch-test", "p2", egress.Policy{})
	is.NoErr(err)
	_, isBatch = batch.(sdk.BatchProcessor)
	is.True(isBatch)
}

func TestRegistry_NewProcessor_BatchProcessorRunsThroughMiddlewareWithID(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	inner := &batchBuiltin{}
	reg := newBatchTestRegistry(t, inner)
	p, err := reg.NewProcessor(ctx, "builtin:batch-test", "my-proc", egress.Policy{})
	is.NoErr(err)

	in := []opencdc.Record{{Position: opencdc.Position("a")}, {Position: opencdc.Position("b")}}
	out, err := p.(sdk.BatchProcessor).ProcessBatch(ctx, in)

	is.NoErr(err)
	is.Equal(len(out), 2)
	is.Equal(inner.gotID, "my-proc")
	is.Equal(opencdc.Record(out[1].(sdk.SingleRecord)).Position, opencdc.Position("b"))

	// The engine's own dispatch reads the same answer through the SDK helper.
	got, err := sdk.ProcessBatchOrProcess(ctx, p, in)
	is.NoErr(err)
	is.Equal(len(got), 2)
}

func TestRegistry_NewProcessor_BatchErrorIsReturnedNotWrappedAway(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	boom := cerrors.New("boom")
	reg := newBatchTestRegistry(t, &batchBuiltin{err: boom})
	p, err := reg.NewProcessor(ctx, "builtin:batch-test", "p", egress.Policy{})
	is.NoErr(err)

	_, err = p.(sdk.BatchProcessor).ProcessBatch(ctx, []opencdc.Record{{}})

	is.True(cerrors.Is(err, boom))
}
