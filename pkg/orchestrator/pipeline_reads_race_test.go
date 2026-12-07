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

package orchestrator

import (
	"fmt"
	"sync"
	"testing"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/http/api/toproto"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor"
)

// TestPipelineAPIReads_NoRaceWithWrites is the regression test for #3666. The
// API reads pipelines through the orchestrator and converts them (toproto)
// field by field while Update, UpdateDLQ, the connector and processor adds and
// removes and the lifecycle's status write change the same instances' fields,
// on the pipeline being read and on another one: a data race on the instance
// unless the read is a snapshot and the writers go through the instance's
// lock. Run it with -race; there is no timing to win, the detector reports two
// unordered accesses to one field.
func TestPipelineAPIReads_NoRaceWithWrites(t *testing.T) {
	s := newWriteStack(t)
	reader, writer := s.newPipeline("reader"), s.newPipeline("writer")
	s.newConnector(reader.ID, "reader-conn")

	const rounds = 150
	var wg sync.WaitGroup
	wg.Add(3)

	// The config writer: every kind of field write on the writer pipeline.
	go func() {
		defer wg.Done()
		for r := 0; r < rounds; r++ {
			if _, err := s.orc.Pipelines.Update(s.ctx, writer.ID, pipeline.Config{Name: fmt.Sprintf("writer-%d", r), Description: "d"}); err != nil {
				t.Errorf("Pipelines.Update: %v", err)
				return
			}
			if _, err := s.orc.Pipelines.UpdateDLQ(s.ctx, writer.ID, pipeline.DLQ{
				Plugin: "builtin:log", Settings: map[string]string{"level": "warn", "r": fmt.Sprint(r)}, WindowSize: 3, WindowNackThreshold: 1,
			}); err != nil {
				t.Errorf("Pipelines.UpdateDLQ: %v", err)
				return
			}
			c1, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", writer.ID,
				connector.Config{Name: fmt.Sprintf("c1-%d", r)})
			if err != nil {
				t.Errorf("Connectors.Create: %v", err)
				return
			}
			c2, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", writer.ID,
				connector.Config{Name: fmt.Sprintf("c2-%d", r)})
			if err != nil {
				t.Errorf("Connectors.Create: %v", err)
				return
			}
			p, err := s.orc.Processors.Create(s.ctx, "noop",
				processor.Parent{ID: writer.ID, Type: processor.ParentTypePipeline}, processor.Config{}, "")
			if err != nil {
				t.Errorf("Processors.Create: %v", err)
				return
			}
			if err := s.orc.Processors.Delete(s.ctx, p.ID); err != nil {
				t.Errorf("Processors.Delete: %v", err)
				return
			}
			// the first of two, so the remove shifts the second
			for _, id := range []string{c1.ID, c2.ID} {
				if err := s.orc.Connectors.Delete(s.ctx, id); err != nil {
					t.Errorf("Connectors.Delete: %v", err)
					return
				}
			}
		}
	}()

	// The lifecycle's status write: Error and status, outside every config
	// write lock. On the reader pipeline only: the in-memory store rejects the
	// commit of a config write whose key a status write changed meanwhile,
	// which is the store's rule, not what this test is about.
	go func() {
		defer wg.Done()
		for r := 0; r < rounds*4; r++ {
			if err := s.pls.UpdateStatus(s.ctx, reader.ID, pipeline.StatusDegraded, fmt.Sprintf("failed %d", r)); err != nil {
				t.Errorf("UpdateStatus: %v", err)
				return
			}
		}
	}()

	// The reader: what the API handlers do, List and Get plus the conversion
	// that reads every field.
	go func() {
		defer wg.Done()
		for r := 0; r < rounds*4; r++ {
			for _, p := range s.orc.Pipelines.List(s.ctx) {
				_ = toproto.Pipeline(p)
				_ = toproto.PipelineDLQ(p.DLQ)
			}
			for _, id := range []string{writer.ID, reader.ID} {
				p, err := s.orc.Pipelines.Get(s.ctx, id)
				if err != nil {
					t.Errorf("Pipelines.Get: %v", err)
					return
				}
				_ = toproto.Pipeline(p)
				_ = toproto.PipelineDLQ(p.DLQ)
			}
		}
	}()
	wg.Wait()
}
