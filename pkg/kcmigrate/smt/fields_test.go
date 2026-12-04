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

package smt_test

import (
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/matryer/is"
)

const (
	hoistClass   = kc + "HoistField$Value"
	insertClass  = kc + "InsertField$Value"
	toKeyClass   = kc + "ValueToKey"
	routerClass  = kc + "RegexRouter"
	hoistKeyCls  = kc + "HoistField$Key"
	insertKeyCls = kc + "InsertField$Key"
)

// afterUnwrap is a chain of the unwrap and one more SMT, with replace.null.with.default
// false where the SMT has the option.
func afterUnwrap(alias, class string, nullOpt bool, kv ...string) []string {
	kvs := append([]string{"transforms." + alias + ".type", class}, kv...)
	if nullOpt {
		kvs = append(kvs, "transforms."+alias+".replace.null.with.default", "false")
	}
	return with("u,"+alias, unwrapKVs(), kvs)
}

func ids(out smt.Outcome) (plugins []string, byID map[string]smt.Emitted) {
	byID = map[string]smt.Emitted{}
	for _, p := range out.Processors {
		plugins = append(plugins, p.Plugin)
		byID[p.ID] = p
	}
	return plugins, byID
}

// refusedWith asserts that kvs are refused as a whole with mention in the
// reason of key, with no processor written, and the entry unsupported and blocking.
func refusedWith(t *testing.T, env smt.Env, key, mention string, kvs []string) {
	t.Helper()
	is := is.New(t)
	out, ds := run(t, env, kvs...)
	is.Equal(len(out.Processors), 0) // all or nothing
	e := entry(ds, key)
	is.Equal(got(e).status, kcmigrate.StatusUnsupported)
	is.True(e.Blocking)
	if !strings.Contains(e.Reason+" "+e.Fix, mention) {
		t.Errorf("%s: %q does not mention %q", key, e.Reason+" "+e.Fix, mention)
	}
	is.True(e.Code != "")
}

func TestHoistField_Emits(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, afterUnwrap("h", hoistClass, false, "transforms.h.field", "row")...)
	is.Equal(got(entry(ds, "transforms.h.type")), ok)
	is.Equal(got(entry(ds, "transforms.h.field")), ok)
	plugins, byID := ids(out)
	is.Equal(plugins, []string{"field.exclude", "field.hoist", "field.hoist"}) // schema keys, After, Before
	is.Equal(byID["smt-h-1"].Settings, map[string]string{"field": ".Payload.After", "name": "row"})
	is.Equal(byID["smt-h-2"].Settings, map[string]string{"field": ".Payload.Before", "name": "row"})

	// Kafka Connect wraps a null value, so a delete's nil after-image is
	// hoisted ({row: nil}); a nil before-image is no image and is left alone
	// (decisions 12 and 17).
	is.Equal(byID["smt-h-1"].Condition, "")
	del := recordOf(opencdc.OperationDelete, structured(map[string]any{"id": 1}), nil)
	ins := recordOf(opencdc.OperationCreate, nil, structured(map[string]any{"id": 1}))
	is.True(conditionTrue(t, byID["smt-h-2"].Condition, del))
	is.True(!conditionTrue(t, byID["smt-h-2"].Condition, ins))
	is.Equal(entry(ds, "transforms.h.field").Target.ConfigPath, "/pipelines/0/connectors/0/processors/1")
}

