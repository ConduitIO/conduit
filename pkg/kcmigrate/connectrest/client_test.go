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
	"time"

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

// WaitStopped does what its godoc says: STOPPED with no task is the stop,
// and every other state is waited through until the timeout, a resume after
// STOPPED included: under the overlap handoff who stopped the connector, and
// what it did before, is not evidence of anything (design doc 20261204). A
// gone connector times out.
func TestClient_WaitStopped(t *testing.T) {
	for name, tc := range map[string]struct {
		seq    []string // connector state, then "+" for one RUNNING task; "" is 404
		reason string
	}{
		"stops":                      {[]string{"RUNNING+", "STOPPED+", "STOPPED"}, ""},
		"resumed after STOPPED":      {[]string{"RUNNING+", "STOPPED+", "RUNNING+", "STOPPED"}, ""},
		"paused after STOPPED":       {[]string{"STOPPED+", "PAUSED", "STOPPED"}, ""},
		"paused and left paused":     {[]string{"STOPPED+", "PAUSED"}, "migrate.kafka_connect.stop_timeout"},
		"gone":                       {[]string{"RUNNING+", ""}, "migrate.kafka_connect.stop_timeout"},
		"never stops within timeout": {[]string{"RUNNING+"}, "migrate.kafka_connect.stop_timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			var n atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(n.Add(1)) - 1
				if i >= len(tc.seq) {
					i = len(tc.seq) - 1
				}
				s := tc.seq[i]
				if s == "" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				tasks := "[]"
				if strings.HasSuffix(s, "+") {
					s, tasks = strings.TrimSuffix(s, "+"), `[{"id":0,"state":"RUNNING"}]`
				}
				_, _ = w.Write([]byte(`{"name":"c","connector":{"state":"` + s + `"},"tasks":` + tasks + `}`))
			}))
			defer srv.Close()
			c, err := New(srv.URL, nil)
			is.NoErr(err)
			err = c.WaitStopped(context.Background(), "c", 300*time.Millisecond, time.Millisecond)
			if tc.reason == "" {
				is.NoErr(err)
				return
			}
			var ce *conduiterr.ConduitError
			is.True(cerrors.As(err, &ce))
			is.Equal(ce.Code.Reason(), tc.reason)
		})
	}
}

// Validate returns the worker's errors by key, sends the class escaped in
// one path segment, and refuses a class that would leave it.
func TestClient_Validate(t *testing.T) {
	is := is.New(t)
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		_, _ = w.Write([]byte(`{"error_count":1,"configs":[{"value":{"name":"producer.override.acks","errors":["The 'None' policy does not allow 'acks' to be overridden in the connector configuration."]}},{"value":{"name":"name","errors":[]}}]}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, nil)
	is.NoErr(err)
	errs, err := c.Validate(context.Background(), "io.debezium.connector.postgresql.PostgresConnector", map[string]string{"producer.override.acks": "all"})
	is.NoErr(err)
	is.Equal(path, "/connector-plugins/io.debezium.connector.postgresql.PostgresConnector/config/validate")
	is.Equal(len(errs), 1)
	is.True(strings.Contains(errs["producer.override.acks"][0], "'None' policy"))
	for _, bad := range []string{"", "a/b", `a\b`, "..", "x..y"} {
		_, err := c.Validate(context.Background(), bad, nil)
		is.True(err != nil)
	}
}
