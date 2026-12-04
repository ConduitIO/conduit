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
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/matryer/is"
)

const (
	enrsClass = "io.debezium.transforms.ExtractNewRecordState"
	replace   = kc + "ReplaceField$Value"
	extract   = kc + "ExtractField$Value"
)

// unwrapKVs is a valid ExtractNewRecordState as the first link of a chain.
func unwrapKVs() []string {
	return []string{"transforms.u.type", enrsClass, "transforms.u.replace.null.with.default", "false"}
}

func chainWith(aliases string, kvs ...[]string) []string {
	return with(aliases, kvs...)
}

func replaceKVs(alias string, kv ...string) []string {
	return append([]string{"transforms." + alias + ".type", replace, "transforms." + alias + ".replace.null.with.default", "false"}, kv...)
}

// tryEval evaluates a template over a record, returning the error instead of
// failing the test.
func tryEval(tmpl string, r opencdc.Record) (string, error) {
	tp, err := template.New("c").Funcs(sprig.FuncMap()).Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := tp.Execute(&b, r); err != nil {
		return "", err
	}
	return b.String(), nil
}

func structured(m map[string]any) opencdc.Data { return opencdc.StructuredData(m) }

func recordOf(op opencdc.Operation, before, after opencdc.Data) opencdc.Record {
	return opencdc.Record{Operation: op, Metadata: opencdc.Metadata{}, Payload: opencdc.Change{Before: before, After: after}}
}

// TestReplaceField_Emits pins what an exclude and a rename become: a
// field.exclude of each image (the after-image skipping a delete's nil, the
// before-image always nil-guarded), an error processor and one rename per
// image, and the schema keys removed before the first processor that
// reshapes or reads fields.
func TestReplaceField_Emits(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, chainWith("u,x,y",
		unwrapKVs(),
		replaceKVs("x", "transforms.x.exclude", "ssn, card", "transforms.x.include", ""),
		replaceKVs("y", "transforms.y.renames", "note:remark"))...)
	for _, k := range []string{"transforms", "transforms.u.type", "transforms.x.exclude", "transforms.x.include", "transforms.y.renames", "transforms.x.replace.null.with.default"} {
		is.Equal(got(entry(ds, k)), ok) // key k
	}
	var plugins []string
	byID := map[string]smt.Emitted{}
	for _, p := range out.Processors {
		plugins = append(plugins, p.Plugin)
		byID[p.ID] = p
	}
	is.Equal(plugins, []string{
		"field.exclude", "field.exclude", // schema keys, After guard; exclude of After
		"field.exclude", "field.exclude", // schema keys, Before guard; exclude of Before
		"field.exclude", // schema keys for the rename guards, every record
		"error", "field.rename", "field.rename",
	})
	is.Equal(byID["smt-x-1"].Settings["fields"], ".Payload.After.ssn,.Payload.After.card")
	is.Equal(byID["smt-x-2"].Settings["fields"], ".Payload.Before.ssn,.Payload.Before.card")
	is.Equal(byID["smt-y-2"].Settings["mapping"], ".Payload.After.note:remark")
	is.Equal(byID["smt-y-3"].Settings["mapping"], ".Payload.Before.note:remark")

	// Report entries point at the processor each option became.
	is.Equal(entry(ds, "transforms.x.exclude").Target.ConfigPath, "/pipelines/0/connectors/0/processors/1")
	is.Equal(entry(ds, "transforms.y.renames").Target.ConfigPath != "", true)

	del := recordOf(opencdc.OperationDelete, structured(map[string]any{"id": 1, "ssn": "s"}), nil)
	ins := recordOf(opencdc.OperationCreate, nil, structured(map[string]any{"id": 1, "ssn": "s", "note": "n"}))
	upd := recordOf(opencdc.OperationUpdate, structured(map[string]any{"id": 1, "note": "a"}), structured(map[string]any{"id": 1, "note": "b"}))
	raw := recordOf(opencdc.OperationCreate, nil, opencdc.RawData("x"))
	cond := func(id string) string {
		return strings.TrimSuffix(strings.TrimPrefix(byID[id].Condition, "{{ "), " }}")
	}
	trueOn := func(id string, r opencdc.Record) bool { return conditionTrue(t, "{{ "+cond(id)+" }}", r) }

	// Decision 17: nothing writes a before-image that is not there, and Kafka
	// Connect's null value (a delete's after-image) is passed through.
	is.True(!trueOn("smt-x-1", del)) // After exclude skips a delete
	is.True(trueOn("smt-x-1", ins))
	is.True(!trueOn("smt-x-2", ins)) // Before exclude skips an insert's nil before-image
	is.True(trueOn("smt-x-2", del))
	is.True(!trueOn("smt-y-1", ins) || trueOn("smt-y-1", ins)) // evaluated without error
	// The rename guard sees the field, present with a value, and an absent
	// field leaves the record alone.
	is.True(trueOn("smt-y-2", ins))
	is.True(!trueOn("smt-y-2", del))
	is.True(!trueOn("smt-y-2", raw))
	is.True(!trueOn("smt-y-3", ins))
	is.True(trueOn("smt-y-3", upd))
	// A record that already has the target fails, as Kafka Connect fails it.
	withTarget := recordOf(opencdc.OperationCreate, nil, structured(map[string]any{"note": "n", "remark": "r"}))
	is.True(trueOn("smt-y-1", withTarget))
	is.True(!trueOn("smt-y-1", ins))
	// A present field with a null value is renamed (Kafka Connect renames it).
	nullNote := recordOf(opencdc.OperationCreate, nil, structured(map[string]any{"note": nil}))
	is.True(trueOn("smt-y-2", nullNote))
}

