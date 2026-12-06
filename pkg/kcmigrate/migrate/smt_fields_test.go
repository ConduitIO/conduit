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

package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/matryer/is"
)

// The B5 chains (InsertField, ValueToKey, HoistField), run through the
// production rules like smt_builtin_test.go's: each holds the A-2, A-3 and A-7
// guards of drift check A11 against a translator that emits processors that
// reshape the record, and that can fail it.

const unwrapLink = "transforms.u.type=io.debezium.transforms.ExtractNewRecordState\ntransforms.u.replace.null.with.default=false\n"

var b5Chains = map[string]string{
	"InsertField static": "transforms=u,x\n" + unwrapLink + "transforms.x.type=org.apache.kafka.connect.transforms.InsertField$Value\n" +
		"transforms.x.static.field=src\ntransforms.x.static.value=pg\ntransforms.x.replace.null.with.default=false\n",
	"InsertField topic": "transforms=u,x\n" + unwrapLink + "transforms.x.type=org.apache.kafka.connect.transforms.InsertField$Value\n" +
		"transforms.x.topic.field=t\ntransforms.x.replace.null.with.default=false\n",
	"ValueToKey": "transforms=u,x\n" + unwrapLink + "transforms.x.type=org.apache.kafka.connect.transforms.ValueToKey\n" +
		"transforms.x.fields=id\ntransforms.x.replace.null.with.default=false\n",
	"HoistField": "transforms=u,x\n" + unwrapLink + "transforms.x.type=org.apache.kafka.connect.transforms.HoistField$Value\ntransforms.x.field=row\n",
}

// TestSMT_B5_Translates: on Debezium Postgres with both converters keeping
// NULL, each B5 chain translates and writes processors, and nothing blocks
// beyond the connector's own findings.
func TestSMT_B5_Translates(t *testing.T) {
	for name, chain := range b5Chains {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res := runPG(t, pgChain(keepNull+chain), true)
			is.True(res.OK)
			rc := res.Report.Connectors[0]
			is.Equal(entryFor(rc, "transforms").Status, kcmigrate.StatusTranslated)
			is.Equal(entryFor(rc, "transforms.x.type").Status, kcmigrate.StatusTranslated)
			is.True(strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "processors:"))
		})
	}
}

// TestSMT_B5_ConverterDefaultStaysBlocking: with a JsonConverter at its default
// the chain translates but the transforms entry is blocking, and plain
// --accept-gaps leaves it so (A2).
func TestSMT_B5_ConverterDefaultStaysBlocking(t *testing.T) {
	const code = "kc.smt_converter_default"
	for name, chain := range b5Chains {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res := runPG(t, pgChain(chain), true)
			is.True(!res.OK)
			rc := res.Report.Connectors[0]
			is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
			is.Equal(entryFor(rc, "transforms").Code, code)
			is.Equal(entryFor(rc, "transforms.x.type").Status, kcmigrate.StatusTranslated)
			is.Equal(len(gapCodes(res, "transforms")), 0)
			res = runPG(t, pgChain(chain), true, code)
			is.True(res.OK)
			is.Equal(gapCodes(res, "transforms"), []string{code})
		})
	}
}

// TestSMT_B5_MySQLChainStaysBlocking: the same chains are refused on Debezium
// MySQL (A3), and plain --accept-gaps does not accept them.
func TestSMT_B5_MySQLChainStaysBlocking(t *testing.T) {
	const code = "kc.smt_class_unverified"
	for name, chain := range b5Chains {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			cfg := mysqlBase + "database.include.list=shop\ndatabase.ssl.mode=disabled\ntable.include.list=shop.orders\n" + chain
			res := runReal(t, "my.properties", cfg, nil, true, shapeCode)
			is.True(!res.OK)
			rc := res.Report.Connectors[0]
			is.Equal(entryFor(rc, "transforms").Code, code)
			is.Equal(entryFor(rc, "transforms.x.type").Code, code)
			is.True(len(gapCodes(res, "transforms")) == 0)
			is.True(!strings.Contains(file(res, "pipelines/my.yaml"), "processors:"))
		})
	}
}

// TestSMT_B5_DebeziumOutputStaysBlocking: in Debezium output mode every B5 SMT
// changes the key, the value or the topic and is refused with
// kc.smt_debezium_output (A7); plain --accept-gaps does not accept it.
func TestSMT_B5_DebeziumOutputStaysBlocking(t *testing.T) {
	const code = "kc.smt_debezium_output"
	run := func(chain string, accept bool, codes ...string) Result {
		t.Helper()
		reg := smt.Builtin()
		reg.AssumeSupported = true // the example class is not a verified connector
		res, err := Run(context.Background(), dbzEngine(t), withValidator(Request{
			Inputs:         []kcmigrate.Input{in("c.properties", smtBase+"example.dbz=true\n"+chain)},
			ConduitVersion: "v", Translators: reg, AcceptGaps: accept, AcceptCodes: codes,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	for name, chain := range b5Chains {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res := run(chain, true)
			is.True(!res.OK)
			rc := res.Report.Connectors[0]
			is.Equal(entryFor(rc, "transforms.x.type").Code, code)
			is.True(len(gapCodes(res, "transforms")) == 0)
			is.True(!strings.Contains(file(res, "pipelines/c.yaml"), "processors:"))
		})
	}
}

// TestSMT_B5_FlattenStaysRefused: Flatten is refused on every class (A1), also
// where the other SMTs of the chain translate, and the refusal needs naming.
func TestSMT_B5_FlattenStaysRefused(t *testing.T) {
	is := is.New(t)
	chain := "transforms=u,f\n" + unwrapLink + "transforms.f.type=org.apache.kafka.connect.transforms.Flatten$Value\n"
	res := runPG(t, pgChain(keepNull+chain), true)
	is.True(!res.OK)
	rc := res.Report.Connectors[0]
	is.Equal(entryFor(rc, "transforms.f.type").Code, "kc.smt_unsupported")
	is.True(!strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "plugin: flatten"))
}
