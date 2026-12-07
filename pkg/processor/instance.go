// Copyright © 2022 Meroxa, Inc.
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

//go:generate stringer -type=ParentType -trimprefix ParentType

package processor

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/inspector"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
)

const (
	ParentTypeConnector ParentType = iota + 1
	ParentTypePipeline
)

const (
	ProvisionTypeAPI ProvisionType = iota
	ProvisionTypeConfig
)

type (
	// ParentType defines the parent type of processor.
	ParentType int
	// ProvisionType defines provisioning type
	ProvisionType int
)

// Instance represents a processor persisted in a database.
// An Instance is used to create a RunnableProcessor which represents
// a processor which can be used in a pipeline.
type Instance struct {
	ID            string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	ProvisionedBy ProvisionType

	Plugin string
	// Condition is a goTemplate formatted string, the value provided to the template is a sdk.Record, it should evaluate
	// to a boolean value, indicating a condition to run the processor for a specific record or not. (template functions
	// provided by `sprig` are injected)
	Condition string
	Parent    Parent
	Config    Config

	// dataMu guards Plugin, Config and UpdatedAt, the fields that change after
	// the instance is published while the API and export read them. ID,
	// CreatedAt, ProvisionedBy, Condition and Parent never change. Writers go
	// through mutate, readers outside the package through Snapshot; see
	// instance_data.go. A leaf lock: nothing is called while it is held.
	dataMu sync.RWMutex

	// Needed because a user can start inspecting a processor
	// before the processor is actually running.
	inInsp  *inspector.Inspector
	outInsp *inspector.Inspector
	// running guards the instance against a concurrent Update/Delete while it is
	// live in a pipeline. It is read on the API goroutine (Service.Update/Delete)
	// and written on the pipeline's Run goroutine (RunnableProcessor.Teardown at
	// stop), so it must be accessed atomically. MakeRunnableProcessor uses
	// CompareAndSwap to reserve it, which also makes the "refuse if already
	// running" guard a single atomic test-and-set rather than a racy read+write.
	running atomic.Bool
	// teardownAbandoned is set while the engine has given up on a Teardown that
	// has not returned (#3479); running stays true meanwhile. It only changes
	// which error the running guards return.
	//
	// The state is a generation pair, not a bool, so a mark that arrives after
	// the instance was restarted cannot taint the new run. runGen counts runs
	// (MakeRunnableProcessor bumps it once it holds the reservation);
	// abandonedGen holds the run generation of the last abandoned Teardown, 0 for
	// none. The instance is abandoned iff abandonedGen == runGen, a single
	// atomic comparison with no check-then-set window: a late mark carries the
	// old generation and is void the moment a restart bumps runGen.
	runGen       atomic.Uint64
	abandonedGen atomic.Uint64
}

// teardownAbandonedNow reports whether the current run's Teardown was abandoned
// and has not returned.
func (i *Instance) teardownAbandonedNow() bool {
	g := i.abandonedGen.Load()
	return g != 0 && g == i.runGen.Load()
}

// errRunning is the error for an operation refused because the instance is
// running: ErrProcessorRunning, coded and naming the abandoned teardown when
// that is why it is still running.
func (i *Instance) errRunning(operation string) error {
	// Invariant 7 / #3479: name the abandoned teardown, so the operator restarts
	// the process instead of retrying.
	// guard: processor-teardown-abandoned-coded tests=^TestService_AbandonedTeardown_
	if i.teardownAbandonedNow() {
		return panicguard.TeardownAbandonedError(i.ID, operation, ErrProcessorRunning)
	}
	return ErrProcessorRunning
}

func (i *Instance) init(logger log.CtxLogger) {
	i.inInsp = inspector.New(logger, inspector.DefaultBufferSize)
	i.outInsp = inspector.New(logger, inspector.DefaultBufferSize)
}

func (i *Instance) InspectIn(ctx context.Context, id string) *inspector.Session {
	return i.inInsp.NewSession(ctx, id)
}

func (i *Instance) InspectOut(ctx context.Context, id string) *inspector.Session {
	return i.outInsp.NewSession(ctx, id)
}

func (i *Instance) Close() {
	i.inInsp.Close()
	i.outInsp.Close()
}

// Parent represents the connection to the entity a processor is connected to.
type Parent struct {
	// ID of the parent.
	ID string
	// Type of the parent.
	Type ParentType
}

// Config holds configuration data for building a processor.
type Config struct {
	Settings map[string]string
	Workers  int
}
