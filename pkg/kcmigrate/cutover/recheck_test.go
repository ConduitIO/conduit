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
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-connector-postgres/source/dbzoffset"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/goccy/go-json"
	"github.com/jackc/pglogrepl"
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
	// activePID is the walsender streaming Debezium's slot; nil is inactive.
	activePID *int32
	// flush is the slot's confirmed_flush_lsn; "" is 0/200.
	flush string
}

func (f *fakeCatalog) rows(sql string) [][]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(sql, "FROM pg_replication_slots WHERE slot_name"):
		var pid any
		if f.activePID != nil {
			pid = *f.activePID
		}
		flush := f.flush
		if flush == "" {
			flush = "0/200"
		}
		return [][]any{{"dbz", f.plugin, "logical", "inventory", false, f.activePID != nil, false, pid, flush, "0/100", "reserved", nil}}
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
// that serves the connector's live config and counts stop requests. A
// RUNNING connector's slot is streamed by walsender pid 42, the one the
// journal recorded. PUT /stop stops it: the status turns STOPPED with no
// task, the walsender exits, and afterStop, when set, runs before the
// response.
type recheckFixture struct {
	cat       *fakeCatalog
	p         *Prepared
	d         DebeziumParams
	stops     *atomic.Int32
	status    string
	mu        sync.Mutex
	config    map[string]string
	afterStop func(*recheckFixture)
	// onOffsets, when set, runs when the final offset is read, after the
	// stop wait has ended.
	onOffsets func(*recheckFixture)
}

const fixturePID int32 = 42

func (f *recheckFixture) setConfig(k, v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.config[k] = v
}

