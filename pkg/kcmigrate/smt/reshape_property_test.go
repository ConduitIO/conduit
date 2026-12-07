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
	"pgregory.net/rapid"
)

// reshapeChain draws an ExtractNewRecordState or ExtractField of after,
// followed by a ReplaceField with a random exclude and renames that are
// individually valid (distinct names, no name both a source and a target, no
// excluded name renamed), as key/value pairs.
func reshapeChain(t *rapid.T) (kvs []string, renames [][2]string) {
	pool := []string{"a", "b", "c", "d", "e", "f"}
	perm := rapid.Permutation(pool).Draw(t, "names")
	nEx := rapid.IntRange(0, 3).Draw(t, "excludes")
	nRen := rapid.IntRange(0, 2).Draw(t, "renames")
	if nEx+2*nRen > len(pool) {
		nEx = len(pool) - 2*nRen
	}
	exclude := perm[:nEx]
	rest := perm[nEx:]
	for i := 0; i < nRen; i++ {
		renames = append(renames, [2]string{rest[2*i], rest[2*i+1]})
	}
	if rapid.Bool().Draw(t, "extractField") {
		kvs = []string{"transforms.u.type", kc + "ExtractField$Value", "transforms.u.field", "after", "transforms.u.replace.null.with.default", "false"}
	} else {
		kvs = unwrapKVs()
	}
	kvs = append(kvs, "transforms.r.type", replace, "transforms.r.replace.null.with.default", "false")
	if len(exclude) > 0 {
		kvs = append(kvs, "transforms.r.exclude", strings.Join(exclude, ","))
	}
	if len(renames) > 0 {
		var m []string
		for _, r := range renames {
			m = append(m, r[0]+":"+r[1])
		}
		kvs = append(kvs, "transforms.r.renames", strings.Join(m, ","))
	}
	return with("u,r", kvs), renames
}

// genData draws the shapes a side can hold: nil, raw bytes, an empty
// structured value, and structured data with any of the pool's fields,
// present with a value or with a null.
func genData(t *rapid.T, label string, pool []string) opencdc.Data {
	switch rapid.IntRange(0, 3).Draw(t, label+"Kind") {
	case 0:
		return nil
	case 1:
		return opencdc.RawData(rapid.SliceOf(rapid.Byte()).Draw(t, label+"Raw"))
	case 2:
		return opencdc.StructuredData{}
	}
	m := opencdc.StructuredData{}
	for _, f := range pool {
		switch rapid.IntRange(0, 2).Draw(t, label+f) {
		case 1:
			m[f] = rapid.Int().Draw(t, label+f+"v")
		case 2:
			m[f] = nil
		}
	}
	return m
}

