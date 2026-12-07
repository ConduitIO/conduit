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

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/goccy/go-json"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/matryer/is"
)

// fakeCatalog answers the reads of Prepare's Debezium check and of Continue
// from a mutable model of the catalog. It is a unit-test stand-in for
// Postgres so that the call sites of the checks can be held by tests
// guardmut runs; the cutover_pg and cutover_dbz suites run the same reads
// against real servers.
type fakeCatalog struct {
	mu sync.Mutex
	// pubTables are the tables of Debezium's publication.
	pubTables []Table
	catalog   []Table
	plugin    string
	// walsender streams Debezium's slot; nil is inactive.
	walsender *WalsenderIdentity
	// hidden hides backend_start (a role without pg_read_all_stats).
	hidden bool
	// flush is the slot's confirmed_flush_lsn; "" is 0/200.
	flush string
	// emitErr fails pg_logical_emit_message; emitted counts the calls.
	emitErr error
	emitted int
}

func (f *fakeCatalog) setWalsender(w *WalsenderIdentity) {
	f.edit(func(c *fakeCatalog) { c.walsender = w })
}

// edit changes the model under its lock (the fake worker's handler runs on
// another goroutine).
func (f *fakeCatalog) edit(fn func(*fakeCatalog)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeCatalog) rows(sql string) [][]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(sql, "LEFT JOIN pg_stat_activity"):
		if f.walsender == nil {
			return [][]any{{nil, nil, true}}
		}
		if f.hidden {
			return [][]any{{f.walsender.PID, nil, false}}
		}
		return [][]any{{f.walsender.PID, f.walsender.BackendStart, true}}
	case strings.Contains(sql, "FROM pg_replication_slots WHERE slot_name"):
		var pid any
		if f.walsender != nil {
			pid = f.walsender.PID
		}
		flush := f.flush
		if flush == "" {
			flush = "0/200"
		}
		return [][]any{{"dbz", f.plugin, "logical", "inventory", false, f.walsender != nil, false, pid, flush, "0/100", "reserved", nil}}
	case strings.Contains(sql, "pg_publication_namespace"):
		return [][]any{{""}}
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

func (f *fakeCatalog) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Contains(sql, "pg_logical_emit_message") {
		f.emitted++
		return pgconn.CommandTag{}, f.emitErr
	}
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

// handoffFixture is a cutover past slot_created (C = 0/100) whose Debezium
// captures public.a and public.b through a FOR TABLE publication, with a fake
// worker that serves the connector's status, live config and offset, and
// counts stop requests. A RUNNING connector's slot is streamed by
// fixtureWalsender, the identity the journal recorded. PUT /stop stops it:
// the status turns STOPPED with no task and the walsender exits; afterStop,
// when set, runs before the response.
type handoffFixture struct {
	cat       *fakeCatalog
	p         *Prepared
	d         DebeziumParams
	stops     *atomic.Int32
	mu        sync.Mutex
	status    string
	config    map[string]string
	afterStop func(*handoffFixture)
}

var fixtureWalsender = &WalsenderIdentity{PID: 42, BackendStart: "2026-12-05 10:00:00+00"}

func (f *handoffFixture) setConfig(k, v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.config[k] = v
}

func (f *handoffFixture) setStatus(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = s
}

