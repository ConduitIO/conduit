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

import (
	"context"
	"reflect"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"pgregory.net/rapid"
)

// b5Steps migrates the named run and returns the processors it emitted.
func b5Steps(t *testing.T, suite, run string) []Step {
	steps, _ := b5Chain(t, suite, run)
	return steps
}

// genSide draws a record side: nil, an empty structured value, or structured
// data with any of a, b, name, id present with a value or a null.
func genSide(rt *rapid.T, label string, withNil bool) opencdc.Data {
	if withNil && rapid.Bool().Draw(rt, label+"Nil") {
		return nil
	}
	m := opencdc.StructuredData{}
	for _, f := range []string{"id", "name", "note", "src", "t"} {
		switch rapid.IntRange(0, 2).Draw(rt, label+f) {
		case 1:
			m[f] = rapid.IntRange(0, 9).Draw(rt, label+f+"v")
		case 2:
			m[f] = nil
		}
	}
	return m
}

func cloneMap(d opencdc.Data) map[string]any {
	sd, ok := d.(opencdc.StructuredData)
	if !ok {
		return nil
	}
	out := map[string]any{}
	for k, v := range sd {
		out[k] = v
	}
	return out
}

// TestB5_ProcessorProperties runs the processors the three translations emit
// over generated records, with the real engine path (condition, deep copy,
// schema middleware), and checks the null table of the design for each:
//   - HoistField wraps every value, a nil after-image included, leaves a nil
//     before-image nil, and fails nothing;
//   - InsertField fails exactly the records whose after-image has the field
//     (null or not), passes a nil after-image through, adds the field to the
//     others, never gives an insert a before-image and never overwrites a
//     column of the before-image;
//   - ValueToKey fails a nil after-image and a record that lacks a listed
//     field, and otherwise the key is exactly the listed fields, nulls
//     included, with the after-image unchanged.
func TestB5_ProcessorProperties(t *testing.T) { //nolint:gocyclo // one block per translation
	hoist := b5Steps(t, "pg-reshape", "hoist")
	insert := b5Steps(t, "pg-reshape", "insert-static-onto-existing") // static.field=name
	toKey := b5Steps(t, "pg-reshape", "value-to-key-two-fields")      // fields=id,name
	r, err := New(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	rapid.Check(t, func(rt *rapid.T) {
		rec := opencdc.Record{
			Operation: opencdc.OperationUpdate, Metadata: opencdc.Metadata{},
			Key:     opencdc.StructuredData{"id": 1},
			Payload: opencdc.Change{Before: genSide(rt, "before", true), After: genSide(rt, "after", true)},
		}
		rec.Metadata.SetCollection("items")
		run := func(steps []Step) Outcome {
			outs, err := r.Run(context.Background(), steps, []opencdc.Record{rec.Clone()})
			if err != nil {
				rt.Fatal(err)
			}
			return outs[0]
		}
		after, afterStruct := rec.Payload.After.(opencdc.StructuredData)

		// HoistField.
		o := run(hoist)
		if o.Err != nil || o.Filtered {
			rt.Fatalf("hoist failed or dropped a record: %v", o.Err)
		}
		var wantAfter any
		if afterStruct {
			wantAfter = map[string]any(after)
		}
		got, _ := o.Decoded.Payload.After.(opencdc.StructuredData)
		if len(got) != 1 || !reflect.DeepEqual(got["row"], wantAfter) {
			rt.Fatalf("hoisted after-image %v, want {row: %v}", o.Decoded.Payload.After, wantAfter)
		}
		if rec.Payload.Before == nil && o.Decoded.Payload.Before != nil {
			rt.Fatalf("a nil before-image became %v", o.Decoded.Payload.Before)
		}
		if rec.Payload.Before != nil {
			if b, _ := o.Decoded.Payload.Before.(opencdc.StructuredData); len(b) != 1 || !reflect.DeepEqual(b["row"], cloneMap(rec.Payload.Before)) {
				rt.Fatalf("hoisted before-image %v", o.Decoded.Payload.Before)
			}
		}

		// InsertField (static.field=name).
		o = run(insert)
		_, has := after["name"]
		switch {
		case afterStruct && has:
			if o.Err == nil {
				rt.Fatalf("a record with the field was not failed: %v", o.Decoded.Payload.After)
			}
		case o.Err != nil:
			rt.Fatalf("insert failed %v: %v", rec.Payload.After, o.Err)
		case rec.Payload.After == nil:
			if o.Decoded.Payload.After != nil {
				rt.Fatalf("a nil after-image became %v", o.Decoded.Payload.After)
			}
		default:
			if got, _ := o.Decoded.Payload.After.(opencdc.StructuredData); got["name"] != "overwritten" || len(got) != len(after)+1 {
				rt.Fatalf("inserted after-image %v from %v", o.Decoded.Payload.After, after)
			}
		}
		if o.Err == nil {
			if rec.Payload.Before == nil && o.Decoded.Payload.Before != nil {
				rt.Fatalf("a nil before-image became %v", o.Decoded.Payload.Before)
			}
			if b, ok := rec.Payload.Before.(opencdc.StructuredData); ok {
				outB, _ := o.Decoded.Payload.Before.(opencdc.StructuredData)
				if _, has := b["name"]; has && !reflect.DeepEqual(outB, b) {
					rt.Fatalf("a before-image with the column was changed: %v -> %v", b, outB)
				}
			}
		}

		// ValueToKey (fields=id,name).
		o = run(toKey)
		_, hasID := after["id"]
		_, hasName := after["name"]
		switch {
		case rec.Payload.After == nil || !hasID || !hasName:
			if o.Err == nil {
				rt.Fatalf("ValueToKey passed after-image %v", rec.Payload.After)
			}
		case o.Err != nil:
			rt.Fatalf("ValueToKey failed %v: %v", after, o.Err)
		default:
			key, _ := o.Decoded.Key.(opencdc.StructuredData)
			if want := (opencdc.StructuredData{"id": after["id"], "name": after["name"]}); !reflect.DeepEqual(key, want) {
				rt.Fatalf("key %v, want %v", o.Decoded.Key, want)
			}
			if !reflect.DeepEqual(cloneMap(o.Decoded.Payload.After), cloneMap(rec.Payload.After)) {
				rt.Fatalf("the after-image changed: %v -> %v", rec.Payload.After, o.Decoded.Payload.After)
			}
		}
	})
}
