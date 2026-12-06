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

// Tests of the per-pipeline write lock itself (#2992): that each of the nine
// config writes takes it, that each redoes its checks under it, that a refused
// or cancelled wait writes nothing, and that a failed call's rollback finishes
// before the next writer starts. The guards in orchestrator.go, pipelines.go,
// connectors.go and processors.go name TestConfigWrites_Exclusion and
// TestConfigWrites_Recheck.

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor"
	"google.golang.org/grpc/codes"
)

func (s *writeStack) locks() *writelock.Locks { return (*base)(s.orc.Pipelines).writes }

// writeCase is one of the nine config writes with a write of another kind on
// the same pipeline to contend with it.
type writeCase struct {
	name string
	// op is the service call the write parks in.
	op string
	// setup builds the fixtures and returns the pipeline, the write under test
	// and the contending write with the service call it ends in.
	setup func(s *writeStack) (pipelineID string, holder func() error, contenderOp string, contender func() error)
}

func writeCases() []writeCase {
	cc := func(v string) connector.Config {
		return connector.Config{Name: "c", Settings: map[string]string{"k": v}}
	}
	pcfg := processor.Config{Settings: map[string]string{"k": "new"}}
	pipelineParent := func(id string) processor.Parent {
		return processor.Parent{ID: id, Type: processor.ParentTypePipeline}
	}
	// rename is the contender for every write but the two that remove or rename
	// the pipeline it renames.
	rename := func(s *writeStack, id string) (string, func() error) {
		return "pipelines.Update", func() error {
			_, err := s.orc.Pipelines.Update(s.ctx, id, pipeline.Config{Name: "p-contender"})
			return err
		}
	}
	return []writeCase{
		{"pipelines.Update", "pipelines.Update", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			conn := s.newConnector(pl.ID, "c")
			return pl.ID, func() error {
					_, err := s.orc.Pipelines.Update(s.ctx, pl.ID, pipeline.Config{Name: "p-holder"})
					return err
				}, "connectors.Update", func() error {
					_, err := s.orc.Connectors.Update(s.ctx, conn.ID, "test-plugin", cc("v2"))
					return err
				}
		}},
		{"pipelines.Delete", "pipelines.Delete", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			return pl.ID, func() error { return s.orc.Pipelines.Delete(s.ctx, pl.ID) },
				"connectors.Create", func() error {
					_, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", pl.ID, cc("v"))
					return err
				}
		}},
		{"pipelines.UpdateDLQ", "pipelines.UpdateDLQ", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			op, c := rename(s, pl.ID)
			return pl.ID, func() error {
				_, err := s.orc.Pipelines.UpdateDLQ(s.ctx, pl.ID, pipeline.DLQ{
					Plugin: "builtin:file", Settings: map[string]string{"path": "/tmp/dlq"},
					WindowSize: 1, WindowNackThreshold: 0,
				})
				return err
			}, op, c
		}},
		{"connectors.Create", "connectors.Create", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			op, c := rename(s, pl.ID)
			return pl.ID, func() error {
				_, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", pl.ID, cc("v"))
				return err
			}, op, c
		}},
		{"connectors.Update", "connectors.Update", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			conn := s.newConnector(pl.ID, "c")
			op, c := rename(s, pl.ID)
			return pl.ID, func() error {
				_, err := s.orc.Connectors.Update(s.ctx, conn.ID, "test-plugin", cc("v2"))
				return err
			}, op, c
		}},
		{"connectors.Delete", "connectors.Delete", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			conn := s.newConnector(pl.ID, "c")
			op, c := rename(s, pl.ID)
			return pl.ID, func() error { return s.orc.Connectors.Delete(s.ctx, conn.ID) }, op, c
		}},
		{"processors.Create", "processors.Create", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			op, c := rename(s, pl.ID)
			return pl.ID, func() error {
				_, err := s.orc.Processors.Create(s.ctx, "noop", pipelineParent(pl.ID), pcfg, "")
				return err
			}, op, c
		}},
		{"processors.Update", "processors.Update", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			proc := s.newProcessor(pipelineParent(pl.ID))
			op, c := rename(s, pl.ID)
			return pl.ID, func() error {
				_, err := s.orc.Processors.Update(s.ctx, proc.ID, "noop", pcfg)
				return err
			}, op, c
		}},
		{"processors.Delete", "processors.Delete", func(s *writeStack) (string, func() error, string, func() error) {
			pl := s.newPipeline("p")
			proc := s.newProcessor(pipelineParent(pl.ID))
			op, c := rename(s, pl.ID)
			return pl.ID, func() error { return s.orc.Processors.Delete(s.ctx, proc.ID) }, op, c
		}},
	}
}

