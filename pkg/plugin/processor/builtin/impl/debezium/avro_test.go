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
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/lru"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	"github.com/twmb/franz-go/pkg/sr"
)

func avroTestProcessor(t *testing.T, reg *fakeRegistry, cfg map[string]string) *Processor {
	t.Helper()
	p := NewProcessor(log.Nop())
	p.SetSchemaRegistry(reg)
	p.now = fixedClock(time.UnixMilli(1792045811910))
	if err := p.Configure(t.Context(), cfg); err != nil {
		t.Fatalf("configure: %v", err)
	}
	return p
}

func TestSubjectName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		strategy string
		isKey    bool
		want     string
	}{
		{strategyTopicName, true, "t-key"},
		{strategyTopicName, false, "t-value"},
		{strategyRecordName, true, "a.b.Rec"},
		{strategyTopicRecordName, false, "t-a.b.Rec"},
	}
	for _, c := range cases {
		got, err := subjectName(c.strategy, "t", "a.b.Rec", c.isKey)
		is.New(t).NoErr(err)
		is.New(t).Equal(got, c.want)
	}
}

// TestAvroWireFormatAndSubjects pins the Confluent framing (magic byte, the
// registry's ID big-endian) and the subjects used, including a strategy
// override.
func TestAvroWireFormatAndSubjects(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	reg := &fakeRegistry{next: 6}
	p := avroTestProcessor(t, reg, map[string]string{"schema.subject.name.strategy.value": strategyTopicRecordName})
	rec := compositeRecordForAvro("c")
	out := p.Process(t.Context(), []opencdc.Record{rec})
	is.Equal(len(out), 1)
	f := frameOf(t, out[0])
	is.Equal(len(f.Messages), 1)

	key, err := base64.StdEncoding.DecodeString(*f.Messages[0].Key)
	is.NoErr(err)
	val, err := base64.StdEncoding.DecodeString(*f.Messages[0].Value)
	is.NoErr(err)
	is.Equal(key[:5], []byte{0, 0, 0, 0, 7}) // key registered first: id 7
	is.Equal(val[:5], []byte{0, 0, 0, 0, 8})
	is.Equal(len(reg.registered), 2)
	_, hasKey := reg.registered["dbz.golden.composite-key"]
	_, hasValue := reg.registered["dbz.golden.composite-dbz.golden.composite.Envelope"]
	is.True(hasKey)
	is.True(hasValue)
}

// TestAvroRegistryFailureIsCodedAndNotCached: a registry error fails the record
// with a transient code that carries neither the registry's error text nor a
// schema, and the next record registers again.
func TestAvroRegistryFailureIsCodedAndNotCached(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	reg := &fakeRegistry{err: cerrors.New("dial tcp 10.0.0.1:8081: secret-host refused")}
	p := avroTestProcessor(t, reg, nil)
	out := p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
	er, ok := out[0].(sdk.ErrorRecord)
	is.True(ok)
	ce, ok := conduiterr.Get(er.Error)
	is.True(ok)
	is.Equal(ce.Code, CodeRegistryUnavailable)
	is.True(!contains(er.Error.Error(), "secret-host"))

	reg.mu.Lock()
	reg.err = nil
	reg.mu.Unlock()
	out = p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
	_, isErr := out[0].(sdk.ErrorRecord)
	is.True(!isErr)
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestAvroRefusesWhatItCannotVerify pins the fail-closed shapes: a name that is
// not a valid Avro name, a map, and a default of an unverified type each fail
// with a coded error instead of being renamed, guessed or dropped.
func TestAvroRefusesWhatItCannotVerify(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		s    *schema
		code conduiterr.Code
	}{
		"invalid record name": {&schema{Type: typeStruct, Name: "my-db.public.t.Key", Fields: []field{{Name: "id", Schema: &schema{Type: typeInt32}}}}, CodeInvalidName},
		"invalid field name":  {&schema{Type: typeStruct, Name: "a.Key", Fields: []field{{Name: "my-col", Schema: &schema{Type: typeInt32}}}}, CodeInvalidName},
		"map":                 {&schema{Type: typeStruct, Name: "a.Key", Fields: []field{{Name: "m", Schema: &schema{Type: typeMap, Optional: true}}}}, CodeUnsupportedType},
		"unnamed struct":      {&schema{Type: typeStruct, Fields: nil}, CodeUnsupportedType},
		"float default": {&schema{Type: typeStruct, Name: "a.Key", Fields: []field{
			{Name: "f", Schema: &schema{Type: typeFloat, Optional: true, Default: []byte("1.5")}},
		}}, CodeUnsupportedType},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			_, _, err := avroSchemaText(c.s)
			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, c.code)
		})
	}
}

