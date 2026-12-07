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

package connector

import (
	"bytes"
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// TestInstance_DataLock_TakeLock checks, for each way the mutable fields of an
// Instance are read or written, that it takes dataMu (#3651). dataMu is held by
// the test; an access that does not take it returns at once, one that does is
// parked on it. Nothing runs concurrently with the field, so the guards are not
// tested by the race detector winning a timing race: see
// TestService_MapHelpers_TakeLock, which this follows. The Service writers are
// not rows here, because they all end in Store.PrepareSet, which takes dataMu
// too and would hide a writer that skipped mutate; TestAPIReads_NoRaceWithWritesOnOtherPipelines in
// pkg/orchestrator covers them under -race.
func TestInstance_DataLock_TakeLock(t *testing.T) {
	ctx := context.Background()
	ops := map[string]func(i *Instance, s *Service){
		"snapshot":         func(i *Instance, _ *Service) { i.Snapshot() },
		"mutate":           func(i *Instance, _ *Service) { i.mutate(func() {}) },
		"mark-config":      func(i *Instance, _ *Service) { i.markConfigActive() },
		"set-state":        func(i *Instance, _ *Service) { i.setState(SourceState{}) },
		"store-prepareset": func(i *Instance, s *Service) { _, _ = s.store.PrepareSet(i.ID, i) },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			s := NewService(log.Nop(), &inmemory.DB{}, nil)
			i, err := s.Create(ctx, "c", TypeSource, "test-plugin", "p",
				Config{Name: "c", Settings: map[string]string{"k": "v"}}, ProvisionTypeAPI)
			is.New(t).NoErr(err)
			requireParksOnDataMu(t, i, func() { op(i, s) })
		})
	}
}

// requireParksOnDataMu holds i.dataMu, runs op in a goroutine, and fails if op
// returns while it is held. It spins on the scheduler until op has parked.
func requireParksOnDataMu(t *testing.T, i *Instance, op func()) {
	t.Helper()
	i.dataMu.Lock()
	held := true
	defer func() {
		if held {
			i.dataMu.Unlock()
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		op()
	}()
	buf := make([]byte, 1<<16)
	for parked := false; !parked; {
		select {
		case <-done:
			t.Fatal("returned while dataMu was held: it does not take the lock")
		default:
		}
		n := runtime.Stack(buf, true)
		// a reader parks on the RWMutex, a writer on its inner Mutex
		parked = bytes.Contains(buf[:n], []byte("[sync.RWMutex.")) || bytes.Contains(buf[:n], []byte("[sync.Mutex.Lock"))
		runtime.Gosched()
	}
	i.dataMu.Unlock()
	held = false
	<-done
}

// TestInstance_Snapshot_IsDetached: the copy shares no map, slice or state
// with the instance, so a write to the instance after the snapshot, whether it
// replaces a field or edits one in place, is not seen through the copy.
func TestInstance_Snapshot_IsDetached(t *testing.T) {
	is := is.New(t)
	live := &Instance{
		ID: "c", Type: TypeSource, PipelineID: "p", Plugin: "plug",
		Config:           Config{Name: "c", Settings: map[string]string{"k": "v"}},
		ProcessorIDs:     []string{"a", "b"},
		State:            SourceState{Position: opencdc.Position("pos")},
		UpdatedAt:        time.Unix(10, 0),
		LastActiveConfig: Config{Name: "c", Settings: map[string]string{"k": "old"}},
	}
	snap := live.Snapshot()
	is.Equal(snap.ID, "c")
	is.Equal(snap.Plugin, "plug")
	is.Equal(snap.Config, live.Config)
	is.Equal(snap.ProcessorIDs, live.ProcessorIDs)
	is.Equal(snap.State, live.State)
	is.Equal(snap.LastActiveConfig, live.LastActiveConfig)
	is.True(snap.UpdatedAt.Equal(live.UpdatedAt))

	live.Config.Settings["k"] = "changed"
	live.LastActiveConfig.Settings["k"] = "changed"
	live.ProcessorIDs[0] = "changed"
	live.State.(SourceState).Position[0] = 'X'
	is.Equal(snap.Config.Settings["k"], "v")
	is.Equal(snap.LastActiveConfig.Settings["k"], "old")
	is.Equal(snap.ProcessorIDs, []string{"a", "b"})
	is.Equal(snap.State, SourceState{Position: opencdc.Position("pos")})

	d := (&Instance{State: DestinationState{Positions: map[string]opencdc.Position{"x": opencdc.Position("p")}}}).Snapshot()
	is.Equal(d.State, DestinationState{Positions: map[string]opencdc.Position{"x": opencdc.Position("p")}})
}

// TestService_Writers_DoNotEditInPlace: AddProcessor and RemoveProcessor
// replace the processor ID slice instead of appending into or shifting the old
// backing array. A reader, or an encode that has not run yet, holding the old
// slice must keep seeing what it saw (#3651).
func TestService_Writers_DoNotEditInPlace(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	s := NewService(log.Nop(), &inmemory.DB{}, nil)
	_, err := s.Create(ctx, "c", TypeSource, "test-plugin", "p", Config{Name: "c"}, ProvisionTypeAPI)
	is.NoErr(err)
	for _, id := range []string{"a", "b", "c"} {
		_, err = s.AddProcessor(ctx, "c", id)
		is.NoErr(err)
	}
	conn, err := s.Get(ctx, "c")
	is.NoErr(err)

	held := conn.ProcessorIDs // what a reader that did not copy would hold
	_, err = s.RemoveProcessor(ctx, "c", "a")
	is.NoErr(err)
	is.Equal(held, []string{"a", "b", "c"})
	is.Equal(conn.ProcessorIDs, []string{"b", "c"})

	held = conn.ProcessorIDs
	_, err = s.AddProcessor(ctx, "c", "d")
	is.NoErr(err)
	is.Equal(held, []string{"b", "c"})
	for _, v := range held[:cap(held)] { // the spare capacity behind it too
		is.True(v != "d")
	}
	is.Equal(conn.ProcessorIDs, []string{"b", "c", "d"})
}

// TestInstance_Snapshot_ClonesPointerStates: a state held by pointer is cloned
// too, not shared.
func TestInstance_Snapshot_ClonesPointerStates(t *testing.T) {
	is := is.New(t)
	src := &SourceState{Position: opencdc.Position("p")}
	dst := &DestinationState{Positions: map[string]opencdc.Position{"x": opencdc.Position("p")}}
	gotSrc := (&Instance{State: src}).Snapshot().State.(*SourceState)
	gotDst := (&Instance{State: dst}).Snapshot().State.(*DestinationState)
	is.True(gotSrc != src && gotDst != dst)
	src.Position[0] = 'X'
	dst.Positions["x"][0] = 'X'
	is.Equal(gotSrc.Position, opencdc.Position("p"))
	is.Equal(gotDst.Positions["x"], opencdc.Position("p"))
}
