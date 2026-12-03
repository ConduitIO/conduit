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

package lint

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/goccy/go-json"
)

// FuzzLint drives the whole lint path (parse, rule data lookup, every rule)
// with arbitrary connector and worker content. It requires: no panic; a
// failure is a coded error; every finding has a registered code, a valid
// severity, a message, a suggestion and a config path that starts with
// /config/ or /; the run is deterministic; and a canary value planted under
// a secret key never reaches the marshaled result.
// requireAbsent fails when the planted canary is in out and the fuzzer did not
// supply it itself.
func requireAbsent(t *testing.T, out, canary string, content []byte, what string) {
	t.Helper()
	// hunter2zq is short, lowercase and setting-shaped, planted as a key name.
	for _, c := range []string{canary, "hunter2zq"} {
		if strings.Contains(out, c) && !bytes.Contains(content, []byte(c)) {
			t.Fatalf("%s (%s): %s", what, c, out)
		}
	}
}

func FuzzLint(f *testing.F) {
	seeds, _ := filepath.Glob("testdata/golden/*/input/*")
	for _, p := range seeds {
		b, err := os.ReadFile(p)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b, byte(0))
		f.Add(b, byte(1))
	}
	for _, s := range []string{
		"", "=", "a=b\na=c\n", `{"name":"n","config":{"connector.class":"x","producer.override.a":"1"}}`,
		"connector.client.config.override.policy=\nconnector.client.config.override.allowlist=,,\n",
		"producer.override.=1\n", "name=a\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\ntasks.max=99999999999999999999\n",
	} {
		f.Add([]byte(s), byte(0))
	}
	eng, err := rules.Builtin()
	if err != nil {
		f.Fatal(err)
	}
	const canary = "CANARY-5c1e7a90"
	f.Fuzz(func(t *testing.T, content []byte, mode byte) {
		planted := append(append([]byte(nil), content...), []byte("\n\ndatabase.password="+canary+"\nproducer.override.sasl.jaas.config="+canary+"\n"+canary+"=x\nproducer.override."+canary+"=1\ntasks.max="+canary+"\nhunter2zq=x\nproducer.override.hunter2zq=1\nhunter2zq2.pw=x\n")...)
		req := Request{Inputs: []kcmigrate.Input{{Name: "f.properties", Content: planted}}, ForCutover: mode&2 != 0, Strict: mode&4 != 0}
		if mode&1 != 0 {
			req.Worker = &kcmigrate.Input{Name: "w.properties", Content: planted}
		}
		res, err := Lint(context.Background(), eng, req)
		if err != nil {
			ce, ok := conduiterr.Get(err)
			if !ok {
				t.Fatalf("uncoded error: %v", err)
			}
			requireAbsent(t, ce.Message+ce.ConfigPath+ce.Suggestion, canary, content, "an error echoes the input")
			return
		}
		for _, fd := range res.Findings {
			if _, ok := conduiterr.LookupCode(fd.Code); !ok {
				t.Fatalf("unregistered code %q", fd.Code)
			}
			switch fd.Severity {
			case SeverityError, SeverityWarning, SeverityInfo:
			default:
				t.Fatalf("bad severity %q", fd.Severity)
			}
			if fd.Message == "" || fd.Suggestion == "" {
				t.Fatalf("finding without message or suggestion: %+v", fd)
			}
			if !strings.HasPrefix(fd.ConfigPath, "/") {
				t.Fatalf("config path %q is not a pointer", fd.ConfigPath)
			}
		}
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		requireAbsent(t, string(b), canary, content, "the input reached the result")
		again, err := Lint(context.Background(), eng, req)
		if err != nil || !reflect.DeepEqual(res, again) {
			t.Fatal("lint is not deterministic")
		}
	})
}
