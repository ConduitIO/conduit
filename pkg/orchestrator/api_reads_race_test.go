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
	"github.com/conduitio/conduit/pkg/processor"
)

// TestAPIReads_NoRaceWithWritesOnOtherPipelines is the regression test for
// #3651. The API reads connectors and processors through the orchestrator and
// converts them (toproto) field by field while a config write on another
// pipeline changes the same instances' fields: a data race on the instance
// unless the read is a snapshot. Run it with -race; there is no timing to win,
// the detector reports two unordered accesses to one field.
func TestAPIReads_NoRaceWithWritesOnOtherPipelines(t *testing.T) {
	s := newWriteStack(t)
	reader, writer := s.newPipeline("reader"), s.newPipeline("writer")
	readerConn := s.newConnector(reader.ID, "reader-conn")
	writerConn := s.newConnector(writer.ID, "writer-conn")
	writerProc := s.newProcessor(processor.Parent{ID: writer.ID, Type: processor.ParentTypePipeline})

	const rounds = 150
	var wg sync.WaitGroup
	wg.Add(2)

	// The writer: every kind of field write on the writer pipeline's entities.
	go func() {
		defer wg.Done()
		for r := 0; r < rounds; r++ {
			cfg := connector.Config{Name: "writer-conn", Settings: map[string]string{"k": fmt.Sprint(r)}}
			if _, err := s.orc.Connectors.Update(s.ctx, writerConn.ID, "test-plugin", cfg); err != nil {
				t.Errorf("Connectors.Update: %v", err)
				return
			}
			p, err := s.orc.Processors.Create(s.ctx, "noop",
				processor.Parent{ID: writerConn.ID, Type: processor.ParentTypeConnector},
				processor.Config{Settings: map[string]string{"k": "v"}}, "")
			if err != nil {
				t.Errorf("Processors.Create: %v", err)
				return
			}
			if _, err := s.orc.Processors.Update(s.ctx, writerProc.ID, "noop",
				processor.Config{Settings: map[string]string{"k": fmt.Sprint(r)}}); err != nil {
				t.Errorf("Processors.Update: %v", err)
				return
			}
			if err := s.orc.Processors.Delete(s.ctx, p.ID); err != nil {
				t.Errorf("Processors.Delete: %v", err)
				return
			}
		}
	}()

	// The reader: what the API handlers do, List and Get plus the conversion
	// that reads every field.
	go func() {
		defer wg.Done()
		for r := 0; r < rounds; r++ {
			for _, c := range s.orc.Connectors.List(s.ctx) {
				_ = toproto.Connector(c)
			}
			for _, p := range s.orc.Processors.List(s.ctx) {
				_ = toproto.Processor(p)
			}
			for _, id := range []string{writerConn.ID, readerConn.ID} {
				c, err := s.orc.Connectors.Get(s.ctx, id)
				if err != nil {
					t.Errorf("Connectors.Get: %v", err)
					return
				}
				_ = toproto.Connector(c)
			}
			p, err := s.orc.Processors.Get(s.ctx, writerProc.ID)
			if err != nil {
				t.Errorf("Processors.Get: %v", err)
				return
			}
			_ = toproto.Processor(p)
		}
	}()
	wg.Wait()
}
