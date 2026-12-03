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
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	proc_mock "github.com/conduitio/conduit/pkg/plugin/processor/mock"
	"github.com/google/uuid"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// A processor that is built and then dropped because its condition does not
// parse was never handed to a pipeline, so nothing else will ever tear it down.
// A standalone processor leaks its guest goroutine until it is (#2998).
func TestService_MakeRunnableProcessor_InvalidCondition_TearsDownBuiltProcessor(t *testing.T) {
	ctx := context.Background()
	procType := "processor-type"

	created := proc_mock.NewProcessor(gomock.NewController(t))
	created.EXPECT().Teardown(gomock.Any()).Return(nil).AnyTimes()
	service := NewService(log.Nop(), &inmemory.DB{}, newPluginService(t, map[string]sdk.Processor{procType: created}))

	inst, err := service.Create(ctx, uuid.NewString(), procType, Parent{}, Config{}, ProvisionTypeAPI, "")
	if err != nil {
		t.Fatal(err)
	}
	inst.Condition = "{{ not a template"

	builders := map[string]func() (*RunnableProcessor, error){
		"start":       func() (*RunnableProcessor, error) { return service.MakeRunnableProcessor(ctx, inst) },
		"reconfigure": func() (*RunnableProcessor, error) { return service.MakeRunnableProcessorForReconfigure(ctx, inst) },
	}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			built := proc_mock.NewProcessor(gomock.NewController(t))
			built.EXPECT().Teardown(gomock.Any()).Return(nil).Times(1)
			service.registry = newPluginService(t, map[string]sdk.Processor{procType: built})
			inst.running.Store(false)

			rp, err := build()

			is.True(err != nil)
			is.Equal(rp, nil)
			is.True(!inst.running.Load()) // the reservation is released too
		})
	}
}