// TestConfigWrites_Exclusion parks each of the nine writes inside its service
// write and runs a write of another kind on the same pipeline. The second must
// not get into its own service write while the first is parked: at no point may
// two writes be inside at once. A write that does not take the lock is let in
// (or lets the other in), which this test sees as two at once.
func TestConfigWrites_Exclusion(t *testing.T) {
	for _, tc := range writeCases() {
		t.Run(tc.name, func(t *testing.T) {
			s := newWriteStack(t)
			pipelineID, holder, contenderOp, contender := tc.setup(s)

			_, _ = s.interleave(tc.op, contenderOp, 1, pipelineID, holder, contender)

			if got := s.h.max(); got != 1 {
				t.Errorf("%d writes to one pipeline were inside a service write at once, want 1: %s did not exclude the other", got, tc.name)
			}
			s.assertConsistent()
			if n := s.locks().Len(); n != 0 {
				t.Errorf("the write lock map still has %d entries after both calls returned", n)
			}
		})
	}
}

// holdLock holds the pipeline's write lock the way a running write would, until
// the returned function is called.
func (s *writeStack) holdLock(pipelineID string) (release func()) {
	s.t.Helper()
	unlock, err := s.locks().Lock(s.ctx, pipelineID, "test")
	s.is.NoErr(err)
	return unlock
}

// startQueued starts fn and returns once it is waiting for the write lock of
// pipelineID.
func (s *writeStack) startQueued(pipelineID string, fn func() error) <-chan error {
	s.t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	for s.locks().Waiters(pipelineID) == 0 {
		select {
		case err := <-done:
			s.t.Fatalf("the write returned %v instead of waiting for the lock", err)
		default:
		}
		runtime.Gosched()
	}
	return done
}

