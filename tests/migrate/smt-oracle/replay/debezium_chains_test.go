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

package replay

// The Debezium Postgres source half of the translator gate (design B4b,
// decision 21): every chain in debeziumRuns is migrated, its emitted
// processors are replayed over every change the Conduit Postgres source
// captured, and each result is diffed against what Kafka Connect 4.2.0 and
// Debezium 3.7.0.Final produced for the same change. The committed goldens
// are replayed, not re-captured (provenance.json; re-capture is
// ConduitIO/conduit#3556).

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	smtoracle "github.com/conduitio/conduit/tests/migrate/smt-oracle"
)

// debeziumErrors pairs the Kafka Connect failures of a Debezium chain with
// the Conduit error the translation fails the record with.
var debeziumErrors = []ErrorMatch{
	// ValueToKey: a record that lacks a listed field (field.set from), and a
	// null value (the error processor on a nil after-image). They come first:
	// the entries below match a DataException on its class alone.
	{KCClass: "DataException", KCMessage: "Field does not exist", Conduit: "does not exist in this record"},
	{KCClass: "DataException", KCMessage: "Only Struct objects supported", Conduit: "the value is null"},
	// ReplaceField and InsertField onto an existing field: a duplicate field,
	// or the reverse lookup of the target finding no source.
	{KCClass: "DataException", Conduit: "is already a field of the record"},
	{KCClass: "SchemaBuilderException", KCMessage: "field name duplication", Conduit: "is already a field of the record"},
}

// debeziumRun returns the run of a suite by name.
func debeziumRun(t *testing.T, suite, name string) (*smtoracle.Cases, smtoracle.InputRun) {
	t.Helper()
	cases, err := smtoracle.LoadCases(suite)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range cases.Runs {
		if r.Run == name {
			return cases, r
		}
	}
	t.Fatalf("suite %s has no run %s", suite, name)
	return nil, smtoracle.InputRun{}
}

// replayedChain is what one Debezium chain did to every captured record.
type replayedChain struct {
	steps []Step
	topic string
	outs  []Outcome
}

func replayDebeziumChain(t *testing.T, steps []Step, topic string, recs []opencdc.Record) replayedChain {
	t.Helper()
	outs, err := newReplayer(t).Run(context.Background(), steps, recs)
	if err != nil {
		t.Fatal(err)
	}
	return replayedChain{steps: steps, topic: topic, outs: outs}
}

