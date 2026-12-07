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

// Regression tests for #2992: orchestrator config writes did not exclude each
// other. Each test parks one write between its checks and its act, runs a
// second write on the same pipeline, and then asserts that no record was left
// pointing at a parent that no longer exists, and that no write reported
// success and was then undone by another.
//
// Without the per-pipeline write lock the second write runs to completion
// while the first is parked, and the first then acts on a state it checked
// before the second changed it. With the lock the second waits, then redoes
// its checks and is refused.

import (
	"testing"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/processor"
)

// forEachStore runs fn on the in-memory store and on Badger. The orphan forms
// on both: reads come from memory, so a store-level conflict check has nothing
// to conflict on (design document 20261203-serialized-config-writes).
func forEachStore(t *testing.T, fn func(t *testing.T, opts ...stackOpt)) {
	t.Helper()
	t.Run("inmemory", func(t *testing.T) { fn(t) })
	t.Run("badger", func(t *testing.T) { fn(t, withBadger()) })
}

// Pipelines.Delete has passed its "no connectors attached" check and is about
// to delete; Connectors.Create on the same pipeline runs in between.
func TestConfigWrites_PipelineDeleteVsConnectorCreate(t *testing.T) {
	forEachStore(t, func(t *testing.T, opts ...stackOpt) {
		s := newWriteStack(t, opts...)
		pl := s.newPipeline("p")

		herr, cerr := s.interleave("pipelines.Delete", "pipelines.AddConnector", 1, pl.ID,
			func() error { return s.orc.Pipelines.Delete(s.ctx, pl.ID) },
			func() error {
				_, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", pl.ID,
					connector.Config{Name: "c", Settings: map[string]string{"k": "v"}})
				return err
			},
		)

		// Delete had nothing attached when it checked, so it must succeed; the
		// create that waited for it must find the pipeline gone and be refused.
		s.is.NoErr(herr)
		if cerr == nil {
			t.Error("Connectors.Create succeeded on a pipeline Pipelines.Delete deleted")
		}
		s.assertConsistent()
	})
}

// The same race for a processor attached to the pipeline itself.
func TestConfigWrites_PipelineDeleteVsProcessorCreate(t *testing.T) {
	forEachStore(t, func(t *testing.T, opts ...stackOpt) {
		s := newWriteStack(t, opts...)
		pl := s.newPipeline("p")

		herr, cerr := s.interleave("pipelines.Delete", "pipelines.AddProcessor", 1, pl.ID,
			func() error { return s.orc.Pipelines.Delete(s.ctx, pl.ID) },
			func() error {
				_, err := s.orc.Processors.Create(s.ctx, "noop",
					processor.Parent{ID: pl.ID, Type: processor.ParentTypePipeline},
					processor.Config{Settings: map[string]string{"k": "v"}}, "")
				return err
			},
		)

		s.is.NoErr(herr)
		if cerr == nil {
			t.Error("Processors.Create succeeded on a pipeline Pipelines.Delete deleted")
		}
		s.assertConsistent()
	})
}

// Connectors.Delete has passed its "no processors attached" check and is about
// to delete; Processors.Create under that connector runs in between.
func TestConfigWrites_ConnectorDeleteVsProcessorCreate(t *testing.T) {
	forEachStore(t, func(t *testing.T, opts ...stackOpt) {
		s := newWriteStack(t, opts...)
		pl := s.newPipeline("p")
		conn := s.newConnector(pl.ID, "c")

		herr, cerr := s.interleave("connectors.Delete", "connectors.AddProcessor", 1, pl.ID,
			func() error { return s.orc.Connectors.Delete(s.ctx, conn.ID) },
			func() error {
				_, err := s.orc.Processors.Create(s.ctx, "noop",
					processor.Parent{ID: conn.ID, Type: processor.ParentTypeConnector},
					processor.Config{Settings: map[string]string{"k": "v"}}, "")
				return err
			},
		)

		s.is.NoErr(herr)
		if cerr == nil {
			t.Error("Processors.Create succeeded under a connector Connectors.Delete deleted")
		}
		s.assertConsistent()
	})
}

// Two Connectors.Update calls on one connector, the first of which fails at
// commit and rolls back to the config it read. The second reported success. If
// the two overlap, the first one's rollback restores the old config over the
// second one's, and a success the caller was told about is gone.
//
// In-memory store only. On Badger a failed commit discards the transaction and
// the rollback's write through it fails, which panics in rollback.R.MustExecute
// whether or not another write is running. That is a separate defect of the
// Update rollback (reported on the PR), not this race.
func TestConfigWrites_ConnectorUpdateVsConnectorUpdateRollback(t *testing.T) {
	s := newWriteStack(t, withFailableCommit(errCommitFailed))
	pl := s.newPipeline("p")
	conn := s.newConnector(pl.ID, "c")
	cfg := func(v string) connector.Config {
		return connector.Config{Name: "c", Settings: map[string]string{"k": v}}
	}

	s.failNextCommit() // the first transaction opened below is the first update's
	herr, cerr := s.interleave("connectors.Update", "connectors.Update", 1, pl.ID,
		func() error {
			_, err := s.orc.Connectors.Update(s.ctx, conn.ID, "test-plugin", cfg("first"))
			return err
		},
		func() error {
			_, err := s.orc.Connectors.Update(s.ctx, conn.ID, "test-plugin", cfg("second"))
			return err
		},
	)

	if herr == nil {
		t.Fatal("the first update was meant to fail at commit and succeeded")
	}
	s.is.NoErr(cerr)
	got, err := s.conns.Get(s.ctx, conn.ID)
	s.is.NoErr(err)
	if v := got.Config.Settings["k"]; v != "second" {
		t.Errorf("connector config is %q after the second update reported success: the first update's rollback undid it", v)
	}
	s.assertConsistent()
}