func TestHoistField_Refusals(t *testing.T) {
	dbzOutput := debeziumEnv
	dbzOutput.DebeziumOutput = true
	for name, tt := range map[string]struct {
		env     smt.Env
		key     string
		mention string
		kvs     []string
	}{
		"key variant":     {debeziumEnv, "transforms.h.type", "mapped in v0.23", with("h", []string{"transforms.h.type", hoistKeyCls, "transforms.h.field", "k"})},
		"abstract":        {debeziumEnv, "transforms.h.type", "is abstract", with("u,h", unwrapKVs(), []string{"transforms.h.type", kc + "HoistField", "transforms.h.field", "row"})},
		"envelope":        {debeziumEnv, "transforms.h.type", "Debezium envelope", with("h", []string{"transforms.h.type", hoistClass, "transforms.h.field", "row"})},
		"sink bytes":      {s3Env, "transforms.h.type", "raw bytes", with("h", []string{"transforms.h.type", hoistClass, "transforms.h.field", "row"})},
		"schema value":    {withValueSchema(debeziumEnv), "transforms.h.type", "type-preserving schema", afterUnwrap("h", hoistClass, false, "transforms.h.field", "row")},
		"debezium output": {dbzOutput, "transforms.h.type", "Debezium output encodes", afterUnwrap("h", hoistClass, false, "transforms.h.field", "row")},
		"no field":        {debeziumEnv, "transforms.h.type", "field is not set", afterUnwrap("h", hoistClass, false)},
		"empty field":     {debeziumEnv, "transforms.h.field", "field is not set", afterUnwrap("h", hoistClass, false, "transforms.h.field", "")},
		"dotted name":     {debeziumEnv, "transforms.h.field", "letters, digits and underscores", afterUnwrap("h", hoistClass, false, "transforms.h.field", "a.b")},
		"unknown option":  {debeziumEnv, "transforms.h.field.syntax.version", "does not know", afterUnwrap("h", hoistClass, false, "transforms.h.field", "row", "transforms.h.field.syntax.version", "V2")},
	} {
		t.Run(name, func(t *testing.T) { refusedWith(t, tt.env, tt.key, tt.mention, tt.kvs) })
	}
}

func TestInsertField_EmitsStatic(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, afterUnwrap("i", insertClass, true, "transforms.i.static.field", "src?", "transforms.i.static.value", `a "q" {{ .Key }}`)...)
	for _, k := range []string{"transforms.i.type", "transforms.i.static.field", "transforms.i.static.value", "transforms.i.replace.null.with.default"} {
		is.Equal(got(entry(ds, k)), ok) // key k
	}
	plugins, byID := ids(out)
	is.Equal(plugins, []string{"field.exclude", "error", "field.set", "field.set"}) // schema keys, duplicate, After, Before
	after, before, dup := byID["smt-i-2"], byID["smt-i-3"], byID["smt-i-1"]
	is.Equal(after.Settings["field"], ".Payload.After.src") // the ? suffix is not part of the name
	is.Equal(after.Settings["type"], "string")
	is.Equal(before.Settings["field"], ".Payload.Before.src")

	// The static value is a quoted literal: nothing in it is a template action.
	rec := recordOf(opencdc.OperationCreate, nil, structured(map[string]any{"id": 1}))
	is.Equal(eval(t, after.Settings["value"], rec), `a "q" {{ .Key }}`)

	exists := recordOf(opencdc.OperationCreate, nil, structured(map[string]any{"src": nil}))
	del := recordOf(opencdc.OperationDelete, structured(map[string]any{"id": 1}), nil)
	delWithField := recordOf(opencdc.OperationDelete, structured(map[string]any{"src": "x"}), nil)
	upd := recordOf(opencdc.OperationUpdate, structured(map[string]any{"id": 1}), structured(map[string]any{"id": 1}))
	raw := recordOf(opencdc.OperationCreate, opencdc.RawData("b"), opencdc.RawData("a"))
	// A record that has the field, even with a null, fails; Kafka Connect throws.
	is.True(conditionTrue(t, dup.Condition, exists))
	is.True(!conditionTrue(t, dup.Condition, rec))
	is.True(!conditionTrue(t, dup.Condition, del))
	// A delete's null value is passed through; an insert's nil before-image is
	// no image; an image that has the column is left as it was.
	is.True(conditionTrue(t, after.Condition, rec))
	is.True(!conditionTrue(t, after.Condition, del))
	is.True(conditionTrue(t, before.Condition, del))
	is.True(!conditionTrue(t, before.Condition, rec))
	is.True(!conditionTrue(t, before.Condition, delWithField))
	is.True(conditionTrue(t, before.Condition, upd))
	is.True(!conditionTrue(t, before.Condition, raw)) // not structured: nothing to add a field to
	for _, id := range []string{"smt-i-1", "smt-i-2", "smt-i-3"} {
		for _, r := range []opencdc.Record{rec, exists, del, delWithField, upd, raw} {
			_, err := tryEval(byID[id].Condition, r)
			is.NoErr(err) // every guard evaluates on every shape
		}
	}
	is.Equal(len(out.Processors), 4)
}

