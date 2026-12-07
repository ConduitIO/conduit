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
	"maps"
	"slices"
)

// This file is how a pipeline Instance's mutable data is shared (#3666), the
// pipeline counterpart of pkg/connector/instance_data.go (#3651).
//
// The Service hands the same *Instance to everyone: the lifecycle runs it, the
// store encodes it, and the API reads it. Config writes serialise per pipeline
// in the orchestrator, but they do not exclude an API read of any pipeline, and
// the lifecycle's status write (Error) is not under that lock at all. So a read
// of Config, DLQ, ConnectorIDs and the rest raced the write that changed them.
//
// Rules, which the guards below and TestInstance_DataLock_TakeLock hold in
// place:
//
//   - Every write to Config, Error, UpdatedAt, DLQ, ConnectorIDs or ProcessorIDs
//     after the instance is published goes through mutate.
//   - A writer replaces, never edits in place: a new ConnectorIDs or
//     ProcessorIDs slice, a new DLQ with its own Settings map. A slice or map a
//     reader already holds is then never written to.
//   - Everything that can run while a write is in flight reads through
//     Snapshot, which returns a detached copy.
//
// Lock order. dataMu is a leaf: mutate and Snapshot hold it for the field access
// alone and call nothing while holding it, so it cannot take part in a cycle.
// No I/O (store write, plugin call) runs under it: Store.Set encodes a Snapshot
// and writes after dataMu is released. The locks that may be held when it is
// taken, outermost first: the orchestrator's per-pipeline write lock, then
// Service.mu (Update holds it across its own mutate so the name set and the
// Config change together), then dataMu. statusLock is a second leaf and is never
// held together with dataMu. The lock order for the connector and processor
// instances in pkg/connector/instance_data.go is unchanged: those locks are
// taken after the pipeline's, never while holding dataMu.

func (p *Instance) dataLock() func() {
	p.dataMu.Lock()
	return p.dataMu.Unlock
}

func (p *Instance) dataRLock() func() {
	p.dataMu.RLock()
	return p.dataMu.RUnlock
}

// mutate runs fn, which assigns the mutable fields, with dataMu held for
// writing. fn must not call anything that takes a lock.
func (p *Instance) mutate(fn func()) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: pipeline-instance-write-lock tests=^TestInstance_DataLock_TakeLock$
	unlock = p.dataLock()
	defer unlock()
	fn()
}

// setError replaces the pipeline's error message. UpdateStatus calls it from
// the lifecycle goroutine, outside every config write lock.
func (p *Instance) setError(msg string) {
	p.mutate(func() { p.Error = msg })
}

// Snapshot returns a copy of the instance's data that nothing else holds: the
// DLQ settings and the connector and processor ID lists are cloned, so a write
// to the instance after Snapshot returns is not seen through the copy and a
// read of the copy is not a race with it. It is what the API, export, the
// store and the lifecycle's start path read.
//
// The copy carries the data only, and the status as it was when the copy was
// taken. It is not registered anywhere and a status set on it does not reach
// the pipeline: use the instance the Service returned for SetStatus and for a
// status that must be current.
func (p *Instance) Snapshot() *Instance {
	status := p.GetStatus() // before dataMu: the two locks are never held together
	unlock := func() {}     //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: pipeline-instance-snapshot-lock tests=^TestInstance_DataLock_TakeLock$
	unlock = p.dataRLock()
	defer unlock()
	out := &Instance{
		ID:            p.ID,
		Config:        p.Config,
		Error:         p.Error,
		CreatedAt:     p.CreatedAt,
		UpdatedAt:     p.UpdatedAt,
		ProvisionedBy: p.ProvisionedBy,
		DLQ:           cloneDLQ(p.DLQ),
		ConnectorIDs:  slices.Clone(p.ConnectorIDs),
		ProcessorIDs:  slices.Clone(p.ProcessorIDs),
		status:        status,
	}
	return out
}

func cloneDLQ(d DLQ) DLQ {
	d.Settings = maps.Clone(d.Settings)
	return d
}

// name returns the pipeline's name, read under dataMu.
func (p *Instance) name() string {
	unlock := p.dataRLock()
	defer unlock()
	return p.Config.Name
}
