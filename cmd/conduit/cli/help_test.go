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

package cli_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/root"
	"github.com/conduitio/ecdysis"
	"github.com/matryer/is"
)

// TestRootHelpListsMigrate: `conduit --help` lists `migrate`. It was hidden
// until the first connector family's rules shipped (they have: Debezium, JDBC,
// Elasticsearch, Kafka mirror), so the headline command of the Kafka Connect
// migration path could not be found from the help. The command is built with
// the decorators cli.Run wires, because a command with no RunE of its own
// (migrate kafka-connect is a CommandWithResult) is not "available" without
// them.
func TestRootHelpListsMigrate(t *testing.T) {
	is := is.New(t)

	e := ecdysis.New(ecdysis.WithDecorators(
		cecdysis.CommandWithExecuteWithClientDecorator{},
		cecdysis.CommandWithExecuteWithClientResultDecorator{},
		cecdysis.CommandWithResultDecorator{},
	))
	c := e.MustBuildCobraCommand(&root.RootCommand{})

	var found bool
	for _, sub := range c.Commands() {
		if sub.Name() == "migrate" {
			found = true
			is.True(!sub.Hidden)
			is.True(sub.IsAvailableCommand())
		}
	}
	is.True(found)

	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs([]string{"--help"})
	is.NoErr(c.Execute())
	is.True(strings.Contains(out.String(), "\n  migrate "))
}
