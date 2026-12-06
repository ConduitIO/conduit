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

var b5Pool = []string{"a", "b", "c", "d", "e", "f"}

// b5Chain draws an unwrap followed by a HoistField, an InsertField (static
// or topic) or a ValueToKey with valid options, and the kind it drew.
func b5Chain(t *rapid.T) (kvs []string, kind, field string) {
	field = rapid.SampledFrom(b5Pool).Draw(t, "field")
	switch kind = rapid.SampledFrom([]string{"hoist", "static", "topic", "tokey"}).Draw(t, "kind"); kind {
	case "hoist":
		kvs = []string{"transforms.x.type", hoistClass, "transforms.x.field", field}
	case "static":
		kvs = []string{
			"transforms.x.type", insertClass, "transforms.x.static.field", field + rapid.SampledFrom([]string{"", "?", "!"}).Draw(t, "suffix"),
			"transforms.x.static.value", rapid.StringMatching(`[!-~]([ -~]{0,6}[!-~])?`).Draw(t, "value"), "transforms.x.replace.null.with.default", "false",
		}
	case "topic":
		kvs = []string{"transforms.x.type", insertClass, "transforms.x.topic.field", field, "transforms.x.replace.null.with.default", "false"}
	default:
		kvs = []string{
			"transforms.x.type", toKeyClass, "transforms.x.fields", strings.Join(rapid.SliceOfNDistinct(rapid.SampledFrom(b5Pool), 1, 3, rapid.ID).Draw(t, "fields"), ","),
			"transforms.x.replace.null.with.default", "false",
		}
	}
	return with("u,x", unwrapKVs(), kvs), kind, field
}

// TestB5_NullAndMissingProperties holds, over generated chains and records
// (nil, raw, empty and structured sides, fields present with a value or a
// null), what the design's null table says of the emitted conditions (the
// replay package runs the same processors for their effect):
//   - every condition evaluates, on every shape, without an error;
//   - a nil before-image is touched by no processor that names it
//     (decisions 12 and 17), and a raw or nil one is never written to;
//   - HoistField's After copy runs on every record, a nil one included (Kafka
//     Connect wraps a null), InsertField's skips a nil after-image;
//   - the InsertField duplicate error fires exactly where the after-image is
//     structured and has the field, null or not;
//   - ValueToKey's error fires exactly where the after-image is nil.
func TestB5_NullAndMissingProperties(t *testing.T) { //nolint:gocyclo // one check per row of the design's null table
	rapid.Check(t, func(rt *rapid.T) {
		kvs, kind, field := b5Chain(rt)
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
		rec := opencdc.Record{
			Operation: opencdc.OperationUpdate, Metadata: opencdc.Metadata{},
			Payload: opencdc.Change{Before: genData(rt, "before", b5Pool), After: genData(rt, "after", b5Pool)},
		}
		rec.Metadata.SetCollection("orders")
		after, afterStruct := rec.Payload.After.(opencdc.StructuredData)
		before, beforeStruct := rec.Payload.Before.(opencdc.StructuredData)
		for _, p := range out.Processors {
			ran := conditionHolds(rt, strings.TrimSpace(p.Condition), rec)
			if strings.TrimSpace(p.Condition) == "" {
				ran = true
			}
			target := p.Settings["field"] + p.Settings["fields"]
			if ran && strings.Contains(target, ".Payload.Before") {
				if rec.Payload.Before == nil {
					rt.Fatalf("%s runs on a record with no before-image\n%v", p.ID, kvs)
				}
				if p.Plugin == "field.set" && !beforeStruct {
					rt.Fatalf("%s writes into a before-image that is not structured: %T\n%v", p.ID, rec.Payload.Before, kvs)
				}
				if p.Plugin == "field.set" {
					if _, has := before[field]; has {
						rt.Fatalf("%s overwrites a column of the before-image\n%v", p.ID, kvs)
					}
				}
			}
			switch {
			case kind == "hoist" && p.Settings["field"] == ".Payload.After" && !ran:
				rt.Fatalf("the hoist of the after-image skips a record (a nil one is wrapped)\n%v", kvs)
			case (kind == "static" || kind == "topic") && ran && p.Plugin == "field.set" && p.Settings["field"] == ".Payload.After."+field && rec.Payload.After == nil:
				rt.Fatalf("the insert runs on a nil after-image\n%v", kvs)
			case (kind == "static" || kind == "topic") && p.Plugin == "error" && strings.Contains(p.Settings["message"], "InsertField"):
				_, has := after[field]
				if want := afterStruct && has; ran != want {
					rt.Fatalf("duplicate error fired=%v, want %v on after %T %v\n%v", ran, want, rec.Payload.After, rec.Payload.After, kvs)
				}
			case kind == "tokey" && p.Plugin == "error":
				if want := rec.Payload.After == nil; ran != want {
					rt.Fatalf("null-value error fired=%v, want %v on after %T\n%v", ran, want, rec.Payload.After, kvs)
				}
			}
		}
	})
}

// TestB5_RefusalsAreComplete: a chain with one bad option on a B5 SMT is
// refused as a whole, writes no processor, and every key of the SMT gets an
// entry with a code, a reason and a fix.
func TestB5_RefusalsAreComplete(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		bad := rapid.SampledFrom([][]string{
			{"transforms.x.type", hoistClass, "transforms.x.field", "a.b"},
			{"transforms.x.type", hoistClass, "transforms.x.field", "a", "transforms.x.other", "1"},
			{"transforms.x.type", insertClass, "transforms.x.static.field", "a", "transforms.x.static.value", "v"}, // null default unset
			{"transforms.x.type", insertClass, "transforms.x.partition.field", "p", "transforms.x.replace.null.with.default", "false"},
			{"transforms.x.type", insertClass, "transforms.x.topic.field", "t", "transforms.x.static.field", "a", "transforms.x.static.value", "v", "transforms.x.replace.null.with.default", "false"},
			{"transforms.x.type", toKeyClass, "transforms.x.fields", "a,a", "transforms.x.replace.null.with.default", "false"},
			{"transforms.x.type", toKeyClass, "transforms.x.fields", "a", "transforms.x.replace.null.with.default", "true"},
			{"transforms.x.type", hoistKeyCls, "transforms.x.field", "a"},
			{"transforms.x.type", insertKeyCls, "transforms.x.static.field", "a", "transforms.x.static.value", "v", "transforms.x.replace.null.with.default", "false"},
		}).Draw(rt, "bad")
		kvs := with("u,x", unwrapKVs(), bad)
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
			if strings.HasPrefix(d.KV.Key, "transforms") {
				if d.Entry.Status == "" || d.Entry.Reason == "" && d.Entry.Blocking {
					rt.Fatalf("%s: %+v", d.KV.Key, d.Entry)
				}
				if d.Entry.Blocking {
					blocking++
					if d.Entry.Status != kcmigrate.StatusUnsupported || d.Entry.Fix == "" || d.Entry.Code == "" {
						rt.Fatalf("%s: %+v", d.KV.Key, d.Entry)
					}
				}
			}
		}
		if blocking == 0 {
			rt.Fatalf("nothing blocks for %v", kvs)
		}
	})
}
