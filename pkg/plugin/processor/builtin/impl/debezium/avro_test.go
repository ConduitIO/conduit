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
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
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
		is.New(t).Equal(subjectName(c.strategy, "t", "a.b.Rec", c.isKey), c.want)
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
