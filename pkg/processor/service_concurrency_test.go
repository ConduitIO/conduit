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
	"bytes"
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/log"
	proc_mock "github.com/conduitio/conduit/pkg/plugin/processor/mock"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// TestService_ConcurrentPipelines_NoMapRace is the processor counterpart of the
// connector test of the same name (#3642): two pipelines create, update, list
// and delete processors at the same time against one shared instance map.
func TestService_ConcurrentPipelines_NoMapRace(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	p := proc_mock.NewProcessor(ctrl)
	p.EXPECT().Teardown(gomock.Any()).Return(nil).AnyTimes()
	reg := newPluginService(t, nil)
	reg.EXPECT().NewProcessor(gomock.Any(), "test-processor", gomock.Any(), gomock.Any()).Return(p, nil).AnyTimes()
	service := NewService(log.Nop(), &inmemory.DB{}, reg)

	const pipelines, rounds = 2, 40
	var wg sync.WaitGroup
	for n := 0; n < pipelines; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			is := is.New(t)
			parent := Parent{ID: fmt.Sprintf("pipeline-%d", n), Type: ParentTypePipeline}
			for r := 0; r < rounds; r++ {
				id := fmt.Sprintf("proc-%d-%d", n, r)
				_, err := service.Create(ctx, id, "test-processor", parent,
					Config{Settings: map[string]string{"k": "v"}, Workers: 1}, ProvisionTypeAPI, "")
				is.NoErr(err)
				_, err = service.Update(ctx, id, "test-processor", Config{Settings: map[string]string{"k": "w"}, Workers: 1})
				is.NoErr(err)
				_ = service.List(ctx)
				got, err := service.Get(ctx, id)
				is.NoErr(err)
				is.Equal(got.Parent, parent)
				is.NoErr(service.Delete(ctx, id))
				// a rollback puts the same instance back, then it goes again
				is.NoErr(service.Restore(ctx, got))
				is.NoErr(service.Delete(ctx, id))
				// a failed commit rolls a Create back with Forget, which drops the
				// instance from the map the other pipeline is reading
				fid := id + "-forget"
				_, err = service.Create(ctx, fid, "test-processor", parent,
					Config{Settings: map[string]string{"k": "v"}, Workers: 1}, ProvisionTypeAPI, "")
				is.NoErr(err)
				is.NoErr(service.Forget(ctx, fid))
			}
		}(n)
	}
	wg.Wait()

	is := is.New(t)
	is.Equal(len(service.List(ctx)), 0)
}

// TestService_MapHelpers_TakeLock checks, for each helper that touches the
// instance map, that it takes mu. mu is held by the test; a helper that does
// not take it returns at once, one that does is parked on it. This is what
// the map-lock guards are tested by: the old way (two goroutines racing, the
// race detector reporting) sometimes died on the runtime's own "concurrent map
// read and map write" fatal error first, which the guard mutation gate cannot
// count as a kill (about 1 run in 8). Here nothing runs concurrently with the
// map, so there is no race to report and no fatal error, and no sleep either:
// the test spins on the scheduler until the helper has parked or returned.
func TestService_MapHelpers_TakeLock(t *testing.T) {
	ops := map[string]func(s *Service){
		"list":     func(s *Service) { s.List(context.Background()) },
		"read":     func(s *Service) { s.lookup("a") },
		"write":    func(s *Service) { s.put("a", &Instance{ID: "a"}) },
		"delete":   func(s *Service) { s.remove("a") },
		"register": func(s *Service) { s.registerIfAbsent(&Instance{ID: "a"}) },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			s := NewService(log.Nop(), &inmemory.DB{}, newPluginService(t, nil))
			s.mu.Lock()
			held := true
			defer func() {
				if held {
					s.mu.Unlock()
				}
			}()
			done := make(chan struct{})
			go func() {
				defer close(done)
				op(s)
			}()
			buf := make([]byte, 1<<16)
			for parked := false; !parked; {
				select {
				case <-done:
					t.Fatal("helper returned while mu was held: it does not take the lock")
				default:
				}
				n := runtime.Stack(buf, true)
				// a reader parks on the RWMutex, a writer on its inner Mutex
				parked = bytes.Contains(buf[:n], []byte("[sync.RWMutex.")) || bytes.Contains(buf[:n], []byte("[sync.Mutex.Lock"))
				runtime.Gosched()
			}
			s.mu.Unlock()
			held = false
			<-done
		})
	}
}
