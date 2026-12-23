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

package offsets

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
)

const pgOffset = `{"lsn_proc":24000000,"lsn_commit":23999000,"lsn":24000000,"txId":555,"ts_usec":1760000000000000}`

func offsetsBody(entries ...string) string { return `{"offsets":[` + strings.Join(entries, ",") + `]}` }

func entry(server, off string) string {
	return `{"partition":{"server":"` + server + `"},"offset":` + off + `}`
}

func codeOf(err error) string {
	var ce *conduiterr.ConduitError
	if cerrors.As(err, &ce) {
		return ce.Code.Reason()
	}
	return ""
}

func TestSelect(t *testing.T) {
	for name, tc := range map[string]struct {
		server  string
		entries []Entry
		want    string // error code, or "" for success
	}{
		"one":               {"", []Entry{{[]byte(`{"server":"a"}`), []byte(pgOffset)}}, ""},
		"none":              {"", nil, "migrate.kafka_connect.offset_not_found"},
		"null offset":       {"", []Entry{{[]byte(`{"server":"a"}`), []byte("null")}}, "migrate.kafka_connect.offset_not_found"},
		"empty offset":      {"", []Entry{{[]byte(`{"server":"a"}`), []byte("{}")}}, "migrate.kafka_connect.offset_not_found"},
		"two, no server":    {"", []Entry{{[]byte(`{"server":"a"}`), []byte(pgOffset)}, {[]byte(`{"server":"b"}`), []byte(pgOffset)}}, "migrate.kafka_connect.ambiguous_partition"},
		"two, server picks": {"b", []Entry{{[]byte(`{"server":"a"}`), []byte(pgOffset)}, {[]byte(`{"server":"b"}`), []byte(pgOffset)}}, ""},
		"server not there":  {"c", []Entry{{[]byte(`{"server":"a"}`), []byte(pgOffset)}}, "migrate.kafka_connect.offset_not_found"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Select("c1", tc.server, tc.entries)
			if tc.want == "" {
				is.New(t).NoErr(err)
				return
			}
			is.New(t).Equal(codeOf(err), tc.want)
		})
	}
}

func TestReadREST(t *testing.T) {
	for name, tc := range map[string]struct {
		offsets    func(w http.ResponseWriter)
		connector  int // status of GET /connectors/c1
		wantCode   string
		wantState  string
		wantServer string
	}{
		"ok, stopped": {offsets: func(w http.ResponseWriter) { _, _ = w.Write([]byte(offsetsBody(entry("a", pgOffset)))) }, connector: 200, wantState: "STOPPED"},
		"no offsets":  {offsets: func(w http.ResponseWriter) { _, _ = w.Write([]byte(offsetsBody())) }, connector: 200, wantCode: "migrate.kafka_connect.offset_not_found"},
		"two": {offsets: func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(offsetsBody(entry("a", pgOffset), entry("b", pgOffset))))
		}, connector: 200, wantCode: "migrate.kafka_connect.ambiguous_partition"},
		"no connector": {offsets: func(w http.ResponseWriter) { w.WriteHeader(404) }, connector: 404, wantCode: "migrate.kafka_connect.offset_not_found"},
		"kafka < 3.5":  {offsets: func(w http.ResponseWriter) { w.WriteHeader(404) }, connector: 200, wantCode: "migrate.kafka_connect.offsets_unreachable"},
		"500":          {offsets: func(w http.ResponseWriter) { w.WriteHeader(500) }, connector: 200, wantCode: "migrate.kafka_connect.offsets_unreachable"},
		"not offsets":  {offsets: func(w http.ResponseWriter) { _, _ = w.Write([]byte(`{"x":1}`)) }, connector: 200, wantCode: "migrate.kafka_connect.offsets_unreachable"},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/connectors/c1/offsets":
					tc.offsets(w)
				case "/connectors/c1/status":
					_, _ = w.Write([]byte(`{"connector":{"state":"STOPPED"}}`))
				case "/connectors/c1":
					w.WriteHeader(tc.connector)
				default:
					w.WriteHeader(418)
				}
			}))
			defer srv.Close()
			f, err := ReadREST(context.Background(), srv.Client(), srv.URL, "c1", tc.wantServer)
			if tc.wantCode != "" {
				is.Equal(codeOf(err), tc.wantCode)
				return
			}
			is.NoErr(err)
			is.Equal(f.Source, SourceREST)
			is.Equal(f.State, tc.wantState)
			is.Equal(string(f.Offset), pgOffset)
		})
	}
}

func TestReadREST_BadURL_AndUnreachable(t *testing.T) {
	is := is.New(t)
	_, err := ReadREST(context.Background(), nil, "ftp://x", "c1", "")
	is.Equal(codeOf(err), "migrate.kafka_connect.offsets_unreachable")
	_, err = ReadREST(context.Background(), nil, "http://127.0.0.1:1", "c1", "")
	is.Equal(codeOf(err), "migrate.kafka_connect.offsets_unreachable")
}

func TestReadFile(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		is.NoErr(os.WriteFile(p, []byte(content), 0o600))
		return p
	}
	f, err := ReadFile(write("ok.json", offsetsBody(entry("a", pgOffset))), "c1", "")
	is.NoErr(err)
	is.Equal(f.Source, SourceFile)
	is.Equal(string(f.Offset), pgOffset)

	_, err = ReadFile(write("empty.json", offsetsBody()), "c1", "")
	is.Equal(codeOf(err), "migrate.kafka_connect.offset_not_found")
	_, err = ReadFile(write("junk.json", "not json"), "c1", "")
	is.Equal(codeOf(err), "migrate.kafka_connect.offsets_unreachable")
	_, err = ReadFile(write("extra.json", `{"offsets":[],"extra":1}`), "c1", "")
	is.Equal(codeOf(err), "migrate.kafka_connect.offsets_unreachable") // an unknown field is a shape this command does not read
	_, err = ReadFile(filepath.Join(dir, "missing.json"), "c1", "")
	is.Equal(codeOf(err), "migrate.kafka_connect.offsets_unreachable")
}

