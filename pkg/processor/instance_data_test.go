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
	"runtime"
	"testing"

	"github.com/matryer/is"
)

// TestInstance_DataLock_TakeLock checks that Snapshot and mutate take dataMu
// (#3651), by the method of connector.TestInstance_DataLock_TakeLock: the test
// holds the lock, and an access that does not take it returns at once.
func TestInstance_DataLock_TakeLock(t *testing.T) {
	ops := map[string]func(i *Instance){
		"snapshot": func(i *Instance) { i.Snapshot() },
		"mutate":   func(i *Instance) { i.mutate(func() {}) },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			i := &Instance{ID: "p"}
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
				op(i)
			}()
			buf := make([]byte, 1<<16)
			for parked := false; !parked; {
				select {
				case <-done:
					t.Fatal("returned while dataMu was held: it does not take the lock")
				default:
				}
				n := runtime.Stack(buf, true)
				parked = bytes.Contains(buf[:n], []byte("[sync.RWMutex.")) || bytes.Contains(buf[:n], []byte("[sync.Mutex.Lock"))
				runtime.Gosched()
			}
			i.dataMu.Unlock()
			held = false
			<-done
		})
	}
}

// TestInstance_Snapshot_IsDetached: the copy shares no map with the instance.
func TestInstance_Snapshot_IsDetached(t *testing.T) {
	is := is.New(t)
	live := &Instance{
		ID: "p", Plugin: "noop", Condition: "c",
		Parent: Parent{ID: "x", Type: ParentTypeConnector},
		Config: Config{Settings: map[string]string{"k": "v"}, Workers: 3},
	}
	snap := live.Snapshot()
	is.Equal(snap.Config, live.Config)
	is.Equal(snap.Parent, live.Parent)
	is.Equal(snap.Condition, "c")
	live.Config.Settings["k"] = "changed"
	is.Equal(snap.Config.Settings["k"], "v")
}
