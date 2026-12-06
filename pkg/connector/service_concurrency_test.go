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
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// TestService_ConcurrentPipelines_NoMapRace drives Create, Get, Update, List
// and Delete from two goroutines, one per pipeline, the way the orchestrator
// does once config writes on different pipelines may run at the same time
// (#3642). The service's instance map is shared between the pipelines, so the
// race detector must stay quiet.
func TestService_ConcurrentPipelines_NoMapRace(t *testing.T) {
	ctx := context.Background()
	service := NewService(log.Nop(), &inmemory.DB{}, nil)

	const pipelines, rounds = 2, 40
	var wg sync.WaitGroup
	for p := 0; p < pipelines; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			is := is.New(t)
			pipelineID := fmt.Sprintf("pipeline-%d", p)
			for r := 0; r < rounds; r++ {
				id := fmt.Sprintf("conn-%d-%d", p, r)
				_, err := service.Create(ctx, id, TypeSource, "test-plugin", pipelineID,
					Config{Name: id, Settings: map[string]string{"k": "v"}}, ProvisionTypeAPI)
				is.NoErr(err)
				_, err = service.Update(ctx, id, "test-plugin", Config{Name: id, Settings: map[string]string{"k": "w"}})
				is.NoErr(err)
				_ = service.List(ctx)
				got, err := service.Get(ctx, id)
				is.NoErr(err)
				is.Equal(got.PipelineID, pipelineID)
				is.NoErr(service.Delete(ctx, id, fakePluginFetcher{}))
				// a rollback puts the same instance back, then it goes again
				is.NoErr(service.Restore(ctx, got))
				is.NoErr(service.Delete(ctx, id, fakePluginFetcher{}))
				// a failed commit rolls a Create back with Forget, which drops the
				// instance from the map the other pipeline is reading
				fid := id + "-forget"
				_, err = service.Create(ctx, fid, TypeSource, "test-plugin", pipelineID,
					Config{Name: fid, Settings: map[string]string{"k": "v"}}, ProvisionTypeAPI)
				is.NoErr(err)
				is.NoErr(service.Forget(ctx, fid))
			}
		}(p)
	}
	wg.Wait()

	is := is.New(t)
	is.Equal(len(service.List(ctx)), 0)
}