func TestInsertField_EmitsTopic(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, afterUnwrap("i", insertClass, true, "transforms.i.topic.field", "t!")...)
	is.Equal(got(entry(ds, "transforms.i.topic.field")), ok)
	plugins, byID := ids(out)
	// The topic guard comes first: the chain reads the topic.
	is.Equal(plugins, []string{"error", "field.exclude", "error", "field.set", "field.set"})
	is.Equal(byID["smt-topic-guard"].Plugin, "error")
	rec := topicOf("orders")
	rec.Payload.After = structured(map[string]any{"id": 1})
	is.Equal(eval(t, byID["smt-i-2"].Settings["value"], rec), "dbz.public.orders")
	is.Equal(byID["smt-i-2"].Settings["field"], ".Payload.After.t")

	// After a RegexRouter the field holds the routed topic, evaluated at its position.
	out, _ = run(t, debeziumEnv, with("u,r,i", unwrapKVs(),
		[]string{"transforms.r.type", routerClass, "transforms.r.regex", `dbz\.public\.(.*)`, "transforms.r.replacement", "cdc.$1"},
		[]string{"transforms.i.type", insertClass, "transforms.i.topic.field", "t", "transforms.i.replace.null.with.default", "false"})...)
	_, byID = ids(out)
	is.Equal(eval(t, byID["smt-i-2"].Settings["value"], rec), "cdc.orders")
	_ = rec

	// An undefined topic refuses.
	env := debeziumEnv
	env.Topic, env.TopicUndefined = "", "The topic is not defined here for a reason of its own."
	refusedWith(t, env, "transforms.i.type", "for a reason of its own", afterUnwrap("i", insertClass, true, "transforms.i.topic.field", "t"))
}

