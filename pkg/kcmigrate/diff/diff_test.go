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
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/registry"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

func engine(t *testing.T) *rules.Engine {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func in(name, content string) []kcmigrate.Input {
	return []kcmigrate.Input{{Name: name, Content: []byte(content)}}
}

func diffOf(t *testing.T, oldC, newC string) Result {
	t.Helper()
	res, err := Diff(context.Background(), engine(t), Request{Old: in("old.properties", oldC), New: in("new.properties", newC)})
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	return res
}

func find(res Result, key string) *Change {
	for _, c := range res.Connectors {
		for i, ch := range c.Changes {
			if ch.Key == key {
				return &c.Changes[i]
			}
		}
	}
	return nil
}

const pg = "name=orders\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n"

func TestDiff_Classes(t *testing.T) {
	tests := []struct {
		name     string
		old, new string
		key      string
		kind     Kind
		class    string
	}{
		{"identity: slot name", pg + "slot.name=a\n", pg + "slot.name=b\n", "slot.name", KindChanged, "identity"},
		{"identity: topic prefix", pg + "topic.prefix=a\n", pg + "topic.prefix=b\n", "topic.prefix", KindChanged, "identity"},
		{"behavior: snapshot mode", pg + "snapshot.mode=initial\n", pg + "snapshot.mode=never\n", "snapshot.mode", KindChanged, "behavior"},
		{"added key", pg, pg + "snapshot.mode=never\n", "snapshot.mode", KindAdded, "behavior"},
		{"removed key", pg + "snapshot.mode=never\n", pg, "snapshot.mode", KindRemoved, "behavior"},
		{"unknown key is behavior, never tuning", pg + "x.custom=1\n", pg + "x.custom=2\n", "x.custom", KindChanged, "behavior"},
		{"secret", pg + "database.password=a\n", pg + "database.password=b\n", "database.password", KindChanged, "secret"},
		{"secret by name on an unknown key", pg + "x.api.token=a\n", pg + "x.api.token=b\n", "x.api.token", KindChanged, "secret"},
		{"secret by value shape", pg + "x.url=https://u:pw1@h/\n", pg + "x.url=https://u:pw2@h/\n", "x.url", KindChanged, "secret"},
		{"effective value is the last occurrence", pg + "snapshot.mode=initial\nsnapshot.mode=never\n", pg + "snapshot.mode=initial\n", "snapshot.mode", KindChanged, "behavior"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			res := diffOf(t, tc.old, tc.new)
			ch := find(res, tc.key)
			if ch == nil {
				// An unknown key is a placeholder; these cases differ in one key only.
				for _, c := range res.Connectors {
					for i := range c.Changes {
						if strings.Contains(c.Changes[i].Key, "unknown key #") {
							ch = &c.Changes[i]
						}
					}
				}
			}
			if ch == nil {
				t.Fatalf("no change for %s: %+v", tc.key, res.Connectors)
			}
			is.Equal(ch.Kind, tc.kind)
			is.Equal(ch.Class, tc.class)
			is.True(ch.Suggestion != "" && ch.Message != "" && ch.Code != "")
			is.True(ch.ConfigPath == "/config/"+tc.key || strings.HasPrefix(ch.ConfigPath, "/config/<unknown key #"))
			_, registered := conduiterr.LookupCode(ch.Code)
			is.True(registered)
		})
	}
}

func TestDiff_TuningFromRuleData(t *testing.T) {
	is := is.New(t)
	res := diffOf(t, pg+"poll.interval.ms=500\n", pg+"poll.interval.ms=1000\n")
	ch := find(res, "poll.interval.ms")
	is.True(ch != nil)
	is.Equal(ch.Class, "tuning")
}

func TestDiff_Unchanged(t *testing.T) {
	is := is.New(t)
	// Order, whitespace and a duplicate that resolves to the same value are
	// not changes: the diff is semantic.
	res := diffOf(t, pg+"tasks.max=1\nsnapshot.mode=never\n", pg+"snapshot.mode=never\ntasks.max=0\ntasks.max=1\n")
	is.Equal(res.Summary.Changes, 0)
	is.Equal(res.Summary.Unchanged, 1)
	is.True(res.OK)
}

func TestDiff_PropertiesAgainstJSON(t *testing.T) {
	is := is.New(t)
	res, err := Diff(context.Background(), engine(t), Request{
		Old: in("c.properties", pg+"tasks.max=1\n"),
		New: in("c.json", `{"name":"orders","config":{"connector.class":"io.debezium.connector.postgresql.PostgresConnector","tasks.max":"1"}}`),
	})
	is.NoErr(err)
	is.Equal(res.Summary.Changes, 0) // the formats are normalized away
}

