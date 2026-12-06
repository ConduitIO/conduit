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

import (
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	proc_mock "github.com/conduitio/conduit/pkg/plugin/processor/mock"
	"github.com/conduitio/conduit/pkg/processor/panicguard"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

func isAbandonedErr(err error) bool {
	ce, ok := conduiterr.Get(err)
	return ok && ce.Code.Reason() == panicguard.CodeProcessorTeardownAbandoned.Reason()
}

// After the engine abandons a processor's Teardown (#3479) the instance stays
// running, and start, update and delete are refused with a coded error that
// names the processor and still matches ErrProcessorRunning. They are allowed
// again if the stuck Teardown ever returns.
func TestService_AbandonedTeardown_RefusesStartUpdateDeleteWithCodedError(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	procType := "processor-type"
	p := proc_mock.NewProcessor(gomock.NewController(t))
	p.EXPECT().Teardown(gomock.Any()).Return(nil).AnyTimes()
	registry := newPluginService(t, map[string]sdk.Processor{procType: p})
	service := NewService(log.Nop(), &inmemory.DB{}, registry)

	i, err := service.Create(ctx, uuid.NewString(), procType, Parent{}, Config{}, ProvisionTypeAPI, "cond")
	is.NoErr(err)
	rp, err := service.MakeRunnableProcessor(ctx, i)
	is.NoErr(err)

	// Plain running (no abandoned teardown): the uncoded sentinel, as before.
	_, err = service.MakeRunnableProcessor(ctx, i)
	is.True(cerrors.Is(err, ErrProcessorRunning))
	is.True(!isAbandonedErr(err))

	rp.MarkTeardownAbandoned()

	_, err = service.MakeRunnableProcessor(ctx, i)
	is.True(isAbandonedErr(err))
	is.True(cerrors.Is(err, ErrProcessorRunning))
	is.True(strings.Contains(err.Error(), i.ID))
	_, err = service.Update(ctx, i.ID, procType, Config{})
	is.True(isAbandonedErr(err))
	is.True(cerrors.Is(err, ErrProcessorRunning))
	err = service.Delete(ctx, i.ID)
	is.True(isAbandonedErr(err))

	// The stuck Teardown returns late: the processor is released.
	is.NoErr(rp.Teardown(ctx))
	is.NoErr(service.Delete(ctx, i.ID))
}

// The boundary race: Teardown returns just as the engine's timer fires, so the
// Teardown clears the flags BEFORE MarkTeardownAbandoned sets the abandoned
// flag. The instance is not running and not stuck; the next start must succeed
// and must not leave a stale flag that turns later refusals of the healthy
// instance into "restart Conduit".
func TestService_AbandonedMarkAfterLateTeardown_DoesNotLeaveStaleFlag(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	procType := "processor-type"
	p := proc_mock.NewProcessor(gomock.NewController(t))
	p.EXPECT().Teardown(gomock.Any()).Return(nil).AnyTimes()
	registry := newPluginService(t, map[string]sdk.Processor{procType: p})
	service := NewService(log.Nop(), &inmemory.DB{}, registry)

	i, err := service.Create(ctx, uuid.NewString(), procType, Parent{}, Config{}, ProvisionTypeAPI, "cond")
	is.NoErr(err)
	rp, err := service.MakeRunnableProcessor(ctx, i)
	is.NoErr(err)

	is.NoErr(rp.Teardown(ctx)) // the late Teardown completes first ...
	rp.MarkTeardownAbandoned() // ... then the engine marks it abandoned (stale)

	rp2, err := service.MakeRunnableProcessor(ctx, i)
	is.NoErr(err) // not stuck: start succeeds

	_, err = service.MakeRunnableProcessor(ctx, i) // refused because running, not abandoned
	is.True(cerrors.Is(err, ErrProcessorRunning))
	is.True(!isAbandonedErr(err))
	is.NoErr(rp2.Teardown(ctx))
}

// The interleaving: (1) Teardown of run 1 returns and running goes false; (2) a
// restart takes the instance (run 2); (3) the engine's timeout path then marks
// run 1's runnable abandoned, late. That mark belongs to run 1 and must not
// taint run 2. A mark for the CURRENT run must still stand.
func TestService_LateAbandonMarkOfEarlierRun_DoesNotTaintRestart(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	procType := "processor-type"
	p := proc_mock.NewProcessor(gomock.NewController(t))
	p.EXPECT().Teardown(gomock.Any()).Return(nil).AnyTimes()
	registry := newPluginService(t, map[string]sdk.Processor{procType: p})
	service := NewService(log.Nop(), &inmemory.DB{}, registry)

	i, err := service.Create(ctx, uuid.NewString(), procType, Parent{}, Config{}, ProvisionTypeAPI, "cond")
	is.NoErr(err)
	run1, err := service.MakeRunnableProcessor(ctx, i)
	is.NoErr(err)
	is.NoErr(run1.Teardown(ctx))                       // (1)
	run2, err := service.MakeRunnableProcessor(ctx, i) // (2)
	is.NoErr(err)
	run1.MarkTeardownAbandoned() // (3) late, for run 1

	_, err = service.MakeRunnableProcessor(ctx, i)
	is.True(cerrors.Is(err, ErrProcessorRunning))
	is.True(!isAbandonedErr(err)) // run 2 is healthy
	err = service.Delete(ctx, i.ID)
	is.True(cerrors.Is(err, ErrProcessorRunning))
	is.True(!isAbandonedErr(err))

	// A real abandon of the current run (generation matches) is not dropped.
	run2.MarkTeardownAbandoned()
	_, err = service.MakeRunnableProcessor(ctx, i)
	is.True(isAbandonedErr(err))
	err = service.Delete(ctx, i.ID)
	is.True(isAbandonedErr(err))
}