func TestInsertField_Refusals(t *testing.T) {
	dbzOutput := debeziumEnv
	dbzOutput.DebeziumOutput = true
	static := []string{"transforms.i.static.field", "src", "transforms.i.static.value", "v"}
	for name, tt := range map[string]struct {
		env     smt.Env
		key     string
		mention string
		kvs     []string
	}{
		"key variant":          {debeziumEnv, "transforms.i.type", "mapped in v0.23", with("i", append([]string{"transforms.i.type", insertKeyCls, "transforms.i.replace.null.with.default", "false"}, static...))},
		"envelope":             {debeziumEnv, "transforms.i.type", "Debezium envelope", with("i", append([]string{"transforms.i.type", insertClass, "transforms.i.replace.null.with.default", "false"}, static...))},
		"sink bytes":           {s3Env, "transforms.i.type", "raw bytes", with("i", append([]string{"transforms.i.type", insertClass, "transforms.i.replace.null.with.default", "false"}, static...))},
		"schema value":         {withValueSchema(debeziumEnv), "transforms.i.type", "type-preserving schema", afterUnwrap("i", insertClass, true, static...)},
		"debezium output":      {dbzOutput, "transforms.i.type", "Debezium output encodes", afterUnwrap("i", insertClass, true, static...)},
		"null default unset":   {debeziumEnv, "transforms.i.type", "replace.null.with.default is true", afterUnwrap("i", insertClass, false, static...)},
		"null default true":    {debeziumEnv, "transforms.i.replace.null.with.default", "replace.null.with.default is true", afterUnwrap("i", insertClass, false, append(static, "transforms.i.replace.null.with.default", "true")...)},
		"partition.field":      {debeziumEnv, "transforms.i.partition.field", "mapped in v0.23", afterUnwrap("i", insertClass, true, append(static, "transforms.i.partition.field", "p")...)},
		"offset.field":         {debeziumEnv, "transforms.i.offset.field", "mapped in v0.23", afterUnwrap("i", insertClass, true, "transforms.i.offset.field", "o")},
		"timestamp.field":      {debeziumEnv, "transforms.i.timestamp.field", "mapped in v0.23", afterUnwrap("i", insertClass, true, "transforms.i.timestamp.field", "ts")},
		"static and topic":     {debeziumEnv, "transforms.i.topic.field", "mapped in v0.23", afterUnwrap("i", insertClass, true, append(static, "transforms.i.topic.field", "t")...)},
		"nothing configured":   {debeziumEnv, "transforms.i.type", "No field is configured", afterUnwrap("i", insertClass, true)},
		"static value only":    {debeziumEnv, "transforms.i.static.value", "No field is configured", afterUnwrap("i", insertClass, true, "transforms.i.static.value", "v")},
		"static without value": {debeziumEnv, "transforms.i.type", "not set or is empty", afterUnwrap("i", insertClass, true, "transforms.i.static.field", "src")},
		"empty static value":   {debeziumEnv, "transforms.i.static.value", "not set or is empty", afterUnwrap("i", insertClass, true, "transforms.i.static.field", "src", "transforms.i.static.value", "")},
		"suffix only":          {debeziumEnv, "transforms.i.static.field", "names no field", afterUnwrap("i", insertClass, true, "transforms.i.static.field", "?", "transforms.i.static.value", "v")},
		"dotted name":          {debeziumEnv, "transforms.i.static.field", "letters, digits and underscores", afterUnwrap("i", insertClass, true, "transforms.i.static.field", "a.b", "transforms.i.static.value", "v")},
		"unknown option":       {debeziumEnv, "transforms.i.field.syntax.version", "does not know", afterUnwrap("i", insertClass, true, append(static, "transforms.i.field.syntax.version", "V2")...)},
	} {
		t.Run(name, func(t *testing.T) {
			refusedWith(t, tt.env, tt.key, tt.mention, tt.kvs)
			// No config value reaches the report.
			_, ds := run(t, tt.env, tt.kvs...)
			for _, d := range ds {
				if strings.Contains(d.Entry.Reason+d.Entry.Fix, "src") && name != "key variant" {
					t.Fatalf("%s: a config value reached the report: %q", d.KV.Key, d.Entry.Reason)
				}
			}
		})
	}
}

func TestValueToKey_Emits(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, afterUnwrap("v", toKeyClass, true, "transforms.v.fields", "id, name")...)
	for _, k := range []string{"transforms.v.type", "transforms.v.fields", "transforms.v.replace.null.with.default"} {
		is.Equal(got(entry(ds, k)), ok) // key k
	}
	plugins, byID := ids(out)
	is.Equal(plugins, []string{"error", "field.exclude", "field.exclude", "field.set", "field.set"})
	// The null-value error, the key schema keys (before the first processor
	// that reshapes the key), the old key emptied, then each field.
	is.Equal(byID["smt-schema-key"].Settings["fields"], ".Metadata[\"opencdc.key.schema.subject\"],.Metadata[\"opencdc.key.schema.version\"]")
	is.Equal(byID["smt-v-2"].Settings["fields"], ".Key")
	is.Equal(byID["smt-v-3"].Settings, map[string]string{"field": ".Key.id", "from": ".Payload.After.id"})
	is.Equal(byID["smt-v-4"].Settings, map[string]string{"field": ".Key.name", "from": ".Payload.After.name"})

	// Kafka Connect throws on a null value: the error fires on a delete's nil
	// after-image, and on nothing else.
	fail := byID["smt-v-1"]
	is.Equal(fail.Plugin, "error")
	del := recordOf(opencdc.OperationDelete, structured(map[string]any{"id": 1}), nil)
	is.True(conditionTrue(t, fail.Condition, del))
	for _, r := range []opencdc.Record{
		recordOf(opencdc.OperationCreate, nil, structured(map[string]any{})),
		recordOf(opencdc.OperationCreate, nil, opencdc.RawData(nil)),
		recordOf(opencdc.OperationCreate, nil, structured(map[string]any{"id": nil})),
	} {
		is.True(!conditionTrue(t, fail.Condition, r))
	}
	// The key entries all point at processors the option became.
	is.True(entry(ds, "transforms.v.fields").Target.ConfigPath != "")
}