// TestConfigWrites_Recheck holds the pipeline's lock, starts a write, changes
// what the write is about to act on behind its back, and lets it go. The write
// must act on what is there when it gets the lock, not on what it read while it
// waited. The entity is replaced by a new instance (or deleted), so the old
// pointer a stale read keeps shows the old state.
func TestConfigWrites_Recheck(t *testing.T) {
	t.Run("connectors.Create finds the pipeline gone", func(t *testing.T) {
		s := newWriteStack(t)
		pl := s.newPipeline("p")
		release := s.holdLock(pl.ID)
		done := s.startQueued(pl.ID, func() error {
			_, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", pl.ID,
				connector.Config{Name: "c", Settings: map[string]string{"k": "v"}})
			return err
		})
		s.is.NoErr(s.pls.Service.Delete(s.ctx, pl.ID))
		release()

		if err := <-done; err == nil {
			t.Error("Connectors.Create succeeded on a pipeline that was deleted while it waited")
		}
		if n := s.h.count("connectors.Create"); n != 0 {
			t.Errorf("the connector was created (%d times) before the missing pipeline was noticed", n)
		}
		s.assertConsistent()
	})

	t.Run("processors.Create finds the pipeline gone", func(t *testing.T) {
		s := newWriteStack(t)
		pl := s.newPipeline("p")
		release := s.holdLock(pl.ID)
		done := s.startQueued(pl.ID, func() error {
			_, err := s.orc.Processors.Create(s.ctx, "noop",
				processor.Parent{ID: pl.ID, Type: processor.ParentTypePipeline},
				processor.Config{Settings: map[string]string{"k": "v"}}, "")
			return err
		})
		s.is.NoErr(s.pls.Service.Delete(s.ctx, pl.ID))
		release()

		if err := <-done; err == nil {
			t.Error("Processors.Create succeeded on a pipeline that was deleted while it waited")
		}
		if n := s.h.count("processors.Create"); n != 0 {
			t.Errorf("the processor was created (%d times) before the missing pipeline was noticed", n)
		}
		s.assertConsistent()
	})

	t.Run("pipelines.Delete finds a connector on the pipeline that replaced it", func(t *testing.T) {
		s := newWriteStack(t)
		pl := s.newPipeline("p")
		release := s.holdLock(pl.ID)
		done := s.startQueued(pl.ID, func() error { return s.orc.Pipelines.Delete(s.ctx, pl.ID) })
		// The pipeline is deleted and created again under the same ID (a
		// provisioning path may choose the ID), with a connector attached.
		s.is.NoErr(s.pls.Service.Delete(s.ctx, pl.ID))
		_, err := s.pls.Service.Create(s.ctx, pl.ID, pipeline.Config{Name: "p-again"}, pipeline.ProvisionTypeAPI)
		s.is.NoErr(err)
		_, err = s.pls.Service.AddConnector(s.ctx, pl.ID, "connector-of-the-new-pipeline")
		s.is.NoErr(err)
		release()

		err = <-done
		if !cerrors.Is(err, ErrPipelineHasConnectorsAttached) {
			t.Errorf("Pipelines.Delete returned %v, want ErrPipelineHasConnectorsAttached: it checked the pipeline it read before it waited", err)
		}
		if n := s.h.count("pipelines.Delete"); n != 0 {
			t.Errorf("the pipeline was deleted (%d times) under a connector it did not see", n)
		}
	})

	t.Run("pipelines.UpdateDLQ finds the pipeline replaced by one a config file owns", func(t *testing.T) {
		s := newWriteStack(t)
		pl := s.newPipeline("p")
		release := s.holdLock(pl.ID)
		done := s.startQueued(pl.ID, func() error {
			_, err := s.orc.Pipelines.UpdateDLQ(s.ctx, pl.ID, pipeline.DLQ{
				Plugin: "builtin:file", Settings: map[string]string{"path": "/tmp/dlq"},
				WindowSize: 1, WindowNackThreshold: 0,
			})
			return err
		})
		s.is.NoErr(s.pls.Service.Delete(s.ctx, pl.ID))
		_, err := s.pls.Service.Create(s.ctx, pl.ID, pipeline.Config{Name: "p-config"}, pipeline.ProvisionTypeConfig)
		s.is.NoErr(err)
		release()

		if err := <-done; !cerrors.Is(err, ErrImmutableProvisionedByConfig) {
			t.Errorf("UpdateDLQ returned %v, want ErrImmutableProvisionedByConfig: it did not repeat the ProvisionedBy check under the lock", err)
		}
		if n := s.h.count("pipelines.UpdateDLQ"); n != 0 {
			t.Errorf("the DLQ of a config-owned pipeline was written (%d times)", n)
		}
	})

	t.Run("connectors.Delete finds a processor on the connector that replaced it", func(t *testing.T) {
		s := newWriteStack(t)
		pl := s.newPipeline("p")
		conn := s.newConnector(pl.ID, "c")
		release := s.holdLock(pl.ID)
		done := s.startQueued(pl.ID, func() error { return s.orc.Connectors.Delete(s.ctx, conn.ID) })
		// The connector is replaced by one with a processor attached.
		s.is.NoErr(s.conns.Service.Delete(s.ctx, conn.ID, (*base)(s.orc.Connectors).connectorPlugins))
		_, err := s.conns.Service.Create(s.ctx, conn.ID, connector.TypeSource, "test-plugin", pl.ID,
			connector.Config{Name: "c", Settings: map[string]string{"k": "v"}}, connector.ProvisionTypeAPI)
		s.is.NoErr(err)
		_, err = s.conns.Service.AddProcessor(s.ctx, conn.ID, "processor-of-the-new-connector")
		s.is.NoErr(err)
		release()

		err = <-done
		if !cerrors.Is(err, ErrConnectorHasProcessorsAttached) {
			t.Errorf("Connectors.Delete returned %v, want ErrConnectorHasProcessorsAttached: it checked the connector it read before it waited", err)
		}
		if n := s.h.count("connectors.Delete"); n != 0 {
			t.Errorf("the connector was deleted (%d times) under a processor it did not see", n)
		}
	})
}

// A write that waits longer than the bound is refused with a coded, retryable
// error and has written nothing.
func TestConfigWrites_RefusedWhenTheLockStaysHeld(t *testing.T) {
	s := newWriteStack(t)
	(*base)(s.orc.Pipelines).writes = writelock.New(writelock.WithWait(20 * time.Millisecond))
	pl := s.newPipeline("p")

	release := s.holdLock(pl.ID)
	defer release()
	_, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", pl.ID,
		connector.Config{Name: "c", Settings: map[string]string{"k": "v"}})

	if !cerrors.Is(err, ErrPipelineConfigBusy) {
		t.Fatalf("got %v, want ErrPipelineConfigBusy", err)
	}
	ce, ok := conduiterr.Get(err)
	if !ok {
		t.Fatalf("%v has no code", err)
	}
	s.is.Equal(ce.Code.Reason(), CodePipelineConfigBusy.Reason())
	s.is.Equal(ce.Code.GRPCCode(), codes.Aborted)
	if ce.Suggestion == "" {
		t.Error("the refusal has no suggestion")
	}
	s.is.Equal(s.h.count("connectors.Create"), 0)
	s.assertConsistent()
}

