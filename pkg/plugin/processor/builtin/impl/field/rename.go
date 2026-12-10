// Copyright © 2024 Meroxa, Inc.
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

//go:generate paramgen -output=rename_paramgen.go renameConfig

package field

import (
	"context"
	"slices"
	"strings"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/internal"
)

type RenameProcessor struct {
	newNames           []string
	fields             [][]string
	referenceResolvers []sdk.ReferenceResolver

	sdk.UnimplementedProcessor
}

func NewRenameProcessor(log.CtxLogger) *RenameProcessor {
	return &RenameProcessor{}
}

type renameConfig struct {
	// Mapping is a comma separated list of keys and values for fields and their
	// new names (keys and values are separated by colons ":").
	//
	// For example: `.Metadata.key:id,.Payload.After.foo:bar`.
	//
	// For more information about the format, see [Referencing fields](https://conduitdata.io/docs/using/processors/referencing-fields).
	Mapping []string `json:"mapping" validate:"required"`
}

func (p *RenameProcessor) Specification() (sdk.Specification, error) {
	return sdk.Specification{
		Name:    "field.rename",
		Summary: "Rename a group of fields.",
		Description: `Rename a group of field names to new names. It is not
allowed to rename top-level fields (` + "`.Operation`" + `, ` + "`.Position`" + `, 
` + "`.Key`" + `, ` + "`.Metadata`" + `, ` + "`.Payload.Before`" + `, ` + "`.Payload.After`" + `).

A field the record does not have is skipped: the record passes through unchanged and
no field is created. This is what Kafka Connect's ReplaceField does with a rename of a
missing field. Before v0.23.0 the processor created the new name with an empty string
(` + "`.Metadata`" + `) or null (a payload or key field) instead.

Note that this processor only runs on structured data, if the record contains raw
JSON data, then use the processor [` + "`json.decode`" + `](/docs/using/processors/builtin/json.decode)
to parse it into structured data first.`,
		Version:    "v0.1.0",
		Author:     "Meroxa, Inc.",
		Parameters: renameConfig{}.Parameters(),
	}, nil
}

func (p *RenameProcessor) Configure(ctx context.Context, c config.Config) error {
	forbiddenFields := []string{
		internal.MetadataReference,
		internal.PayloadReference,
		internal.PayloadBeforeReference,
		internal.PayloadAfterReference,
		internal.PositionReference,
		internal.KeyReference,
		internal.OperationReference,
	}

	cfg := renameConfig{}
	err := sdk.ParseConfig(ctx, c, &cfg, renameConfig{}.Parameters())
	if err != nil {
		return cerrors.Errorf("failed to parse configuration: %w", err)
	}
	p.referenceResolvers = make([]sdk.ReferenceResolver, len(cfg.Mapping))
	p.newNames = make([]string, len(cfg.Mapping))
	p.fields = make([][]string, len(cfg.Mapping))
	for i, pair := range cfg.Mapping {
		parts := strings.Split(pair, ":")
		if len(parts) != 2 {
			return cerrors.Errorf("wrong format for the %q param, should be a comma separated list of keys and values,"+
				"ex: .Metadata.key:id,.Payload.After.foo:bar", "mapping")
		}

		key := strings.TrimSpace(parts[0])
		if slices.Contains(forbiddenFields, key) {
			return cerrors.Errorf("cannot rename one of the top-level fields %q", key)
		}
		p.referenceResolvers[i], err = sdk.NewReferenceResolver(key)
		if err != nil {
			return cerrors.Errorf("invalid reference: %w", err)
		}

		p.fields[i] = referenceFields(key)

		value := strings.TrimSpace(parts[1])
		if len(value) == 0 {
			return cerrors.Errorf("cannot rename the key %q to an empty string", key)
		}
		p.newNames[i] = value
	}

	return nil
}

func (p *RenameProcessor) Process(_ context.Context, records []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, 0, len(records))
	for _, record := range records {
		rec := record
		for i, newName := range p.newNames {
			// Invariant 6: a rename of a field the record does not have
			// changes nothing. The SDK's Rename would create newName with an
			// empty or null value, a field the source never had (#3771).
			// Kafka Connect's ReplaceField skips a missing field the same way.
			// A path through a scalar (x=1 in .Key.x.y) is not missing: it
			// goes to the resolver, which fails the record as before.
			if _, res := lookup(rec, p.fields[i]); res == lookupMissing && !hasScalarParent(rec, p.fields[i]) {
				continue
			}
			ref, err := p.referenceResolvers[i].Resolve(&rec)
			if err != nil {
				return append(out, sdk.ErrorRecord{Error: err})
			}
			_, err = ref.Rename(newName)
			if err != nil {
				return append(out, sdk.ErrorRecord{Error: err})
			}
		}
		out = append(out, sdk.SingleRecord(rec))
	}
	return out
}

// hasScalarParent reports whether a field on the path (not the last one) holds
// a value that has no fields: a number, string, list and so on. lookup reads
// that as missing, like a null or absent parent, but the SDK resolver fails
// the record for it (the parent does not contain structured data), and
// field.rename keeps that failure (invariant 6: a path through the wrong type
// is an error, not a skip).
func hasScalarParent(rec opencdc.Record, fields []string) bool {
	for n := 1; n < len(fields); n++ {
		v, res := lookup(rec, fields[:n])
		if res != lookupFound {
			continue
		}
		switch v.(type) {
		case nil, map[string]any, opencdc.StructuredData, opencdc.Metadata, opencdc.Change:
		default:
			return true
		}
	}
	return false
}
