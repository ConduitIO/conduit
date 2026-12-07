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

package registry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/matryer/is"
)

// fake serves the Confluent Schema Registry API shapes for one subject
// "orders-value" at version 3, level BACKWARD, and records every request.
type fake struct {
	mu   sync.Mutex
	reqs []string
	auth []string
	body string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.EscapedPath()+"?"+r.URL.RawQuery)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	if r.Method == http.MethodPost {
		b, _ := io.ReadAll(r.Body)
		f.body = string(b)
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", contentType)
	switch {
	case r.Method == http.MethodGet && r.URL.EscapedPath() == "/subjects/orders-value/versions/latest":
		_, _ = w.Write([]byte(`{"subject":"orders-value","id":7,"version":3,"schema":"\"string\""}`))
	case r.Method == http.MethodGet && r.URL.EscapedPath() == "/subjects/pb-value/versions/latest":
		_, _ = w.Write([]byte(`{"subject":"pb-value","id":8,"version":1,"schemaType":"PROTOBUF","schema":"x"}`))
	case r.Method == http.MethodGet && r.URL.EscapedPath() == "/subjects/a%2Fb/versions/latest":
		_, _ = w.Write([]byte(`{"version":1}`))
	case r.Method == http.MethodGet && r.URL.EscapedPath() == "/config/orders-value":
		_, _ = w.Write([]byte(`{"compatibilityLevel":"BACKWARD"}`))
	case r.Method == http.MethodPost && r.URL.EscapedPath() == "/compatibility/subjects/orders-value/versions/latest":
		if strings.Contains(f.body, "incompatible") {
			_, _ = w.Write([]byte(`{"is_compatible":false,"messages":["Incompatible because of x","y"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"is_compatible":true}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error_code":40401,"message":"Subject not found."}`))
	}
}

func newFake(t *testing.T) (*fake, *Client) {
	t.Helper()
	f := &fake{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "Bearer s3cr3t-token")
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func TestClient_Latest(t *testing.T) {
	is := is.New(t)
	f, c := newFake(t)
	l, err := c.Latest(context.Background(), "orders-value")
	is.NoErr(err)
	is.Equal(*l, Latest{Version: 3, SchemaType: "AVRO"}) // the API omits schemaType for Avro

	l, err = c.Latest(context.Background(), "pb-value")
	is.NoErr(err)
	is.Equal(l.SchemaType, "PROTOBUF")

	l, err = c.Latest(context.Background(), "nope")
	is.NoErr(err)
	is.True(l == nil) // a missing subject is an answer

	l, err = c.Latest(context.Background(), "a/b")
	is.NoErr(err)
	is.Equal(l.Version, 1) // a slash in a subject stays one path segment
	is.True(strings.Contains(strings.Join(f.reqs, "\n"), "/subjects/a%2Fb/versions/latest"))
	for _, a := range f.auth {
		is.Equal(a, "Bearer s3cr3t-token")
	}
}

func TestClient_Level(t *testing.T) {
	is := is.New(t)
	f, c := newFake(t)
	lv, err := c.Level(context.Background(), "orders-value")
	is.NoErr(err)
	is.Equal(lv, "BACKWARD")
	is.True(strings.Contains(f.reqs[0], "defaultToGlobal=true")) // falls back to the global level
}

func TestClient_Check(t *testing.T) {
	is := is.New(t)
	f, c := newFake(t)

	v, err := c.Check(context.Background(), "orders-value", `{"type":"string"}`, "")
	is.NoErr(err)
	is.True(v.Compatible && !v.NoHistory)
	is.True(!strings.Contains(f.body, "schemaType")) // Avro is the default and is not sent

	v, err = c.Check(context.Background(), "orders-value", "incompatible", "PROTOBUF")
	is.NoErr(err)
	is.True(!v.Compatible)
	is.Equal(len(v.Messages), 2)
	is.True(strings.Contains(f.body, `"schemaType":"PROTOBUF"`))

	v, err = c.Check(context.Background(), "new-subject", "x", "")
	is.NoErr(err)
	is.True(v.NoHistory) // 404: nothing to be compatible with
}

// The client has no way to change a registry: every request it ever makes is
// a GET of a subject or config, or the compatibility POST.
func TestClient_ReadOnly(t *testing.T) {
	is := is.New(t)
	f, c := newFake(t)
	ctx := context.Background()
	_, _ = c.Latest(ctx, "orders-value")
	_, _ = c.Level(ctx, "orders-value")
	_, _ = c.Check(ctx, "orders-value", "s", "")
	for _, r := range f.reqs {
		ok := strings.HasPrefix(r, "GET /subjects/") || strings.HasPrefix(r, "GET /config/") || strings.HasPrefix(r, "POST /compatibility/subjects/")
		is.True(ok)
	}
}

func TestClient_Errors(t *testing.T) {
	big := strings.Repeat("x", maxResponse+10)
	tests := []struct {
		name   string
		handle http.HandlerFunc
		kind   Kind
		status int
	}{
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }, KindUnreachable, 503},
		{"unauthorized", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"message":"bad credentials"}`))
		}, KindRejected, 401},
		{"forbidden", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) }, KindRejected, 403},
		{"redirect is not followed", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
		}, KindUnreachable, 302},
		{"oversized response", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(big)) }, KindUnreachable, 200},
		{"not the registry's JSON", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }, KindUnreachable, 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			srv := httptest.NewServer(tc.handle)
			defer srv.Close()
			c, err := New(srv.URL, "Bearer s3cr3t-token")
			is.NoErr(err)
			_, err = c.Latest(context.Background(), "orders-value")
			var re *Error
			is.True(cerrors.As(err, &re))
			is.Equal(re.Kind, tc.kind)
			is.Equal(re.Status, tc.status)
			is.True(!strings.Contains(err.Error(), "s3cr3t-token"))
		})
	}
}

func TestClient_Unreachable(t *testing.T) {
	is := is.New(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more
	c, err := New(url, "")
	is.NoErr(err)
	_, err = c.Latest(context.Background(), "x")
	var re *Error
	is.True(cerrors.As(err, &re))
	is.Equal(re.Kind, KindUnreachable)
}

func TestNew_Validation(t *testing.T) {
	for _, tc := range []struct{ name, url, want string }{
		{"userinfo", "https://user:pw@registry:8081", "credentials"},
		{"scheme", "ftp://registry", "http or https"},
		{"no scheme", "registry:8081", "http or https"},
		{"no host", "https://", "no host"},
		{"query", "https://registry:8081?x=1", "query"},
		{"fragment", "https://registry:8081#x", "query"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			_, err := New(tc.url, "")
			is.True(err != nil)
			is.True(strings.Contains(err.Error(), tc.want))
			is.True(!strings.Contains(err.Error(), "pw")) // never echoes the credential
		})
	}
	is := is.New(t)
	c, err := New("https://registry.example:8081/prefix/", "")
	is.NoErr(err)
	is.Equal(c.URL(), "https://registry.example:8081/prefix")
}
