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
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/matryer/is"
)

// defaultsDescriptor is the descriptor of a table whose columns carry
// DEFAULTs, in the form the Postgres source writes it (decimal defaults as the
// numeric literal).
const defaultsDescriptor = `{"version":1,` +
	`"key":{"type":"struct","fields":[{"type":"int32","optional":false,"field":"id"}],"optional":false,"name":"dbz.golden.defaults.Key"},` +
	`"value":{"type":"struct","optional":true,"name":"dbz.golden.defaults.Value","fields":[` +
	`{"type":"int32","optional":false,"field":"id"},` +
	`{"type":"string","optional":true,"default":"dflt","field":"d_text"},` +
	`{"type":"int32","optional":true,"default":42,"field":"d_int"},` +
	`{"type":"bytes","optional":true,"name":"org.apache.kafka.connect.data.Decimal","version":1,"parameters":{"scale":"2","connect.decimal.precision":"5"},"default":1.50,"field":"d_num"},` +
	`{"type":"boolean","optional":true,"default":false,"field":"d_bool"},` +
	`{"type":"string","optional":true,"field":"plain"}]}}`

func defaultsRecord() opencdc.Record {
	md := compositeMetadata("c", "")
	md[metaDescriptor] = defaultsDescriptor
	md[metaTopic] = "dbz.golden.defaults"
	return opencdc.Record{
		Operation: opencdc.OperationCreate,
		Key:       opencdc.StructuredData{"id": int32(1)},
		// every column NULL: an INSERT of explicit NULLs
		Payload:  opencdc.Change{After: opencdc.StructuredData{"id": int32(1), "d_text": nil, "d_int": nil, "d_num": nil, "d_bool": nil, "plain": nil}},
		Metadata: md,
	}
}

// TestNullWithDefaultIsWrittenAsTheDefault pins what real Debezium does and the
// first end-to-end diff found: a NULL in a column that has a DEFAULT is written
// as the default (Connect's Struct.get, replace.null.with.default), and a NULL
// in a column without one stays null. JSON in both decimal formats and Avro.
func TestNullWithDefaultIsWrittenAsTheDefault(t *testing.T) {
	t.Parallel()

	t.Run("json base64", func(t *testing.T) {
		is := is.New(t)
		cfg := newEncodeConfig(converterJSON, decimalBase64, false, true)
		d, err := parseDescriptor(defaultsRecord().Metadata[metaDescriptor])
		is.NoErr(err)
		msgs, err := expandPlan(t.Context(), defaultsRecord(), d, cfg, fixedClock(time.UnixMilli(1792045811910)))
		is.NoErr(err)
		val := decodeStr(t, msgs[0].Value)
		is.True(strings.Contains(val, `"after":{"id":1,"d_text":"dflt","d_int":42,"d_num":"AJY=","d_bool":false,"plain":null}`))
	})

	t.Run("json numeric", func(t *testing.T) {
		is := is.New(t)
		cfg := newEncodeConfig(converterJSON, decimalNumeric, false, true)
		d, err := parseDescriptor(defaultsRecord().Metadata[metaDescriptor])
		is.NoErr(err)
		msgs, err := expandPlan(t.Context(), defaultsRecord(), d, cfg, fixedClock(time.UnixMilli(1792045811910)))
		is.NoErr(err)
		val := decodeStr(t, msgs[0].Value)
		is.True(strings.Contains(val, `"after":{"id":1,"d_text":"dflt","d_int":42,"d_num":1.50,"d_bool":false,"plain":null}`))
	})

	t.Run("avro", func(t *testing.T) {
		is := is.New(t)
		reg := &fakeRegistry{}
		p := avroTestProcessor(t, reg, nil)
		out := p.Process(t.Context(), []opencdc.Record{defaultsRecord()})
		is.NoErr(frameErr(out[0]))
		f := frameOf(t, out[0])
		wire, err := base64.StdEncoding.DecodeString(*f.Messages[0].Value)
		is.NoErr(err)
		d, err := parseDescriptor(defaultsDescriptor)
		is.NoErr(err)
		d, err = d.forDecimalFormat(decimalBase64)
		is.NoErr(err)
		_, got := decodeWire(t, wire, envelopeSchema(d.Value, Compat35))
		after := got.(map[string]any)["after"].(map[string]any)
		is.Equal(after["d_text"], "dflt")
		is.Equal(after["d_int"], int64(42))
		is.Equal(after["d_num"], "1.50")
		is.Equal(after["d_bool"], false)
		is.True(after["plain"] == nil)
	})
}