func newHandoffFixture(t *testing.T, step Step, status string) *handoffFixture {
	t.Helper()
	a, b := Table{"public", "a"}, Table{"public", "b"}
	f := &handoffFixture{
		cat:    &fakeCatalog{pubTables: []Table{a, b}, catalog: []Table{a, b}, plugin: "pgoutput"},
		stops:  &atomic.Int32{},
		status: status,
		config: map[string]string{
			"name": "c", "connector.class": "io.debezium.connector.postgresql.PostgresConnector",
			"table.include.list": `public\.a,public\.b`, "database.password": "secret", keyProducerOverrideAcks: "all",
		},
	}
	if status == stateRunning {
		f.cat.walsender = fixtureWalsender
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
			_, _ = w.Write([]byte(`{"offsets":[{"partition":{"server":"c"},"offset":{"lsn_proc":512,"lsn_commit":512,"lsn":512,"txId":7,"ts_usec":1760000000000000}}]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config"):
			f.mu.Lock()
			defer f.mu.Unlock()
			b, _ := json.Marshal(f.config)
			_, _ = w.Write(b)
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/stop"):
			f.stops.Add(1)
			f.setStatus(stateStopped)
			f.cat.setWalsender(nil)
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
	j := &Journal{
		Pipeline: "p", Step: step,
		Debezium: JournalDebezium{
			Connector: "c", SlotName: "dbz", PublicationName: "dbzpub", Plugin: "pgoutput", Walsender: fixtureWalsender,
			Config: &JournalConfig{Name: "c", Config: redactConfig(f.config), Redacted: true},
		},
		Publication: JournalPublication{Name: "conduitpub", Tables: []Table{a, b}},
	}
	if !step.Before(StepWaited) {
		j.Debezium.Waited = &JournalWaited{LSNCommit: "0/200", Flush: "0/200", At: time.Now()}
	}
	f.p = &Prepared{
		Journal: j, C: 0x100, Server: ServerInfo{VersionNum: 160000}, reads: f.cat, Session: &Session{},
		params: Params{
			Pipeline: "p", Connector: "c", DebeziumSlot: "dbz", DebeziumPublication: "dbzpub", JournalDir: t.TempDir(),
			ConduitSlot: "conduit", ConduitPublication: "conduitpub",
		},
	}
	f.d = DebeziumParams{Connect: cl, Server: "c", StopConnector: true, Poll: time.Millisecond, WaitTimeout: 5 * time.Second, StopTimeout: 5 * time.Second}
	return f
}

const (
	reasonNotCaptured      = "postgres.import.tables_not_captured"
	reasonConnectorChanged = "migrate.kafka_connect.connector_changed"
	reasonSkips            = "migrate.kafka_connect.failure_skips_records"
	reasonNotStreaming     = "migrate.kafka_connect.connector_not_streaming"
)

// The happy path through the fake: the wait passes, the pass is checked, the
// CLI stops the connector, the scope check passes, handed_off is journalled
// with the final offset; a re-run reports from the journal.
func TestContinue_FakeFlow(t *testing.T) {
	is := is.New(t)
	f := newHandoffFixture(t, StepWaiting, stateRunning)
	obs, err := f.p.Continue(context.Background(), f.d)
	is.NoErr(err)
	is.Equal(f.stops.Load(), int32(1))
	is.Equal(f.p.Journal.Step, StepHandedOff)
	is.Equal(obs.StoppedBy, stoppedByCLI)
	is.Equal(obs.Lc.String(), "0/200")
	is.Equal(obs.TxID, uint32(7))
	is.Equal(f.p.Journal.Debezium.Waited.LSNCommit, "0/200")
	is.Equal(f.p.Journal.Debezium.Config.Config["database.password"], secretRedacted)

	obs2, err := f.p.Continue(context.Background(), f.d) // STOPPED still: reports
	is.NoErr(err)
	is.Equal(obs2.Lc, obs.Lc)
	f.setStatus(stateRunning) // resumed after the handoff: never two writers
	_, err = f.p.Continue(context.Background(), f.d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_running")
}

// The operator stops Debezium; the CLI never does without --stop-connector.
// A STOPPED connector with no task is accepted whoever stopped it.
func TestContinue_FakeStoppedByTheOperator(t *testing.T) {
	is := is.New(t)
	f := newHandoffFixture(t, StepWaited, stateRunning)
	f.d.StopConnector = false
	f.d.StopTimeout = 50 * time.Millisecond
	_, err := f.p.Continue(context.Background(), f.d)
	is.Equal(reason(err), "migrate.kafka_connect.stop_timeout")
	is.True(strings.Contains(suggestion(err), "--stop-connector"))
	is.Equal(f.stops.Load(), int32(0))
	is.Equal(f.p.Journal.Step, StepHandingOff)

	f.setStatus(stateStopped)
	f.cat.setWalsender(nil)
	obs, err := f.p.Continue(context.Background(), f.d)
	is.NoErr(err)
	is.Equal(obs.StoppedBy, stoppedByOperator)
	is.Equal(f.stops.Load(), int32(0))
}

// A PAUSED connector is not stopped, and the CLI does not stop it: the
// handoff waits and ends in stop_timeout.
func TestContinue_FakePausedIsNotStopped(t *testing.T) {
	is := is.New(t)
	f := newHandoffFixture(t, StepWaited, "PAUSED")
	f.d.StopTimeout = 50 * time.Millisecond
	_, err := f.p.Continue(context.Background(), f.d)
	is.Equal(reason(err), "migrate.kafka_connect.stop_timeout")
	is.Equal(f.stops.Load(), int32(0))
	is.Equal(f.p.Journal.Step, StepHandingOff)
}

// Invariant 3: the pass is accepted only when the walsender is Prepare's at
// both reads around the config read, and the live config passes the
// failure-mode refusals and equals Prepare's (design doc 20261204).
func TestCheckPass(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*handoffFixture)
		reason string
	}{
		"unchanged":          {func(*handoffFixture) {}, ""},
		"secret rotated":     {func(f *handoffFixture) { f.setConfig("database.password", "rotated") }, ""},
		"tolerance all left": {func(f *handoffFixture) { f.setConfig(keyErrorsTolerance, "all") }, reasonSkips},
		"acks 0 left":        {func(f *handoffFixture) { f.setConfig(keyProducerOverrideAcks, "0") }, reasonSkips},
		"failure mode skip":  {func(f *handoffFixture) { f.setConfig(keyFailureMode, "skip") }, reasonSkips},
		"config narrowed":    {func(f *handoffFixture) { f.setConfig("table.include.list", `public\.a`) }, reasonConnectorChanged},
		"task restarted": {func(f *handoffFixture) {
			f.cat.setWalsender(&WalsenderIdentity{PID: 43, BackendStart: "2026-12-05 10:01:00+00"})
		}, reasonConnectorChanged},
		"pid reused": {func(f *handoffFixture) {
			f.cat.setWalsender(&WalsenderIdentity{PID: 42, BackendStart: "2026-12-05 11:00:00+00"})
		}, reasonConnectorChanged},
		"restarted between the two reads": {func(f *handoffFixture) {
			testHookBetweenIdentityAndConfig = func() { f.cat.setWalsender(&WalsenderIdentity{PID: 43, BackendStart: "x"}) }
		}, reasonConnectorChanged},
		"not streaming": {func(f *handoffFixture) { f.cat.setWalsender(nil) }, reasonNotStreaming},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			t.Cleanup(func() { testHookBetweenIdentityAndConfig = nil })
			f := newHandoffFixture(t, StepWaiting, stateRunning)
			tc.change(f)
			_, err := f.p.Continue(context.Background(), f.d)
			if tc.reason == "" {
				is.NoErr(err)
				is.Equal(f.p.Journal.Step, StepHandedOff)
				return
			}
			is.Equal(reason(err), tc.reason)
			is.Equal(f.stops.Load(), int32(0))      // nothing stopped
			is.Equal(f.p.Journal.Step, StepWaiting) // the pass is not journalled
		})
	}
}

// The scope check after the stop (design doc 20261204, "The scope check"):
// the live config equals Prepare's and passes the failure-mode refusals,
// Debezium's publication holds exactly the journalled tables, and its
// filters still select them. A change reverted before the stop passes: it
// cost duplicates only (premise (e)).
func TestScopeCheck(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*handoffFixture)
		reason string
	}{
		"unchanged": {func(*handoffFixture) {}, ""},
		"publication dropped and re-added": {func(f *handoffFixture) {
			f.cat.edit(func(c *fakeCatalog) { c.pubTables = []Table{c.pubTables[1], c.pubTables[0]} })
		}, ""},
		"config changed and reverted": {func(f *handoffFixture) {
			f.setConfig("table.include.list", `public\.a`)
			f.setConfig("table.include.list", `public\.a,public\.b`)
		}, ""},
		"tolerance all left": {func(f *handoffFixture) { f.setConfig(keyErrorsTolerance, "all") }, reasonSkips},
		"acks override removed": {func(f *handoffFixture) {
			f.mu.Lock()
			defer f.mu.Unlock()
			delete(f.config, keyProducerOverrideAcks)
		}, reasonSkips},
		"config narrowed and left": {func(f *handoffFixture) { f.setConfig("table.include.list", `public\.a`) }, reasonConnectorChanged},
		"config key added":         {func(f *handoffFixture) { f.setConfig("skipped.operations", "u") }, reasonConnectorChanged},
		"table dropped from publication": {func(f *handoffFixture) {
			f.cat.edit(func(c *fakeCatalog) { c.pubTables = c.pubTables[:1] })
		}, reasonNotCaptured},
		// Debezium's patterns match case-insensitively, so Public.a is selected.
		"new table the filter selects": {func(f *handoffFixture) {
			f.cat.edit(func(c *fakeCatalog) { c.catalog = append(c.catalog, Table{"Public", "a"}) })
		}, reasonNotCaptured},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			f := newHandoffFixture(t, StepWaited, stateRunning)
			f.afterStop = tc.change
			_, err := f.p.Continue(context.Background(), f.d)
			is.Equal(f.stops.Load(), int32(1))
			if tc.reason == "" {
				is.NoErr(err)
				is.Equal(f.p.Journal.Step, StepHandedOff)
				return
			}
			is.Equal(reason(err), tc.reason)
			if tc.reason != reasonSkips {
				is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
				is.True(strings.Contains(suggestion(err), "nothing is lost"))
			}
			is.Equal(f.p.Journal.Step, StepHandingOff) // no handed_off: the pipeline is not written
			is.True(f.p.Journal.Debezium.HandedOff == nil)
		})
	}
}

// A decoderbufs Debezium reads no publication: only its filters are checked.
func TestScopeCheck_Decoderbufs(t *testing.T) {
	is := is.New(t)
	f := newHandoffFixture(t, StepHandingOff, stateStopped)
	f.cat.plugin = pluginDecoderbufs
	f.p.Journal.Debezium.Plugin = pluginDecoderbufs
	f.cat.pubTables = nil
	is.NoErr(f.p.scopeCheck(context.Background(), f.d))
	f.cat.catalog = append(f.cat.catalog, Table{"PUBLIC", "B"})
	is.Equal(reason(f.p.scopeCheck(context.Background(), f.d)), reasonNotCaptured)
}

// Invariant 3: Prepare's reads of Debezium (identity, config, identity) are
// refused or recorded before anything is written; on a re-run once C may
// exist they are compared with the journal; past the pass they are ignored.
func TestAcceptDebeziumAtPrepare(t *testing.T) {
	good := map[string]string{"table.include.list": `public\.a`, keyProducerOverrideAcks: "all"}
	other := &WalsenderIdentity{PID: 43, BackendStart: "2026-12-05 10:01:00+00"}
	reads := func(first, second *WalsenderIdentity, cfg map[string]string) debeziumAtPrepare {
		return debeziumAtPrepare{first: first, second: second, config: cfg}
	}
	with := func(k, v string) map[string]string { m := maps.Clone(good); m[k] = v; return m }
	for name, tc := range map[string]struct {
		step   Step
		marker bool
		plugin string
		r      debeziumAtPrepare
		reason string
	}{
		"fresh, recorded":              {StepPreflight, false, "pgoutput", reads(fixtureWalsender, fixtureWalsender, good), ""},
		"fresh, read failed":           {StepPreflight, false, "pgoutput", debeziumAtPrepare{err: identityMismatch("x")}, "migrate.kafka_connect.identity_mismatch"},
		"fresh, tolerance all":         {StepPreflight, false, "pgoutput", reads(fixtureWalsender, fixtureWalsender, with(keyErrorsTolerance, "all")), reasonSkips},
		"fresh, no acks override":      {StepPreflight, false, "pgoutput", reads(fixtureWalsender, fixtureWalsender, map[string]string{}), reasonSkips},
		"fresh, restarted during read": {StepPreflight, false, "pgoutput", reads(fixtureWalsender, other, good), reasonConnectorChanged},
		"fresh, not streaming":         {StepPublication, false, "pgoutput", reads(nil, nil, good), reasonNotStreaming},
		"fresh, marker unsupported":    {StepPreflight, true, pluginDecoderbufs, reads(fixtureWalsender, fixtureWalsender, good), "migrate.kafka_connect.cutover_marker_unsupported"},
		"fresh, marker supported":      {StepPreflight, true, "pgoutput", reads(fixtureWalsender, fixtureWalsender, good), ""},
		"re-run, same":                 {StepWaiting, false, "pgoutput", reads(fixtureWalsender, fixtureWalsender, good), ""},
		"re-run, restarted since":      {StepSlotCreated, false, "pgoutput", reads(other, other, good), reasonConnectorChanged},
		"re-run, config changed":       {StepCreatingSlot, false, "pgoutput", reads(fixtureWalsender, fixtureWalsender, with("snapshot.mode", "always")), reasonConnectorChanged},
		"past the pass, ignored":       {StepHandingOff, false, "pgoutput", debeziumAtPrepare{err: identityMismatch("x")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			j := &Journal{Pipeline: "p", Step: tc.step}
			if !tc.step.Before(StepCreatingSlot) {
				j.Debezium = JournalDebezium{Walsender: fixtureWalsender, Plugin: "pgoutput", Config: &JournalConfig{Name: "c", Config: redactConfig(good), Redacted: true}}
			}
			p := &Prepared{Journal: j, params: Params{Pipeline: "p", Connector: "c", JournalDir: t.TempDir(), EmitCutoverMarker: tc.marker}}
			err := p.acceptDebeziumAtPrepare(context.Background(), nil, tc.r, tc.plugin)
			if tc.reason != "" {
				is.Equal(reason(err), tc.reason)
				return
			}
			is.NoErr(err)
			if tc.step.Before(StepCreatingSlot) {
				is.Equal(*j.Debezium.Walsender, *fixtureWalsender)
				is.Equal(j.Debezium.Plugin, tc.plugin)
				is.Equal(j.Debezium.Config.Config, redactConfig(good))
			}
		})
	}
}

// The walsender identity: none, hidden by privileges (refused), and gone
// between the two views for a role that can see it (none).
func TestReadWalsender(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	cat := &fakeCatalog{walsender: fixtureWalsender}
	w, err := readWalsender(ctx, cat, "dbz")
	is.NoErr(err)
	is.Equal(*w, *fixtureWalsender)
	cat.hidden = true
	_, err = readWalsender(ctx, cat, "dbz")
	is.Equal(reason(err), "migrate.kafka_connect.walsender_identity_unreadable")
	is.True(strings.Contains(suggestion(err), "pg_read_all_stats"))
	cat.walsender = nil
	w, err = readWalsender(ctx, cat, "dbz")
	is.NoErr(err)
	is.True(w == nil)
}

// A marker that cannot be written is coded, never a timeout, and nothing is
// stopped. Written markers are counted.
func TestWaitForDebezium_Markers(t *testing.T) {
	is := is.New(t)
	f := newHandoffFixture(t, StepWaiting, stateRunning)
	f.p.params.EmitCutoverMarker = true
	f.cat.emitErr = cerrors.New("permission denied for function pg_logical_emit_message")
	_, err := f.p.Continue(context.Background(), f.d)
	is.Equal(reason(err), "migrate.kafka_connect.cutover_marker_failed")
	is.Equal(f.stops.Load(), int32(0))

	f.cat.emitErr = nil
	obs, err := f.p.Continue(context.Background(), f.d)
	is.NoErr(err)
	is.True(obs.MarkersSent >= 1)
	is.Equal(f.cat.emitted, 2)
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

func TestDecideCapturedUnchanged(t *testing.T) {
	is := is.New(t)
	a, b := Table{"public", "a"}, Table{"public", "b"}
	dotSchema, dotName := Table{"rr7.x", "y"}, Table{"rr7", "x.y"}
	is.NoErr(decideCapturedUnchanged([]Table{a, b}, []Table{b, a}))
	err := decideCapturedUnchanged([]Table{a, b}, []Table{a})
	is.Equal(reason(err), reasonNotCaptured)
	is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
	is.Equal(reason(decideCapturedUnchanged([]Table{a}, []Table{a, b})), reasonNotCaptured)
	is.Equal(reason(decideCapturedUnchanged([]Table{dotSchema}, []Table{dotName})), reasonNotCaptured)
}
