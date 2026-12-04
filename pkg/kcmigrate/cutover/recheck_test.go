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

package cutover

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit-connector-postgres/source/dbzoffset"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/conduitio/conduit/pkg/kcmigrate/offsets"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/matryer/is"
)

// fakeCatalog answers the reads recheckCaptured makes, from a mutable model
// of the catalog. It is a unit-test stand-in for Postgres so that the
// recheck's call sites can be held by tests guardmut runs; the cutover_pg and
// cutover_dbz suites run the same reads against real servers.
type fakeCatalog struct {
	mu sync.Mutex
	// pubTables are the tables of Debezium's publication; pubRels is its
	// pg_publication_rel identity text, changed by a drop and re-add.
	pubTables []Table
	pubRels   string
	catalog   []Table
	plugin    string
}

func (f *fakeCatalog) rows(sql string) [][]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(sql, "FROM pg_replication_slots WHERE slot_name"):
		return [][]any{{"dbz", f.plugin, "logical", "inventory", false, false, false, nil, "0/200", "0/100", "reserved", nil}}
	case strings.Contains(sql, "server_version_num"):
		return [][]any{{160000}}
	case strings.Contains(sql, "pg_publication_namespace"):
		return [][]any{{""}}
	case strings.Contains(sql, "string_agg(r.prrelid"):
		return [][]any{{"1/1/{}", f.pubRels}}
	case strings.Contains(sql, "SELECT puballtables FROM pg_publication"):
		return [][]any{{false}}
	case strings.Contains(sql, "FROM pg_publication_tables"):
		var out [][]any
		for _, t := range f.pubTables {
			out = append(out, []any{t.Schema, t.Name})
		}
		return out
	case strings.Contains(sql, "relkind IN"):
		var out [][]any
		for _, t := range f.catalog {
			out = append(out, []any{t.Schema, t.Name, false})
		}
		return out
	}
	panic("fakeCatalog: unexpected query: " + sql)
}

func (f *fakeCatalog) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	r := f.rows(sql)
	if len(r) == 0 {
		return fakeRow{err: pgx.ErrNoRows}
	}
	return fakeRow{vals: r[0]}
}

func (f *fakeCatalog) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	return &fakeRows{data: f.rows(sql), i: -1}, nil
}

func (f *fakeCatalog) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, cerrors.New("fakeCatalog: no writes")
}

type fakeRow struct {
	vals []any
	err  error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return assign(r.vals, dest)
}

// assign sets each dest pointer from vals; a value goes through one level of
// pointer when the destination is a pointer to a pointer (a nullable column).
func assign(vals, dest []any) error {
	if len(vals) != len(dest) {
		return fmt.Errorf("fake: %d values for %d destinations", len(vals), len(dest))
	}
	for i, d := range dest {
		dv := reflect.ValueOf(d).Elem()
		if vals[i] == nil {
			dv.Set(reflect.Zero(dv.Type()))
			continue
		}
		v := reflect.ValueOf(vals[i])
		switch {
		case v.Type().AssignableTo(dv.Type()):
			dv.Set(v)
		case dv.Kind() == reflect.Pointer && v.Type().AssignableTo(dv.Type().Elem()):
			p := reflect.New(dv.Type().Elem())
			p.Elem().Set(v)
			dv.Set(p)
		default:
			return fmt.Errorf("fake: cannot scan %T into %s", vals[i], dv.Type())
		}
	}
	return nil
}

type fakeRows struct {
	data [][]any
	i    int
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return nil }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Next() bool                                   { r.i++; return r.i < len(r.data) }
func (r *fakeRows) Scan(dest ...any) error                       { return assign(r.data[r.i], dest) }
func (r *fakeRows) Values() ([]any, error)                       { return r.data[r.i], nil }
func (r *fakeRows) RawValues() [][]byte                          { return nil }
func (r *fakeRows) Conn() *pgx.Conn                              { return nil }
func (r *fakeRows) TypeMap() *pgtype.Map                         { return nil }

// recheckFixture is a cutover past config_saved whose Debezium captures
// public.a and public.b through a FOR TABLE publication, with a fake worker
// that counts stop requests.
type recheckFixture struct {
	cat    *fakeCatalog
	p      *Prepared
	d      DebeziumParams
	stops  *atomic.Int32
	status string
}