func TestValueToKey_Refusals(t *testing.T) {
	dbzOutput := debeziumEnv
	dbzOutput.DebeziumOutput = true
	keySchema := debeziumEnv
	keySchema.KeySchema = true
	for name, tt := range map[string]struct {
		env     smt.Env
		key     string
		mention string
		kvs     []string
	}{
		"abstract":         {debeziumEnv, "transforms.v.type", "has no class", afterUnwrap("v", toKeyClass+"$Value", true, "transforms.v.fields", "id")},
		"envelope":         {debeziumEnv, "transforms.v.type", "Debezium envelope", with("v", []string{"transforms.v.type", toKeyClass, "transforms.v.fields", "id", "transforms.v.replace.null.with.default", "false"})},
		"sink bytes":       {s3Env, "transforms.v.type", "raw bytes", with("v", []string{"transforms.v.type", toKeyClass, "transforms.v.fields", "id", "transforms.v.replace.null.with.default", "false"})},
		"schema value":     {withValueSchema(debeziumEnv), "transforms.v.type", "type-preserving schema", afterUnwrap("v", toKeyClass, true, "transforms.v.fields", "id")},
		"schema key":       {keySchema, "transforms.v.type", "type-preserving schema", afterUnwrap("v", toKeyClass, true, "transforms.v.fields", "id")},
		"debezium output":  {dbzOutput, "transforms.v.type", "Debezium output encodes", afterUnwrap("v", toKeyClass, true, "transforms.v.fields", "id")},
		"null default":     {debeziumEnv, "transforms.v.type", "replace.null.with.default is true", afterUnwrap("v", toKeyClass, false, "transforms.v.fields", "id")},
		"no fields":        {debeziumEnv, "transforms.v.type", "fields is not set", afterUnwrap("v", toKeyClass, true)},
		"empty fields":     {debeziumEnv, "transforms.v.fields", "letters, digits", afterUnwrap("v", toKeyClass, true, "transforms.v.fields", " , ")},
		"duplicate field":  {debeziumEnv, "transforms.v.fields", "twice", afterUnwrap("v", toKeyClass, true, "transforms.v.fields", "id,id")},
		"dotted field":     {debeziumEnv, "transforms.v.fields", "letters, digits and underscores", afterUnwrap("v", toKeyClass, true, "transforms.v.fields", "a.b")},
		"syntax version":   {debeziumEnv, "transforms.v.field.syntax.version", "does not know", afterUnwrap("v", toKeyClass, true, "transforms.v.fields", "id", "transforms.v.field.syntax.version", "V2")},
		"mirror raw bytes": {kafkaEnv, "transforms.v.type", "raw bytes", with("v", []string{"transforms.v.type", toKeyClass, "transforms.v.fields", "id", "transforms.v.replace.null.with.default", "false"})},
	} {
		t.Run(name, func(t *testing.T) { refusedWith(t, tt.env, tt.key, tt.mention, tt.kvs) })
	}
}

// TestB5_MixedChainIsAllOrNothing: a translatable InsertField beside a refused
// link writes nothing and says which link blocks it.
func TestB5_MixedChainIsAllOrNothing(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, with("u,i,v", unwrapKVs(),
		[]string{"transforms.i.type", insertClass, "transforms.i.static.field", "src", "transforms.i.static.value", "v", "transforms.i.replace.null.with.default", "false"},
		[]string{"transforms.v.type", toKeyClass, "transforms.v.fields", "id"})...) // null default unset: refused
	is.Equal(len(out.Processors), 0)
	is.Equal(got(entry(ds, "transforms.v.type")).blocking, true)
	e := entry(ds, "transforms.i.type")
	is.Equal(e.Blocking, true)
	is.True(strings.Contains(e.Reason, "v")) // names the refused alias
}