func TestDiff_SecretsNeverPrinted(t *testing.T) {
	is := is.New(t)
	const a, b = "CANARY-old-71c2", "CANARY-new-9d04"
	res := diffOf(t,
		pg+"database.password="+a+"\nx.url=jdbc:postgresql://h/db?password="+a+"\nplain=ok\n",
		pg+"database.password="+b+"\nx.url=jdbc:postgresql://h/db?password="+b+"\nplain=ok2\n")
	out, err := json.Marshal(res)
	is.NoErr(err)
	for _, c := range []string{a, b, "71c2", "9d04"} {
		is.True(!strings.Contains(string(out), c))
	}
	ch := find(res, "database.password")
	is.True(ch.Old == nil && ch.New == nil)
	is.Equal(res.Summary.Secret, 2)
	// An unchanged secret is not a change and prints nothing.
	same := diffOf(t, pg+"database.password="+a+"\n", pg+"database.password="+a+"\n")
	is.Equal(same.Summary.Changes, 0)
}

func TestDiff_LongValuesAreNotPrinted(t *testing.T) {
	is := is.New(t)
	res := diffOf(t, pg+"table.include.list="+strings.Repeat("a", 5000)+"\n", pg+"table.include.list=b\n")
	ch := find(res, "table.include.list")
	is.True(ch.Old == nil && ch.New == nil) // an allowlisted key with an unsafe-shaped value still prints nothing
}

func TestDiff_ConnectorPairing(t *testing.T) {
	is := is.New(t)
	other := "name=other\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n"

	// Added and removed.
	res, err := Diff(context.Background(), engine(t), Request{
		Old: []kcmigrate.Input{{Name: "a.properties", Content: []byte(pg)}, {Name: "b.properties", Content: []byte(other)}},
		New: []kcmigrate.Input{{Name: "a.properties", Content: []byte(pg)}, {Name: "c.properties", Content: []byte("name=third\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n")}, {Name: "d.properties", Content: []byte("name=fourth\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n")}},
	})
	is.NoErr(err)
	is.Equal(res.Summary.Added, 2)
	is.Equal(res.Summary.Removed, 1) // two unmatched new, one unmatched old: no guessing a rename
	is.Equal(res.Summary.Unchanged, 1)
	is.True(!res.OK || res.FailOn == "") // no --fail-on: not failed by itself

	// One unmatched on each side is a rename: an identity change of name.
	res = diffOf(t, pg, strings.Replace(pg, "name=orders", "name=orders-v2", 1))
	is.Equal(res.Summary.Added+res.Summary.Removed, 0)
	is.Equal(res.Connectors[0].OldName, "orders")
	ch := find(res, "name")
	is.True(ch != nil)
	is.Equal(ch.Class, "identity")
}

func TestDiff_FailOn(t *testing.T) {
	tests := []struct {
		failOn string
		old    string
		new    string
		ok     bool
	}{
		{"", pg + "slot.name=a\n", pg + "slot.name=b\n", true}, // a diff is a report
		{"identity", pg + "slot.name=a\n", pg + "slot.name=b\n", false},
		{"identity", pg + "snapshot.mode=initial\n", pg + "snapshot.mode=never\n", true},
		{"behavior", pg + "snapshot.mode=initial\n", pg + "snapshot.mode=never\n", false},
		{"behavior", pg + "slot.name=a\n", pg + "slot.name=b\n", false}, // identity outranks behavior
		{"behavior", pg + "poll.interval.ms=1\n", pg + "poll.interval.ms=2\n", true},
		{"behavior", pg + "database.password=a\n", pg + "database.password=b\n", true},
		{"any", pg + "poll.interval.ms=1\n", pg + "poll.interval.ms=2\n", false},
		{"any", pg + "database.password=a\n", pg + "database.password=b\n", false},
		{"any", pg, pg, true},
		{"identity", pg, "name=x\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n", false}, // a rename
	}
	for i, tc := range tests {
		t.Run(tc.failOn+"/"+strconv.Itoa(i), func(t *testing.T) {
			is := is.New(t)
			res, err := Diff(context.Background(), engine(t), Request{Old: in("o.properties", tc.old), New: in("n.properties", tc.new), FailOn: tc.failOn})
			is.NoErr(err)
			is.Equal(res.OK, tc.ok)
		})
	}

	_, err := Diff(context.Background(), engine(t), Request{Old: in("o.properties", pg), New: in("n.properties", pg), FailOn: "everything"})
	ce, ok := conduiterr.Get(err)
	is.New(t).True(ok)
	is.New(t).Equal(ce.Code, CodeFailOnInvalid)
	is.New(t).True(ce.Suggestion != "" && ce.ConfigPath == "--fail-on")
}

func TestDiff_BadInput(t *testing.T) {
	is := is.New(t)
	_, err := Diff(context.Background(), engine(t), Request{Old: in("o.properties", pg)})
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, CodeSideEmpty)
	is.Equal(ce.ConfigPath, "new")

	_, err = Diff(context.Background(), engine(t), Request{Old: in("o.json", `{"name":`), New: in("n.properties", pg)})
	ce, ok = conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, kcmigrate.CodeInputUnreadable)
}

