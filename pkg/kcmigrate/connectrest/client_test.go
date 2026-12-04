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

package connectrest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
)

// A connector name is one path segment. url.PathEscape turns "/" into %2F but
// leaves ".." alone, and whether a worker resolves it is the worker's business:
// the name is refused before a request exists, for the destructive verbs too.
func TestClient_RefusesUnsafeConnectorNames(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c, err := New(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, name := range []string{"..", ".", "a/b", "../x", "a/../b", `a\b`, "a..b", "x\x00y", "a\nb", "a\rb", "a\tb", "a\x7fb", "a b", "a\x1bb"} {
		t.Run(strings.NewReplacer("\x00", "NUL", "\n", "NL").Replace(name), func(t *testing.T) {
			is := is.New(t)
			for _, call := range map[string]func() error{
				"status": func() error { _, _, err := c.Status(ctx, name); return err },
				"config": func() error { _, err := c.Config(ctx, name); return err },
				"stop":   func() error { return c.Stop(ctx, name) },
				"delete": func() error { return c.Delete(ctx, name) },
			} {
				err := call()
				var ce *conduiterr.ConduitError
				is.True(cerrors.As(err, &ce))
				is.Equal(ce.Code.Reason(), "migrate.kafka_connect.connector_name_invalid")
			}
		})
	}
	is.New(t).Equal(hits.Load(), int32(0)) // nothing reached the wire

	// An ordinary name, with characters Kafka Connect allows, is sent once and escaped.
	var path string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv2.Close()
	c2, _ := New(srv2.URL, nil)
	_, found, err := c2.Status(ctx, "inventory v1.2")
	is.New(t).NoErr(err)
	is.New(t).True(!found)
	is.New(t).Equal(path, "/connectors/inventory%20v1.2/status")
}
