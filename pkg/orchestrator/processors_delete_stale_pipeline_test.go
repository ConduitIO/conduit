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
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/matryer/is"
)

// TestProcessorOrchestrator_Delete_RollbackReReadsPipelineUnderLock: a processor
// delete that waited on the pipeline write lock while another
// write committed a processor ID, then failed its own commit, must restore the
// pipeline's ProcessorIDs to what the store holds, not to its pre-lock read.
func TestProcessorOrchestrator_Delete_RollbackReReadsPipelineUnderLock(t *testing.T) {
	forEachFaultStore(t, func(t *testing.T, db *faultDB) {
		is := is.New(t)
		e := newCommitFailureEnv(t, db)
		parent := processor.Parent{ID: e.pl.ID, Type: processor.ParentTypePipeline}
		cfg := processor.Config{Settings: map[string]string{"k": "v"}, Workers: 1}
		first := e.addProcessor(t, parent, cfg)

		var h writelock.Hold
		is.NoErr(h.Acquire(e.ctx, e.orc.WriteLocks(), e.pl.ID, "test-concurrent-write"))
		done := make(chan error, 1)
		go func() { done <- e.orc.Processors.Delete(e.ctx, first.ID) }()
		for e.orc.WriteLocks().Waiters(e.pl.ID) == 0 {
			time.Sleep(time.Millisecond)
		}
		// The concurrent write, committed while Delete waits on the lock.
		_, err := e.pls.AddProcessor(e.ctx, e.pl.ID, "concurrent")
		is.NoErr(err)
		wantErr := cerrors.New("commit refused")
		db.failNextCommits(wantErr)
		h.Release()
		err = <-done
		is.True(cerrors.Is(err, wantErr))
		db.heal()

		pls, _, _ := e.restarted(t)
		stored, err := pls.Get(e.ctx, e.pl.ID)
		is.NoErr(err)
		live, err := e.pls.Get(e.ctx, e.pl.ID)
		is.NoErr(err)
		is.Equal(live.Snapshot().ProcessorIDs, stored.ProcessorIDs) // memory matches store
	})
}