func TestDiff_LintDelta(t *testing.T) {
	is := is.New(t)
	res := diffOf(t,
		pg+"tasks.max=4\nslot.drop.on.stop=true\n",
		pg+"tasks.max=1\nslot.drop.on.stop=true\ndatabase.password=literal\n")
	codes := func(fs []lint.Finding) []string {
		var out []string
		for _, f := range fs {
			out = append(out, f.Code)
		}
		return out
	}
	is.Equal(codes(res.Lint.Introduced), []string{"kc.lint.plaintext_secret"})
	is.Equal(codes(res.Lint.Resolved), []string{"kc.lint.tasks_max_exceeds_source_limit"})
	is.Equal(codes(res.Lint.Unchanged), []string{"kc.lint.postgres_slot_drop_on_stop"}) // line numbers moving does not make it new
}

func TestDiff_Golden(t *testing.T) {
	is := is.New(t)
	cases, err := filepath.Glob(filepath.Join("testdata", "golden", "*", "old"))
	is.NoErr(err)
	is.True(len(cases) > 0)
	for _, oldDir := range cases {
		dir := filepath.Dir(oldDir)
		name := filepath.Base(dir)
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res, err := Diff(context.Background(), engine(t), Request{Old: readDir(t, oldDir), New: readDir(t, filepath.Join(dir, "new")), FailOn: "behavior"})
			is.NoErr(err)
			got, err := json.MarshalIndent(res, "", "  ")
			is.NoErr(err)
			got = append(got, '\n')
			path := filepath.Join(dir, "expected.json")
			if os.Getenv("UPDATE_GOLDEN") != "" {
				is.NoErr(os.WriteFile(path, got, 0o600))
			}
			want, err := os.ReadFile(path)
			is.NoErr(err)
			is.Equal(string(got), string(want))
		})
	}
}

func readDir(t *testing.T, dir string) []kcmigrate.Input {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []kcmigrate.Input
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, kcmigrate.Input{Name: e.Name(), Content: b})
	}
	return out
}

// ---- subjects and the registry ----

const avroConv = "key.converter=io.confluent.connect.avro.AvroConverter\nvalue.converter=io.confluent.connect.avro.AvroConverter\n"

func pgWith(prefix, tables string) string {
	return pg + avroConv + "topic.prefix=" + prefix + "\ntable.include.list=" + tables + "\n"
}

func TestSubjects(t *testing.T) {
	tests := []struct {
		name    string
		conn    string
		worker  string
		want    []string
		whyPart string
	}{
		{"debezium postgres", pgWith("shop", "public.orders,public.items"), "", []string{"shop.public.orders-key", "shop.public.orders-value", "shop.public.items-key", "shop.public.items-value"}, ""},
		{"table pattern is underivable", pgWith("shop", "public\\..*"), "", nil, "pattern"},
		{"no table list is underivable", pg + avroConv + "topic.prefix=shop\n", "", nil, "every table"},
		{"routing transform on a source", pgWith("shop", "public.orders") + "transforms=r\ntransforms.r.type=org.apache.kafka.connect.transforms.RegexRouter\n", "", nil, "rename topics"},
		{"non-routing transform is fine", pgWith("shop", "public.orders") + "transforms=u\ntransforms.u.type=io.debezium.transforms.ExtractNewRecordState\n", "", []string{"shop.public.orders-key", "shop.public.orders-value"}, ""},
		{"record name strategy", pgWith("shop", "public.orders") + "value.converter.value.subject.name.strategy=io.confluent.kafka.serializers.subject.RecordNameStrategy\n", "", []string{"shop.public.orders-key"}, "RecordNameStrategy"},
		{"explicit topic strategy", pgWith("shop", "public.orders") + "key.converter.key.subject.name.strategy=io.confluent.kafka.serializers.subject.TopicNameStrategy\n", "", []string{"shop.public.orders-key", "shop.public.orders-value"}, ""},
		{"sink topics", "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=a,b\n" + avroConv, "", []string{"a-key", "a-value", "b-key", "b-value"}, ""},
		{"sink with a routing transform still reads the original topics", "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=a\ntransforms=r\ntransforms.r.type=org.apache.kafka.connect.transforms.RegexRouter\n" + avroConv, "", []string{"a-key", "a-value"}, ""},
		{"sink topics.regex", "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics.regex=a.*\n" + avroConv, "", nil, "topics.regex"},
		{"json converter has no subjects", "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=a\nkey.converter=org.apache.kafka.connect.json.JsonConverter\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\n", "", nil, ""},
		{"converter from the worker", "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=a\n", avroConv, []string{"a-key", "a-value"}, ""},
		{"converter unknown without a worker", "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=a\n", "", nil, "key.converter is not set"},
		{"unknown source class", "name=s\nconnector.class=com.example.Source\n" + avroConv, "", nil, "cannot be derived"},
		{"legacy server name", pg + avroConv + "database.server.name=old\ntable.include.list=public.t\n", "", []string{"old.public.t-key", "old.public.t-value"}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			cs, err := kcmigrate.ParseConnectors(kcmigrate.Input{Name: "c.properties", Content: []byte(tc.conn)}, "")
			is.NoErr(err)
			var w *kcmigrate.Worker
			if tc.worker != "" {
				ww, err := kcmigrate.ParseWorker(kcmigrate.Input{Name: "w.properties", Content: []byte(tc.worker)})
				is.NoErr(err)
				w = &ww
			}
			scope, _ := engine(t).KnownClass(cs[0].Class)
			d := deriveSubjects(cs[0], w, scope)
			var got []string
			for _, s := range d.Subjects {
				got = append(got, s.Name)
			}
			is.Equal(got, tc.want)
			why := strings.Join(d.Why, "|")
			if tc.whyPart == "" {
				is.Equal(why, "")
			} else {
				is.True(strings.Contains(why, tc.whyPart))
			}
		})
	}
}