// A write whose request ends while it waits returns the context error and has
// written nothing.
func TestConfigWrites_ContextEndsWhileWaiting(t *testing.T) {
	s := newWriteStack(t)
	pl := s.newPipeline("p")
	release := s.holdLock(pl.ID)

	ctx, cancel := context.WithCancel(s.ctx)
	done := s.startQueued(pl.ID, func() error {
		return s.orc.Pipelines.Delete(ctx, pl.ID)
	})
	cancel()
	err := <-done
	if !cerrors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	release()
	s.is.Equal(s.h.count("pipelines.Delete"), 0)
	if _, err := s.pls.Get(s.ctx, pl.ID); err != nil {
		t.Errorf("the pipeline is gone: %v", err)
	}
	s.is.Equal(s.locks().Len(), 0)
}

// When a connector delete fails and rolls back, the next writer of the pipeline
// starts only after the rollback finished: the half-deleted state (the record
// gone, the pipeline still listing it) is never seen by another write.
func TestConfigWrites_RollbackFinishesBeforeTheNextWriter(t *testing.T) {
	s := newWriteStack(t)
	pl := s.newPipeline("p")
	conn := s.newConnector(pl.ID, "c")

	s.h.mu.Lock()
	s.h.failRemove = true
	s.h.mu.Unlock()
	var sawInconsistent atomic.Bool
	s.h.mu.Lock()
	s.h.onEnter = map[string]func(){"connectors.Create": func() {
		// The connector the failed delete removed must be back, and listed.
		c, err := s.conns.Get(s.ctx, conn.ID)
		cur, perr := s.pls.Get(s.ctx, pl.ID)
		if err != nil || c == nil || perr != nil || !contains(cur.ConnectorIDs, conn.ID) {
			sawInconsistent.Store(true)
		}
	}}
	s.h.mu.Unlock()

	herr, cerr := s.interleave("pipelines.RemoveConnector", "pipelines.AddConnector", 1, pl.ID,
		func() error { return s.orc.Connectors.Delete(s.ctx, conn.ID) },
		func() error {
			_, err := s.orc.Connectors.Create(s.ctx, connector.TypeSource, "test-plugin", pl.ID,
				connector.Config{Name: "c2", Settings: map[string]string{"k": "v"}})
			return err
		},
	)

	if !cerrors.Is(herr, errRemoveFailed) {
		t.Fatalf("the delete returned %v, want the injected failure", herr)
	}
	s.is.NoErr(cerr)
	if sawInconsistent.Load() {
		t.Error("a second write ran while the first was between its failed step and the end of its rollback")
	}
	s.assertConsistent()
}

// A write that changes an entity while another update of that entity was being
// validated (outside the lock) is not overwritten by the older update: the
// older update is refused and retryable.
func TestConfigWrites_UpdateValidatedAgainstStaleStoredSettingsIsRefused(t *testing.T) {
	s := newWriteStack(t)
	pl := s.newPipeline("p")
	conn := s.newConnector(pl.ID, "c") // settings {"k":"initial"}

	// The update names "***" for k: keep the stored value. Another write changes
	// k while this one waits for the lock.
	release := s.holdLock(pl.ID)
	done := s.startQueued(pl.ID, func() error {
		_, err := s.orc.Connectors.Update(s.ctx, conn.ID, "test-plugin",
			connector.Config{Name: "c", Settings: map[string]string{"k": "***"}})
		return err
	})
	_, err := s.conns.Service.Update(s.ctx, conn.ID, "test-plugin",
		connector.Config{Name: "c", Settings: map[string]string{"k": "changed-meanwhile"}})
	s.is.NoErr(err)
	release()

	if err := <-done; !cerrors.Is(err, ErrPipelineConfigBusy) {
		t.Errorf("got %v, want ErrPipelineConfigBusy: the update was validated against the old stored value", err)
	}
	got, err := s.conns.Get(s.ctx, conn.ID)
	s.is.NoErr(err)
	s.is.Equal(got.Config.Settings["k"], "changed-meanwhile")
}
