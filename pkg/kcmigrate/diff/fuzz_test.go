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

package diff

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/goccy/go-json"
)

// FuzzDiff drives parse, pairing, classification and the offline subject
// drift with arbitrary old and new content. It requires: no panic; a failure
// is a coded error; every change has a registered code, a known class and a
// suggestion; no secret value reaches the marshaled result (a canary is
// planted under a secret-typed key and inside a connection URL on each
// side); the diff of a side with itself has no changes; and the run is
// deterministic.
// canaryKey is short, lowercase and setting-shaped: planted as a key name.
const canaryOld, canaryNew, canaryKey = "CANARY-OLD-2b7c", "CANARY-NEW-e41f", "hunter2zq"

// requireAbsent fails when a planted canary is in out and the fuzzer did not
// supply it itself.
func requireAbsent(t *testing.T, out, oldC, newC []byte, what string) {
	t.Helper()
	for _, c := range []string{canaryOld, canaryNew, canaryKey} {
		if bytes.Contains(out, []byte(c)) && !bytes.Contains(oldC, []byte(c)) && !bytes.Contains(newC, []byte(c)) {
			i := bytes.Index(out, []byte(c))
			t.Fatalf("%s (%s): %s", what, c, out[max(0, i-200):min(len(out), i+40)])
		}
	}
}

func FuzzDiff(f *testing.F) {
	seeds, _ := filepath.Glob("testdata/golden/*/*/*")
	for _, p := range seeds {
		b, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b, b)
		f.Add(b, []byte("name=x\n"))
	}
	for _, s := range []string{
		"", "a=b", `{"name":"n","config":{"connector.class":"x","tasks.max":"1"}}`, "name=a\nname=b\n",
		"name=a\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\ntopic.prefix=p\ntable.include.list=a.b,,c.d\nvalue.converter=io.confluent.connect.avro.AvroConverter\n",
	} {
		f.Add([]byte(s), []byte(s))
	}
	eng, err := rules.Builtin()
	if err != nil {
		f.Fatal(err)
	}
	// Canaries as values of secret keys and of unknown keys, under keys that
	// prefix rules cover, as key names (a pasted PEM line), and as
	// token-shaped values of allowlisted keys.
	plant := func(b []byte, c string) []byte {
		return append(append([]byte(nil), b...), []byte("\n\ndatabase.password="+c+"\nx.url=https://u:"+c+"@h/\nx.unknown.key="+c+"\nkeyfile="+c+
			"\nproducer.override.ssl.keystore.key="+c+"\ntransforms.x.headers=Authorization: Bearer "+c+"\ndriver.url=jdbc:oracle:thin:u/"+c+"@h/d\nvalue.converter.x="+c+
			"\n"+c+"=x\nproducer.override."+c+"=1\n"+canaryKey+"=x\nproducer.override."+canaryKey+"=1\n"+canaryKey+"2.pw=x\n"+
			"snapshot.mode="+c+"\nslot.name="+c+"\ntasks.max="+c+"\nconnector.class="+c+"\ntopics="+c+"\nkey.converter="+c+"\nerrors.tolerance="+c+"\n")...)
	}
	f.Fuzz(func(t *testing.T, oldC, newC []byte) {
		req := Request{
			Old: []kcmigrate.Input{{Name: "o.properties", Content: plant(oldC, canaryOld)}},
			New: []kcmigrate.Input{{Name: "n.properties", Content: plant(newC, canaryNew)}},
		}
		res, err := Diff(context.Background(), eng, req)
		if err != nil {
			ce, ok := conduiterr.Get(err)
			if !ok {
				t.Fatalf("uncoded error: %v", err)
			}
			requireAbsent(t, []byte(ce.Message+ce.ConfigPath+ce.Suggestion), oldC, newC, "an error echoes the input")
			return
		}
		if err := Check(context.Background(), eng, &res, nil, nil); err != nil {
			t.Fatalf("offline Check failed: %v", err)
		}
		checkChanges(t, res)
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		requireAbsent(t, b, oldC, newC, "the input reached the result")

		self, err := Diff(context.Background(), eng, Request{Old: req.Old, New: req.Old})
		if err == nil && self.Summary.Changes != 0 {
			t.Fatalf("a side differs from itself: %+v", self.Summary)
		}
		again, err := Diff(context.Background(), eng, req)
		if err != nil {
			t.Fatal(err)
		}
		if err := Check(context.Background(), eng, &again, nil, nil); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(res.Connectors, again.Connectors) || !reflect.DeepEqual(res.Registry, again.Registry) {
			t.Fatal("diff is not deterministic")
		}
	})
}

// checkChanges requires every change to have a registered code, a known class,
// a message and a suggestion.
func checkChanges(t *testing.T, res Result) {
	t.Helper()
	for _, c := range res.Connectors {
		for _, ch := range c.Changes {
			if _, ok := conduiterr.LookupCode(ch.Code); !ok {
				t.Fatalf("unregistered code %q", ch.Code)
			}
			switch ch.Class {
			case rules.DiffIdentity, rules.DiffBehavior, rules.DiffTuning, rules.DiffSecret:
			default:
				t.Fatalf("bad class %q", ch.Class)
			}
			if ch.Suggestion == "" || ch.Message == "" {
				t.Fatalf("change without message or suggestion: %+v", ch)
			}
		}
	}
}