// diffDebezium compares every change of the captured workload with Kafka
// Connect's output for it, and returns the differences. It also checks the
// tombstone that follows each delete against what the translation says about
// it. Conduit emits none, so there is no record to compare: ExtractNewRecordState
// drops Debezium's own tombstone (drop.tombstones is its default in 3.7) and
// every other chain of debeziumRuns passes it through, which is the
// kc.output_shape_differs note's subject, not a translation.
func diffDebezium(t *testing.T, suiteName, run string, rc replayedChain, recs []opencdc.Record) (diffs []string, compared int) {
	t.Helper()
	_, ir := debeziumRun(t, suiteName, run)
	keptTombstone := true
	for _, tr := range ir.Chain {
		if strings.HasSuffix(tr.Type, "ExtractNewRecordState") {
			keptTombstone = false
		}
	}
	suite, err := smtoracle.Load(suiteName)
	if err != nil {
		t.Fatal(err)
	}
	pairs, err := smtoracle.Pairs()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pairs {
		kc := kcView(t, suite, run, p.Debezium)
		cd, err := FromConduit(rc.outs[p.Conduit], Mapping{Topic: evalTopic(t, rc.topic, recs[p.Conduit])})
		if err != nil {
			t.Fatal(err)
		}
		opts := PostgresOptions(p.Table)
		opts.Wrapper = hoistedUnder(ir)
		opts.ErrorMatch = debeziumErrors
		ds, err := Compare(kc, cd, opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range ds {
			diffs = append(diffs, p.Debezium+" "+p.Op+": "+d)
		}
		compared++
		if p.Tombstone != "" {
			for _, d := range CompareTombstone(kcView(t, suite, run, p.Tombstone), keptTombstone) {
				diffs = append(diffs, p.Tombstone+": "+d)
			}
		}
	}
	return diffs, compared
}

// TestTranslators_DebeziumChains is the gate for the Debezium source chains:
// each chain of debeziumRuns translates, and its replay diffs clean over
// every captured change, topic and value, including the deletes (a null
// value) and the changes of tables that lack the columns a transform names.
func TestTranslators_DebeziumChains(t *testing.T) {
	recs, err := Records()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for suite, runs := range debeziumRuns {
		for run := range runs {
			names = append(names, suite+"/"+run)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		suiteName, runName, _ := strings.Cut(name, "/")
		t.Run(name, func(t *testing.T) {
			_, run := debeziumRun(t, suiteName, runName)
			res, pipe := migrateChain(t, debeziumBase, run)
			if !chainTranslated(t, res) {
				t.Fatalf("expected the chain to translate, it was refused:\n%s", refusalReasons(res))
			}
			steps, topic := chainOf(t, pipe, 0)
			rc := replayDebeziumChain(t, steps, topic, recs)
			diffs, compared := diffDebezium(t, suiteName, runName, rc, recs)
			if compared < 20 {
				t.Fatalf("only %d changes were compared", compared)
			}
			for _, d := range diffs {
				t.Error(d)
			}
			problems, seen := imageProblems(t, run, rc, recs)
			for _, p := range problems {
				t.Error(p)
			}
			if (len(excluded(run)) > 0 || len(renamed(run)) > 0) && seen == 0 {
				t.Error("no before-image of the capture has a field the chain reshapes; the image check covers nothing")
			}
		})
	}
}

// hoistedUnder returns the field a run's last HoistField$Value wraps the row
// in, or "" (Options.Wrapper).
func hoistedUnder(run smtoracle.InputRun) (name string) {
	for _, tr := range run.Chain {
		if strings.HasPrefix(tr.Type, "HoistField$Value") {
			name = tr.Config["field"]
		}
	}
	return name
}

// excluded returns the fields a run's ReplaceField excludes, and renamed its
// mappings.
func excluded(run smtoracle.InputRun) (fields []string) {
	for _, tr := range run.Chain {
		if strings.HasPrefix(tr.Type, "ReplaceField") && tr.Config["exclude"] != "" {
			fields = append(fields, strings.Split(tr.Config["exclude"], ",")...)
		}
	}
	return fields
}

func renamed(run smtoracle.InputRun) (m [][2]string) {
	for _, tr := range run.Chain {
		if strings.HasPrefix(tr.Type, "ReplaceField") && tr.Config["renames"] != "" {
			for _, pair := range strings.Split(tr.Config["renames"], ",") {
				a, b, _ := strings.Cut(pair, ":")
				m = append(m, [2]string{a, b})
			}
		}
	}
	return m
}

// assertImages checks what Compare cannot, because Kafka Connect's value has
// no before-image (decisions 12 and 17): an image the chain was meant to
// reshape is reshaped the same way, and a record that had no before-image
// still has none (a nil before is "no image", not an empty row). It returns
// the problems it found and the number of before-images it saw reshaped.
func imageProblems(t *testing.T, run smtoracle.InputRun, rc replayedChain, recs []opencdc.Record) (problems []string, seen int) {
	t.Helper()
	errorf := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	for i, o := range rc.outs {
		if o.Err != nil || o.Filtered {
			continue
		}
		in, out := recs[i], o.Decoded
		if in.Payload.Before == nil && out.Payload.Before != nil {
			errorf("record %d (%s) had no before-image and the chain gave it one: %#v", i, in.Operation, out.Payload.Before)
		}
		inBefore, inOK := decodedStruct(t, rc, in.Payload.Before, in.Metadata)
		outBefore, outOK := out.Payload.Before.(opencdc.StructuredData)
		if !inOK {
			continue
		}
		if !outOK {
			errorf("record %d (%s): the before-image is %T after the chain", i, in.Operation, out.Payload.Before)
			continue
		}
		for _, f := range excluded(run) {
			if _, was := inBefore[f]; was {
				seen++
				if _, still := outBefore[f]; still {
					errorf("record %d (%s): the before-image still has the excluded field %s", i, in.Operation, f)
				}
			}
		}
		for _, m := range renamed(run) {
			if v, was := inBefore[m[0]]; was {
				seen++
				if _, still := outBefore[m[0]]; still {
					errorf("record %d (%s): the before-image still has %s", i, in.Operation, m[0])
				}
				if got, ok := outBefore[m[1]]; !ok || !reflect.DeepEqual(got, v) {
					errorf("record %d (%s): the before-image has %s=%v, want %v", i, in.Operation, m[1], got, v)
				}
			}
		}
	}
	return problems, seen
}

// decodedStruct decodes a record image the way the replay does, so the
// field set of the input before-image can be read.
func decodedStruct(t *testing.T, _ replayedChain, d opencdc.Data, md opencdc.Metadata) (opencdc.StructuredData, bool) {
	t.Helper()
	if d == nil {
		return nil, false
	}
	md2 := opencdc.Metadata{}
	for k, v := range md {
		md2[k] = v
	}
	rec := opencdc.Record{Metadata: md2, Payload: opencdc.Change{Before: d}}
	outs, err := newReplayer(t).Run(context.Background(), nil, []opencdc.Record{rec})
	if err != nil {
		t.Fatal(err)
	}
	sd, ok := outs[0].Decoded.Payload.Before.(opencdc.StructuredData)
	return sd, ok
}

// TestTranslators_SameConfigsAreVerified: the pg-sink-default-converter
// chains that translate are the configurations of chains whose diff this
// package runs, so translating them rests on a diff.
func TestTranslators_SameConfigsAreVerified(t *testing.T) {
	for name, of := range sameChainAs {
		suiteName, runName, _ := strings.Cut(name, "/")
		_, a := debeziumRun(t, suiteName, runName)
		_, b := debeziumRun(t, of[0], of[1])
		if !debeziumRuns[of[0]][of[1]] {
			t.Errorf("%s: %s/%s is not a verified chain", name, of[0], of[1])
		}
		if len(a.Chain) != len(b.Chain) {
			t.Errorf("%s: the chain differs from %s/%s", name, of[0], of[1])
			continue
		}
		for i := range a.Chain {
			x, y := a.Chain[i], b.Chain[i]
			if x.Type != y.Type || !reflect.DeepEqual(x.Config, y.Config) || x.Predicate != y.Predicate || x.Negate != y.Negate {
				t.Errorf("%s: link %d differs from %s/%s", name, i, of[0], of[1])
			}
		}
	}
}

// TestTranslators_GuardsNeedTheDecodedRow is the negative control for
// Processor.NeedsDecoded: the Postgres source attaches a schema, so the
// row reaches the chain as encoded bytes and a condition that tests a field
// of it is false until a processor has decoded it and dropped the schema
// keys. Without the schema-key removal before the rename guards, the
// renames are skipped and the replay must report the difference.
func TestTranslators_GuardsNeedTheDecodedRow(t *testing.T) {
	recs, err := Records()
	if err != nil {
		t.Fatal(err)
	}
	_, run := debeziumRun(t, "pg-reshape", "rename-defaulted-column-false")
	_, pipe := migrateChain(t, debeziumBase, run)
	steps, topic := chainOf(t, pipe, 0)
	var without []Step
	for _, st := range steps {
		if !strings.Contains(st.Settings["fields"], "schema.subject") {
			without = append(without, st)
		}
	}
	if len(without) == len(steps) {
		t.Fatal("the chain has no schema-key removal to leave out")
	}
	diffs, _ := diffDebezium(t, "pg-reshape", run.Run, replayDebeziumChain(t, without, topic, recs), recs)
	lost := 0
	for _, d := range diffs {
		if strings.Contains(d, "value.remark: only in Kafka Connect") {
			lost++
		}
	}
	if lost == 0 {
		t.Fatalf("without the schema-key removal the rename guards still saw the row; the control no longer exercises NeedsDecoded: %v", diffs)
	}
}

// TestTranslators_BeforeImageIsReshaped is the negative control for
// assertImages: the exclude chain without its before-image processor leaves
// the field in the before-image of every update and delete, which Compare
// cannot see and the image check must.
func TestTranslators_BeforeImageIsReshaped(t *testing.T) {
	recs, err := Records()
	if err != nil {
		t.Fatal(err)
	}
	_, run := debeziumRun(t, "pg-reshape", "exclude")
	_, pipe := migrateChain(t, debeziumBase, run)
	steps, topic := chainOf(t, pipe, 0)
	var afterOnly []Step
	for _, st := range steps {
		if strings.Contains(st.Settings["fields"], ".Payload.Before.") {
			continue
		}
		afterOnly = append(afterOnly, st)
	}
	if len(afterOnly) == len(steps) {
		t.Fatal("the chain has no before-image processor to leave out")
	}
	rc := replayDebeziumChain(t, afterOnly, topic, recs)
	problems, _ := imageProblems(t, run, rc, recs)
	failed := 0
	for _, o := range rc.outs {
		if o.Err != nil {
			failed++
		}
	}
	if failed == 0 && len(problems) == 0 {
		t.Fatal("an exclude without its before-image copy is neither failed by the SDK nor seen by the image check")
	}
}