func newRecheckFixture(t *testing.T, step Step, status string) *recheckFixture {
	t.Helper()
	a, b := Table{"public", "a"}, Table{"public", "b"}
	f := &recheckFixture{
		cat:    &fakeCatalog{pubTables: []Table{a, b}, pubRels: "10:1,11:1", catalog: []Table{a, b}, plugin: "pgoutput"},
		stops:  &atomic.Int32{},
		status: status,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"version":"4.0.0"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/status"):
			tasks := `[{"id":0,"state":"RUNNING"}]`
			if f.status == stateStopped {
				tasks = `[]`
			}
			_, _ = fmt.Fprintf(w, `{"name":"c","connector":{"state":%q},"tasks":%s}`, f.status, tasks)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/stop"):
			f.stops.Add(1)
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	cl, err := connectrest.New(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := dbzoffset.PublicationIdentity(context.Background(), f.cat, "dbzpub")
	if err != nil {
		t.Fatal(err)
	}
	j := &Journal{
		Pipeline: "p", Step: step,
		Debezium: JournalDebezium{
			Connector: "c", SlotName: "dbz", PublicationName: "dbzpub", PublicationIdentity: id, FlushAtWait: "0/200",
			StopMethod: stopMethodStop,
			Config:     &JournalConfig{Name: "c", Config: map[string]string{"table.include.list": `public\.a,public\.b`}},
		},
		Publication: JournalPublication{Name: "conduitpub", Tables: []Table{a, b}},
	}
	f.p = &Prepared{
		Journal: j, C: 0x100, Server: ServerInfo{VersionNum: 160000}, reads: f.cat,
		params: Params{Pipeline: "p", Connector: "c", DebeziumSlot: "dbz", DebeziumPublication: "dbzpub", JournalDir: t.TempDir()},
	}
	f.d = DebeziumParams{
		Connect: cl, StopConnector: true, Poll: 1,
		ReadFinalOffset: func(context.Context) (offsets.Found, error) {
			return offsets.Found{Offset: []byte(`{"lsn_proc":512,"lsn_commit":512,"lsn":512,"txId":7,"ts_usec":1760000000000000}`)}, nil
		},
	}
	return f
}

// The changes recheckCaptured must refuse, each made to the fixture's
// catalog after Prepare recorded it.
var capturedChanges = map[string]func(*fakeCatalog){
	"table dropped from the publication": func(c *fakeCatalog) { c.pubTables = c.pubTables[:1]; c.pubRels = "10:1" },
	"table dropped and added back":       func(c *fakeCatalog) { c.pubRels = "10:1,11:9" },
	// Debezium's patterns match case-insensitively, so Public.a is selected.
	"new table the filter selects": func(c *fakeCatalog) { c.catalog = append(c.catalog, Table{"Public", "a"}) },
}

// Invariant 3: with Debezium still running, a change since Prepare in what it
// captures is refused before the stop request, and the connector is left
// running (round 7 on #3591).
func TestStopDebezium_RechecksWhatDebeziumCaptures(t *testing.T) {
	for name, change := range capturedChanges {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			f := newRecheckFixture(t, StepConfigSaved, stateRunning)
			change(f.cat)
			_, err := f.p.stopDebezium(context.Background(), f.d)
			is.Equal(reason(err), "postgres.import.tables_not_captured")
			is.True(strings.Contains(err.Error(), "changed during the cutover"))
			is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
			is.Equal(f.stops.Load(), int32(0))
			is.True(f.p.Journal.Step.Before(StepStopped))
		})
	}
}

// Invariant 3: a change that only the check after the stop can see (made
// once the stop was requested) is refused before stopped is journalled.
func TestObserveStopped_RechecksWhatDebeziumCaptured(t *testing.T) {
	for name, change := range capturedChanges {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			f := newRecheckFixture(t, StepStopping, stateStopped)
			_, err := f.p.stopDebezium(context.Background(), f.d) // unchanged: completes
			is.NoErr(err)
			is.Equal(f.p.Journal.Step, StepStopped)

			f = newRecheckFixture(t, StepStopping, stateStopped)
			change(f.cat)
			_, err = f.p.stopDebezium(context.Background(), f.d)
			is.Equal(reason(err), "postgres.import.tables_not_captured")
			is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
			is.True(strings.Contains(suggestion(err), "--check-rollback"))
			is.Equal(f.p.Journal.Step, StepStopping)
			is.True(f.p.Journal.Debezium.Stop == nil)
		})
	}
}

// A decoderbufs Debezium reads no publication: only its filters are checked.
func TestRecheckCaptured_Decoderbufs(t *testing.T) {
	is := is.New(t)
	f := newRecheckFixture(t, StepStopping, stateStopped)
	f.cat.plugin = pluginDecoderbufs
	f.p.Journal.Debezium.PublicationIdentity = ""
	f.cat.pubTables = nil
	is.NoErr(f.p.recheckCaptured(context.Background(), true))
	f.cat.catalog = append(f.cat.catalog, Table{"PUBLIC", "B"})
	is.Equal(reason(f.p.recheckCaptured(context.Background(), true)), "postgres.import.tables_not_captured")
}

func TestDecideCapturedUnchanged(t *testing.T) {
	is := is.New(t)
	const nc = "postgres.import.tables_not_captured"
	a, b := Table{"public", "a"}, Table{"public", "b"}
	dotSchema, dotName := Table{"rr7.x", "y"}, Table{"rr7", "x.y"}
	is.NoErr(decideCapturedUnchanged(false, "p", []Table{a, b}, []Table{b, a}, "v1:x", "v1:x"))
	is.NoErr(decideCapturedUnchanged(true, "p", []Table{a}, []Table{a}, "", "")) // decoderbufs

	err := decideCapturedUnchanged(false, "p", []Table{a, b}, []Table{a}, "v1:x", "v1:x")
	is.Equal(reason(err), nc)
	is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
	is.Equal(reason(decideCapturedUnchanged(false, "p", []Table{a}, []Table{a, b}, "v1:x", "v1:x")), nc)
	is.Equal(reason(decideCapturedUnchanged(false, "p", []Table{dotSchema}, []Table{dotName}, "v1:x", "v1:x")), nc)

	err = decideCapturedUnchanged(true, "p", []Table{a, b}, []Table{a, b}, "v1:x", "v1:y")
	is.Equal(reason(err), nc)
	is.True(strings.Contains(err.Error(), "added back"))
	is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
	is.Equal(reason(decideCapturedUnchanged(false, "p", []Table{a}, []Table{a}, "v1:x", "")), nc)
}
