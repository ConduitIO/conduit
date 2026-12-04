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

package schemaregistry

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/lru"
	"github.com/matryer/is"
	"github.com/twmb/franz-go/pkg/sr"
)

// TestClient_LatestSchema pins the TTL semantics of LatestSchema (#1095) against
// a stub registry that serves GET /subjects/{s}/versions/latest and counts the
// requests: a negative maxAge holds the first answer, maxAge 0 asks every time,
// a positive maxAge asks again only once the answer is older, a newer version is
// seen exactly when the registry is asked, and a failure is not cached. (The
// in-memory registry used by the other tests does not serve "latest", and the
// semantics under test are the client's, not the registry's.)
func TestClient_LatestSchema(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	var version, hits atomic.Int32
	version.Store(1)
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/subjects/s/versions/latest" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		v := version.Load()
		w.Header().Set("Content-Type", "application/vnd.schemaregistry.v1+json")
		_, _ = fmt.Fprintf(w, `{"subject":"s","id":%d,"version":%d,"schema":"\"string\""}`, v, v)
	}))
	defer srv.Close()

	c, err := NewClient(log.Nop(), sr.URLs(srv.URL))
	is.NoErr(err)

	got, err := c.LatestSchema(ctx, "s", -1)
	is.NoErr(err)
	is.Equal(got.ID, 1)
	is.Equal(hits.Load(), int32(1))

	// a newer version appears; a negative maxAge keeps the held one
	version.Store(2)
	got, err = c.LatestSchema(ctx, "s", -1)
	is.NoErr(err)
	is.Equal(got.ID, 1)
	is.Equal(hits.Load(), int32(1))

	// a positive maxAge that has not elapsed also serves the held answer
	got, err = c.LatestSchema(ctx, "s", time.Hour)
	is.NoErr(err)
	is.Equal(got.ID, 1)
	is.Equal(hits.Load(), int32(1))

	// maxAge 0 asks and sees the new version
	got, err = c.LatestSchema(ctx, "s", 0)
	is.NoErr(err)
	is.Equal(got.ID, 2)
	is.Equal(hits.Load(), int32(2))

	// a positive maxAge that has elapsed asks again
	version.Store(3)
	time.Sleep(20 * time.Millisecond)
	got, err = c.LatestSchema(ctx, "s", 10*time.Millisecond)
	is.NoErr(err)
	is.Equal(got.ID, 3)
	is.Equal(hits.Load(), int32(3))

	// a failure is an error and the held answer is not poisoned
	fail.Store(true)
	_, err = c.LatestSchema(ctx, "s", 0)
	is.True(err != nil)
	fail.Store(false)
	got, err = c.LatestSchema(ctx, "s", -1)
	is.NoErr(err)
	is.Equal(got.ID, 3)
}

// TestClient_LatestCacheIsBounded pins that the latest-schema cache never holds
// more than its cap under subject churn, and that an evicted subject is looked
// up again and answered correctly.
func TestClient_LatestCacheIsBounded(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.schemaregistry.v1+json")
		_, _ = fmt.Fprintf(w, `{"subject":"s","id":%d,"version":1,"schema":"\"string\""}`, 5)
	}))
	defer srv.Close()

	c, err := NewClient(log.Nop(), sr.URLs(srv.URL))
	is.NoErr(err)
	c.latestCache = lru.New[string, latestEntry](4)

	size := func() int {
		c.latestMu.Lock()
		defer c.latestMu.Unlock()
		return c.latestCache.Len()
	}
	for i := range 50 {
		_, err := c.LatestSchema(ctx, fmt.Sprintf("subject-%d", i), -1)
		is.NoErr(err)
		is.True(size() <= 4)
	}
	is.Equal(size(), 4)

	// subject-0 was evicted long ago: it is fetched again, and still answers
	before := hits.Load()
	got, err := c.LatestSchema(ctx, "subject-0", -1)
	is.NoErr(err)
	is.Equal(got.ID, 5)
	is.True(hits.Load() > before)

	// a recent one is served from memory
	before = hits.Load()
	_, err = c.LatestSchema(ctx, "subject-0", -1)
	is.NoErr(err)
	is.Equal(hits.Load(), before)
}