// TestReplaceField_NullAndMissingProperties holds, over generated chains and
// records, what the design's null table says of the emitted conditions
// (tests/migrate/smt-oracle replays the same processors for their effect):
//   - every condition evaluates, on nil, raw, empty and structured sides,
//     without an error;
//   - a record without a before-image (nil) is touched by no processor that
//     names .Payload.Before (decision 17): a nil before stays nil;
//   - a record whose after-image is nil (a delete) is touched by no
//     processor that names .Payload.After, and the rename guards fail no
//     record Kafka Connect passes;
//   - a rename guard is true exactly when the image is structured and has
//     the field, whatever its value, and the error guard is true exactly when
//     the after-image is structured and has the rename target.
func TestReplaceField_NullAndMissingProperties(t *testing.T) { //nolint:gocyclo // one check per row of the design's null table
	rapid.Check(t, func(rt *rapid.T) {
		kvs, renames := reshapeChain(rt)
		ds := decisions(t, kvs...)
		out, err := smt.Apply(data(t), smt.Builtin(), debeziumEnv, ds)
		if err != nil {
			rt.Fatal(err)
		}
		for _, d := range ds {
			if d.Entry.Blocking {
				rt.Fatalf("a valid chain was refused: %s %+v\n%v", d.KV.Key, d.Entry, kvs)
			}
		}
		pool := []string{"a", "b", "c", "d", "e", "f"}
		rec := opencdc.Record{
			Operation: opencdc.OperationUpdate, Metadata: opencdc.Metadata{},
			Payload: opencdc.Change{Before: genData(rt, "before", pool), After: genData(rt, "after", pool)},
		}
		for _, p := range out.Processors {
			cond := strings.TrimSpace(p.Condition)
			if cond == "" {
				if p.Plugin != "field.exclude" || !strings.Contains(p.Settings["fields"], "schema.") {
					rt.Fatalf("processor %s has no condition\n%v", p.ID, kvs)
				}
				continue
			}
			ran := conditionHolds(rt, cond, rec)
			touchesBefore := strings.Contains(p.Settings["fields"]+p.Settings["mapping"], ".Payload.Before")
			touchesAfter := strings.Contains(p.Settings["fields"]+p.Settings["mapping"], ".Payload.After")
			if ran && touchesBefore && rec.Payload.Before == nil {
				rt.Fatalf("%s runs on a record with no before-image\n%v", p.ID, kvs)
			}
			if ran && touchesAfter && rec.Payload.After == nil {
				rt.Fatalf("%s runs on a record with a nil after-image\n%v", p.ID, kvs)
			}
			if ran && p.Plugin == "field.rename" {
				img := rec.Payload.After
				if touchesBefore {
					img = rec.Payload.Before
				}
				sd, isStruct := img.(opencdc.StructuredData)
				if !isStruct {
					rt.Fatalf("%s renames on a side that is not structured: %T\n%v", p.ID, img, kvs)
				}
				from, _, _ := strings.Cut(p.Settings["mapping"][strings.LastIndex(p.Settings["mapping"], ".")+1:], ":")
				if _, has := sd[from]; !has {
					rt.Fatalf("%s renames %s which the image does not have\n%v", p.ID, from, kvs)
				}
			}
		}
		// The error guard fires exactly where the after-image has a target.
		after, isStruct := rec.Payload.After.(opencdc.StructuredData)
		for _, r := range renames {
			_, has := after[r[1]]
			want := isStruct && has
			fired := false
			for _, p := range out.Processors {
				if p.Plugin == "error" && strings.Contains(p.Settings["message"], "target "+r[1]+" ") {
					fired = fired || conditionHolds(rt, p.Condition, rec)
				}
			}
			if fired != want {
				rt.Fatalf("error guard for target %s fired=%v, want %v on after %T %v\n%v", r[1], fired, want, rec.Payload.After, rec.Payload.After, kvs)
			}
		}
	})
}

func conditionHolds(rt *rapid.T, cond string, r opencdc.Record) bool {
	rt.Helper()
	v, err := tryEval(cond, r)
	if err != nil {
		rt.Fatalf("condition %q fails on %T/%T: %v", cond, r.Payload.Before, r.Payload.After, err)
	}
	return v == "true"
}

// TestReplaceField_RefusalsAreComplete: for chains drawn from
// the refusing options, Apply refuses the chain as a whole, writes no
// processor, and gives every key of the SMT an entry.
func TestReplaceField_RefusalsAreComplete(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		bad := rapid.SampledFrom([]struct{ k, v string }{
			{"include", "a"}, {"renames", "a:b,b:a"}, {"renames", "a:a"}, {"renames", "x"}, {"exclude", "a.b"}, {"blacklist", "a"},
		}).Draw(rt, "bad")
		kvs := with("u,r", unwrapKVs(), replaceKVs("r", "transforms.r.exclude", "c", "transforms.r."+bad.k, bad.v))
		ds := decisions(t, kvs...)
		out, err := smt.Apply(data(t), smt.Builtin(), debeziumEnv, ds)
		if err != nil {
			rt.Fatal(err)
		}
		if len(out.Processors) != 0 || out.TopicChanged {
			rt.Fatalf("a refused chain wrote %d processors", len(out.Processors))
		}
		blocking := 0
		for _, d := range ds {
			if strings.HasPrefix(d.KV.Key, "transforms") && d.Entry.Blocking {
				blocking++
				if d.Entry.Status != kcmigrate.StatusUnsupported || d.Entry.Reason == "" || d.Entry.Fix == "" {
					rt.Fatalf("%s: %+v", d.KV.Key, d.Entry)
				}
			}
		}
		if blocking == 0 {
			rt.Fatalf("nothing blocks for %v", kvs)
		}
	})
}
