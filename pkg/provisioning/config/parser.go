// Copyright © 2023 Meroxa, Inc.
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

package config

import (
	"context"
	"io"
)

// Pipeline's shape is constrained by the root github.com/conduitio/conduit package's PipelineConfig,
// a type alias (not a copy) of this exact struct (AC-3/AC-7 of the embed workstream,
// docs/design-documents/20260722-embed-libconduit-v1.md). A field added, removed, or renamed here
// changes PipelineConfig identically and is therefore subject to that package's deprecation policy
// (announce in one release, warn for at least one more, remove no earlier than the third minor
// release after announcement) — the same discipline already applied to the connector protocol,
// pipeline config schema, and error codes. Connector, Processor, and DLQ below are constrained the
// same way.
type Pipeline struct {
	ID          string
	Status      string
	Name        string
	Description string
	Connectors  []Connector
	Processors  []Processor
	DLQ         DLQ

	// AllowPositionReset is the pipeline's explicit, per-pipeline opt-in to a
	// config-file change that deletes the stored position of a source
	// connector (the connector was removed from the file, or renamed, which is
	// a delete of the old id and a create of the new one). Without it Init
	// refuses to apply such a change (provisioning.position_reset_refused),
	// leaves the stored pipeline untouched and does not start it. YAML:
	// pipeline-level "allow-position-reset: true", config version 2.3.
	// It is a property of the file, not of the stored pipeline, so it is not
	// exported and not compared (PipelineIgnoredFields).
	AllowPositionReset bool
}

type Connector struct {
	ID         string
	Type       string
	Plugin     string
	Name       string
	Settings   map[string]string
	Processors []Processor
}

type Processor struct {
	ID        string
	Plugin    string
	Settings  map[string]string
	Workers   int
	Condition string
}

type DLQ struct {
	Plugin              string
	Settings            map[string]string
	WindowSize          *int
	WindowNackThreshold *int
}

// Classify fields as immutable, mutable or ignored. This is used by the
// provisioning logic to identify if an entity needs to be updated, recreated or
// if no action needs to be taken in case a certain field is updated. All fields
// except "ID" need to be added to exactly one slice.
var (
	PipelineMutableFields = []string{"Name", "Description", "Connectors", "Processors", "DLQ"}
	PipelineIgnoredFields = []string{"Status", "AllowPositionReset"}

	ConnectorImmutableFields = []string{"Type"}
	ConnectorMutableFields   = []string{"Name", "Settings", "Processors", "Plugin"}
)

// Parser reads data from reader and parses all pipelines defined in the
// configuration.
type Parser interface {
	Parse(ctx context.Context, reader io.Reader) ([]Pipeline, error)
}
