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

package migrate

import (
	"context"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/matryer/is"
)

// The generator validates every file it writes. A plugin reference pinned to the
// built-in Kafka connector's version, the shape the Kafka mirror translation
// writes, must pass that check.
func TestValidatePipeline_AcceptsAPinnedBuiltinReference(t *testing.T) {
	is := is.New(t)
	v := migrate.BuiltinConnectorVersion("builtin:kafka")
	is.True(v != "")
	f := "version: \"2.2\"\npipelines:\n  - id: p\n    status: stopped\n    connectors:\n" +
		"      - id: s\n        type: source\n        plugin: builtin:kafka@" + v + "\n        settings:\n          servers: localhost:9092\n          topics: t\n" +
		"      - id: d\n        type: destination\n        plugin: builtin:kafka@" + v + "\n        settings:\n          servers: localhost:9092\n          topic: t\n"
	is.NoErr(ValidatePipeline(context.Background())("p.yaml", []byte(f)))
}