// fakeRegistry implements the three Schema Registry calls kc diff makes.
// "orders" is registered at version 4 with BACKWARD; "free" with NONE; a
// schema containing BREAKING is incompatible.
type fakeRegistry struct{ posts int }

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/vnd.schemaregistry.v1+json")
	p := r.URL.EscapedPath()
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/subjects/orders-"):
		_, _ = w.Write([]byte(`{"version":4}`))
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/subjects/free-"):
		_, _ = w.Write([]byte(`{"version":1}`))
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/config/orders-"):
		_, _ = w.Write([]byte(`{"compatibilityLevel":"FULL_TRANSITIVE"}`)) // defaultToGlobal
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/config/free-"):
		_, _ = w.Write([]byte(`{"compatibilityLevel":"NONE"}`))
	case r.Method == http.MethodPost && p == "/compatibility/subjects/orders-value/versions/latest":
		f.posts++
		var body struct{ Schema string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(body.Schema, "BREAKING") {
			_, _ = w.Write([]byte(`{"is_compatible":false,"messages":["Incompatible: field removed"]}`))
			return
		}
		_, _ = w.Write([]byte(`{"is_compatible":true}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error_code":40401,"message":"Subject not found."}`))
	}
}

func checkWith(t *testing.T, srvURL, oldC, newC string, cands []Candidate) (Result, error) {
	t.Helper()
	res, err := Diff(context.Background(), engine(t), Request{Old: in("o.properties", oldC), New: in("n.properties", newC)})
	if err != nil {
		t.Fatal(err)
	}
	var client *registry.Client
	if srvURL != "" {
		client, err = registry.New(srvURL, "")
		if err != nil {
			t.Fatal(err)
		}
	}
	return res, Check(context.Background(), engine(t), &res, client, cands)
}

func findingCodes(r *Registry) []string {
	var out []string
	for _, f := range r.Findings {
		out = append(out, f.Code)
	}
	return out
}

func TestCheck_DriftOffline(t *testing.T) {
	is := is.New(t)
	res, err := checkWith(t, "", pgWith("shop", "public.orders"), pgWith("shop2", "public.orders"), nil)
	is.NoErr(err)
	is.Equal(res.Registry.URL, "") // nothing was contacted
	is.Equal(findingCodes(res.Registry), []string{"kc.diff.subject_added", "kc.diff.subject_added", "kc.diff.subject_orphaned", "kc.diff.subject_orphaned"})
	for _, f := range res.Registry.Findings {
		is.True(f.Suggestion != "" && f.Subject != "")
	}
}

func TestCheck_UnderivableIsReportedNotAssumedClean(t *testing.T) {
	is := is.New(t)
	res, err := checkWith(t, "", pgWith("shop", "public\\..*"), pgWith("shop", "public.orders"), nil)
	is.NoErr(err)
	codes := findingCodes(res.Registry)
	is.Equal(codes, []string{"kc.diff.subjects_underivable"}) // and no drift claimed from the derivable side
}

