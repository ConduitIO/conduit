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

package conduit

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/goccy/go-json"
	"github.com/rs/zerolog"
)

// startNSourceDLQPipeline runs, on arch-v2 with the real builtin connectors,
// a pipeline of n generator sources (recordCount records each) whose own
// (source-scoped) processor nacks every record, so every record is routed to a builtin:file
// DLQ at dlqPath with the given window. It returns the runtime once started.
func startNSourceDLQPipeline(
	ctx context.Context, t *testing.T, dir, dlqPath string, n, recordCount, windowSize, threshold int,
) *Runtime {
	t.Helper()
	pipelinesDir := filepath.Join(dir, "pipelines")
	if err := os.MkdirAll(pipelinesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var sources strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sources, `      - id: gen%d
        type: source
        plugin: builtin:generator
        settings:
          recordCount: "%d"
          format.type: structured
          format.options.id: int
          format.options.name: string
          operations: create
          sdk.batch.size: "1000"
          sdk.batch.delay: "10ms"
          sdk.schema.extract.key.enabled: "false"
          sdk.schema.extract.payload.enabled: "false"
        processors:
          - id: nack%d
            plugin: error
`, i, recordCount, i)
	}
	y := fmt.Sprintf(`version: "2.2"
pipelines:
  - id: nsrc
    status: stopped
    connectors:
%s      - id: out
        type: destination
        plugin: builtin:file
        settings:
          path: %s
      - id: out2
        type: destination
        plugin: builtin:file
        settings:
          path: %s
    dead-letter-queue:
      plugin: builtin:file
      settings:
        path: %s
      window-size: %d
      window-nack-threshold: %d
`, sources.String(), filepath.Join(dir, "out.jsonl"), filepath.Join(dir, "out2.jsonl"), dlqPath, windowSize, threshold)
	if err := os.WriteFile(filepath.Join(pipelinesDir, "nsrc.yaml"), []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}

	logs := &trailingLogs{}
	cfg := DefaultConfigWithBasePath(dir)
	cfg.Connectors.File.AllowedDirs = []string{dir}
	cfg.DB.Type = DBTypeInMemory
	cfg.API.Enabled = false
	cfg.Pipelines.Path = pipelinesDir
	cfg.Preview.PipelineArchV2 = true
	cfg.Log.NewLogger = func(level, _ string) log.CtxLogger {
		l, _ := zerolog.ParseLevel(level)
		return log.New(zerolog.New(logs).With().Timestamp().Logger().Level(l))
	}
	r, err := NewRuntime(cfg)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	runDone := make(chan error, 1)
	go func() { runDone <- r.Run(ctx) }()
	t.Cleanup(func() {
		select {
		case <-runDone:
		case <-time.After(30 * time.Second):
			t.Error("runtime did not stop within 30s")
		}
	})
	select {
	case <-r.Ready:
	case err := <-runDone:
		t.Fatalf("runtime exited before ready: %v\nlogs:\n%s", err, logs.String())
	case <-ctx.Done():
		t.Fatalf("runtime not ready: %v", ctx.Err())
	}
	if r.ProvisioningErr != nil {
		t.Fatalf("provisioning: %v\nlogs:\n%s", r.ProvisioningErr, logs.String())
	}
	if err := r.Orchestrator.Pipelines.Start(ctx, "nsrc"); err != nil {
		t.Fatalf("start: %v\nlogs:\n%s", err, logs.String())
	}
	return r
}

// dlqFileRecords reads the DLQ file and returns the DLQ records on its lines,
// and the lines that are not a whole, valid JSON record.
func dlqFileRecords(path string) (recs []opencdc.Record, bad []string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil
	}
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		rec, ok := decodeDLQLine(line)
		if !ok {
			bad = append(bad, string(line))
			continue
		}
		recs = append(recs, rec)
	}
	return recs, bad
}

// decodeDLQLine decodes one DLQ line. A torn line can make the record decoder
// panic instead of fail, which is as bad as a decode error for the caller.
func decodeDLQLine(line []byte) (rec opencdc.Record, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	var out opencdc.Record
	if err := json.Unmarshal(line, &out); err != nil {
		return rec, false
	}
	return out, true
}

// TestRuntime_ArchV2_SharedFileDLQ_NoLossAcrossSources is the regression test
// for #3501. Several sources nack concurrently into one builtin:file DLQ. A
// record routed to the DLQ is acked at its source (invariants 1 and 3), so
// every nacked record must be in the DLQ file, whole, exactly once. With one
// DLQ connector per source, N file destinations opened the same path.
func TestRuntime_ArchV2_SharedFileDLQ_NoLossAcrossSources(t *testing.T) {
	const (
		sources = 4
		perSrc  = 4000
		total   = sources * perSrc
	)
	dir := t.TempDir()
	dlqPath := filepath.Join(dir, "dlq.jsonl")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r := startNSourceDLQPipeline(ctx, t, dir, dlqPath, sources, perSrc, total*2+1, total*2)

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		recs, _ := dlqFileRecords(dlqPath)
		if len(recs) >= total {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Let any straggler land, then check the final state.
	time.Sleep(500 * time.Millisecond)
	recs, bad := dlqFileRecords(dlqPath)

	// A DLQ record carries the source connector ID and the failed record's
	// position; that pair is unique per nacked record.
	seen := map[string]int{}
	for _, rec := range recs {
		connID, _ := rec.Metadata.GetConduitSourceConnectorID()
		seen[connID+"/"+string(rec.Position)]++
	}
	dups := 0
	for _, c := range seen {
		if c > 1 {
			dups += c - 1
		}
	}
	if st, e := os.Stat(dlqPath); e == nil {
		t.Logf("dlq size %d bytes, %d recs", st.Size(), len(recs))
	}
	if len(bad) > 0 || len(recs) != total || dups > 0 {
		t.Fatalf("DLQ file has %d valid records (want %d), %d torn or invalid lines, %d duplicates; pipeline status %v",
			len(recs), total, len(bad), dups, pipelineStatus(r))
	}
}

// TestRuntime_ArchV2_DLQWindowIsPipelineWide is the regression test for #3500.
// The pipeline tolerates K nacks, whatever the number of sources: classic
// enforces the threshold over the pipeline, so arch-v2 must too. With one
// window per source, N sources tolerated K*N.
func TestRuntime_ArchV2_DLQWindowIsPipelineWide(t *testing.T) {
	const (
		sources   = 4
		perSrc    = 1000
		threshold = 25
	)
	dir := t.TempDir()
	dlqPath := filepath.Join(dir, "dlq.jsonl")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	r := startNSourceDLQPipeline(ctx, t, dir, dlqPath, sources, perSrc, threshold*2, threshold)

	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if pipelineStatus(r) == pipeline.StatusDegraded {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	recs, bad := dlqFileRecords(dlqPath)
	if pipelineStatus(r) != pipeline.StatusDegraded {
		t.Fatalf("pipeline status %v, want degraded: the threshold was never exceeded", pipelineStatus(r))
	}
	if len(bad) > 0 {
		t.Fatalf("%d torn lines in the DLQ file", len(bad))
	}
	if len(recs) > threshold {
		t.Fatalf("%d records were routed to the DLQ, the pipeline-wide threshold is %d (%d sources tolerate %d)",
			len(recs), threshold, sources, sources*threshold)
	}
}

func pipelineStatus(r *Runtime) pipeline.Status {
	pl, err := r.Orchestrator.Pipelines.Get(context.Background(), "nsrc")
	if err != nil {
		return pipeline.Status(-1)
	}
	return pl.GetStatus()
}
