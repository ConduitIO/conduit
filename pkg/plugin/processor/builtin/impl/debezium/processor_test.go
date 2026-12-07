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

package debezium

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

// compositeDescriptor returns the dbz.golden.composite descriptor: a
// two-column key (seq, region) and a three-column value (region, seq, note).
func compositeDescriptor() string {
	key := &schema{
		Type: typeStruct,
		Name: "dbz.golden.composite.Key",
		Fields: []field{
			{Name: "seq", Schema: &schema{Type: typeInt32, Optional: false}},
			{Name: "region", Schema: &schema{Type: typeString, Optional: false}},
		},
	}
	value := &schema{
		Type:     typeStruct,
		Optional: true,
		Name:     "dbz.golden.composite.Value",
		Fields: []field{
			{Name: "region", Schema: &schema{Type: typeString, Optional: false}},
			{Name: "seq", Schema: &schema{Type: typeInt32, Optional: false}},
			{Name: "note", Schema: &schema{Type: typeString, Optional: true}},
		},
	}
	var b bytes.Buffer
	b.WriteString(`{"version":1,"key":`)
	key.write(&b, "")
	b.WriteString(`,"value":`)
	value.write(&b, "")
	b.WriteByte('}')
	return b.String()
}

func compositeMetadata(op, oldKey string) opencdc.Metadata {
	md := opencdc.Metadata{
		metaCollection:               "golden.composite",
		metaTopic:                    "dbz.golden.composite",
		metaOp:                       op,
		metaDescriptor:               compositeDescriptor(),
		metaSourcePfx + srcVersion:   "3.7.0.Final",
		metaSourcePfx + srcConnector: "postgresql",
		metaSourcePfx + srcName:      "dbz",
		metaSourcePfx + srcTSMs:      "1792045811692",
		metaSourcePfx + srcSnapshot:  "false",
		metaSourcePfx + srcDB:        "golden",
		metaSourcePfx + srcSequence:  `["25308336","25308336"]`,
		metaSourcePfx + srcTSUs:      "1792045811692315",
		metaSourcePfx + srcTSNs:      "1792045811692315000",
		metaSourcePfx + srcSchema:    "golden",
		metaSourcePfx + srcTable:     "composite",
		metaSourcePfx + srcTxID:      "777",
		metaSourcePfx + srcLSN:       "25308336",
	}
	if oldKey != "" {
		md[metaOldKey] = oldKey
	}
	return md
}

func newEncodeConfig(converter, decimal string, schemas, tombstones bool) encodeConfig {
	return encodeConfig{
		KeyConverter:       converter,
		ValueConverter:     converter,
		KeySchemasEnable:   schemas,
		ValueSchemasEnable: schemas,
		DecimalFormat:      decimal,
		TombstonesOnDelete: tombstones,
		Compat:             Compat35,
	}
}

// encodeRecord runs the plan expansion and frame encoding, returning the
// decoded messages.
func encodeRecord(t *testing.T, rec opencdc.Record, cfg encodeConfig) []message {
	t.Helper()
	d, err := parseDescriptor(rec.Metadata[metaDescriptor])
	if err != nil {
		t.Fatalf("parseDescriptor: %v", err)
	}
	msgs, err := expandPlan(t.Context(), rec, d, cfg, fixedClock(time.UnixMilli(1792045811910)))
	if err != nil {
		t.Fatalf("expandPlan: %v", err)
	}
	return msgs
}

func decodeStr(t *testing.T, s *string) string {
	t.Helper()
	if s == nil {
		return ""
	}
	b, err := base64.StdEncoding.DecodeString(*s)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	return string(b)
}

func TestInsertExpandsToOneMessage(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	rec := opencdc.Record{
		Key:       opencdc.StructuredData{"seq": int32(1), "region": "us"},
		Payload:   opencdc.Change{After: opencdc.StructuredData{"region": "us", "seq": int32(1), "note": "second"}},
		Metadata:  compositeMetadata("c", ""),
		Operation: opencdc.OperationCreate,
	}
	msgs := encodeRecord(t, rec, newEncodeConfig(converterJSON, decimalBase64, true, true))
	is.Equal(len(msgs), 1)
	is.Equal(msgs[0].Topic, "dbz.golden.composite")

	key := decodeStr(t, msgs[0].Key)
	is.Equal(key, `{"schema":{"type":"struct","fields":[{"type":"int32","optional":false,"field":"seq"},{"type":"string","optional":false,"field":"region"}],"optional":false,"name":"dbz.golden.composite.Key"},"payload":{"seq":1,"region":"us"}}`)

	var val map[string]any
	err := json.Unmarshal([]byte(decodeStr(t, msgs[0].Value)), &val)
	is.NoErr(err)
	payload := val["payload"].(map[string]any)
	is.Equal(payload["op"], "c")
	is.Equal(payload["before"], nil)
	after := payload["after"].(map[string]any)
	is.Equal(after["region"], "us")
	is.Equal(after["seq"], float64(1))
	is.Equal(after["note"], "second")

	schemaObj := val["schema"].(map[string]any)
	is.Equal(schemaObj["name"], "dbz.golden.composite.Envelope")
}