func TestCheck_Registry(t *testing.T) {
	is := is.New(t)
	fr := &fakeRegistry{}
	srv := httptest.NewServer(fr)
	defer srv.Close()
	conn := "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=orders,fresh\n" + avroConv

	t.Run("compatible", func(t *testing.T) {
		res, err := checkWith(t, srv.URL, conn, conn, []Candidate{{Subject: "orders-value", Schema: `{"type":"string"}`}})
		is.NoErr(err)
		is.True(res.OK)
		var orders SubjectStatus
		for _, s := range res.Registry.Subjects {
			if s.Subject == "orders-value" {
				orders = s
			}
		}
		is.Equal(orders, SubjectStatus{Subject: "orders-value", Registered: true, Version: 4, Compatibility: "FULL_TRANSITIVE", Candidate: true})
	})
	t.Run("incompatible fails the run", func(t *testing.T) {
		res, err := checkWith(t, srv.URL, conn, conn, []Candidate{{Subject: "orders-value", Schema: "BREAKING"}})
		is.NoErr(err)
		is.True(!res.OK)
		var f Finding
		for _, x := range res.Registry.Findings {
			if x.Code == "kc.diff.schema_incompatible" {
				f = x
			}
		}
		is.True(strings.Contains(f.Message, "FULL_TRANSITIVE") && strings.Contains(f.Message, "field removed") && strings.Contains(f.Message, "version 4"))
		is.True(f.Suggestion != "")
	})
	t.Run("level NONE proves nothing and is flagged, not asked", func(t *testing.T) {
		before := fr.posts
		res, err := checkWith(t, srv.URL, conn, conn, []Candidate{{Subject: "free-value", Schema: "BREAKING"}})
		is.NoErr(err)
		is.True(res.OK) // a NONE subject cannot fail...
		is.True(strings.Contains(strings.Join(findingCodes(res.Registry), ","), "kc.diff.compatibility_none"))
		is.Equal(fr.posts, before) // ...so no verdict is requested
	})
	t.Run("unregistered subject", func(t *testing.T) {
		res, err := checkWith(t, srv.URL, conn, conn, []Candidate{{Subject: "brand-new-value", Schema: "s"}})
		is.NoErr(err)
		is.True(res.OK)
		is.True(strings.Contains(strings.Join(findingCodes(res.Registry), ","), "kc.diff.subject_not_registered"))
	})
	t.Run("candidates need a registry", func(t *testing.T) {
		_, err := checkWith(t, "", conn, conn, []Candidate{{Subject: "orders-value", Schema: "s"}})
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, CodeRegistryURLInvalid)
	})
}

func TestCheck_RegistryFailuresAreCodedAndNeverAPass(t *testing.T) {
	conn := "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=orders\n" + avroConv
	for _, tc := range []struct {
		name   string
		status int
		code   conduiterr.Code
	}{
		{"unavailable", 503, CodeRegistryUnreachable},
		{"unauthorized", 401, CodeRegistryRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
			defer srv.Close()
			res, err := checkWith(t, srv.URL, conn, conn, []Candidate{{Subject: "orders-value", Schema: "s"}})
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, tc.code)
			is.True(ce.Suggestion != "" && ce.ConfigPath != "")
			is.True(res.Registry == nil) // no registry section means no verdict
		})
	}

	is := is.New(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := checkWith(t, url, conn, conn, nil)
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, CodeRegistryUnreachable)
}

func TestCodesAreRegistered(t *testing.T) {
	is := is.New(t)
	for _, c := range []conduiterr.Code{
		CodeIdentityChanged, CodeBehaviorChanged, CodeTuningChanged, CodeSecretChanged, CodeConnectorAdded, CodeConnectorRemoved,
		CodeSubjectAdded, CodeSubjectOrphaned, CodeSubjectsUnderivable, CodeSchemaIncompatible, CodeCompatibilityNone, CodeSubjectNotRegistered,
		CodeFailOnInvalid, CodeSideEmpty, CodeRegistryURLInvalid, CodeRegistryAuthInvalid, CodeSchemaInvalid, CodeRegistryUnreachable, CodeRegistryRejected,
	} {
		got, ok := conduiterr.LookupCode(c.Reason())
		is.True(ok)
		is.True(strings.HasPrefix(got.Reason(), "kc.diff."))
	}
}

// canaryKeys are credentials under the keys a reviewer found printed, plus
// unknown keys with a credential-looking value. None may appear anywhere in
// the output.
var canaryKeys = []struct{ key, oldV, newV string }{
	{"gcs.credentials.json", `{"private_key":"CANARY-GCS-OLD"}`, `{"private_key":"CANARY-GCS-NEW"}`},
	{"keyfile", "CANARY-KEYFILE-OLD", "CANARY-KEYFILE-NEW"},
	{"headers", "Authorization: Bearer CANARY-HDR-OLD", "Authorization: Bearer CANARY-HDR-NEW"},
	{"x.unknown.setting", "CANARY-UNK-OLD", "CANARY-UNK-NEW"},
	{"x.unknown.credentialish", "eyJhbGciOiJIUzI1NiJ9.CANARY-JWT-OLD", "eyJhbGciOiJIUzI1NiJ9.CANARY-JWT-NEW"},
	// Keys under prefix rules in the rule data: "known" is not "safe".
	{"producer.override.ssl.keystore.key", "-----BEGIN PRIVATE KEY-----CANARY-PEM-OLD", "-----BEGIN PRIVATE KEY-----CANARY-PEM-NEW"},
	{"consumer.override.sasl.jaas.config", "x required password=CANARY-JAAS-OLD;", "x required password=CANARY-JAAS-NEW;"},
	{"transforms.x.headers", "Authorization: Bearer CANARY-TRF-OLD", "Authorization: Bearer CANARY-TRF-NEW"},
	{"transforms.x.static.value", "CANARY-STATIC-OLD", "CANARY-STATIC-NEW"},
	{"value.converter.basic.auth.user.info", "svc:CANARY-UI-OLD", "svc:CANARY-UI-NEW"},
	{"value.converter.schema.registry.url", "https://u:CANARY-SR-OLD@r:8081", "https://u:CANARY-SR-NEW@r:8081"},
	{"driver.url", "jdbc:oracle:thin:svc/CANARY-ORA-OLD@host:1521/db", "jdbc:oracle:thin:svc/CANARY-ORA-NEW@host:1521/db"},
	{"connection.url", "postgres://u:CANARY/SLASH-OLD@h/db", "postgres://u:CANARY/SLASH-NEW@h/db"},
	{"connection.parameters", "-c sslpassword=CANARY-SSLPW-OLD", "-c sslpassword=CANARY-SSLPW-NEW"},
	// An allowlisted key does not make a URL or a token printable.
	{"topics", "https://u:CANARY-TOPICS-OLD@h/", "https://u:CANARY-TOPICS-NEW@h/"},
	{"name", "svc/CANARY-NAME-OLD@h", "svc/CANARY-NAME-NEW@h"},
}

