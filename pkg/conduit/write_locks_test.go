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

package conduit

import (
	"testing"

	"github.com/matryer/is"
)

// #2992: the orchestrator's config writes and provisioning's ImportAPI and
// DeleteAPI (the Kafka Connect REST adapter) write the same pipelines. They
// exclude each other only through one shared set of per-pipeline write locks,
// so the runtime must hand both the same set. Two private sets would compile,
// pass every unit test of each package and exclude nothing.
func TestRuntime_OrchestratorAndProvisioningShareWriteLocks(t *testing.T) {
	is := is.New(t)
	cfg := DefaultConfigWithBasePath(t.TempDir())
	cfg.DB.Type = DBTypeInMemory
	cfg.Pipelines.Path = t.TempDir()

	r, err := NewRuntime(cfg)
	is.NoErr(err)

	is.True(r.Orchestrator.WriteLocks() != nil)
	is.True(r.Orchestrator.WriteLocks() == r.ProvisionService.WriteLocks())
}
