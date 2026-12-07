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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
	"github.com/twmb/franz-go/pkg/sr"
)

// TestClient_SubjectIsAPathSegment pins that a hostile subject cannot change
// which registry resource a request addresses: every request path keeps the
// subject as one escaped segment ("/" becomes %2F, "?" %3F, "%" %25), for
// registration and for the latest lookup. (The escaping is done by the franz-go
// client this wrapper uses; this test is what keeps an upgrade or a hand-built
// path from silently dropping it.)
func TestClient_SubjectIsAPathSegment(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.EscapedPath()+"?"+r.URL.RawQuery)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.schemaregistry.v1+json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/schemas/ids/"):
			_, _ = w.Write([]byte(`[{"subject":"x","version":1}]`))
		default:
			_, _ = w.Write([]byte(`{"id":1,"version":1,"subject":"x","schema":"\"string\""}`))
		}
	}))
	defer srv.Close()

	c, err := NewClient(log.Nop(), sr.URLs(srv.URL))
	is.NoErr(err)

	for _, subject := range []string{"../x", "a/b", "a?b=c", "a%2Fb", "a#b", "a b"} {
		mu.Lock()
		paths = nil
		mu.Unlock()
		_, _ = c.RegisterSchema(ctx, subject, sr.Schema{Schema: `"string"`, Type: sr.TypeAvro})
		_, _ = c.LatestSchema(ctx, subject, 0)

		mu.Lock()
		got := append([]string(nil), paths...)
		mu.Unlock()
		is.True(len(got) > 0)
		for _, p := range got {
			if !strings.HasPrefix(p, "/subjects/") {
				continue
			}
			rest := strings.TrimPrefix(p, "/subjects/")
			seg, _, _ := strings.Cut(rest, "/")
			is.True(!strings.ContainsAny(seg, "?#"))                       // no query or fragment injected through the subject
			is.True(!strings.Contains(rest, "../"))                        // no traversal
			is.True(strings.Contains(p, "/versions"))                      // the resource is still the subject's versions
			is.True(strings.Count(strings.SplitN(p, "?", 2)[0], "/") <= 4) // subject added no path segments
		}
	}
}