func canaryConfigs() (oldC, newC string) {
	oldC, newC = pg, pg
	for _, c := range canaryKeys {
		oldC += c.key + "=" + c.oldV + "\n"
		newC += c.key + "=" + c.newV + "\n"
	}
	oldC += "x.removed.only=CANARY-REMOVED\n"
	newC += "x.added.only=CANARY-ADDED\n"
	return oldC, newC
}

func TestDiff_NeverPrintsAnUnclassifiedValue(t *testing.T) {
	is := is.New(t)
	oldC, newC := canaryConfigs()
	res := diffOf(t, oldC, newC)
	b, err := json.Marshal(res)
	is.NoErr(err)
	if i := strings.Index(string(b), "CANARY"); i >= 0 {
		t.Fatalf("leak: %s", string(b)[max(0, i-120):i+40])
	}
	for _, c := range res.Connectors {
		for _, ch := range c.Changes {
			is.True(ch.Old == nil && ch.New == nil) // none of these keys has a printable value
			is.True(ch.Class != "tuning")           // reported, never under-classified
		}
	}
	known := diffOf(t, pg+"poll.interval.ms=500\n", pg+"poll.interval.ms=1000\n")
	is.True(find(known, "poll.interval.ms").Old != nil) // a known non-secret key still shows its values
}

// Every key kc diff may print is non-secret by construction: not a secret
// name, not under any prefix that holds credentials or free text, not a URL,
// path or header key, and not claimed by a secret rule.
func TestPrintableKeys_AreNonSecretByConstruction(t *testing.T) {
	eng := engine(t)
	dangerousPrefixes := []string{
		"transforms.", "predicates.", "producer.", "consumer.", "admin.", "driver.", "ssl.", "sasl.",
		"database.ssl", "config.providers", "connection.", "value.converter.", "key.converter.basic",
	}
	dangerousParts := []string{
		"password", "secret", "token", "credential", "jaas", "keystore", "truststore", "keyfile", "user.info",
		"url", "uri", "path", "file", "header", "script", "override", "auth", "passphrase", "key.", ".key",
	}
	// The one allowed "key." and ".key" forms are the converter class names
	// and their schemas.enable flags.
	exempt := map[string]bool{
		"errors.deadletterqueue.context.headers.enable": true,
		"key.converter": true, "key.converter.schemas.enable": true,
		"value.converter": true, "value.converter.schemas.enable": true,
	}
	for key := range printableShapes {
		t.Run(key, func(t *testing.T) {
			is := is.New(t)
			is.True(!lint.IsSecret(eng.KeyInfo("", key), key))
			is.True(!lint.LooksSecret(key))
			is.True(!eng.KeyInfo("", key).Secret)
			for _, p := range dangerousPrefixes {
				if exempt[key] {
					continue
				}
				is.True(!strings.HasPrefix(key, p)) // no prefix family is printable
			}
			for _, part := range dangerousParts {
				if exempt[key] {
					continue
				}
				is.True(!strings.Contains(key, part))
			}
		})
	}
	// The allowlist is exact: a longer name under an allowlisted one is not printable.
	for _, k := range []string{"name.x", "topics.regex", "snapshot.mode.x", "tasks.max.enforce", "transforms.name", "producer.override.tasks.max"} {
		is.New(t).True(!printable(eng, k, "v", true))
	}
}

