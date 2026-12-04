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

package builtin

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	schemaregistry "github.com/conduitio/conduit-schema-registry"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

// jsonOnly keeps the processor on the JsonConverter: the Avro converter needs a
// Confluent registry and these tests run against the builtin one.
var jsonOnly = config.Config{"key.converter": "json", "value.converter": "json"}

// debeziumEncodeDescriptor is a one-table descriptor: key {id int32}, value
// {id int32, name string?}, as the Postgres source's Debezium mode writes it.
const debeziumEncodeDescriptor = `{"version":1,` +
	`"key":{"type":"struct","fields":[{"type":"int32","optional":false,"field":"id"}],"optional":false,"name":"dbz.public.t.Key"},` +
	`"value":{"type":"struct","fields":[{"type":"int32","optional":false,"field":"id"},{"type":"string","optional":true,"field":"name"}],"optional":true,"name":"dbz.public.t.Value"}}`

func debeziumEncodeRecord(op string) opencdc.Record {
	return opencdc.Record{
		Operation: opencdc.OperationCreate,
		Key:       opencdc.StructuredData{"id": int32(1)},
		Payload:   opencdc.Change{After: opencdc.StructuredData{"id": int32(1), "name": "a"}},
		Metadata: opencdc.Metadata{
			"debezium.topic":            "dbz.public.t",
			"debezium.op":               op,
			"debezium.descriptor":       debeziumEncodeDescriptor,
			"debezium.source.version":   "3.7.0.Final",
			"debezium.source.connector": "postgresql",
			"debezium.source.name":      "dbz",
			"debezium.source.ts_ms":     "1792045811692",
			"debezium.source.snapshot":  "false",
			"debezium.source.db":        "db",
			"debezium.source.schema":    "public",
			"debezium.source.table":     "t",
			"debezium.source.txId":      "777",
			"debezium.source.lsn":       "25308336",
			"debezium.source.sequence":  `["25308336","25308336"]`,
			"debezium.source.ts_us":     "1792045811692315",
			"debezium.source.ts_ns":     "1792045811692315000",
		},
	}
}

func newDebeziumEncode(t *testing.T) (context.Context, *Registry, sdk.Processor) {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	sr, err := schemaregistry.NewSchemaRegistry(&inmemory.DB{})
	is.NoErr(err)
	reg := NewRegistry(log.Nop(), DefaultBuiltinProcessors, sr)
	ctx = contextWithSchemaService(ctx, reg.schemaService)
	p, err := reg.NewProcessor(ctx, plugin.FullName("builtin:debezium.encode"), "dbz-enc", egress.Policy{})
	is.NoErr(err)
	return ctx, reg, p
}

// TestDebeziumEncode_IsABuiltin pins that debezium.encode (#3183) is reachable
// from a pipeline: it is in the builtin registry, listed with its
// specification, and resolves by the name a pipeline config uses.
func TestDebeziumEncode_IsABuiltin(t *testing.T) {
	is := is.New(t)
	_, reg, _ := newDebeziumEncode(t)

	var found bool
	for name, spec := range reg.List() {
		if name.PluginName() == "debezium.encode" {
			found = true
			is.Equal(spec.Name, "debezium.encode")
			is.True(len(spec.Parameters) > 0)
		}
	}
	is.True(found)
}

// TestDebeziumEncode_ThroughTheRegistry runs a record through the processor as
// the registry builds it (SDK middleware included): one insert becomes one
// message plan with the Debezium key and an envelope value.
func TestDebeziumEncode_ThroughTheRegistry(t *testing.T) {
	is := is.New(t)
	ctx, _, p := newDebeziumEncode(t)
	is.NoErr(p.Configure(ctx, jsonOnly))
	is.NoErr(p.Open(ctx))

	out := p.Process(ctx, []opencdc.Record{debeziumEncodeRecord("c")})
	is.Equal(len(out), 1)
	single, ok := out[0].(sdk.SingleRecord)
	is.True(ok)
	rec := opencdc.Record(single)
	is.Equal(rec.Metadata["kafka.messages.version"], "1")

	var frame struct {
		Version  int `json:"version"`
		Messages []struct {
			Topic string  `json:"topic"`
			Key   *string `json:"key"`
			Value *string `json:"value"`
		} `json:"messages"`
	}
	is.NoErr(json.Unmarshal(rec.Payload.After.Bytes(), &frame))
	is.Equal(frame.Version, 1)
	is.Equal(len(frame.Messages), 1)
	is.Equal(frame.Messages[0].Topic, "dbz.public.t")
	key, err := base64.StdEncoding.DecodeString(*frame.Messages[0].Key)
	is.NoErr(err)
	is.Equal(string(key), `{"schema":{"type":"struct","fields":[{"type":"int32","optional":false,"field":"id"}],"optional":false,"name":"dbz.public.t.Key"},"payload":{"id":1}}`)
	val, err := base64.StdEncoding.DecodeString(*frame.Messages[0].Value)
	is.NoErr(err)
	var env struct {
		Payload struct {
			Op    string         `json:"op"`
			After map[string]any `json:"after"`
		} `json:"payload"`
	}
	is.NoErr(json.Unmarshal(val, &env))
	is.Equal(env.Payload.Op, "c")
	is.Equal(env.Payload.After["name"], "a")
}

