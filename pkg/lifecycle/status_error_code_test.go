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
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/lifecycle/enginefatal"
	"github.com/conduitio/conduit/pkg/lifecycle/stream"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/field"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/goccy/go-json"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

// syncBuffer is a log sink the node and cleanup goroutines can write to
// concurrently.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// lines returns the JSON log lines whose message is msg.
func (b *syncBuffer) lines(t *testing.T, msg string) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(b.buf.Bytes()))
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

// processorRecordError runs a real built-in processor on one record and
// returns the error of the ErrorRecord it produces.
func processorRecordError(t *testing.T, p sdk.Processor, cfg config.Config, rec opencdc.Record) error {
	t.Helper()
	ctx := context.Background()
	if err := p.Configure(ctx, cfg); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if err := p.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}
	out := p.Process(ctx, []opencdc.Record{rec})
	if len(out) != 1 {
		t.Fatalf("got %d processed records, want 1", len(out))
	}
	er, ok := out[0].(sdk.ErrorRecord)
	if !ok {
		t.Fatalf("got %T, want sdk.ErrorRecord", out[0])
	}
	return er.Error
}

// dlqRefusalChain wraps a processor's record error the way the classic engine
// does when the default DLQ (threshold 0) refuses the nack: the engine-fatal
// classification, the source acker's DLQ write error and the processor
// node's wrap.
func dlqRefusalChain(recordErr error) error {
	return cerrors.Errorf("error executing processor: %w",
		cerrors.Errorf("failed to write message to DLQ: %w", enginefatal.Classify(recordErr)))
}

// TestServiceLifecycle_DegradedStatusErrorCarriesCode is the #3786 regression
// test. A pipeline degraded by an engine-fatal processor code used to show
// only the message text in its status error (the API's state.error) and its
// "pipeline stopped" log line: ConduitError.Error returns the message alone,
// and the status was written as fmt.Sprintf("%+v", err). Found by the v0.23.0
// upgrade test (#3785) with field.set.time_missing.
func TestServiceLifecycle_DegradedStatusErrorCarriesCode(t *testing.T) {
	testCases := []struct {
		name     string
		err      func(t *testing.T) error
		wantCode string
	}{{
		name: "field.set.time_missing",
		err: func(t *testing.T) error {
			return processorRecordError(t, field.NewSetProcessor(log.Nop()),
				config.Config{"field": ".Payload.After.when", "value": `{{ date "2006-01-02" .Payload.After.missing }}`},
				opencdc.Record{Payload: opencdc.Change{After: opencdc.StructuredData{"id": 1}}})
		},
		wantCode: field.CodeSetTimeMissing.Reason(),
	}, {
		name: "smt.record_rejected",
		err: func(t *testing.T) error {
			return processorRecordError(t, impl.NewErrorProcessor(log.Nop()),
				config.Config{"code": "smt.record_rejected", "message": "rejected by the chain"},
				opencdc.Record{})
		},
		wantCode: impl.CodeSMTRecordRejected.Reason(),
	}, {
		name: "processor.panic",
		err: func(*testing.T) error {
			return conduiterr.New(panicguard.CodeProcessorPanic, `processor "p" panicked during process: boom`)
		},
		wantCode: panicguard.CodeProcessorPanic.Reason(),
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			recordErr := tc.err(t)
			// The code is in the chain: the engine classifies it as fatal.
			is.True(enginefatal.IsFatalCode(recordErr))

			logs := &syncBuffer{}
			pl := &pipeline.Instance{ID: uuid.NewString(), Config: pipeline.Config{Name: "p"}}
			rec := newStatusRecorder(testPipelineService{pl.ID: pl})
			ls := NewService(log.New(zerolog.New(logs)), testErrRecoveryCfg(),
				testConnectorService{}, testProcessorService{}, testConnectorPluginService{}, rec)
			rp := &runnablePipeline{
				pipeline:         pl,
				n:                []stream.Node{newScriptedNode(dlqRefusalChain(recordErr), nil)},
				backoff:          testErrRecoveryCfg().toBackoff(),
				recoveryAttempts: &atomic.Int64{},
			}
			is.NoErr(ls.runPipeline(context.Background(), rp))
			err := ls.WaitPipeline(pl.ID)
			is.True(err != nil)
			is.Equal(pl.GetStatus(), pipeline.StatusDegraded)

			// The status error (state.error in the API, the Error line of
			// `conduit pipelines describe`, and its --json) starts with the code.
			if !strings.HasPrefix(pl.Error, tc.wantCode+": ") {
				t.Fatalf("status error does not start with %q: %q", tc.wantCode+": ", pl.Error)
			}
			is.True(strings.Contains(pl.Error, recordErr.Error())) // the text is kept

			// The log lines that report the failure carry the code as a field.
			for _, msg := range []string{"node stopped", "pipeline stopped"} {
				lines := logs.lines(t, msg)
				is.True(len(lines) >= 1)
				for _, l := range lines {
					if l["code"] != tc.wantCode {
						t.Fatalf("%q log line has code %v, want %q: %v", msg, l["code"], tc.wantCode, l)
					}
				}
			}
		})
	}
}