func TestDeleteExpandsToDeleteAndTombstone(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	rec := opencdc.Record{
		Key:       opencdc.StructuredData{"seq": int32(1), "region": "us"},
		Payload:   opencdc.Change{Before: opencdc.StructuredData{"region": "us", "seq": int32(1), "note": nil}},
		Metadata:  compositeMetadata("d", ""),
		Operation: opencdc.OperationDelete,
	}
	msgs := encodeRecord(t, rec, newEncodeConfig(converterJSON, decimalBase64, true, true))
	is.Equal(len(msgs), 2)

	// delete event
	var del map[string]any
	err := json.Unmarshal([]byte(decodeStr(t, msgs[0].Value)), &del)
	is.NoErr(err)
	is.Equal(del["payload"].(map[string]any)["op"], "d")

	// tombstone: same key, null value
	is.Equal(msgs[1].Value, nil)
	is.Equal(*msgs[1].Key, *msgs[0].Key)

	// tombstones.on.delete=false collapses to one message
	msgs = encodeRecord(t, rec, newEncodeConfig(converterJSON, decimalBase64, true, false))
	is.Equal(len(msgs), 1)
}

func TestPrimaryKeyChangeExpandsToThreeMessages(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	rec := opencdc.Record{
		Key: opencdc.StructuredData{"seq": int32(2), "region": "us"},
		Payload: opencdc.Change{
			Before: opencdc.StructuredData{"region": "us", "seq": int32(1), "note": nil},
			After:  opencdc.StructuredData{"region": "us", "seq": int32(2), "note": "second"},
		},
		Metadata:  compositeMetadata("u", `{"seq":1,"region":"us"}`),
		Operation: opencdc.OperationUpdate,
	}
	msgs := encodeRecord(t, rec, newEncodeConfig(converterJSON, decimalBase64, true, true))
	is.Equal(len(msgs), 3)

	keySchema := `{"type":"struct","fields":[{"type":"int32","optional":false,"field":"seq"},{"type":"string","optional":false,"field":"region"}],"optional":false,"name":"dbz.golden.composite.Key"}`
	oldKey := `{"schema":` + keySchema + `,"payload":{"seq":1,"region":"us"}}`
	newKey := `{"schema":` + keySchema + `,"payload":{"seq":2,"region":"us"}}`
	newKeyHeader := `{"seq":2,"region":"us"}`
	oldKeyHeader := `{"seq":1,"region":"us"}`

	// delete: old key, header __debezium.newkey = new key
	is.Equal(decodeStr(t, msgs[0].Key), oldKey)
	var del map[string]any
	err := json.Unmarshal([]byte(decodeStr(t, msgs[0].Value)), &del)
	is.NoErr(err)
	is.Equal(del["payload"].(map[string]any)["op"], "d")
	is.Equal(len(msgs[0].Headers), 1)
	is.Equal(msgs[0].Headers[0].Key, headerNewKey)
	is.Equal(decodeStr(t, msgs[0].Headers[0].Value), newKeyHeader)

	// tombstone: old key, null value, same header
	is.Equal(*msgs[1].Key, *msgs[0].Key)
	is.Equal(msgs[1].Value, nil)
	is.Equal(decodeStr(t, msgs[1].Headers[0].Value), newKeyHeader)

	// create: new key, header __debezium.oldkey = old key
	is.Equal(decodeStr(t, msgs[2].Key), newKey)
	var create map[string]any
	err = json.Unmarshal([]byte(decodeStr(t, msgs[2].Value)), &create)
	is.NoErr(err)
	is.Equal(create["payload"].(map[string]any)["op"], "c")
	is.Equal(msgs[2].Headers[0].Key, headerOldKey)
	is.Equal(decodeStr(t, msgs[2].Headers[0].Value), oldKeyHeader)
}

func TestSchemasDisabledOmitsSchemaWrapper(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	rec := opencdc.Record{
		Key:       opencdc.StructuredData{"seq": int32(1), "region": "eu"},
		Payload:   opencdc.Change{After: opencdc.StructuredData{"region": "eu", "seq": int32(1), "note": "first"}},
		Metadata:  compositeMetadata("r", ""),
		Operation: opencdc.OperationSnapshot,
	}
	msgs := encodeRecord(t, rec, newEncodeConfig(converterJSON, decimalBase64, false, true))
	is.Equal(len(msgs), 1)

	key := decodeStr(t, msgs[0].Key)
	is.Equal(key, `{"seq":1,"region":"eu"}`)

	var val map[string]any
	err := json.Unmarshal([]byte(decodeStr(t, msgs[0].Value)), &val)
	is.NoErr(err)
	_, hasSchema := val["schema"]
	is.Equal(hasSchema, false)
	is.Equal(val["op"], "r")
}

