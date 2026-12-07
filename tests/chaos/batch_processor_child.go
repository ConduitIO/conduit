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
	"time"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/rs/zerolog"
)

// This file gives the lifecycle scenarios (recovery_child.go) a processor with
// the batch surface, for TestSIGKILL_BatchProcessor_*: the real engine calls it
// through processor.RunnableProcessor, so the SIGKILL lands with a batch inside
// a ProcessBatch call, exactly where a processor holds records the source has
// handed over and nothing downstream has acked.

const (
	batchProcPluginName = "chaos-batch"
	batchProcID         = "chaos-batch-proc"
)

// chaosBatchProcessor passes every record through unchanged, one outcome per
// record in input order, and holds each call for hold so the parent can aim a
// SIGKILL at it.
type chaosBatchProcessor struct {
	sdk.UnimplementedProcessor
	hold time.Duration
}

func (chaosBatchProcessor) Specification() (sdk.Specification, error) {
	return sdk.Specification{Name: batchProcPluginName, Version: "v0.1.0"}, nil
}

func (chaosBatchProcessor) Configure(context.Context, config.Config) error { return nil }

// Process is the fallback an engine without the batch surface would call. The
// scenario asserts it is never reached: the engine must take ProcessBatch.
func (chaosBatchProcessor) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	fmt.Println("LC_BATCH_FALLBACK", len(recs))
	return passThrough(recs)
}

func (p chaosBatchProcessor) ProcessBatch(ctx context.Context, recs []opencdc.Record) ([]sdk.ProcessedRecord, error) {
	fmt.Println(markerLCBatchEnter, len(recs))
	select {
	case <-time.After(p.hold):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return passThrough(recs), nil
}

func passThrough(recs []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, len(recs))
	for i, r := range recs {
		out[i] = sdk.SingleRecord(r)
	}
	return out
}

// batchPluginService serves chaosBatchProcessor to a processor.Service.
type batchPluginService struct{ hold time.Duration }

func (s batchPluginService) NewProcessor(context.Context, string, string, egress.Policy) (sdk.Processor, error) {
	return chaosBatchProcessor{hold: s.hold}, nil
}

// newBatchProcessorService builds a real processor.Service holding one
// processor instance and returns it with the instance's ID.
func newBatchProcessorService(ctx context.Context, hold time.Duration) (*processor.Service, string, error) {
	svc := processor.NewService(log.New(zerolog.Nop()), &inmemory.DB{}, batchPluginService{hold: hold})
	_, err := svc.Create(
		ctx, batchProcID, batchProcPluginName,
		processor.Parent{ID: lcPipelineID, Type: processor.ParentTypePipeline},
		processor.Config{}, processor.ProvisionTypeAPI, "",
	)
	if err != nil {
		return nil, "", fmt.Errorf("create the batch processor instance: %w", err)
	}
	return svc, batchProcID, nil
}
