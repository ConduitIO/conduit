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

//go:generate mockgen -typed -destination=source_mock_test.go -package=funnel . Source

package funnel

import (
	"context"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
)

type SourceTask struct {
	id     string
	source Source
	logger log.CtxLogger

	metrics ConnectorMetrics
}

type Source interface {
	ID() string
	Open(context.Context) error
	Read(context.Context) ([]opencdc.Record, error)
	Ack(context.Context, []opencdc.Position) error
	Teardown(context.Context) error
	// Errors carries failures the connector reports asynchronously, chiefly
	// a position write the persister could not commit. Worker.WatchConnectorErrors
	// reads it and the run fails on the first error (#2929).
	Errors() <-chan error
}

// AckWaitReleaser is implemented by a source whose Ack can wait on a bounded
// ack backlog (*connector.Source, #3446). Worker.Stop releases those waits
// before anything that could wait on a parked Ack. The returned rearm undoes
// exactly that release; Stop calls it when it fails before the source is torn
// down, so the bound is never left off while the pipeline keeps running.
type AckWaitReleaser interface {
	ReleaseAckWaiters() (rearm func())
}

// releaseAckWaiters releases src's parked acks if it has a bounded backlog
// and returns the matching rearm (a no-op otherwise).
func releaseAckWaiters(src Source) (rearm func()) {
	if r, ok := src.(AckWaitReleaser); ok {
		return r.ReleaseAckWaiters()
	}
	return func() {}
}

func NewSourceTask(
	id string,
	source Source,
	logger log.CtxLogger,
	metrics ConnectorMetrics,
) *SourceTask {
	logger = logger.WithComponent("task:source")
	logger.Logger = logger.With().Str(log.ConnectorIDField, id).Logger()
	return &SourceTask{
		id:      id,
		source:  source,
		logger:  logger,
		metrics: metrics,
	}
}

func (t *SourceTask) ID() string {
	return t.id
}

func (t *SourceTask) Open(ctx context.Context) error {
	t.logger.Debug(ctx).Msg("opening source")
	err := t.source.Open(ctx)
	if err != nil {
		return cerrors.Errorf("failed to open source connector: %w", err)
	}
	t.logger.Debug(ctx).Msg("source open")
	return nil
}

func (t *SourceTask) Close(context.Context) error {
	// The source is torn down by the worker (Worker.tearDownSource, called from
	// both Stop and Close), not here.
	return nil
}

func (t *SourceTask) Do(ctx context.Context, b *Batch) error {
	start := time.Now()

	recs, err := t.source.Read(ctx)
	if err != nil {
		t.metrics.ObserveError()
		return cerrors.Errorf("failed to read from source: %w", err)
	}

	t.metrics.Observe(recs, start)

	// Overwrite the batch with the new records.
	*b = *NewBatch(recs)
	return nil
}

func (t *SourceTask) GetSource() Source {
	return t.source
}

func (t *SourceTask) connectorErrors() <-chan error {
	return t.source.Errors()
}