// TestReplaceField_BeforeCopyNeverFails: the before-image copy of a rename
// runs only where the image has the field and not the target, so it cannot
// fail a record Kafka Connect, which has no before-image, passes.
func TestReplaceField_BeforeCopyNeverFails(t *testing.T) {
	is := is.New(t)
	out, _ := run(t, debeziumEnv, chainWith("u,y", unwrapKVs(), replaceKVs("y", "transforms.y.renames", "note:remark"))...)
	var before smt.Emitted
	for _, p := range out.Processors {
		if p.Plugin == "field.rename" && strings.Contains(p.Settings["mapping"], "Before") {
			before = p
		}
	}
	is.True(before.ID != "")
	both := recordOf(opencdc.OperationUpdate, structured(map[string]any{"note": 1, "remark": 2}), structured(map[string]any{"note": 1}))
	is.True(!conditionTrue(t, before.Condition, both))
}

func TestReplaceField_NoOpIsTranslated(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.exclude", ""))...)
	is.Equal(got(entry(ds, "transforms.x.type")), ok)
	is.Equal(len(out.Processors), 0)
}

// TestReplaceField_Refusals: every configuration outside the exact subset is
// refused, with the option the reason is about, and refuses the chain.
func TestReplaceField_Refusals(t *testing.T) {
	tests := []struct {
		name    string
		env     smt.Env
		kvs     []string
		key     string // the key that carries the reason
		mention string
	}{
		{"include", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.include", "id")), "transforms.x.include", "include is mapped in v0.23"},
		{"swap", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.renames", "a:b,b:a")), "transforms.x.renames", "swap or a chain"},
		{"chain", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.renames", "a:b,b:c")), "transforms.x.renames", "swap or a chain"},
		{"renamed twice", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.renames", "a:b,a:c")), "transforms.x.renames", "earlier mapping renames"},
		{"two onto one", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.renames", "a:c,b:c")), "transforms.x.renames", "renames to a name"},
		{"to itself", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.renames", "a:a")), "transforms.x.renames", "to itself"},
		{"excluded and renamed", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.exclude", "a", "transforms.x.renames", "a:b")), "transforms.x.renames", "lists"},
		{"renamed onto excluded", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.exclude", "b", "transforms.x.renames", "a:b")), "transforms.x.renames", "lists"},
		{"not old:new", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.renames", "a")), "transforms.x.renames", "not old:new"},
		{"dotted name", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.exclude", "a.b")), "transforms.x.exclude", "letters, digits and underscores"},
		{"space in name", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.renames", "a b:c")), "transforms.x.renames", "letters, digits and underscores"},
		{"key variant", debeziumEnv, chainWith("u,x", unwrapKVs(), []string{"transforms.x.type", kc + "ReplaceField$Key", "transforms.x.exclude", "id"}), "transforms.x.type", "ReplaceField$Key"},
		{"abstract class", debeziumEnv, chainWith("u,x", unwrapKVs(), []string{"transforms.x.type", kc + "ReplaceField", "transforms.x.exclude", "id"}), "transforms.x.type", "abstract"},
		{"before the unwrap", debeziumEnv, chainWith("x,u", replaceKVs("x", "transforms.x.exclude", "id"), unwrapKVs()), "transforms.x.type", "Debezium envelope"},
		{"no unwrap at all", debeziumEnv, chainWith("x", replaceKVs("x", "transforms.x.exclude", "id")), "transforms.x.type", "Debezium envelope"},
		{"null default unset", debeziumEnv, chainWith("u,x", unwrapKVs(), []string{"transforms.x.type", replace, "transforms.x.exclude", "id"}), "transforms.x.type", "replace.null.with.default is true"},
		{"null default true", debeziumEnv, chainWith("u,x", unwrapKVs(), []string{"transforms.x.type", replace, "transforms.x.exclude", "id", "transforms.x.replace.null.with.default", "true"}), "transforms.x.replace.null.with.default", "replace.null.with.default is true"},
		{"null default garbage", debeziumEnv, chainWith("u,x", unwrapKVs(), []string{"transforms.x.type", replace, "transforms.x.exclude", "id", "transforms.x.replace.null.with.default", "maybe"}), "transforms.x.replace.null.with.default", "not true or false"},
		{"removed blacklist option", debeziumEnv, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.blacklist", "id")), "transforms.x.blacklist", "does not know"},
		{"schema-carrying value converter", withValueSchema(debeziumEnv), chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.exclude", "id")), "transforms.x.type", "type-preserving schema"},
		{"sink on bytes", s3Env, chainWith("x", replaceKVs("x", "transforms.x.exclude", "id")), "transforms.x.type", "raw bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			out, ds := run(t, tt.env, tt.kvs...)
			is.Equal(len(out.Processors), 0) // all or nothing
			e := entry(ds, tt.key)
			if e.Status != kcmigrate.StatusUnsupported || !e.Blocking || !strings.Contains(e.Reason, tt.mention) {
				t.Fatalf("%s: %+v, want a blocking refusal mentioning %q", tt.key, e, tt.mention)
			}
			if strings.Contains(e.Reason+e.Fix, "a.b") || strings.Contains(e.Reason+e.Fix, "ssn") {
				t.Fatalf("a config value reached the report: %q", e.Reason)
			}
			is.Equal(got(entry(ds, "transforms")).blocking, true)
		})
	}
}

func withValueSchema(e smt.Env) smt.Env {
	e.ValueSchema = true
	return e
}

// TestReplaceField_DebeziumOutput: in Debezium output mode every SMT that
// changes the record is kc.smt_debezium_output, never kc.smt_unsupported.
func TestReplaceField_DebeziumOutput(t *testing.T) {
	is := is.New(t)
	env := debeziumEnv
	env.DebeziumOutput = true
	out, ds := run(t, env, chainWith("u,x", unwrapKVs(), replaceKVs("x", "transforms.x.exclude", "id"))...)
	is.Equal(len(out.Processors), 0)
	is.Equal(entry(ds, "transforms.x.type").Code, "kc.smt_debezium_output")
	is.Equal(entry(ds, "transforms.u.type").Code, "kc.smt_debezium_output")
}

// TestExtractNewRecordState: the default tombstone mode needs no processor on
// the native source; every option or mode that changes the record is refused.
func TestExtractNewRecordState(t *testing.T) {
	is := is.New(t)
	out, ds := run(t, debeziumEnv, with("u", unwrapKVs())...)
	is.Equal(got(entry(ds, "transforms.u.type")), ok)
	is.Equal(len(out.Processors), 0)
	for _, k := range []string{"transforms.u.type", "transforms.u.replace.null.with.default"} {
		is.Equal(got(entry(ds, k)), ok)
	}
	_, ds = run(t, debeziumEnv, with("u", unwrapKVs(), []string{"transforms.u.delete.tombstone.handling.mode", "tombstone"})...)
	is.Equal(got(entry(ds, "transforms.u.delete.tombstone.handling.mode")), ok) // the default, spelled out

	for name, tt := range map[string]struct {
		kvs     []string
		key     string
		mention string
	}{
		"null default unset":       {[]string{"transforms.u.type", enrsClass}, "transforms.u.type", "replace.null.with.default is true"},
		"null default true":        {[]string{"transforms.u.type", enrsClass, "transforms.u.replace.null.with.default", "true"}, "transforms.u.replace.null.with.default", "replace.null.with.default is true"},
		"drop mode":                {append(unwrapKVs(), "transforms.u.delete.tombstone.handling.mode", "drop"), "transforms.u.delete.tombstone.handling.mode", "only the default"},
		"rewrite mode":             {append(unwrapKVs(), "transforms.u.delete.tombstone.handling.mode", "rewrite"), "transforms.u.delete.tombstone.handling.mode", "only the default"},
		"rewrite with tombstone":   {append(unwrapKVs(), "transforms.u.delete.tombstone.handling.mode", "rewrite-with-tombstone"), "transforms.u.delete.tombstone.handling.mode", "only the default"},
		"add.fields":               {append(unwrapKVs(), "transforms.u.add.fields", "op"), "transforms.u.add.fields", "mapped in v0.23"},
		"add.headers":              {append(unwrapKVs(), "transforms.u.add.headers", "op"), "transforms.u.add.headers", "mapped in v0.23"},
		"route.by.field":           {append(unwrapKVs(), "transforms.u.route.by.field", "id"), "transforms.u.route.by.field", "mapped in v0.23"},
		"drop.fields.header.name":  {append(unwrapKVs(), "transforms.u.drop.fields.header.name", "x"), "transforms.u.drop.fields.header.name", "mapped in v0.23"},
		"legacy delete.handling":   {append(unwrapKVs(), "transforms.u.delete.handling.mode", "rewrite"), "transforms.u.delete.handling.mode", "not an option"},
		"legacy drop.tombstones":   {append(unwrapKVs(), "transforms.u.drop.tombstones", "false"), "transforms.u.drop.tombstones", "not an option"},
		"abstract suffix":          {[]string{"transforms.u.type", enrsClass + "$Value", "transforms.u.replace.null.with.default", "false"}, "transforms.u.type", "has no class"},
		"unknown option":           {append(unwrapKVs(), "transforms.u.operation.header", "true"), "transforms.u.operation.header", "does not know"},
		"predicate on the unwrap":  {append(unwrapKVs(), "transforms.u.predicate", "p"), "transforms.u.predicate", "predicate"},
		"schema-carrying value":    {unwrapKVs(), "transforms.u.type", "type-preserving schema"},
		"sink chain (bytes value)": {unwrapKVs(), "transforms.u.type", "raw bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			env := debeziumEnv
			switch name {
			case "schema-carrying value":
				env = withValueSchema(env)
			case "sink chain (bytes value)":
				env = s3Env
			}
			kvs := with("u", tt.kvs)
			if strings.Contains(name, "predicate") {
				kvs = with("u", tt.kvs, []string{"predicates", "p", "predicates.p.type", kcp + "TopicNameMatches", "predicates.p.pattern", "x"})
			}
			out, ds := run(t, env, kvs...)
			is := is.New(t)
			is.Equal(len(out.Processors), 0)
			e := entry(ds, tt.key)
			if e.Status != kcmigrate.StatusUnsupported || !e.Blocking || !strings.Contains(e.Reason, tt.mention) {
				t.Fatalf("%s: %+v, want a blocking refusal mentioning %q", tt.key, e, tt.mention)
			}
		})
	}
}

// TestExtractField_AfterIsAnUnwrapPoint: field=after is an unwrap point
// (decision 18) that writes no processor, so a ReplaceField after it
// translates and a second unwrap point is refused.
func TestExtractField_AfterIsAnUnwrapPoint(t *testing.T) {
	is := is.New(t)
	ef := func(alias string, kv ...string) []string {
		return append([]string{"transforms." + alias + ".type", extract, "transforms." + alias + ".field", "after", "transforms." + alias + ".replace.null.with.default", "false"}, kv...)
	}
	out, ds := run(t, debeziumEnv, with("e", ef("e"))...)
	is.Equal(got(entry(ds, "transforms.e.field")), ok)
	is.Equal(len(out.Processors), 0)

	_, ds = run(t, debeziumEnv, with("e", ef("e", "transforms.e.field.syntax.version", "V2"))...)
	is.Equal(got(entry(ds, "transforms.e.field.syntax.version")), ok)

	out, ds = run(t, debeziumEnv, chainWith("e,x", ef("e"), replaceKVs("x", "transforms.x.exclude", "ssn"))...)
	is.Equal(got(entry(ds, "transforms.x.type")), ok)
	is.True(len(out.Processors) > 0)

	for name, tt := range map[string]struct {
		env     smt.Env
		kvs     []string
		key     string
		mention string
	}{
		"a column":        {debeziumEnv, []string{"transforms.e.type", extract, "transforms.e.field", "name", "transforms.e.replace.null.with.default", "false"}, "transforms.e.field", "scalar"},
		"before":          {debeziumEnv, []string{"transforms.e.type", extract, "transforms.e.field", "before", "transforms.e.replace.null.with.default", "false"}, "transforms.e.field", "scalar"},
		"no field":        {debeziumEnv, []string{"transforms.e.type", extract, "transforms.e.replace.null.with.default", "false"}, "transforms.e.type", "field is not set"},
		"null default":    {debeziumEnv, []string{"transforms.e.type", extract, "transforms.e.field", "after"}, "transforms.e.type", "replace.null.with.default is true"},
		"key variant":     {debeziumEnv, []string{"transforms.e.type", kc + "ExtractField$Key", "transforms.e.field", "after"}, "transforms.e.type", "ExtractField$Key"},
		"abstract":        {debeziumEnv, []string{"transforms.e.type", kc + "ExtractField", "transforms.e.field", "after"}, "transforms.e.type", "abstract"},
		"bad syntax":      {debeziumEnv, []string{"transforms.e.type", extract, "transforms.e.field", "after", "transforms.e.field.syntax.version", "V3", "transforms.e.replace.null.with.default", "false"}, "transforms.e.field.syntax.version", "not V1 or V2"},
		"schema-carrying": {withValueSchema(debeziumEnv), []string{"transforms.e.type", extract, "transforms.e.field", "after", "transforms.e.replace.null.with.default", "false"}, "transforms.e.type", "type-preserving schema"},
		"sink":            {s3Env, []string{"transforms.e.type", extract, "transforms.e.field", "after", "transforms.e.replace.null.with.default", "false"}, "transforms.e.type", "raw bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			out, ds := run(t, tt.env, with("e", tt.kvs)...)
			e := entry(ds, tt.key)
			if len(out.Processors) != 0 || e.Status != kcmigrate.StatusUnsupported || !e.Blocking || !strings.Contains(e.Reason, tt.mention) {
				t.Fatalf("%s: %+v, want a blocking refusal mentioning %q", tt.key, e, tt.mention)
			}
		})
	}

	// A second unwrap point, and an ExtractField of after after the unwrap.
	_, ds = run(t, debeziumEnv, chainWith("u,e", unwrapKVs(), ef("e"))...)
	is.Equal(got(entry(ds, "transforms.e.field")), refused)
	_, ds = run(t, debeziumEnv, chainWith("e,u", ef("e"), unwrapKVs())...)
	is.Equal(got(entry(ds, "transforms.u.type")), refused)
}

// TestFlatten_RefusedEverywhere: Flatten is not translated on any class
// (drift check A1); the refusal names the oracle finding.
func TestFlatten_RefusedEverywhere(t *testing.T) {
	for name, env := range map[string]smt.Env{"debezium": debeziumEnv, "sink": s3Env} {
		for _, class := range []string{kc + "Flatten$Value", kc + "Flatten$Key", kc + "Flatten"} {
			out, ds := run(t, env, chainWith("u,f", unwrapKVs(), []string{"transforms.f.type", class})...)
			e := entry(ds, "transforms.f.type")
			if len(out.Processors) != 0 || e.Status != kcmigrate.StatusUnsupported || !e.Blocking || !strings.Contains(e.Reason, "schema default in place of a NULL") {
				t.Errorf("%s %s: %+v", name, class, e)
			}
		}
	}
}