// goodValues has, for every allowlisted key, a value its shape accepts. A key
// without an entry, or an entry its shape rejects, fails: a shape that accepts
// nothing is as wrong as one that accepts a token.
var goodValues = map[string]string{
	"name": "orders-cdc", "connector.class": "io.debezium.connector.postgresql.PostgresConnector",
	"topic.prefix": "shop", "database.server.name": "shop", "slot.name": "orders_slot", "publication.name": "orders_pub",
	"topics": "orders,items", "table.include.list": "public.orders,public.items", "schema.include.list": "public",
	"key.converter": "io.confluent.connect.avro.AvroConverter", "value.converter": "org.apache.kafka.connect.json.JsonConverter",
	"errors.deadletterqueue.topic.name": "orders-dlq",
	"snapshot.mode":                     "never", "errors.tolerance": "all", "lsn.flush.mode": "connector", "offset.mismatch.strategy": "adjust",
	"event.processing.failure.handling.mode": "warn", "event.deserialization.failure.handling.mode": "fail",
	"event.converting.failure.handling.mode": "skip", "publication.autocreate.mode": "filtered",
	"decimal.handling.mode": "precise", "insert.mode": "upsert", "pk.mode": "record_key",
	"errors.log.enable": "true", "errors.log.include.messages": "false", "errors.deadletterqueue.context.headers.enable": "true",
	"key.converter.schemas.enable": "false", "value.converter.schemas.enable": "true", "flush.lsn.source": "true",
	"slot.drop.on.stop": "false", "tombstones.on.delete": "true", "include.schema.changes": "false",
	"auto.create": "true", "auto.evolve": "false",
	"tasks.max": "1", "poll.interval.ms": "500", "max.batch.size": "2048", "max.queue.size": "8192",
	"heartbeat.interval.ms": "0", "errors.retry.timeout": "600000", "errors.retry.delay.max.ms": "60000",
	"errors.deadletterqueue.topic.replication.factor": "3",
}

// tokens are credential-shaped strings. None may be printable under any
// allowlisted key, whatever its shape.
var tokens = []string{
	"sk_" + "live_4eC39HqLyjWDarjtT1zdp7dc", "sk_" + "test_51H8abcDEFghiJKLmnoPQRstuVWXyz0123456789",
	"gh" + "p_16C7e42F292c6912E7710c838347Ae178B4a", "github_pat_11ABCDEFG0abcdefghijkl_mnopqrstuvwxyz0123456789",
	"AK" + "IAIOSFODNN7EXAMPLE", "ASIAY34FZKBOKMUTVV7A",
	"xo" + "xb-123456789012-1234567890123-AbCdEfGhIjKlMnOpQrStUvWx",
	"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
	"3a7bd3e2360a3d29eea436fcfb7e44c735d117c42d1c1835420b6b9942dd4f1b",
	"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	"LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0tCk1JSUV2Z0lCQURBTkJna3Foa2lHOXcwQkFRRUZBQVNDQktnd2dnU2tBZ0VBQW9JQkFRQw==",
	"-----BEGIN PRIVATE KEY-----", "Bearer abcdef", "u/pw@h", "https://u:pw@h/", "a b", "x=y", `{"a":1}`, "a\nb",
}

func TestPrintableShapes_AcceptTheirValuesAndNoTokens(t *testing.T) {
	eng := engine(t)
	is := is.New(t)
	is.Equal(len(goodValues), len(printableShapes)) // every key has a positive example
	for key := range printableShapes {
		good, ok := goodValues[key]
		is.True(ok)
		is.True(printable(eng, key, good, true)) // the shape accepts a real value
		for _, tok := range tokens {
			if printable(eng, key, tok, true) {
				t.Fatalf("%s prints the token %q", key, tok)
			}
		}
		is.True(printable(eng, key, "", false)) // an absent side prints as absent
	}
	// Enums are fixed sets; counts are digits only.
	is.True(!printable(eng, "snapshot.mode", "Never", true))
	is.True(!printable(eng, "snapshot.mode", "never ", true))
	is.True(!printable(eng, "tasks.max", "1000000000", true)) // more than 9 digits
	is.True(!printable(eng, "tasks.max", "-1", true))
	is.True(!printable(eng, "connector.class", "com.example.Custom", true)) // only classes the rule data knows
	is.True(!printable(eng, "key.converter", "com.example.Converter", true))
}

// Key names are input too: a PEM pasted without continuation lines makes each
// base64 line a key name.
const pemLines = "MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKgwggSkAgEAAoIBAQCCANARYPEMLINEONE\n" +
	"abcdEFGHijklMNOPqrstUVWXyz0123456789+/abcdEFGHijklMNOPqrstUVWXyz0123PEMLINETWO\n"

func pemConfig(prefix string) string {
	var b strings.Builder
	b.WriteString(prefix)
	for _, l := range strings.Fields(strings.ReplaceAll(pemLines, "\\n", "\n")) {
		b.WriteString(l + "=\n")
	}
	// A short password on a continuation line is an ordinary-looking key name.
	b.WriteString("hunter2=\ns3cretpass=\nsupersecret.pw=\ntasks.max=2\n")
	return b.String()
}