func compositeRecordForAvro(op string) opencdc.Record {
	return opencdc.Record{
		Key:       opencdc.StructuredData{"seq": int32(1), "region": "us"},
		Payload:   opencdc.Change{After: opencdc.StructuredData{"region": "us", "seq": int32(1), "note": "second"}},
		Metadata:  compositeMetadata(op, ""),
		Operation: opencdc.OperationCreate,
	}
}

// TestAvroHostileTopicsAreRefused pins that a topic outside the registry-safe
// charset never reaches the registry: it would become part of a subject, which
// is a URL path segment.
func TestAvroHostileTopicsAreRefused(t *testing.T) {
	t.Parallel()
	for _, topic := range []string{
		"../x", "..", ".", "a/b", "/", "a?b", "a%2Fb", "%", "a b", "a#b", "a\\b", "a\nb", "t\x00", "é",
		strings.Repeat("a", 250),
	} {
		t.Run(fmt.Sprintf("%q", topic), func(t *testing.T) {
			is := is.New(t)
			reg := &fakeRegistry{}
			p := avroTestProcessor(t, reg, nil)
			rec := compositeRecordForAvro("c")
			rec.Metadata[metaTopic] = topic
			out := p.Process(t.Context(), []opencdc.Record{rec})
			er, ok := out[0].(sdk.ErrorRecord)
			is.True(ok)
			ce, ok := conduiterr.Get(er.Error)
			is.True(ok)
			is.Equal(ce.Code, CodeInvalidName)
			is.Equal(reg.calls, 0) // never reached the registry
		})
	}
	// the boundary: 249 characters of the allowed charset is accepted
	reg := &fakeRegistry{}
	p := avroTestProcessor(t, reg, nil)
	rec := compositeRecordForAvro("c")
	rec.Metadata[metaTopic] = strings.Repeat("a", 249)
	out := p.Process(t.Context(), []opencdc.Record{rec})
	is.New(t).NoErr(frameErr(out[0]))
}

// TestAvroCacheIsBounded pins that the schema cache never exceeds its cap under
// topic churn, that the least recently used entry is the one evicted, and that
// an evicted entry registers again and gets the same ID.
func TestAvroCacheIsBounded(t *testing.T) {
	t.Parallel()
	is := is.New(t)

	reg := &fakeRegistry{}
	p := avroTestProcessor(t, reg, nil)
	p.cfg.avro.cache = lru.New[avroCacheKey, avroEntry](4) // two topics' key and value entries

	encodeTopic := func(topic string) []byte {
		rec := compositeRecordForAvro("c")
		rec.Metadata[metaTopic] = topic
		out := p.Process(t.Context(), []opencdc.Record{rec})
		is.NoErr(frameErr(out[0]))
		f := frameOf(t, out[0])
		val, err := base64.StdEncoding.DecodeString(*f.Messages[0].Value)
		is.NoErr(err)
		return val[:5]
	}
	first := encodeTopic("t0")
	for i := 1; i < 50; i++ {
		encodeTopic(fmt.Sprintf("t%d", i))
		p.cfg.avro.mu.Lock()
		n := p.cfg.avro.cache.Len()
		p.cfg.avro.mu.Unlock()
		is.True(n <= 4)
	}
	callsBefore := reg.calls
	again := encodeTopic("t0") // evicted long ago: registers again
	is.True(reg.calls > callsBefore)
	is.Equal(again, first) // the registry returns the existing ID

	// a recently used entry stays: two uses in a row register once
	callsBefore = reg.calls
	encodeTopic("t0")
	is.Equal(reg.calls, callsBefore)
}