// TestProcessorAvroNeedsConfluentRegistry pins debezium.registry_not_confluent:
// without a Confluent registry (here none at all, as with the builtin one) the
// default Avro converter is refused at configure time, and json is not.
func TestProcessorAvroNeedsConfluentRegistry(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	for _, cfg := range []map[string]string{
		{}, // avro is the default
		{"key.converter": "json", "value.converter": "avro"},
		{"key.converter": "avro", "value.converter": "json"},
	} {
		err := NewProcessor(log.Nop()).Configure(t.Context(), cfg)
		is.True(err != nil)
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, CodeRegistryNotConfluent)
		is.True(ce.Suggestion != "")
	}
	is.NoErr(NewProcessor(log.Nop()).Configure(t.Context(), map[string]string{"key.converter": "json", "value.converter": "json"}))
}

// TestProcessorRefusesUnsupportedAvroSettings pins that Avro settings the
// encoder does not implement fail at configure time with the setting's path
// instead of being ignored.
func TestProcessorRefusesUnsupportedAvroSettings(t *testing.T) {
	t.Parallel()
	for path, val := range map[string]string{
		"schema.auto.register":         "false",
		"avro.connect.meta.data":       "false",
		"avro.enhanced.schema.support": "true",
		"avro.scrub.invalid.names":     "true",
	} {
		t.Run(path, func(t *testing.T) {
			is := is.New(t)
			p := NewProcessor(log.Nop())
			p.SetSchemaRegistry(&fakeRegistry{})
			err := p.Configure(t.Context(), map[string]string{path: val})
			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeConfigInvalid)
			is.Equal(ce.ConfigPath, path)
		})
	}
}

func TestProcessorDescriptorMissing(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	p := NewProcessor(log.Nop())
	err := p.Configure(t.Context(), map[string]string{"key.converter": "json", "value.converter": "json"})
	is.NoErr(err)

	rec := opencdc.Record{Metadata: opencdc.Metadata{}}
	_, err = p.processRecord(t.Context(), rec)
	is.True(err != nil)
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, CodeDescriptorMissing)
}

// TestExtendedHeaders pins issue #3384, item 2: with
// debezium.extended.headers.enabled every table message carries the four
// __debezium.context.* headers after its key header, a logical message none,
// and with it off (the default) nothing is added.
func TestExtendedHeaders(t *testing.T) {
	t.Parallel()
	jsonCfg := map[string]string{"key.converter": "json", "value.converter": "json"}
	encode := func(t *testing.T, cfg map[string]string, rec opencdc.Record) []message {
		t.Helper()
		p := NewProcessor(log.Nop())
		p.now = fixedClock(time.UnixMilli(1792045811910))
		all := map[string]string{}
		for k, v := range jsonCfg {
			all[k] = v
		}
		for k, v := range cfg {
			all[k] = v
		}
		if err := p.Configure(t.Context(), all); err != nil {
			t.Fatalf("configure: %v", err)
		}
		out := p.Process(t.Context(), []opencdc.Record{rec})
		return frameOf(t, out[0]).Messages
	}
	hdrKeys := func(m message) []string {
		var ks []string
		for _, h := range m.Headers {
			ks = append(ks, h.Key)
		}
		return ks
	}

	t.Run("on", func(t *testing.T) {
		is := is.New(t)
		rec := compositeRecordForAvro("c")
		msgs := encode(t, map[string]string{"debezium.extended.headers.enabled": "true"}, rec)
		is.Equal(len(msgs), 1)
		is.Equal(hdrKeys(msgs[0]), []string{headerContextLogicalName, headerContextTaskID, headerContextName, headerContextRunID})
		is.Equal(decodeStr(t, msgs[0].Headers[0].Value), "dbz")
		is.Equal(decodeStr(t, msgs[0].Headers[1].Value), "0")
		is.Equal(decodeStr(t, msgs[0].Headers[2].Value), "postgresql")
		is.Equal(len(decodeStr(t, msgs[0].Headers[3].Value)), 36) // a UUID
	})
	t.Run("primary-key change: key header first, context on all three", func(t *testing.T) {
		is := is.New(t)
		rec := opencdc.Record{
			Key: opencdc.StructuredData{"seq": int32(2), "region": "us"},
			Payload: opencdc.Change{
				Before: opencdc.StructuredData{"region": "us", "seq": int32(1), "note": nil},
				After:  opencdc.StructuredData{"region": "us", "seq": int32(2), "note": "second"},
			},
			Metadata:  compositeMetadata("u", `{"seq":1,"region":"us"}`),
			Operation: opencdc.OperationUpdate,
		}
		msgs := encode(t, map[string]string{"debezium.extended.headers.enabled": "true"}, rec)
		is.Equal(len(msgs), 3)
		is.Equal(hdrKeys(msgs[0])[0], headerNewKey)
		is.Equal(hdrKeys(msgs[2])[0], headerOldKey)
		for _, m := range msgs {
			is.Equal(len(m.Headers), 5)
		}
	})
	t.Run("off by default", func(t *testing.T) {
		is := is.New(t)
		msgs := encode(t, nil, compositeRecordForAvro("c"))
		is.Equal(len(msgs[0].Headers), 0)
	})
	t.Run("a logical message carries none", func(t *testing.T) {
		is := is.New(t)
		msgs := encode(t, map[string]string{"debezium.extended.headers.enabled": "true"}, logicalMessageRecord())
		is.Equal(len(msgs), 1)
		is.Equal(len(msgs[0].Headers), 0)
	})
}

