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
	"maps"
	"slices"

	"github.com/conduitio/conduit-commons/opencdc"
)

// This file is how an Instance's mutable data is shared (#3651).
//
// The Service hands the same *Instance to everyone: the lifecycle runs it, the
// persister encodes it, and the API reads it. Config writes on one pipeline do
// not exclude API reads of anything, so a read of Config, ProcessorIDs, State
// and the rest raced the write that changed them.
//
// Rules, which are what the guards below and TestInstance_DataLock_TakeLock
// hold in place:
//
//   - Every write to Plugin, Config, ProcessorIDs, State, UpdatedAt or
//     LastActiveConfig after the instance is published goes through mutate.
//   - A writer replaces, never edits in place: it assigns a new Config, a new
//     ProcessorIDs slice and a new State. A map or slice a reader already holds
//     is then never written to, which is what lets Store.PrepareSet keep
//     sharing them with the closure that encodes later.
//   - Everything outside the package reads through Snapshot. It returns a
//     detached copy, so the caller can read it for as long as it likes.
//
// Lock order. dataMu is a leaf: mutate, Snapshot and Store.PrepareSet hold it
// for the field access alone and call nothing while holding it, so it cannot
// take part in a cycle. The locks that may be held when it is taken, outermost
// first: the orchestrator's per-pipeline write lock, then Service.mu (released
// before an instance is touched), then the embedded Instance lock (Source and
// Destination hold it across plugin calls and Persist, whose PrepareSet takes
// dataMu under it), then dataMu. Nothing takes the Instance lock or any other
// lock while holding dataMu, so no code path reverses that order.

// dataLock and dataRLock take dataMu and return the matching unlock. The
// callers take the unlock as a value, so the guard marker can sit on a plain
// assignment, as in Service.lock (#3642).
func (i *Instance) dataLock() func() {
	i.dataMu.Lock()
	return i.dataMu.Unlock
}

func (i *Instance) dataRLock() func() {
	i.dataMu.RLock()
	return i.dataMu.RUnlock
}

// mutate runs fn, which assigns the mutable fields, with dataMu held for
// writing. fn must not call anything that takes a lock.
func (i *Instance) mutate(fn func()) {
	// nolintlint: wastedassign reports this line or not depending on the rest
	// of the package (it stopped reporting it with #3813's changes, then
	// reported it once the directive was dropped), so the directive must not
	// be judged unused.
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign,nolintlint // the guard below is removable; the mutant keeps this no-op
	// guard: connector-instance-write-lock tests=^TestInstance_DataLock_TakeLock$
	unlock = i.dataLock()
	defer unlock()
	fn()
}

// markConfigActive records the current Config as the one the connector was
// last started with. Source.Open and Destination.Open call it.
func (i *Instance) markConfigActive() {
	i.mutate(func() { i.LastActiveConfig = i.Config })
}

// setState replaces the connector's state. Source.Ack calls it.
func (i *Instance) setState(state any) {
	i.mutate(func() { i.State = state })
}

// Snapshot returns a copy of the instance's data that nothing else holds: the
// settings maps, the processor ID list and the state are cloned, so a write to
// the instance after Snapshot returns is not seen through the copy and a read
// of the copy is not a race with it. It is what the API and export read.
//
// The copy carries the data only (ID, Type, Config, PipelineID, Plugin,
// ProcessorIDs, State, ProvisionedBy, CreatedAt, UpdatedAt, LastActiveConfig).
// It has no logger, persister or inspector and is not registered anywhere, so
// it can be read and stored but not started, inspected or closed; use the
// instance the Service returned for that.
func (i *Instance) Snapshot() *Instance {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: connector-instance-snapshot-lock tests=^TestInstance_DataLock_TakeLock$
	unlock = i.dataRLock()
	defer unlock()
	return &Instance{
		ID:                i.ID,
		Type:              i.Type,
		Config:            cloneConfig(i.Config),
		PipelineID:        i.PipelineID,
		Plugin:            i.Plugin,
		ProcessorIDs:      slices.Clone(i.ProcessorIDs),
		State:             cloneState(i.State),
		ProvisionedBy:     i.ProvisionedBy,
		CreatedAt:         i.CreatedAt,
		UpdatedAt:         i.UpdatedAt,
		LastActiveConfig:  cloneConfig(i.LastActiveConfig),
		FirstStartPending: i.FirstStartPending,
	}
}

func cloneConfig(c Config) Config {
	return Config{Name: c.Name, Settings: maps.Clone(c.Settings)}
}

func cloneState(state any) any {
	switch st := state.(type) {
	case SourceState:
		return SourceState{Position: slices.Clone(st.Position)}
	case DestinationState:
		out := DestinationState{}
		if st.Positions != nil {
			out.Positions = make(map[string]opencdc.Position, len(st.Positions))
			for k, v := range st.Positions {
				out.Positions[k] = slices.Clone(v)
			}
		}
		return out
	case *SourceState:
		if st == nil {
			return st
		}
		return &SourceState{Position: slices.Clone(st.Position)}
	case *DestinationState:
		if st == nil {
			return st
		}
		d := cloneState(*st).(DestinationState)
		return &d
	default:
		// nil, or a shape this package never builds (Source.Ack and the store
		// only produce the value types above). Returned as is: it cannot be
		// cloned without knowing it, and nothing writes one.
		return state
	}
}