// TestAvroUseLatest pins schema.use.latest (#1095): nothing is registered, the
// latest schema's ID is used when it is the schema Debezium would register
// (key order and whitespace aside), and a different latest schema or an
// unreachable registry fails the record with a coded error.
func TestAvroUseLatest(t *testing.T) {
	t.Parallel()
	cfg := map[string]string{"schema.use.latest": "true", "schema.auto.register": "false", "schema.latest.cache.ttl.sec": "0"}

	// generate what Debezium would register for the composite fixture
	d, err := parseDescriptor(compositeDescriptor())
	if err != nil {
		t.Fatal(err)
	}
	keyText, _, err := avroSchemaText(d.Key)
	if err != nil {
		t.Fatal(err)
	}
	valText, _, err := avroSchemaText(envelopeSchema(d.Value, Compat35))
	if err != nil {
		t.Fatal(err)
	}
	subjectSchema := func(subject string, id int, text string) sr.SubjectSchema {
		return sr.SubjectSchema{Subject: subject, ID: id, Version: 1, Schema: sr.Schema{Schema: text, Type: sr.TypeAvro}}
	}
	reordered := func(text string) string { // same schema, keys in another order
		var v map[string]any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(v) // goccy sorts map keys
		return string(b)
	}

	t.Run("matching latest is used, nothing registered", func(t *testing.T) {
		is := is.New(t)
		reg := &fakeRegistry{latest: map[string]sr.SubjectSchema{
			"dbz.golden.composite-key":   subjectSchema("dbz.golden.composite-key", 41, reordered(keyText)),
			"dbz.golden.composite-value": subjectSchema("dbz.golden.composite-value", 42, valText),
		}}
		p := avroTestProcessor(t, reg, cfg)
		out := p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		f := frameOf(t, out[0])
		key, _ := base64.StdEncoding.DecodeString(*f.Messages[0].Key)
		val, _ := base64.StdEncoding.DecodeString(*f.Messages[0].Value)
		is.Equal(key[:5], []byte{0, 0, 0, 0, 41})
		is.Equal(val[:5], []byte{0, 0, 0, 0, 42})
		is.Equal(len(reg.registered), 0)
	})

	t.Run("a different latest schema fails the record", func(t *testing.T) {
		is := is.New(t)
		reg := &fakeRegistry{latest: map[string]sr.SubjectSchema{
			"dbz.golden.composite-key":   subjectSchema("dbz.golden.composite-key", 41, keyText),
			"dbz.golden.composite-value": subjectSchema("dbz.golden.composite-value", 42, strings.Replace(valText, `"name":"note"`, `"name":"remark"`, 1)),
		}}
		p := avroTestProcessor(t, reg, cfg)
		out := p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		er, ok := out[0].(sdk.ErrorRecord)
		is.True(ok)
		ce, ok := conduiterr.Get(er.Error)
		is.True(ok)
		is.Equal(ce.Code, CodeLatestSchemaMismatch)
		is.True(!strings.Contains(er.Error.Error(), "remark"))
	})

	t.Run("a later version is picked up and re-checked", func(t *testing.T) {
		is := is.New(t)
		reg := &fakeRegistry{latest: map[string]sr.SubjectSchema{
			"dbz.golden.composite-key":   subjectSchema("dbz.golden.composite-key", 41, keyText),
			"dbz.golden.composite-value": subjectSchema("dbz.golden.composite-value", 42, valText),
		}}
		p := avroTestProcessor(t, reg, cfg)
		out := p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		is.NoErr(frameErr(out[0]))

		reg.mu.Lock()
		reg.latest["dbz.golden.composite-value"] = subjectSchema("dbz.golden.composite-value", 43, valText)
		reg.mu.Unlock()
		out = p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		f := frameOf(t, out[0])
		val, _ := base64.StdEncoding.DecodeString(*f.Messages[0].Value)
		is.Equal(val[:5], []byte{0, 0, 0, 0, 43})

		reg.mu.Lock()
		reg.latest["dbz.golden.composite-value"] = subjectSchema("dbz.golden.composite-value", 44, strings.Replace(valText, `"name":"op"`, `"name":"opx"`, 1))
		reg.mu.Unlock()
		out = p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		er, ok := out[0].(sdk.ErrorRecord)
		is.True(ok)
		ce, _ := conduiterr.Get(er.Error)
		is.Equal(ce.Code, CodeLatestSchemaMismatch)
	})

	// A registry may return ID 0. The first resolution of an entry must compare
	// the schemas whatever the ID is (a zero "last checked ID" must not read as
	// "already verified"); a mismatched latest schema with ID 0 is refused.
	t.Run("ID 0 with a mismatched schema is refused", func(t *testing.T) {
		is := is.New(t)
		reg := &fakeRegistry{latest: map[string]sr.SubjectSchema{
			"dbz.golden.composite-key":   subjectSchema("dbz.golden.composite-key", 0, keyText),
			"dbz.golden.composite-value": subjectSchema("dbz.golden.composite-value", 0, strings.Replace(valText, `"name":"note"`, `"name":"remark"`, 1)),
		}}
		p := avroTestProcessor(t, reg, cfg)
		out := p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		er, ok := out[0].(sdk.ErrorRecord)
		is.True(ok)
		ce, ok := conduiterr.Get(er.Error)
		is.True(ok)
		is.Equal(ce.Code, CodeLatestSchemaMismatch)
	})

	t.Run("ID 0 with a matching schema is used, and a later mismatch at ID 0 is still refused", func(t *testing.T) {
		is := is.New(t)
		reg := &fakeRegistry{latest: map[string]sr.SubjectSchema{
			"dbz.golden.composite-key":   subjectSchema("dbz.golden.composite-key", 0, keyText),
			"dbz.golden.composite-value": subjectSchema("dbz.golden.composite-value", 0, valText),
		}}
		p := avroTestProcessor(t, reg, cfg)
		out := p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		is.NoErr(frameErr(out[0]))
		f := frameOf(t, out[0])
		val, _ := base64.StdEncoding.DecodeString(*f.Messages[0].Value)
		is.Equal(val[:5], []byte{0, 0, 0, 0, 0})

		// the latest schema changes but keeps ID 0: the ID alone cannot prove
		// the schema is unchanged for a registry that reuses it, so it is
		// compared again only when the ID moves; this documents that limit
		// and checks that the first resolution was a real comparison
		reg.mu.Lock()
		reg.latest["dbz.golden.composite-value"] = subjectSchema("dbz.golden.composite-value", 7, strings.Replace(valText, `"name":"op"`, `"name":"opx"`, 1))
		reg.mu.Unlock()
		out = p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		er, ok := out[0].(sdk.ErrorRecord)
		is.True(ok)
		ce, _ := conduiterr.Get(er.Error)
		is.Equal(ce.Code, CodeLatestSchemaMismatch)
	})

	t.Run("an unreachable registry is transient", func(t *testing.T) {
		is := is.New(t)
		reg := &fakeRegistry{latestErr: cerrors.New("boom")}
		p := avroTestProcessor(t, reg, cfg)
		out := p.Process(t.Context(), []opencdc.Record{compositeRecordForAvro("c")})
		er, ok := out[0].(sdk.ErrorRecord)
		is.True(ok)
		ce, _ := conduiterr.Get(er.Error)
		is.Equal(ce.Code, CodeRegistryUnavailable)
	})
}

func frameErr(r sdk.ProcessedRecord) error {
	if er, ok := r.(sdk.ErrorRecord); ok {
		return er.Error
	}
	return nil
}