// TestHeaderConverterOnlySimple pins that header.converter values other than
// SimpleHeaderConverter are rejected instead of producing unverified bytes.
func TestHeaderConverterOnlySimple(t *testing.T) {
	t.Parallel()
	is := is.New(t)
	for _, hc := range []string{"StringConverter", "JsonConverter"} {
		err := NewProcessor(log.Nop()).Configure(t.Context(), map[string]string{"key.converter": "json", "value.converter": "json", "header.converter": hc})
		is.True(err != nil)
	}
	is.NoErr(NewProcessor(log.Nop()).Configure(t.Context(), map[string]string{"key.converter": "json", "value.converter": "json", "header.converter": "SimpleHeaderConverter"}))
}

// logicalMessageRecord is a pg_logical_emit_message record in the shape
// message.go documents.
func logicalMessageRecord() opencdc.Record {
	md := compositeMetadata("m", "")
	delete(md, metaDescriptor)
	md[metaTopic] = "dbz.message"
	md[metaSourcePfx+srcSchema] = ""
	md[metaSourcePfx+srcTable] = ""
	return opencdc.Record{
		Operation: opencdc.OperationCreate,
		Key:       opencdc.StructuredData{"prefix": "golden"},
		Payload:   opencdc.Change{After: opencdc.StructuredData{"prefix": "golden", "content": []byte("payload")}},
		Metadata:  md,
	}
}

// TestLogicalMessageErrors pins that a malformed logical message record fails
// with a stable code instead of being coerced: a key-less record, a prefix that
// is not a string, content that is not bytes.
func TestLogicalMessageErrors(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*opencdc.Record){
		"no key":           func(r *opencdc.Record) { r.Key = nil },
		"prefix not text":  func(r *opencdc.Record) { r.Payload.After = opencdc.StructuredData{"prefix": 7, "content": []byte("x")} },
		"content not byte": func(r *opencdc.Record) { r.Payload.After = opencdc.StructuredData{"prefix": "p", "content": "text"} },
		"after is raw":     func(r *opencdc.Record) { r.Payload.After = opencdc.RawData("x") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			rec := logicalMessageRecord()
			mutate(&rec)
			cfg := newEncodeConfig(converterJSON, decimalBase64, true, true)
			err := expandPlanErr(t, rec, cfg)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeRecordSchemaMismatch)
		})
	}
}

// TestCompatRefusalsAreCoded pins that an unsupported debezium.compat value,
// including the 3.0.5 boundary the design lists, fails with debezium.config_invalid
// carrying the config path and a reason, not an uncoded validation error.
func TestCompatRefusalsAreCoded(t *testing.T) {
	t.Parallel()
	for _, compat := range []string{"3.0.5", "pre-2.6", "2.7", "x"} {
		t.Run(compat, func(t *testing.T) {
			is := is.New(t)
			cfg := map[string]string{"key.converter": "json", "value.converter": "json", "debezium.compat": compat}
			err := NewProcessor(log.Nop()).Configure(t.Context(), cfg)
			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeConfigInvalid)
			is.Equal(ce.ConfigPath, "debezium.compat")
			is.True(ce.Suggestion != "")
			if compat == "3.0.5" {
				is.True(strings.Contains(ce.Message, "DBZ-8496"))
			}
		})
	}
	for _, ok := range []string{Compat26, Compat35} {
		cfg := map[string]string{"key.converter": "json", "value.converter": "json", "debezium.compat": ok}
		is.New(t).NoErr(NewProcessor(log.Nop()).Configure(t.Context(), cfg))
	}
}
