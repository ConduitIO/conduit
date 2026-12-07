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

package pipeline

import (
	"bytes"
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// TestInstance_DataLock_TakeLock checks, for each way the mutable fields of a
// pipeline Instance are read or written, that it takes dataMu (#3666). dataMu
// is held by the test; an access that does not take it returns at once, one
// that does is parked on it. Nothing runs concurrently with the field, so the
// guards are not tested by the race detector winning a timing race: see
// pkg/connector.TestInstance_DataLock_TakeLock, which this follows. The Service
// writers are not rows here, because each of them ends in Store.Set, which
// takes dataMu through Snapshot and would hide a writer that skipped mutate;
// TestPipelineAPIReads_NoRaceWithWrites in pkg/orchestrator covers them under
// -race.
func TestInstance_DataLock_TakeLock(t *testing.T) {
	ctx := context.Background()
	ops := map[string]func(p *Instance, s *Service){
		"snapshot":     func(p *Instance, _ *Service) { p.Snapshot() },
		"mutate":       func(p *Instance, _ *Service) { p.mutate(func() {}) },
		"set-error":    func(p *Instance, _ *Service) { p.setError("e") },
		"name":         func(p *Instance, _ *Service) { _ = p.name() },
		"store-encode": func(p *Instance, s *Service) { _, _ = s.store.encode(p) },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			s := NewService(log.Nop(), &inmemory.DB{})
			p, err := s.Create(ctx, "p", Config{Name: "p"}, ProvisionTypeAPI)
			is.New(t).NoErr(err)
			requireParksOnDataMu(t, p, func() { op(p, s) })
		})
	}
}

// requireParksOnDataMu holds p.dataMu, runs op in a goroutine, and fails if op
// returns while it is held. It spins on the scheduler until op has parked.
func requireParksOnDataMu(t *testing.T, p *Instance, op func()) {
	t.Helper()
	p.dataMu.Lock()
	held := true
	defer func() {
		if held {
			p.dataMu.Unlock()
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
	p.dataMu.Unlock()
	held = false
	<-done
}

// TestInstance_Snapshot_IsDetached: the copy shares no map or slice with the
// instance, so a write to the instance after the snapshot, whether it replaces
// a field or edits one in place, is not seen through the copy.
func TestInstance_Snapshot_IsDetached(t *testing.T) {
	is := is.New(t)
	live := &Instance{
		ID: "p", Config: Config{Name: "n", Description: "d"}, Error: "boom",
		CreatedAt: time.Unix(5, 0), UpdatedAt: time.Unix(10, 0), ProvisionedBy: ProvisionTypeConfig,
		DLQ:          DLQ{Plugin: "builtin:log", Settings: map[string]string{"k": "v"}, WindowSize: 3, WindowNackThreshold: 1},
		ConnectorIDs: []string{"a", "b"},
		ProcessorIDs: []string{"x"},
	}
	live.SetStatus(StatusDegraded)
	snap := live.Snapshot()
	is.Equal(snap.ID, "p")
	is.Equal(snap.Config, live.Config)
	is.Equal(snap.Error, "boom")
	is.True(snap.UpdatedAt.Equal(live.UpdatedAt) && snap.CreatedAt.Equal(live.CreatedAt))
	is.Equal(snap.ProvisionedBy, ProvisionTypeConfig)
	is.Equal(snap.DLQ, live.DLQ)
	is.Equal(snap.ConnectorIDs, live.ConnectorIDs)
	is.Equal(snap.ProcessorIDs, live.ProcessorIDs)
	is.Equal(snap.GetStatus(), StatusDegraded)

	live.DLQ.Settings["k"] = "changed"
	live.ConnectorIDs[0] = "changed"
	live.ProcessorIDs[0] = "changed"
	live.SetStatus(StatusRunning)
	is.Equal(snap.DLQ.Settings["k"], "v")
	is.Equal(snap.ConnectorIDs, []string{"a", "b"})
	is.Equal(snap.ProcessorIDs, []string{"x"})
	is.Equal(snap.GetStatus(), StatusDegraded)
}

// TestService_Writers_DoNotEditInPlace: AddConnector, RemoveConnector,
// AddProcessor, RemoveProcessor and UpdateDLQ replace the ID slices and the DLQ
// settings instead of appending into, shifting or sharing the old ones. A
// reader holding the old value must keep seeing what it saw (#3666).
func TestService_Writers_DoNotEditInPlace(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	s := NewService(log.Nop(), &inmemory.DB{})
	pl, err := s.Create(ctx, "p", Config{Name: "p"}, ProvisionTypeAPI)
	is.NoErr(err)
	for _, id := range []string{"a", "b", "c"} {
		_, err = s.AddConnector(ctx, "p", id)
		is.NoErr(err)
		_, err = s.AddProcessor(ctx, "p", id)
		is.NoErr(err)
	}

	heldC, heldP := pl.ConnectorIDs, pl.ProcessorIDs // what a reader that did not copy would hold
	_, err = s.RemoveConnector(ctx, "p", "a")
	is.NoErr(err)
	_, err = s.RemoveProcessor(ctx, "p", "a")
	is.NoErr(err)
	is.Equal(heldC, []string{"a", "b", "c"})
	is.Equal(heldP, []string{"a", "b", "c"})
	is.Equal(pl.ConnectorIDs, []string{"b", "c"})
	is.Equal(pl.ProcessorIDs, []string{"b", "c"})

	heldC, heldP = pl.ConnectorIDs, pl.ProcessorIDs
	_, err = s.AddConnector(ctx, "p", "d")
	is.NoErr(err)
	_, err = s.AddProcessor(ctx, "p", "d")
	is.NoErr(err)
	is.Equal(heldC, []string{"b", "c"})
	is.Equal(heldP, []string{"b", "c"})
	for _, held := range [][]string{heldC, heldP} {
		for _, v := range held[:cap(held)] { // the spare capacity behind it too
			is.True(v != "d")
		}
	}

	settings := map[string]string{"k": "v"}
	_, err = s.UpdateDLQ(ctx, "p", DLQ{Plugin: "builtin:log", Settings: settings, WindowSize: 1})
	is.NoErr(err)
	settings["k"] = "changed" // the caller edits its map after the write
	is.Equal(pl.DLQ.Settings["k"], "v")
}

// TestStore_EncodeReadsASnapshot: what the store writes is the instance as one
// consistent copy, with its status.
func TestStore_EncodeReadsASnapshot(t *testing.T) {
	is := is.New(t)
	s := NewService(log.Nop(), &inmemory.DB{})
	pl, err := s.Create(context.Background(), "p", Config{Name: "p"}, ProvisionTypeAPI)
	is.NoErr(err)
	is.NoErr(s.UpdateStatus(context.Background(), "p", StatusDegraded, "boom"))
	got, err := s.store.Get(context.Background(), "p")
	is.NoErr(err)
	is.Equal(got.Error, "boom")
	is.Equal(got.GetStatus(), StatusDegraded)
	is.Equal(got.ID, pl.ID)
}
