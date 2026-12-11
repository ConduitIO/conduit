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

package field

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

func TestRenameField_Process(t *testing.T) {
	is := is.New(t)
	proc := NewRenameProcessor(log.Nop())
	ctx := context.Background()
	cfg := config.Config{"mapping": ".Metadata.key1:newKey,.Payload.After.foo:newFoo"}
	records := []opencdc.Record{
		{
			Metadata: map[string]string{"key1": "val1", "key2": "val2"},
			Payload: opencdc.Change{
				Before: nil,
				After: opencdc.StructuredData{
					"foo": "bar",
				},
			},
		},
	}
	want := sdk.SingleRecord{
		Metadata: map[string]string{"newKey": "val1", "key2": "val2"},
		Payload: opencdc.Change{
			Before: nil,
			After: opencdc.StructuredData{
				"newFoo": "bar",
			},
		},
	}
	err := proc.Configure(ctx, cfg)
	is.NoErr(err)
	output := proc.Process(context.Background(), records)
	is.True(len(output) == 1)
	is.Equal(output[0], want)
}

func TestRenameField_Configure(t *testing.T) {
	proc := NewRenameProcessor(log.Nop())
	ctx := context.Background()
	testCases := []struct {
		name    string
		cfg     config.Config
		wantErr bool
	}{
		{
			name:    "valid config",
			cfg:     config.Config{"mapping": ".Payload.After.foo:bar"},
			wantErr: false,
		}, {
			name:    "invalid config, contains a top-level reference",
			cfg:     config.Config{"mapping": ".Metadata:foo,.Payload.After.foo:bar"},
			wantErr: true,
		}, {
			name:    "mapping param is missing",
			cfg:     config.Config{},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			err := proc.Configure(ctx, tc.cfg)
			if tc.wantErr {
				is.True(err != nil)
				return
			}
			is.NoErr(err)
		})
	}
}

// A rename of a field the record does not have is skipped, as Kafka Connect's
// ReplaceField skips it (tests/migrate/smt-oracle, suite replacefield, record
// missing-fields): the record is unchanged and nothing is created (#3771).
// Invariant 6: the SDK's Rename would invent the new name with an empty
// string (metadata) or null (a key or payload field).
func TestRenameField_MissingField(t *testing.T) {
	testCases := []struct {
		name    string
		mapping string
		in      opencdc.Record
	}{
		{
			name:    "metadata key",
			mapping: ".Metadata.missing:new",
			in:      opencdc.Record{Metadata: opencdc.Metadata{"other": "v"}},
		}, {
			name:    "nil metadata",
			mapping: ".Metadata.missing:new",
			in:      opencdc.Record{},
		}, {
			name:    "payload field",
			mapping: ".Payload.After.missing:new",
			in:      opencdc.Record{Payload: opencdc.Change{After: opencdc.StructuredData{"other": 1}}},
		}, {
			name:    "nested payload field under a missing parent",
			mapping: ".Payload.After.a.b:c",
			in:      opencdc.Record{Payload: opencdc.Change{After: opencdc.StructuredData{"other": 1}}},
		}, {
			name:    "nested payload field under a null parent",
			mapping: ".Payload.After.a.b:c",
			in:      opencdc.Record{Payload: opencdc.Change{After: opencdc.StructuredData{"a": nil}}},
		}, {
			name:    "payload side is nil",
			mapping: ".Payload.After.missing:new",
			in:      opencdc.Record{},
		}, {
			name:    "key field",
			mapping: ".Key.missing:new",
			in:      opencdc.Record{Key: opencdc.StructuredData{"id": 1}},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			proc := NewRenameProcessor(log.Nop())
			is.NoErr(proc.Configure(context.Background(), config.Config{"mapping": tc.mapping}))
			in := tc.in.Clone()
			out := proc.Process(context.Background(), []opencdc.Record{tc.in})
			is.Equal(len(out), 1)
			is.Equal(out[0], sdk.SingleRecord(in)) // unchanged, nothing created
		})
	}

	t.Run("a present field with a null value is renamed", func(t *testing.T) {
		is := is.New(t)
		proc := NewRenameProcessor(log.Nop())
		is.NoErr(proc.Configure(context.Background(), config.Config{"mapping": ".Payload.After.a:b"}))
		out := proc.Process(context.Background(), []opencdc.Record{
			{Payload: opencdc.Change{After: opencdc.StructuredData{"a": nil}}},
		})
		is.Equal(out[0], sdk.SingleRecord{Payload: opencdc.Change{After: opencdc.StructuredData{"b": nil}}})
	})

	t.Run("a missing mapping does not stop the others", func(t *testing.T) {
		is := is.New(t)
		proc := NewRenameProcessor(log.Nop())
		is.NoErr(proc.Configure(context.Background(), config.Config{"mapping": ".Metadata.missing:new,.Metadata.k:k2"}))
		out := proc.Process(context.Background(), []opencdc.Record{{Metadata: opencdc.Metadata{"k": "v"}}})
		is.Equal(out[0], sdk.SingleRecord{Metadata: opencdc.Metadata{"k2": "v"}})
	})

	t.Run("a path through a scalar parent still fails the record", func(t *testing.T) {
		for name, tc := range map[string]struct {
			mapping string
			rec     opencdc.Record
		}{
			"key":            {".Key.x.y:z", opencdc.Record{Key: opencdc.StructuredData{"x": 1}}},
			"payload":        {".Payload.After.x.y:z", opencdc.Record{Payload: opencdc.Change{After: opencdc.StructuredData{"x": "s"}}}},
			"deeper":         {".Payload.After.a.x.y:z", opencdc.Record{Payload: opencdc.Change{After: opencdc.StructuredData{"a": map[string]any{"x": 1.5}}}}},
			"before":         {".Payload.Before.x.y:z", opencdc.Record{Payload: opencdc.Change{Before: opencdc.StructuredData{"x": true}}}},
			"list as parent": {".Key.x.y:z", opencdc.Record{Key: opencdc.StructuredData{"x": []any{1}}}},
		} {
			t.Run(name, func(t *testing.T) {
				is := is.New(t)
				proc := NewRenameProcessor(log.Nop())
				is.NoErr(proc.Configure(context.Background(), config.Config{"mapping": tc.mapping}))
				out := proc.Process(context.Background(), []opencdc.Record{tc.rec})
				_, ok := out[0].(sdk.ErrorRecord)
				is.True(ok)
			})
		}
	})

	t.Run("a rename onto an existing field still fails", func(t *testing.T) {
		is := is.New(t)
		proc := NewRenameProcessor(log.Nop())
		is.NoErr(proc.Configure(context.Background(), config.Config{"mapping": ".Metadata.k:k2"}))
		out := proc.Process(context.Background(), []opencdc.Record{{Metadata: opencdc.Metadata{"k": "v", "k2": "x"}}})
		_, ok := out[0].(sdk.ErrorRecord)
		is.True(ok)
	})
}