// TestDebeziumEncode_RefusesWhatItCannotEncode pins issue #3384 end to end: a
// truncate or logical message record, and a configuration asking for the
// extended headers, fail with a stable code through the registry. Nothing is
// dropped and nothing is encoded as something else.
func TestDebeziumEncode_RefusesWhatItCannotEncode(t *testing.T) {
	for _, op := range []string{"t", "m"} {
		t.Run("op_"+op, func(t *testing.T) {
			is := is.New(t)
			ctx, _, p := newDebeziumEncode(t)
			is.NoErr(p.Configure(ctx, jsonOnly))
			is.NoErr(p.Open(ctx))

			out := p.Process(ctx, []opencdc.Record{debeziumEncodeRecord(op)})
			is.Equal(len(out), 1)
			errRec, ok := out[0].(sdk.ErrorRecord)
			is.True(ok)
			ce, ok := conduiterr.Get(errRec.Error)
			is.True(ok)
			is.Equal(ce.Code.Reason(), "debezium.operation_unsupported")
		})
	}

	t.Run("extended_headers", func(t *testing.T) {
		is := is.New(t)
		ctx, _, p := newDebeziumEncode(t)
		err := p.Configure(ctx, config.Config{"key.converter": "json", "value.converter": "json", "debezium.extended.headers.enabled": "true"})
		is.True(err != nil)
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code.Reason(), "debezium.extended_headers_unsupported")
	})
}

// TestDebeziumEncode_SchemaMiddlewareStaysOut pins that the SDK schema
// middleware does not touch the record: a record that still carries payload
// and key schema metadata (a processor before the encoder kept it) must reach
// the encoder as it is and leave as a plan frame, not be decoded against a
// registry subject or have the frame encoded with one.
func TestDebeziumEncode_SchemaMiddlewareStaysOut(t *testing.T) {
	is := is.New(t)
	ctx, _, p := newDebeziumEncode(t)
	is.NoErr(p.Configure(ctx, jsonOnly))
	is.NoErr(p.Open(ctx))

	rec := debeziumEncodeRecord("c")
	rec.Metadata[opencdc.MetadataPayloadSchemaSubject] = "dbz-subject"
	rec.Metadata[opencdc.MetadataPayloadSchemaVersion] = "1"
	rec.Metadata[opencdc.MetadataKeySchemaSubject] = "dbz-key-subject"
	rec.Metadata[opencdc.MetadataKeySchemaVersion] = "1"

	out := p.Process(ctx, []opencdc.Record{rec})
	is.Equal(len(out), 1)
	single, ok := out[0].(sdk.SingleRecord)
	is.True(ok) // not an ErrorRecord from the middleware
	got := opencdc.Record(single)
	var frame struct {
		Version int `json:"version"`
	}
	is.NoErr(json.Unmarshal(got.Payload.After.Bytes(), &frame))
	is.Equal(frame.Version, 1)
}

// TestDebeziumEncode_AvroNeedsConfluentRegistry pins debezium.registry_not_confluent
// through the real builtin registry: the default Avro converter is refused when
// the engine's registry is the builtin one, at configure time.
func TestDebeziumEncode_AvroNeedsConfluentRegistry(t *testing.T) {
	is := is.New(t)
	ctx, _, p := newDebeziumEncode(t)
	err := p.Configure(ctx, config.Config{})
	is.True(err != nil)
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code.Reason(), "debezium.registry_not_confluent")
}
