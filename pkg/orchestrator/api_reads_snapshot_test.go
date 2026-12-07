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
	"testing"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor"
)

// TestAPIReads_ReturnSnapshots holds the orchestrator's four read paths to
// the rule of #3651: what the API gets back is never the live instance the
// service keeps, and changing the live instance afterwards does not change
// what was returned. Deterministic: nothing runs concurrently, the race is
// made of exactly this aliasing.
func TestAPIReads_ReturnSnapshots(t *testing.T) {
	s := newWriteStack(t)
	pl := s.newPipeline("p")
	created := s.newConnector(pl.ID, "c")
	proc := s.newProcessor(processor.Parent{ID: created.ID, Type: processor.ParentTypeConnector})

	liveConn, err := s.conns.Get(s.ctx, created.ID)
	s.is.NoErr(err)
	liveProc, err := s.procs.Get(s.ctx, proc.ID)
	s.is.NoErr(err)

	// Create and Update return what the API serializes in its response.
	s.is.True(created != liveConn)
	s.is.True(proc != liveProc)
	updatedConn, err := s.orc.Connectors.Update(s.ctx, created.ID, "test-plugin",
		connector.Config{Name: "c", Settings: map[string]string{"k": "updated"}})
	s.is.NoErr(err)
	s.is.True(updatedConn != liveConn)
	updatedProc, err := s.orc.Processors.Update(s.ctx, proc.ID, "noop",
		processor.Config{Settings: map[string]string{"k": "updated"}})
	s.is.NoErr(err)
	s.is.True(updatedProc != liveProc)

	gotConn, err := s.orc.Connectors.Get(s.ctx, created.ID)
	s.is.NoErr(err)
	gotProc, err := s.orc.Processors.Get(s.ctx, proc.ID)
	s.is.NoErr(err)
	listConn := s.orc.Connectors.List(s.ctx)[created.ID]
	listProc := s.orc.Processors.List(s.ctx)[proc.ID]

	for _, got := range []*connector.Instance{gotConn, listConn, updatedConn} {
		s.is.True(got != liveConn)
		s.is.Equal(got.Config.Settings["k"], "updated")
		s.is.Equal(got.ProcessorIDs, []string{proc.ID})
	}
	for _, got := range []*processor.Instance{gotProc, listProc, updatedProc} {
		s.is.True(got != liveProc)
		s.is.Equal(got.Config.Settings["k"], "updated")
	}

	// the live instances change after the API read them
	liveConn.Config.Settings["k"] = "changed"
	liveConn.ProcessorIDs[0] = "changed"
	liveProc.Config.Settings["k"] = "changed"
	for _, got := range []*connector.Instance{gotConn, listConn, updatedConn} {
		s.is.Equal(got.Config.Settings["k"], "updated")
		s.is.Equal(got.ProcessorIDs, []string{proc.ID})
	}
	for _, got := range []*processor.Instance{gotProc, listProc, updatedProc} {
		s.is.Equal(got.Config.Settings["k"], "updated")
	}
}

// TestAPIReads_ReturnPipelineSnapshots is TestAPIReads_ReturnSnapshots for the
// pipeline reads (#3666): Get, List, Create, Update and UpdateDLQ return a copy,
// and a change to the live instance afterwards is not seen through it.
func TestAPIReads_ReturnPipelineSnapshots(t *testing.T) {
	s := newWriteStack(t)
	created, err := s.orc.Pipelines.Create(s.ctx, pipeline.Config{Name: "p"})
	s.is.NoErr(err)
	live, err := s.pls.Service.Get(s.ctx, created.ID)
	s.is.NoErr(err)
	s.is.True(created != live)

	updated, err := s.orc.Pipelines.Update(s.ctx, created.ID, pipeline.Config{Name: "p", Description: "updated"})
	s.is.NoErr(err)
	s.is.True(updated != live)
	updatedDLQ, err := s.orc.Pipelines.UpdateDLQ(s.ctx, created.ID, pipeline.DLQ{
		Plugin: "builtin:log", Settings: map[string]string{"k": "updated"}, WindowSize: 2, WindowNackThreshold: 1,
	})
	s.is.NoErr(err)
	s.is.True(updatedDLQ != live)
	conn := s.newConnector(created.ID, "c")

	got, err := s.orc.Pipelines.Get(s.ctx, created.ID)
	s.is.NoErr(err)
	listed := s.orc.Pipelines.List(s.ctx)[created.ID]
	for _, p := range []*pipeline.Instance{got, listed, updatedDLQ} {
		s.is.True(p != live)
		s.is.Equal(p.Config.Description, "updated")
		s.is.Equal(p.DLQ.Settings["k"], "updated")
	}
	s.is.Equal(got.ConnectorIDs, []string{conn.ID})
	s.is.Equal(listed.ConnectorIDs, []string{conn.ID})

	// the live instance changes after the API read it
	live.DLQ.Settings["k"] = "changed"
	live.ConnectorIDs[0] = "changed"
	live.Config.Description = "changed"
	for _, p := range []*pipeline.Instance{got, listed, updatedDLQ} {
		s.is.Equal(p.DLQ.Settings["k"], "updated")
	}
	s.is.Equal(got.ConnectorIDs, []string{conn.ID})
	s.is.Equal(listed.ConnectorIDs, []string{conn.ID})
	s.is.Equal(got.Config.Description, "updated")
}
