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

package rules

import (
	"testing"
	"testing/fstest"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/matryer/is"
)

const sharedForTransforms = `rulesVersion: 1
scope: shared
upstream: {name: kafka, version: "4.2"}
keys:
  - key: value.converter
    status: unsupported
    blocking: true
    code: kc.key_unsupported
    reason: shared converter
    fix: shared fix
    diff: identity
defaults:
  - key: header.converter
    default: Simple
    note: {code: kc.default_differs, reason: shared header note}
`

const classWithTransforms = `rulesVersion: 1
scope: source
class: com.example.Dual
upstream: {name: example, version: "1"}
emits:
  - {plugin: builtin:postgres, role: source}
  - {plugin: builtin:kafka, role: destination}
keys:
  - key: example.mode
    status: translated
    reason: the mode shape
    emit: {kind: none}
    diff: identity
  - key: value.converter
    status: translated
    reason: the class converter
    emit: {kind: none}
    diff: identity
withTransforms:
  - key: example.mode
    status: unsupported
    blocking: true
    code: kc.target_capability_missing
    reason: the transforms shape
    fix: remove the transforms
    diff: identity
  - key: value.converter
    shared: true
defaults:
  - key: header.converter
    default: Simple
    when: no-transforms
    same: true
  - key: example.x
    default: "1"
    when: transforms
    note: {code: kc.default_differs, reason: only with transforms}
`

func transformsEngine(t *testing.T) *Engine {
	t.Helper()
	e, err := Load(fstest.MapFS{
		"shared.yaml": {Data: []byte(sharedForTransforms)},
		"dual.yaml":   {Data: []byte(classWithTransforms)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// A connector with a non-blank transforms key is classified by the class's
// withTransforms rules, and a rule that is shared defers to the shared file.
func TestEngine_WithTransforms(t *testing.T) {
	e := transformsEngine(t)
	for name, tt := range map[string]struct {
		transforms string // "" means no transforms key at all
		mode       string // reason of example.mode
		converter  string // reason of value.converter
	}{
		"none":        {"", "the mode shape", "the class converter"},
		"blank":       {" ", "the mode shape", "the class converter"},
		"transforms":  {"a,b", "the transforms shape", "shared converter"},
		"a reference": {"${file:/x:y}", "the transforms shape", "shared converter"},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			kvs := []string{"example.mode", "x", "value.converter", "c"}
			if tt.transforms != "" {
				kvs = append(kvs, "transforms", tt.transforms)
			}
			c := e.Classify(connector("com.example.Dual", kvs...))
			is.Equal(c.Connector.Entries[0].Reason, tt.mode)
			is.Equal(c.Connector.Entries[1].Reason, tt.converter)
		})
	}
}

// The last transforms value decides, as the last value of any key does.
func TestHasTransforms(t *testing.T) {
	is := is.New(t)
	kv := func(k, v string) kcmigrate.KV { return kcmigrate.KV{Key: k, Value: kcmigrate.NewValue(v)} }
	is.True(!HasTransforms(nil))
	is.True(HasTransforms([]kcmigrate.KV{kv("transforms", "a")}))
	is.True(!HasTransforms([]kcmigrate.KV{kv("transforms", "a"), kv("transforms", "")}))
	is.True(HasTransforms([]kcmigrate.KV{kv("transforms", ""), kv("transforms", "a")}))
}

// A class default of its own replaces the shared note for the same key when it
// applies, and the shared note comes back when it does not.
func TestEngine_DefaultNotesWhen(t *testing.T) {
	e := transformsEngine(t)
	notes := func(kvs ...string) map[string]bool {
		out := map[string]bool{}
		for _, n := range e.DefaultNotes(connector("com.example.Dual", kvs...), nil) {
			out[n.Reason] = true
		}
		return out
	}
	is := is.New(t)
	got := notes()
	is.True(!got["shared header note"]) // same: the class output has no such difference
	is.True(!got["only with transforms"])
	got = notes("transforms", "a")
	is.True(got["shared header note"])
	is.True(got["only with transforms"])
}

// withTransforms keys are validated like keys, and a shared rule has nothing
// else.
func TestLoad_WithTransformsIsValidated(t *testing.T) {
	bad := map[string]string{
		"duplicate":            "withTransforms:\n  - key: a\n    shared: true\n  - key: a\n    shared: true\n",
		"shared with a status": "withTransforms:\n  - key: a\n    shared: true\n    status: translated\n",
		"no outcome":           "withTransforms:\n  - key: a\n    diff: identity\n",
	}
	for name, extra := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := Load(fstest.MapFS{"c.yaml": {Data: []byte("rulesVersion: 1\nscope: source\nclass: com.example.C\nupstream: {name: e, version: \"1\"}\nemits:\n  - {plugin: builtin:postgres, role: source}\n  - {plugin: builtin:kafka, role: destination}\nkeys: []\n" + extra)}})
			if err == nil {
				t.Fatal("want a load error")
			}
		})
	}
}
