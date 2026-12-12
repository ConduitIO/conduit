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

package lifecycle

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/lifecycle/enginefatal"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/field"
	"github.com/goccy/go-json"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

// syncLogBuffer is a log sink the engine's goroutines can write to
// concurrently.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) lines(t *testing.T, msg string) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(b.buf.Bytes()))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("log line is not JSON: %v: %s", err, sc.Text())
		}
		if m["message"] == msg {
			out = append(out, m)
		}
	}
	return out
}

func recordErrorOf(t *testing.T, p sdk.Processor, cfg config.Config, rec opencdc.Record) error {
	t.Helper()
	ctx := context.Background()
	if err := p.Configure(ctx, cfg); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if err := p.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}
	out := p.Process(ctx, []opencdc.Record{rec})
	er, ok := out[0].(sdk.ErrorRecord)
	if !ok {
		t.Fatalf("got %T, want sdk.ErrorRecord", out[0])
	}
	return er.Error
}

// TestServiceLifecycle_DegradedStatusErrorCarriesCode is the arch-v2 half of
// pkg/lifecycle's #3786 regression test: a run that fails with an engine-fatal
// coded error degrades with the code at the start of its status error and as
// the code field of its "pipeline stopped" log line. Before the fix both
// carried only the message text.
func TestServiceLifecycle_DegradedStatusErrorCarriesCode(t *testing.T) {
	testCases := []struct {
		name     string
		err      func(t *testing.T) error
		wantCode string
	}{{
		name: "field.set.time_missing",
		err: func(t *testing.T) error {
			return recordErrorOf(t, field.NewSetProcessor(log.Nop()),
				config.Config{"field": ".Payload.After.when", "value": `{{ date "2006-01-02" .Payload.After.missing }}`},
				opencdc.Record{Payload: opencdc.Change{After: opencdc.StructuredData{"id": 1}}})
		},
		wantCode: field.CodeSetTimeMissing.Reason(),
	}, {
		name: "smt.record_rejected",
		err: func(t *testing.T) error {
			return recordErrorOf(t, impl.NewErrorProcessor(log.Nop()),
				config.Config{"code": "smt.record_rejected", "message": "rejected by the chain"},
				opencdc.Record{})
		},
		wantCode: impl.CodeSMTRecordRejected.Reason(),
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			ctx, killAll := context.WithCancel(context.Background())
			defer killAll()

			recordErr := tc.err(t)
			// The DLQ refusal under threshold 0 (funnel.DLQ.Nack).
			runErr := enginefatal.Classify(recordErr)

			logs := &syncLogBuffer{}
			logger := log.New(zerolog.New(logs))
			db := &inmemory.DB{}
			persister := connector.NewPersister(log.Nop(), db, time.Second, 3)
			defer stopAndWaitPersister(t, killAll, persister)

			ps := pipeline.NewService(log.Nop(), db)
			pl, err := ps.Create(ctx, uuid.NewString(), pipeline.Config{Name: "coded"}, pipeline.ProvisionTypeAPI)
			is.NoErr(err)

			ctrl := gomock.NewController(t)
			records := generateRecords(1)
			src, srcD := generatorSourceFatalError(ctrl, persister, records, runErr)
			dst, dstD := asserterDestination(ctrl, persister, records, false)
			dlq, dlqD := asserterDestination(ctrl, persister, nil, false)
			pl.DLQ.Plugin = dlq.Plugin
			pl, err = ps.AddConnector(ctx, pl.ID, src.ID)
			is.NoErr(err)
			pl, err = ps.AddConnector(ctx, pl.ID, dst.ID)
			is.NoErr(err)

			ls := NewService(logger, testErrRecoveryCfg(),
				testConnectorService{src.ID: src, dst.ID: dst, testDLQID: dlq},
				testProcessorService{},
				testConnectorPluginService{src.Plugin: srcD, dst.Plugin: dstD, dlq.Plugin: dlqD},
				ps, false)
			is.NoErr(ls.Start(ctx, pl.ID))
			is.True(ls.WaitPipeline(pl.ID) != nil)
			is.Equal(pl.GetStatus(), pipeline.StatusDegraded)

			if !strings.HasPrefix(pl.Error, tc.wantCode+": ") {
				t.Fatalf("status error does not start with %q: %q", tc.wantCode+": ", pl.Error)
			}
			is.True(strings.Contains(pl.Error, recordErr.Error()))

			lines := logs.lines(t, "pipeline stopped")
			is.Equal(len(lines), 1)
			if lines[0]["code"] != tc.wantCode {
				t.Fatalf(`"pipeline stopped" log line has code %v, want %q: %v`, lines[0]["code"], tc.wantCode, lines[0])
			}
		})
	}
}
