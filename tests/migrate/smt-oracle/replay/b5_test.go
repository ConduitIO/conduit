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

// The B5 half of the translator gate (design B5): the chains of InsertField,
// ValueToKey and HoistField in debeziumRuns diff clean over Kafka Connect's
// output in TestTranslators_DebeziumChains. What Kafka Connect's value cannot
// show (the before-image, decisions 12 and 17) is checked here, and each
// processor of the three translations is shown necessary: the chain without it
// must differ from Kafka Connect, so the diff is known to be able to fail.

import (
	"reflect"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
)

// b5Chain migrates a Debezium run and returns its steps and topic.
func b5Chain(t *testing.T, suite, run string) ([]Step, string) {
	t.Helper()
	_, ir := debeziumRun(t, suite, run)
	res, pipe := migrateChain(t, debeziumBase, ir)
	if !chainTranslated(t, res) {
		t.Fatalf("%s/%s was refused:\n%s", suite, run, refusalReasons(res))
	}
	return chainOf(t, pipe, 0)
}

// without returns steps minus the ones drop reports true for, and fails if it
// drops none: a control that removes nothing proves nothing.
func without(t *testing.T, steps []Step, drop func(Step) bool) []Step {
	t.Helper()
	var out []Step
	for _, s := range steps {
		if !drop(s) {
			out = append(out, s)
		}
	}
	if len(out) == len(steps) {
		t.Fatal("the control removed no processor")
	}
	return out
}

// TestB5_ProcessorsAreNecessary: each processor of a B5 translation matters to
// the diff against Kafka Connect.
func TestB5_ProcessorsAreNecessary(t *testing.T) {
	recs, err := Records()
	if err != nil {
		t.Fatal(err)
	}
	controls := []struct {
		name, suite, run string
		drop             func(Step) bool
		want             string // a fragment of a reported difference
	}{
		{
			name: "InsertField onto an existing field without the duplicate error", suite: "pg-reshape", run: "insert-static-onto-existing",
			drop: func(s Step) bool { return s.Plugin == "builtin:error" },
			want: "error",
		},
		{
			name: "InsertField without the After copy", suite: "pg-reshape", run: "insert-static-new",
			drop: func(s Step) bool {
				return s.Plugin == "builtin:field.set" && strings.HasPrefix(s.Settings["field"], ".Payload.After.")
			},
			want: "value.src: only in Kafka Connect",
		},
		{
			name: "InsertField topic without its field.set", suite: "pg-reshape", run: "insert-topic",
			drop: func(s Step) bool { return s.Plugin == "builtin:field.set" },
			want: "value.t: only in Kafka Connect",
		},
		{
			name: "HoistField without the hoist", suite: "pg-reshape", run: "hoist",
			drop: func(s Step) bool { return s.Plugin == "builtin:field.hoist" },
			want: "only in Kafka Connect",
		},
		{
			name: "ValueToKey without emptying the old key", suite: "pg-reshape", run: "value-to-key",
			drop: func(s Step) bool { return s.Plugin == "builtin:field.exclude" && s.Settings["fields"] == ".Key" },
			want: "key.id: only in Conduit",
		},
		{
			name: "ValueToKey without the key fields", suite: "pg-reshape", run: "value-to-key",
			drop: func(s Step) bool { return s.Plugin == "builtin:field.set" },
			want: "key",
		},
		{
			name: "ValueToKey without the null-value error", suite: "pg-reshape", run: "value-to-key",
			drop: func(s Step) bool { return s.Plugin == "builtin:error" },
			want: "error",
		},
	}
	for _, c := range controls {
		t.Run(c.name, func(t *testing.T) {
			steps, topic := b5Chain(t, c.suite, c.run)
			diffs, _ := diffDebezium(t, c.suite, c.run, replayDebeziumChain(t, without(t, steps, c.drop), topic, recs), recs)
			for _, d := range diffs {
				if strings.Contains(d, c.want) {
					return
				}
			}
			t.Fatalf("without it the replay reports no difference containing %q: %v", c.want, diffs)
		})
	}
}

// TestB5_BeforeImages: Kafka Connect's value has no before-image, so Compare
// cannot see it. HoistField wraps the before-image as it wraps the after-image
// and InsertField adds the field to it; both leave a nil before-image nil
// (decision 17), and InsertField never overwrites a column the image already has.
func TestB5_BeforeImages(t *testing.T) {
	recs, err := Records()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		run   string
		check func(in, out opencdc.StructuredData) string
	}{
		{"hoist", func(in, out opencdc.StructuredData) string {
			if len(out) != 1 || !reflect.DeepEqual(out["row"], map[string]any(in)) {
				return "the before-image is not {row: <old image>}"
			}
			return ""
		}},
		{"insert-static-new", func(in, out opencdc.StructuredData) string {
			if out["src"] != "pg" || len(out) != len(in)+1 {
				return "the before-image has no src=pg field added"
			}
			return ""
		}},
		{"insert-topic", func(in, out opencdc.StructuredData) string {
			if _, ok := out["t"].(string); !ok || len(out) != len(in)+1 {
				return "the before-image has no t field added"
			}
			return ""
		}},
		{"insert-static-onto-defaulted-existing", func(in, out opencdc.StructuredData) string {
			// The table of an update has the column, so After fails first; a
			// delete passes the null value through and its before-image,
			// which has the column, is left as it was.
			if !reflect.DeepEqual(out, in) {
				return "the before-image of a delete was overwritten"
			}
			return ""
		}},
	} {
		t.Run(c.run, func(t *testing.T) {
			steps, topic := b5Chain(t, "pg-reshape", c.run)
			rc := replayDebeziumChain(t, steps, topic, recs)
			checked := 0
			for i, o := range rc.outs {
				if o.Err != nil || o.Filtered {
					continue
				}
				in, out := recs[i], o.Decoded
				if in.Payload.Before == nil {
					if out.Payload.Before != nil {
						t.Errorf("record %d (%s) had no before-image and the chain gave it one: %#v", i, in.Operation, out.Payload.Before)
					}
					continue
				}
				inB, ok := decodedStruct(t, rc, in.Payload.Before, in.Metadata)
				outB, outOK := out.Payload.Before.(opencdc.StructuredData)
				if !ok || !outOK {
					t.Errorf("record %d (%s): the before-image is %T after the chain", i, in.Operation, out.Payload.Before)
					continue
				}
				if msg := c.check(inB, outB); msg != "" {
					t.Errorf("record %d (%s): %s: %v", i, in.Operation, msg, outB)
				}
				checked++
			}
			if checked == 0 {
				t.Error("no before-image of the capture reached the chain; the check covers nothing")
			}
		})
	}
}

// TestB5_NoBeforeCopyLeavesTheImage is the negative control of
// TestB5_BeforeImages: without its before-image processors the chain leaves the
// old image as it was.
func TestB5_NoBeforeCopyLeavesTheImage(t *testing.T) {
	recs, err := Records()
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := b5Chain(t, "pg-reshape", "hoist")
	steps = without(t, steps, func(s Step) bool { return s.Settings["field"] == ".Payload.Before" })
	outs, err := newReplayer(t).Run(t.Context(), steps, recs)
	if err != nil {
		t.Fatal(err)
	}
	for i, o := range outs {
		if recs[i].Payload.Before != nil && o.Err == nil {
			if sd, ok := o.Decoded.Payload.Before.(opencdc.StructuredData); ok {
				if _, wrapped := sd["row"]; !wrapped {
					return
				}
			}
		}
	}
	t.Fatal("a hoist without its before-image processor still wrapped every before-image")
}
