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

package processor

import "maps"

// This file is how an Instance's mutable data is shared (#3651); the
// connector package has the same rules, see connector/instance_data.go for
// the reasoning.
//
//   - Plugin, Config and UpdatedAt are written only through mutate, and a
//     writer assigns a new Config rather than editing the Settings map.
//   - Everything outside the package reads through Snapshot.
//
// Lock order: dataMu is a leaf. It is held for the field access alone and
// nothing is called while it is held, so it can be taken under any other lock
// (the orchestrator's per-pipeline write lock, Service.mu once released, the
// lifecycle's admission lock) and cannot take part in a cycle.

func (i *Instance) dataLock() func() {
	i.dataMu.Lock()
	return i.dataMu.Unlock
}

func (i *Instance) dataRLock() func() {
	i.dataMu.RLock()
	return i.dataMu.RUnlock
}

// mutate runs fn, which assigns Plugin, Config and UpdatedAt, with dataMu held
// for writing. fn must not call anything that takes a lock.
func (i *Instance) mutate(fn func()) {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: processor-instance-write-lock tests=^TestInstance_DataLock_TakeLock$
	unlock = i.dataLock()
	defer unlock()
	fn()
}

// Snapshot returns a copy of the instance's data that nothing else holds: the
// settings map is cloned, so a write to the instance after Snapshot returns is
// not seen through the copy and a read of the copy is not a race with it. It
// is what the API and export read.
//
// The copy carries the data only (ID, Plugin, Condition, Parent, Config,
// ProvisionedBy, CreatedAt, UpdatedAt). It has no inspectors and no running
// state and is not registered anywhere, so it can be read and stored but not
// made runnable, inspected or closed; use the instance the Service returned
// for that.
func (i *Instance) Snapshot() *Instance {
	unlock := func() {} //nolint:ineffassign,staticcheck,wastedassign // the guard below is removable; the mutant keeps this no-op
	// guard: processor-instance-snapshot-lock tests=^TestInstance_DataLock_TakeLock$
	unlock = i.dataRLock()
	defer unlock()
	return &Instance{
		ID:            i.ID,
		CreatedAt:     i.CreatedAt,
		UpdatedAt:     i.UpdatedAt,
		ProvisionedBy: i.ProvisionedBy,
		Plugin:        i.Plugin,
		Condition:     i.Condition,
		Parent:        i.Parent,
		Config:        Config{Settings: maps.Clone(i.Config.Settings), Workers: i.Config.Workers},
	}
}