func TestParseSource(t *testing.T) {
	is := is.New(t)
	for in, want := range map[string]Source{"": SourceREST, "rest": SourceREST, "topic": SourceTopic, "file": SourceFile} {
		got, err := ParseSource(in)
		is.NoErr(err)
		is.Equal(got, want)
	}
	_, err := ParseSource("kafka")
	is.True(err != nil)
}

func TestResolveTopic(t *testing.T) {
	key := func(name, server string) []byte { return []byte(`["` + name + `",{"server":"` + server + `"}]`) }
	for name, tc := range map[string]struct {
		recs     []TopicRecord
		server   string
		wantCode string
		wantOff  string
	}{
		"last value wins":           {recs: []TopicRecord{{key("c1", "a"), []byte(`{"lsn":1}`)}, {key("c1", "a"), []byte(pgOffset)}}, wantOff: pgOffset},
		"tombstone wins":            {recs: []TopicRecord{{key("c1", "a"), []byte(pgOffset)}, {key("c1", "a"), nil}}, wantCode: "migrate.kafka_connect.offset_not_found"},
		"rewritten after tombstone": {recs: []TopicRecord{{key("c1", "a"), []byte(`{"lsn":1}`)}, {key("c1", "a"), nil}, {key("c1", "a"), []byte(pgOffset)}}, wantOff: pgOffset},
		"other connector ignored":   {recs: []TopicRecord{{key("c2", "a"), []byte(pgOffset)}}, wantCode: "migrate.kafka_connect.offset_not_found"},
		"foreign key ignored":       {recs: []TopicRecord{{[]byte("not json"), []byte(pgOffset)}, {[]byte(`["c1"]`), []byte(pgOffset)}}, wantCode: "migrate.kafka_connect.offset_not_found"},
		"two partitions":            {recs: []TopicRecord{{key("c1", "a"), []byte(pgOffset)}, {key("c1", "b"), []byte(pgOffset)}}, wantCode: "migrate.kafka_connect.ambiguous_partition"},
		"two partitions, server":    {recs: []TopicRecord{{key("c1", "a"), []byte(`{"lsn":1}`)}, {key("c1", "b"), []byte(pgOffset)}}, server: "b", wantOff: pgOffset},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			f, err := ResolveTopic(tc.recs, "connect-offsets", "c1", tc.server)
			if tc.wantCode != "" {
				is.Equal(codeOf(err), tc.wantCode)
				return
			}
			is.NoErr(err)
			is.Equal(string(f.Offset), tc.wantOff)
			is.Equal(f.Topic, "connect-offsets")
			is.True(strings.HasPrefix(f.Key, `["c1"`))
		})
	}
}

// Invariant 3: a partition is complete only when its last record is the one
// before the end. A gap (a transaction marker, a record not yet fetched) is
// not proof.
func TestEndTracker(t *testing.T) {
	is := is.New(t)
	tr := newEndTracker(map[int32]int64{0: 0, 1: 5, 2: 0}, map[int32]int64{0: 3, 1: 5, 2: 0})
	is.Equal(tr.incomplete(), []int32{0}) // 1 and 2 are empty
	tr.see(0, 0)
	tr.see(0, 1)
	is.Equal(tr.incomplete(), []int32{0})
	tr.see(0, 2)
	is.Equal(len(tr.incomplete()), 0)

	tr = newEndTracker(map[int32]int64{0: 0}, map[int32]int64{0: 10})
	tr.see(0, 7) // last seen 7, end 10: offsets 8 and 9 are unexplained
	is.Equal(tr.incomplete(), []int32{0})
}

func TestReadTopic_NeedsBrokersAndTopic(t *testing.T) {
	_, err := ReadTopic(context.Background(), TopicConfig{}, "c1", "")
	is.New(t).Equal(codeOf(err), "migrate.kafka_connect.offsets_unreachable")
}

// A connector name that needs escaping reaches the worker escaped once. The
// double-escaping bug asked for "my%2520conn" and got a misleading 404, which
// the command reported as offset_not_found for a connector that exists.
func TestReadREST_EscapesTheConnectorNameOnce(t *testing.T) {
	for _, name := range []string{"my conn", "a/b", "100%", "ünï", "a?b#c"} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			var gotRaw []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotRaw = append(gotRaw, r.URL.EscapedPath())
				if !strings.HasPrefix(r.URL.Path, "/connectors/"+name) { // the decoded path is the real name
					w.WriteHeader(404)
					return
				}
				switch strings.TrimPrefix(r.URL.Path, "/connectors/"+name) {
				case "/offsets":
					_, _ = w.Write([]byte(offsetsBody(entry("a", pgOffset))))
				case "/status":
					_, _ = w.Write([]byte(`{"connector":{"state":"STOPPED"}}`))
				default:
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()
			f, err := ReadREST(context.Background(), srv.Client(), srv.URL, name, "")
			is.NoErr(err)
			is.Equal(string(f.Offset), pgOffset)
			is.Equal(f.State, "STOPPED")
			want := "/connectors/" + url.PathEscape(name) + "/offsets"
			is.Equal(gotRaw[0], want)                                           // on the wire: escaped once
			is.True(!strings.Contains(gotRaw[0], "%25"+"20") || name == "100%") // never "%2520" for a space
		})
	}
}
