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

package provisioning

import (
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/provisioning/config/yaml"
	"github.com/matryer/is"
)

const reservedYAML = `
version: 2.2
pipelines:
  - id: p
    status: stopped
    connectors:
      - id: dst
        type: destination
        plugin: builtin:kafka
        settings:
          topic: dst
          mirror: "true"
          conduit.pipeline.maxSameRecordRetries: "10"
`

// The provisioning path: a pipeline YAML that sets the engine's reserved
// setting parses (the parser does not know connector settings) and is refused
// when the connector is created or updated.
func TestProvisioning_RefusesReservedSettings(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	pipelines, err := yaml.NewParser(log.Nop()).Parse(ctx, strings.NewReader(reservedYAML))
	is.NoErr(err)
	cfg := pipelines[0].Connectors[0]
	is.Equal(cfg.Settings[connector.RecoveryBoundSetting], "10")

	db := &inmemory.DB{}
	connService := connector.NewService(log.Nop(), db, connector.NewPersister(log.Nop(), db, connector.DefaultPersisterDelayThreshold, 1))

	err = createConnectorAction{cfg: cfg, pipelineID: "p", connectorService: connService}.Do(ctx)
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, connector.CodeConnectorReservedSetting)

	// An update of an existing connector to the reserved key is refused too.
	conn, err := connService.Create(ctx, "dst", connector.TypeDestination, "builtin:kafka", "p",
		connector.Config{Name: "dst", Settings: map[string]string{"topic": "dst"}}, connector.ProvisionTypeConfig)
	is.NoErr(err)
	old := cfg
	old.Settings = map[string]string{"topic": "dst"}
	err = updateConnectorAction{oldConfig: old, newConfig: cfg, connectorService: connService}.Do(ctx)
	ce, ok = conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, connector.CodeConnectorReservedSetting)
	got, err := connService.Get(ctx, conn.ID)
	is.NoErr(err)
	is.Equal(got.Config.Settings, map[string]string{"topic": "dst"})
}
