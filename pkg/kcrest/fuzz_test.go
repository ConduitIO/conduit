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

package kcrest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"pgregory.net/rapid"
)

// FuzzParseCreateBody holds the body parser to its contract for any bytes:
// no panic, and a nil error means a usable config map.
func FuzzParseCreateBody(f *testing.F) {
	for _, seed := range []string{
		``, `{}`, `[]`, `null`, `{"name":"a","config":{"connector.class":"x"}}`,
		`{"name":"a","config":{"tasks.max":1,"b":true}}`, `{"name":"a","config":{"x":null}}`,
		`{"name":"a","config":{"x":{}}}`, `{"name":"a","config":{},"initial_state":"PAUSED"}`,
		`{"name":"`, `{"config":{"a":"\ud800"}}`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		_, cfg, state, err := parseCreateBody(b)
		if err != nil {
			return
		}
		if cfg == nil {
			t.Fatal("nil config without an error")
		}
		switch state {
		case StateRunning, StatePaused, StateStopped:
		default:
			t.Fatalf("state %q", state)
		}
	})
}

// FuzzWriteHandlers sends arbitrary bodies to the write endpoints: never a
// panic, never a 5xx for a client's bad input, and always a JSON body.
func FuzzWriteHandlers(f *testing.F) {
	for _, seed := range []string{
		``, `{}`, `{"name":"a","config":{"connector.class":"com.example.Mirror"}}`,
		`{"connector.class":"com.example.Mirror","topics":"a"}`, `{"name":"../x","config":{"connector.class":"x"}}`,
		`{"name":"a","config":{"connector.class":"com.example.Mirror","tasks.max":"-1"}}`,
	} {
		f.Add(seed, true)
		f.Add(seed, false)
	}
	h := newHarness(f, nil, nil)
	f.Fuzz(func(t *testing.T, body string, post bool) {
		method, path := "PUT", "/connectors/fuzz/config"
		if post {
			method, path = "POST", "/connectors"
		}
		req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.Handler().ServeHTTP(w, req)
		if w.Code >= http.StatusInternalServerError {
			t.Fatalf("%d for %q: %s", w.Code, body, w.Body)
		}
		if !json.Valid(w.Body.Bytes()) {
			t.Fatalf("not JSON: %q", w.Body)
		}
	})
}

// TestStoredConfigRoundTripsProperty: whatever config a client sends through
// create and then update, GET config returns exactly the last one plus the
// name (the property Strimzi's reconcile loop depends on).
func TestStoredConfigRoundTripsProperty(t *testing.T) {
	h := newHarness(t, nil, nil)
	n := 0
	rapid.Check(t, func(rt *rapid.T) {
		n++
		name := "p" + strings.Repeat("x", n%5) + string(rune('a'+n%26))
		draw := func(label string) map[string]string {
			cfg := okConfig()
			cfg["topics"] = rapid.StringMatching(`[a-z0-9._-]{1,20}(,[a-z0-9._-]{1,20}){0,3}`).Draw(rt, label)
			return cfg
		}
		first, second := draw("first"), draw("second")

		if w := h.send("PUT", "/connectors/"+name+"/config", first); w.Code != http.StatusCreated && w.Code != http.StatusOK {
			rt.Fatalf("first: %d %s", w.Code, w.Body)
		}
		if w := h.send("PUT", "/connectors/"+name+"/config", second); w.Code != http.StatusOK {
			rt.Fatalf("second: %d %s", w.Code, w.Body)
		}
		var got map[string]string
		if err := json.Unmarshal(h.send("GET", "/connectors/"+name+"/config", "").Body.Bytes(), &got); err != nil {
			rt.Fatal(err)
		}
		want := map[string]string{"name": name}
		for k, v := range second {
			want[k] = v
		}
		if len(got) != len(want) {
			rt.Fatalf("got %v want %v", got, want)
		}
		for k, v := range want {
			if got[k] != v {
				rt.Fatalf("%q: got %q want %q", k, got[k], v)
			}
		}
	})
}
