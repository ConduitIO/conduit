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

package lifecycle

import (
	"context"

	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/lifecycle/startcheck"
	"github.com/conduitio/conduit/pkg/pipeline"
)

// connectorPluginResolver is implemented by the connector plugin service. It
// answers from the registries' cached lists, so it starts no process.
type connectorPluginResolver interface {
	Resolve(name string) (spec pconnector.Specification, standalone, ok bool)
}

// processorPluginKind is implemented by the processor service.
type processorPluginKind interface {
	IsStandalonePlugin(name string) (standalone, ok bool)
}

// checkStart runs the pipeline-start checks (package startcheck) against the
// stored pipeline, before anything is built or opened: a refused start reads
// nothing from a source and acks nothing (invariants 1 and 3). A lookup the
// service cannot make (a plugin service without the optional methods) is left
// nil, and the rules that need it refuse rather than assume.
//
// On a recovery restart (predecessor != nil) a refusal is fatal: the stored
// configuration will not change by itself, so retrying only loops, and the
// pipeline degrades with the coded error instead.
func (s *Service) checkStart(ctx context.Context, pl *pipeline.Instance, recovery bool) error {
	// Reads of the live instance race the one config write that is admitted
	// while a run exists: provisioning's in-place apply renames a running
	// pipeline through pipeline.Service.Update without the mutation mark. Read
	// a detached copy (#3666). Lock order is unchanged: this takes dataMu, the
	// leaf, holding nothing else of the pipeline's.
	pl = pl.Snapshot()
	env := startcheck.Env{Connectors: s.connectors, Processors: s.processors}
	if r, ok := s.connectorPlugins.(connectorPluginResolver); ok {
		env.ConnectorPlugin = r.Resolve
	}
	if k, ok := s.processors.(processorPluginKind); ok {
		env.ProcessorStandalone = k.IsStandalonePlugin
	}
	err := startcheck.Check(ctx, pl, env)
	if err != nil && recovery {
		// Only a coded placement refusal is fatal; a failure to look something
		// up stays retriable.
		if _, coded := conduiterr.Get(err); coded {
			return cerrors.FatalError(err)
		}
	}
	return err
}