func TestDiff_KeyNamesAreShapeChecked(t *testing.T) {
	is := is.New(t)
	oldC, newC := pemConfig(pg), pemConfig(pg)+"hunter2-token-key-name-CANARYKEY=x\nshortlowercase=x\n"
	res := diffOf(t, oldC, newC)
	b, err := json.Marshal(res)
	is.NoErr(err)
	for _, leak := range []string{"PEMLINEONE", "PEMLINETWO", "CANARYKEY", "MIIEvg", "hunter2", "s3cretpass", "supersecret"} {
		is.True(!strings.Contains(string(b), leak))
	}
	// The added key is still reported, as a placeholder.
	var placeholders int
	for _, c := range res.Connectors {
		for _, ch := range c.Changes {
			if strings.Contains(ch.Key, "unknown key #") {
				placeholders++
				is.True(strings.HasPrefix(ch.ConfigPath, "/config/<unknown key #"))
				is.True(ch.Message != "" && ch.Suggestion != "")
			}
		}
	}
	is.Equal(placeholders, 2) // both added keys, and nothing else with a name
}

func TestDiff_KeyNameInJSONPointerAndErrors(t *testing.T) {
	is := is.New(t)
	const bad = "PEMLINEONE+abcdEFGH/ijkl"
	js := `{"name":"orders","config":{"connector.class":"io.debezium.connector.postgresql.PostgresConnector","` + bad + `":"x"}}`
	res, err := Diff(context.Background(), engine(t), Request{Old: in("o.json", js), New: in("n.json", strings.Replace(js, `"x"`, `"y"`, 1))})
	is.NoErr(err)
	b, _ := json.Marshal(res)
	is.True(!strings.Contains(string(b), "PEMLINEONE")) // the origin pointer ends in the key

	// A parser error that quotes a member name does not echo it.
	_, err = Diff(context.Background(), engine(t), Request{
		Old: in("o.json", `{"name":"orders","`+bad+`":"x","config":{}}`), New: in("n.properties", pg),
	})
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.True(!strings.Contains(ce.Message, "PEMLINEONE") && !strings.Contains(ce.ConfigPath, "PEMLINEONE"))
	is.True(ce.Suggestion != "")
}

// Two connectors that share a display name are still two connectors: the lint
// delta and renames are keyed by the real identity, and sanitized only when
// rendered.
func TestDiff_ConnectorsSharingADisplayNameStayDistinct(t *testing.T) {
	is := is.New(t)
	const cls = "connector.class=io.debezium.connector.postgresql.PostgresConnector\n"
	// Both names are unprintable, so both display as "connector in same.properties".
	nameA, nameB := "svc/PEM-A+secretsecretsecretsecret@h", "svc/PEM-B+secretsecretsecretsecret@h"
	mk := func(name, tasks string) kcmigrate.Input {
		return kcmigrate.Input{Name: "same.properties", Content: []byte("name=" + name + "\n" + cls + "tasks.max=" + tasks + "\n")}
	}
	res, err := Diff(context.Background(), engine(t), Request{
		Old: []kcmigrate.Input{mk(nameA, "4"), mk(nameB, "4")},
		New: []kcmigrate.Input{mk(nameA, "1"), mk(nameB, "4")},
	})
	is.NoErr(err)
	b, _ := json.Marshal(res)
	is.True(!strings.Contains(string(b), "PEM-A") && !strings.Contains(string(b), "PEM-B"))
	is.Equal(res.Connectors[0].Name, res.Connectors[1].Name) // the display names collide
	// A's warning is resolved; B's is unchanged. A display-name key would
	// merge them and report neither resolved.
	is.Equal(len(res.Lint.Resolved), 1)
	is.Equal(len(res.Lint.Unchanged), 1)
	is.Equal(len(res.Lint.Introduced), 0)

	// A rename of one connector next to another with the same display name.
	nameC := "svc/PEM-C+secretsecretsecretsecret@h"
	res, err = Diff(context.Background(), engine(t), Request{
		Old: []kcmigrate.Input{mk(nameA, "4"), mk(nameB, "4")},
		New: []kcmigrate.Input{mk(nameA, "4"), mk(nameC, "4")},
	})
	is.NoErr(err)
	is.Equal(len(res.Lint.Introduced), 0) // B renamed to C: its finding is the same finding
	is.Equal(len(res.Lint.Resolved), 0)
	is.Equal(len(res.Lint.Unchanged), 2)
}

// A token-shaped value under an allowlisted key is not printed, whatever the
// key: the per-key shapes exclude it.
func TestDiff_TokenValuesOnAllowlistedKeysAreNotPrinted(t *testing.T) {
	is := is.New(t)
	toks := []string{
		"sk_" + "live_4eC39HqLyjWDarjtT1zdp7dc", "gh" + "p_16C7e42F292c6912E7710c838347Ae178B4a", "AK" + "IAIOSFODNN7EXAMPLE",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
	}
	for _, key := range []string{"slot.name", "topic.prefix", "snapshot.mode", "tasks.max", "table.include.list", "connector.class", "value.converter", "errors.deadletterqueue.topic.name"} {
		for _, tok := range toks {
			res := diffOf(t, pg+key+"=safe\n", pg+key+"="+tok+"\n")
			b, err := json.Marshal(res)
			is.NoErr(err)
			if strings.Contains(string(b), tok[:12]) {
				t.Fatalf("%s=%s printed", key, tok)
			}
		}
	}
}