func newRecheckFixture(t *testing.T, step Step, status string) *recheckFixture {
	t.Helper()
	a, b := Table{"public", "a"}, Table{"public", "b"}
	f := &recheckFixture{
		cat:    &fakeCatalog{pubTables: []Table{a, b}, pubRels: "10:1,11:1", catalog: []Table{a, b}, plugin: "pgoutput"},
		stops:  &atomic.Int32{},
		status: status,
		config: map[string]string{"name": "c", "table.include.list": `public\.a,public\.b`, "database.password": "secret"},
	}
	if status == stateRunning {
		pid := fixturePID
		f.cat.activePID = &pid
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"version":"4.0.0"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/status"):
			f.mu.Lock()
			status := f.status
			f.mu.Unlock()
			tasks := fmt.Sprintf(`[{"id":0,"state":%q}]`, status)
			if status == stateStopped {
				tasks = `[]`
			}
			_, _ = fmt.Fprintf(w, `{"name":"c","connector":{"state":%q},"tasks":%s}`, status, tasks)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/offsets"):
			if f.onOffsets != nil {
				f.onOffsets(f)
			}
			_, _ = w.Write([]byte(`{"offsets":[{"partition":{"server":"c"},"offset":{"lsn_proc":512,"lsn_commit":512,"lsn":512,"txId":7,"ts_usec":1760000000000000}}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config"):
			f.mu.Lock()
			defer f.mu.Unlock()
			b, _ := json.Marshal(f.config)
			_, _ = w.Write(b)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/stop"):
			f.stops.Add(1)
			f.mu.Lock()
			f.status = stateStopped
			f.mu.Unlock()
			f.cat.mu.Lock()
			f.cat.activePID = nil
			f.cat.mu.Unlock()
			if f.afterStop != nil {
				f.afterStop(f)
			}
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
			StopMethod: stopMethodStop, WalsenderPID: fixturePID, StopRequested: status == stateStopped,
			Config: &JournalConfig{Name: "c", Config: redactConfig(f.config), Redacted: true},
		},
		Publication: JournalPublication{Name: "conduitpub", Tables: []Table{a, b}},
	}
	f.p = &Prepared{
		Journal: j, C: 0x100, Server: ServerInfo{VersionNum: 160000}, reads: f.cat, Session: &Session{},
		params: Params{
			Pipeline: "p", Connector: "c", DebeziumSlot: "dbz", DebeziumPublication: "dbzpub", JournalDir: t.TempDir(),
			ConduitSlot: "conduit", ConduitPublication: "conduitpub",
		},
	}
	f.d = DebeziumParams{
		Connect: cl, StopConnector: true, Poll: 1, StopTimeout: 10 * time.Second,
	}
	return f
}

// capturedChange is a change recheckCaptured must refuse, made to the
// fixture after the cutover recorded what Debezium captures, and the code it
// is refused with.
type capturedChange struct {
	change func(*recheckFixture)
	reason string
}

const (
	reasonNotCaptured      = "postgres.import.tables_not_captured"
	reasonConnectorChanged = "migrate.kafka_connect.connector_changed"
)

var capturedChanges = map[string]capturedChange{
	"table dropped from the publication": {func(f *recheckFixture) { f.cat.pubTables = f.cat.pubTables[:1]; f.cat.pubRels = "10:1" }, reasonNotCaptured},
	"table dropped and added back":       {func(f *recheckFixture) { f.cat.pubRels = "10:1,11:9" }, reasonNotCaptured},
	// Debezium's patterns match case-insensitively, so Public.a is selected.
	"new table the filter selects": {func(f *recheckFixture) { f.cat.catalog = append(f.cat.catalog, Table{"Public", "a"}) }, reasonNotCaptured},
	// Round 8 on #3591: a narrower include list PUT after config_saved. The
	// tables computed from the saved config are unchanged.
	"connector config narrowed":  {func(f *recheckFixture) { f.setConfig("table.include.list", `public\.a`) }, reasonConnectorChanged},
	"connector config key added": {func(f *recheckFixture) { f.setConfig("skipped.operations", "u") }, reasonConnectorChanged},
}

// Invariant 3: with Debezium still running, a change since Prepare in what it
// captures, or in the connector, is refused before the stop request, and the
// connector is left running (rounds 7 and 8 on #3591).
func TestStopDebezium_RechecksWhatDebeziumCaptures(t *testing.T) {
	changes := maps.Clone(capturedChanges)
	// A task restarted during the wait (its config changed and changed back)
	// streams Debezium's slot from another walsender.
	changes["task restarted"] = capturedChange{func(f *recheckFixture) { pid := fixturePID + 1; f.cat.activePID = &pid }, reasonConnectorChanged}
	changes["task not streaming"] = capturedChange{func(f *recheckFixture) { f.cat.activePID = nil }, reasonConnectorChanged}
	for name, c := range changes {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			f := newRecheckFixture(t, StepConfigSaved, stateRunning)
			c.change(f)
			_, err := f.p.stopDebezium(context.Background(), f.d)
			is.Equal(reason(err), c.reason)
			is.True(strings.Contains(err.Error(), "during the cutover") || strings.Contains(err.Error(), "differs from the config saved"))
			is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
			is.Equal(f.stops.Load(), int32(0))
			is.True(f.p.Journal.Step.Before(StepStopped))
		})
	}
}

// Invariant 3: a change that only the check after the stop can see (made
// once this run's stop request returned) is refused before stopped is
// journalled. Without a change, the run that stopped the connector observes
// it and journals stopped.
func TestObserveStopped_RechecksWhatDebeziumCaptured(t *testing.T) {
	for name, c := range capturedChanges {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			f := newRecheckFixture(t, StepConfigSaved, stateRunning)
			_, err := f.p.stopDebezium(context.Background(), f.d) // unchanged: completes
			is.NoErr(err)
			is.Equal(f.stops.Load(), int32(1))
			is.Equal(f.p.Journal.Step, StepStopped)

			f = newRecheckFixture(t, StepConfigSaved, stateRunning)
			f.afterStop = c.change
			_, err = f.p.stopDebezium(context.Background(), f.d)
			is.Equal(reason(err), c.reason)
			is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
			is.True(strings.Contains(suggestion(err), "--check-rollback"))
			is.Equal(f.stops.Load(), int32(1))
			is.Equal(f.p.Journal.Step, StepStopping)
			is.True(f.p.Journal.Debezium.Stop == nil)
		})
	}
}

// The check before the stop passes for an unchanged running connector, and a
// secret's literal value changed is not a change (both sides are redacted).
func TestRecheckCaptured_RunningUnchanged(t *testing.T) {
	is := is.New(t)
	f := newRecheckFixture(t, StepConfigSaved, stateRunning)
	f.setConfig("database.password", "rotated")
	is.NoErr(f.p.recheckCaptured(context.Background(), f.d, false))
	// A stopped connector has no walsender, and none is compared.
	f.cat.activePID = nil
	is.NoErr(f.p.recheckCaptured(context.Background(), f.d, true))
}

func TestChangedConfigKeys(t *testing.T) {
	is := is.New(t)
	saved := redactConfig(map[string]string{
		"name": "c", "table.include.list": "public.a,public.b", "slot.name": "dbz",
		"database.password": "pw", "database.user": "${file:/s.properties:user}",
	})
	same := map[string]string{
		"name": "c", "table.include.list": "public.a,public.b", "slot.name": "dbz",
		"database.password": "other", "database.user": "${file:/s.properties:user}",
	}
	is.Equal(len(changedConfigKeys(saved, same)), 0)

	live := maps.Clone(same)
	live["table.include.list"] = "public.a"
	delete(live, "slot.name")
	live["publication.autocreate.mode"] = "filtered"
	live["database.user"] = "${file:/other.properties:user}"
	live["snapshot.mode"] = ""
	is.Equal(changedConfigKeys(saved, live), []string{"database.user", "publication.autocreate.mode", "slot.name", "snapshot.mode", "table.include.list"})
	// A reference replaced by a literal secret is a change; the literal is
	// compared redacted and never shown.
	live = maps.Clone(same)
	live["database.user"] = "bob"
	is.Equal(changedConfigKeys(saved, live), []string{"database.user"})
}

func TestDecideConnectorUnchanged(t *testing.T) {
	is := is.New(t)
	pid := func(v int32) *int32 { return &v }
	is.NoErr(decideConnectorUnchanged(false, "c", nil, 7, pid(7)))
	is.NoErr(decideConnectorUnchanged(true, "c", nil, 7, nil)) // after the cutover's stop: no walsender compared
	is.NoErr(decideConnectorUnchanged(true, "c", nil, 0, nil))

	err := decideConnectorUnchanged(false, "c", []string{"table.include.list", "slot.name"}, 7, pid(7))
	is.Equal(reason(err), reasonConnectorChanged)
	is.True(strings.Contains(err.Error(), "table.include.list, slot.name"))
	is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
	err = decideConnectorUnchanged(true, "c", []string{"snapshot.mode"}, 7, nil)
	is.Equal(reason(err), reasonConnectorChanged)
	is.True(strings.Contains(suggestion(err), "Debezium is stopped"))

	for _, tc := range []struct {
		recorded int32
		live     *int32
	}{{7, pid(8)}, {7, nil}, {0, pid(7)}, {0, nil}} {
		err := decideConnectorUnchanged(false, "c", nil, tc.recorded, tc.live)
		is.Equal(reason(err), reasonConnectorChanged)
		is.True(strings.Contains(err.Error(), "restarted"))
		is.True(strings.Contains(err.Error(), "network blip")) // the known false refusal is named
	}
}

// A decoderbufs Debezium reads no publication: only its filters are checked.
func TestRecheckCaptured_Decoderbufs(t *testing.T) {
	is := is.New(t)
	f := newRecheckFixture(t, StepStopping, stateStopped)
	f.cat.plugin = pluginDecoderbufs
	f.p.Journal.Debezium.PublicationIdentity = ""
	f.cat.pubTables = nil
	is.NoErr(f.p.recheckCaptured(context.Background(), f.d, true))
	f.cat.catalog = append(f.cat.catalog, Table{"PUBLIC", "B"})
	is.Equal(reason(f.p.recheckCaptured(context.Background(), f.d, true)), "postgres.import.tables_not_captured")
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

// Invariant 3: only a RUNNING connector with every task RUNNING is checked
// and stopped, and a STOPPED one is observed only by the run that stopped it
// and saw it stop (round 9 on #3591: a manual stop and a pause each hid a
// config changed and changed back on a real Debezium; round 10: so did a
// manual stop after a run killed past its own stop request, whatever the
// journal said).
func TestDecideStopAction(t *testing.T) {
	is := is.New(t)
	pp := Params{Pipeline: "p", Connector: "c", JournalDir: "/j", ConduitSlot: "conduit_slot", ConduitPublication: "conduit_pub"}
	run := func(s string) []connectrest.Task { return []connectrest.Task{{ID: 0, State: s}} }
	running := connectrest.Status{State: stateRunning, Tasks: run(stateRunning)}
	stopped := connectrest.Status{State: stateStopped}

	a, err := decideStopAction(pp, running, true, false, false)
	is.NoErr(err)
	is.Equal(a, actionCheckAndStop)
	a, err = decideStopAction(pp, running, true, true, false) // killed before the PUT
	is.NoErr(err)
	is.Equal(a, actionCheckAndStop)
	a, err = decideStopAction(pp, stopped, true, true, true) // this run's own stop, seen
	is.NoErr(err)
	is.Equal(a, actionObserve)

	for name, tc := range map[string]struct {
		st                    connectrest.Status
		found, stopRq, byThis bool
		why                   string
	}{
		"stopped by hand":            {stopped, true, false, false, "this cutover did not stop it"},
		"stopped by hand, finishing": {connectrest.Status{State: stateStopped, Tasks: run(stateRunning)}, true, false, false, "this cutover did not stop it"},
		// Round 10: the journal says an earlier run asked for the stop, and
		// that run was killed. A resume, a change and change back and a
		// manual stop may have come between, which no run can see.
		"stopped after an earlier run's request":            {stopped, true, true, false, "an earlier run of this cutover asked it to stop"},
		"stopped after an earlier run's request, finishing": {connectrest.Status{State: stateStopped, Tasks: run(stateRunning)}, true, true, false, "an earlier run"},
		"paused":                   {connectrest.Status{State: "PAUSED", Tasks: run("PAUSED")}, true, false, false, "PAUSED"},
		"paused after our request": {connectrest.Status{State: "PAUSED", Tasks: run("PAUSED")}, true, true, false, "PAUSED"},
		"unassigned":               {connectrest.Status{State: "UNASSIGNED", Tasks: run("UNASSIGNED")}, true, false, false, "UNASSIGNED"},
		"restarting":               {connectrest.Status{State: "RESTARTING", Tasks: run("RESTARTING")}, true, false, false, "RESTARTING"},
		"failed":                   {connectrest.Status{State: "FAILED", Tasks: run("FAILED")}, true, false, false, "FAILED"},
		"task failed":              {connectrest.Status{State: stateRunning, Tasks: run("FAILED")}, true, false, false, "0 FAILED"},
		"task unassigned":          {connectrest.Status{State: stateRunning, Tasks: run("UNASSIGNED")}, true, false, false, "0 UNASSIGNED"},
		"no task":                  {connectrest.Status{State: stateRunning}, true, false, false, "tasks: none"},
		"gone":                     {connectrest.Status{}, false, true, false, "is gone"},
		// After this run saw its own stop: anything but STOPPED with no
		// task means someone acted on the connector since.
		"seen stopped, task again": {connectrest.Status{State: stateStopped, Tasks: run(stateRunning)}, true, true, true, "with a task again"},
		"seen stopped, resumed":    {running, true, true, true, "after this run saw it stop"},
		"seen stopped, paused":     {connectrest.Status{State: "PAUSED", Tasks: run("PAUSED")}, true, true, true, "after this run saw it stop"},
		"seen stopped, gone":       {connectrest.Status{}, false, true, true, "is gone"},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			_, err := decideStopAction(pp, tc.st, tc.found, tc.stopRq, tc.byThis)
			is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
			is.True(strings.Contains(err.Error(), tc.why))
			// The suggestion is the recovery, with the names filled in.
			for _, want := range []string{
				"Nothing was stopped by this run",
				"PUT /connectors/c/resume",
				"SELECT pg_drop_replication_slot('conduit_slot');",
				`DROP PUBLICATION IF EXISTS "conduit_pub";`,
				"/j/p.cutover.json",
				"--cutover --stop-connector",
			} {
				is.True(strings.Contains(suggestion(err), want))
			}
		})
	}
}

// Through stopDebezium: a PAUSED connector, a STOPPED one this cutover did
// not stop, and a STOPPED one an earlier, killed run asked to stop
// (stopRequested journalled; round 10 on #3591) are refused, nothing is
// stopped or journalled as stopped, and the journal is left as it was.
func TestStopDebezium_RefusesAConnectorItCannotCheck(t *testing.T) {
	for _, tc := range []struct {
		status    string
		requested bool
	}{{"PAUSED", false}, {stateStopped, false}, {stateStopped, true}, {"UNASSIGNED", false}} {
		t.Run(fmt.Sprintf("%s stopRequested=%v", tc.status, tc.requested), func(t *testing.T) {
			is := is.New(t)
			f := newRecheckFixture(t, StepStopping, tc.status)
			f.p.Journal.Debezium.StopRequested = tc.requested
			_, err := f.p.stopDebezium(context.Background(), f.d)
			is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
			is.Equal(f.stops.Load(), int32(0))
			is.Equal(f.p.Journal.Step, StepStopping)
			is.Equal(f.p.Journal.Debezium.StopRequested, tc.requested)
			is.True(f.p.Journal.Debezium.Stop == nil)
		})
	}
}

// The cutover's own stop wait (round 11 on #3591). Each refusal below is
// what only someone else's action explains, between PUT /stop and the stop
// being complete; the accepted sequence is the one Kafka Connect 4.0.0 and
// Debezium 3.2.4.Final go through for our own stop (stopWatch).
func TestStopWatch(t *testing.T) {
	const own int32 = 42
	pp := Params{Pipeline: "p", Connector: "c", JournalDir: "/j", DebeziumSlot: "dbz", ConduitSlot: "conduit_slot", ConduitPublication: "conduit_pub"}
	task := func(s string) []connectrest.Task { return []connectrest.Task{{ID: 0, State: s}} }
	running := connectrest.Status{State: stateRunning, Tasks: task(stateRunning)}
	stopping := connectrest.Status{State: stateStopped, Tasks: task(stateRunning)}
	stopped := connectrest.Status{State: stateStopped}
	held := func(pid int32, f string) *SlotRow {
		l, _ := pglogrepl.ParseLSN(f)
		return &SlotRow{Active: true, ActivePID: &pid, ConfirmedFlush: &l}
	}
	free := func(f string) *SlotRow {
		l, _ := pglogrepl.ParseLSN(f)
		return &SlotRow{ConfirmedFlush: &l}
	}
	type poll struct {
		st    connectrest.Status
		found bool
		slot  *SlotRow
	}
	ok := func(st connectrest.Status, slot *SlotRow) poll { return poll{st, true, slot} }

	// Our own stop, as measured: accepted, done only at the last poll.
	ours := []poll{
		ok(running, held(own, "0/300")),
		ok(stopping, held(own, "0/380")), // the old task still flushes
		ok(stopping, free("0/400")),
		ok(stopped, free("0/400")),
	}
	w := &stopWatch{walsender: own, flushAtPut: 0x300}
	for i, pl := range ours {
		done, err := w.next(pp, pl.st, pl.found, pl.slot)
		is.New(t).NoErr(err)
		is.New(t).Equal(done, i == len(ours)-1)
	}
	// One step at a time, too: STOPPED with no task and released at the first poll.
	w = &stopWatch{walsender: own, flushAtPut: 0x300}
	done, err := w.next(pp, stopped, true, free("0/300"))
	is.New(t).NoErr(err)
	is.New(t).True(done)

	for name, tc := range map[string]struct {
		polls  []poll
		reason string
		why    string
	}{
		"gone": {[]poll{ok(running, held(own, "0/300")), {stopped, false, free("0/300")}}, reasonUnchecked, "is gone"},
		// The reviewer's sequence: resumed after our stop was seen.
		"resumed after STOPPED": {[]poll{ok(stopping, held(own, "0/300")), ok(running, held(own, "0/300"))}, reasonUnchecked, "is RUNNING after this run saw it STOPPED"},
		"paused after STOPPED":  {[]poll{ok(stopped, free("0/300")), ok(connectrest.Status{State: "PAUSED"}, free("0/300"))}, reasonUnchecked, "is PAUSED after"},
		"paused":                {[]poll{ok(connectrest.Status{State: "PAUSED", Tasks: task("PAUSED")}, held(own, "0/300"))}, reasonUnchecked, "PAUSED"},
		"unassigned":            {[]poll{ok(connectrest.Status{State: "UNASSIGNED", Tasks: task("UNASSIGNED")}, held(own, "0/300"))}, reasonUnchecked, "UNASSIGNED"},
		"failed":                {[]poll{ok(connectrest.Status{State: "FAILED", Tasks: task("FAILED")}, held(own, "0/300"))}, reasonUnchecked, "FAILED"},
		"running, task failed":  {[]poll{ok(connectrest.Status{State: stateRunning, Tasks: task("FAILED")}, held(own, "0/300"))}, reasonUnchecked, "0 FAILED"},
		"task again":            {[]poll{ok(stopped, free("0/300")), ok(stopping, free("0/300"))}, reasonUnchecked, "has a task again"},
		"stopping, task unassigned": {
			[]poll{ok(stopping, held(own, "0/300")), ok(connectrest.Status{State: stateStopped, Tasks: task("UNASSIGNED")}, held(own, "0/300"))},
			reasonUnchecked, "task that is not RUNNING",
		},
		"foreign walsender, running":  {[]poll{ok(running, held(own+1, "0/300"))}, reasonUnchecked, "walsender pid 43"},
		"foreign walsender, stopping": {[]poll{ok(stopping, held(own, "0/300")), ok(stopping, held(own+7, "0/300"))}, reasonUnchecked, "walsender pid 49"},
		"foreign walsender, stopped":  {[]poll{ok(stopping, free("0/300")), ok(stopped, held(own+1, "0/300"))}, reasonUnchecked, "walsender pid 43"},
		// The pid of the stopped walsender, reused: still not the one that stopped.
		"walsender back after release": {[]poll{ok(stopping, free("0/300")), ok(stopping, held(own, "0/300"))}, reasonUnchecked, "streamed again"},
		"released while running":       {[]poll{ok(running, held(own, "0/300")), ok(running, free("0/300"))}, reasonUnchecked, "is being restarted"},
		"flush behind the PUT":         {[]poll{ok(running, held(own, "0/2FF"))}, "migrate.kafka_connect.identity_mismatch", "behind 0/300"},
		"flush moved after release":    {[]poll{ok(stopping, free("0/300")), ok(stopped, free("0/310"))}, reasonUnchecked, "moved from 0/300 to 0/310"},
		"slot gone":                    {[]poll{ok(stopping, nil)}, "migrate.kafka_connect.identity_mismatch", "missing or lost"},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			w := &stopWatch{walsender: own, flushAtPut: 0x300}
			var err error
			for i, pl := range tc.polls {
				_, err = w.next(pp, pl.st, pl.found, pl.slot)
				if i < len(tc.polls)-1 {
					is.NoErr(err)
				}
			}
			is.Equal(reason(err), tc.reason)
			is.True(strings.Contains(err.Error(), tc.why))
			if tc.reason == reasonUnchecked {
				is.True(strings.Contains(suggestion(err), "This run asked the connector to stop"))
				is.True(strings.Contains(suggestion(err), "PUT /connectors/c/resume"))
			}
		})
	}
}

const reasonUnchecked = "migrate.kafka_connect.connector_unchecked"

// Through stopDebezium: a resume or another task during the stop wait, and a
// change once the wait ended and before the final offset was read, are
// refused, and stopped is not journalled.
func TestObserveStopped_RefusesWhatRanAfterTheWait(t *testing.T) {
	for name, change := range map[string]func(*recheckFixture){
		"resumed": func(f *recheckFixture) { f.mu.Lock(); f.status = stateRunning; f.mu.Unlock() },
		"another walsender": func(f *recheckFixture) {
			pid := fixturePID + 1
			f.cat.mu.Lock()
			f.cat.activePID = &pid
			f.cat.mu.Unlock()
		},
		"slot moved, no walsender": func(f *recheckFixture) { f.cat.mu.Lock(); f.cat.flush = "0/280"; f.cat.mu.Unlock() },
	} {
		for _, when := range []string{"during the wait", "after the wait"} {
			if name == "slot moved, no walsender" && when == "during the wait" {
				continue // before the release is seen, our own task still flushes
			}
			t.Run(name+" "+when, func(t *testing.T) {
				is := is.New(t)
				f := newRecheckFixture(t, StepConfigSaved, stateRunning)
				if when == "during the wait" {
					f.afterStop = change
				} else {
					f.onOffsets = change
				}
				_, err := f.p.stopDebezium(context.Background(), f.d)
				is.Equal(reason(err), reasonUnchecked)
				is.True(strings.Contains(suggestion(err), "This run asked the connector to stop"))
				is.Equal(f.stops.Load(), int32(1))
				is.Equal(f.p.Journal.Step, StepStopping)
				is.True(f.p.Journal.Debezium.Stop == nil)
			})
		}
	}
}

// The recovery SQL in connector_unchecked's suggestion is pasted by an
// operator: the publication is quoted as an identifier and the slot as a
// string literal, so a name that needs quoting still makes valid SQL.
func TestConnectorUnchecked_QuotesTheRecoverySQL(t *testing.T) {
	is := is.New(t)
	pp := Params{Pipeline: "p", Connector: "c", JournalDir: "/j", ConduitSlot: "slot'x", ConduitPublication: `Conduit Pub"1`}
	for _, err := range []error{connectorUnchecked(pp, "x"), uncheckedAfterStop(pp, "x")} {
		is.True(strings.Contains(suggestion(err), `SELECT pg_drop_replication_slot('slot''x'); DROP PUBLICATION IF EXISTS "Conduit Pub""1";`))
	}
}
