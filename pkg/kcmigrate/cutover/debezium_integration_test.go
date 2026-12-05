//go:build cutover_dbz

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
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conduitio/conduit-connector-postgres/source/dbzoffset"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/goccy/go-json"
	"github.com/jackc/pgx/v5"
	"github.com/matryer/is"
)

// These tests run against a real Postgres and a real Kafka Connect with
// Debezium (testdata/docker-compose.yml, or any stack with Debezium 2.7 or
// later). A missing variable is a failure, never a skip.
//
//	CUTOVER_PG_URL=postgres://postgres:postgres@127.0.0.1:<port>/inventory
//	CUTOVER_CONNECT_URL=http://127.0.0.1:<port>
//	go test -tags cutover_dbz ./pkg/kcmigrate/cutover
func dbzURLs(t testing.TB) (pg, connect string) {
	t.Helper()
	pg, connect = os.Getenv("CUTOVER_PG_URL"), os.Getenv("CUTOVER_CONNECT_URL")
	if pg == "" || connect == "" {
		t.Fatal("INFRA: CUTOVER_PG_URL and CUTOVER_CONNECT_URL must be set (see testdata/docker-compose.yml)")
	}
	return pg, connect
}

type denv struct {
	t       *testing.T
	admin   *pgx.Conn
	connect *connectrest.Client
	url     string
	curl    string
	id      string
	dir     string
	version int
	table   string
	p       Params
}

func newDenv(t *testing.T) *denv {
	t.Helper()
	ctx := context.Background()
	pgu, cu := dbzURLs(t)
	admin, err := pgx.Connect(ctx, pgu)
	if err != nil {
		t.Fatalf("INFRA: %v", err)
	}
	cl, err := connectrest.New(cu, nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &denv{t: t, admin: admin, connect: cl, url: pgu, curl: cu, dir: t.TempDir()}
	e.id = fmt.Sprintf("d%d", time.Now().UnixNano()%1_000_000_000)
	e.table = e.id + "_orders"
	if err := admin.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&e.version); err != nil {
		t.Fatal(err)
	}
	e.exec("CREATE TABLE " + e.table + " (id serial primary key, v text)")

	cfg := map[string]string{
		"connector.class":   "io.debezium.connector.postgresql.PostgresConnector",
		"database.hostname": "pg", "database.port": "5432", "database.user": dbzPGCredential, "database.password": dbzPGCredential,
		"database.dbname": "inventory", "topic.prefix": e.id, "plugin.name": "pgoutput",
		"slot.name": e.id + "_dbz", "publication.name": e.id + "_dbzpub", "publication.autocreate.mode": "filtered",
		keyTableInclude: "public." + e.table, "snapshot.mode": "never", "tasks.max": "1",
	}
	e.post("/connectors", map[string]any{"name": e.id, "config": cfg}, http.StatusCreated)
	t.Cleanup(e.cleanup)
	e.waitRunning()

	e.p = Params{
		Pipeline: "p-" + e.id, Connector: e.id, PGURL: pgu, JournalDir: e.dir, ConnectURL: cu,
		DebeziumSlot: e.id + "_dbz", DebeziumPlugin: "pgoutput",
		DebeziumPublication: e.id + "_dbzpub", DebeziumPublicationMode: PublicationModeFiltered,
		ConduitSlot: e.id + "_cdc", ConduitPublication: e.id + "_pub",
		Tables: []Table{{"public", e.table}}, SlotCreateTimeout: 30 * time.Second,
	}
	// Two committed transactions, so Debezium has an offset with lsn_commit.
	e.insert(1)
	time.Sleep(300 * time.Millisecond)
	e.insert(1)
	e.waitLc()
	return e
}

func (e *denv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.admin.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *denv) insert(n int) {
	e.t.Helper()
	for i := 0; i < n; i++ {
		e.exec("INSERT INTO " + e.table + " (v) VALUES ('x')")
	}
}

// dbzPGCredential is the user and password of the compose stack's Postgres.
const dbzPGCredential = "postgres"

// postJSON POSTs body as JSON to url.
func postJSON(ctx context.Context, url string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}

func (e *denv) post(path string, body any, want int) {
	e.t.Helper()
	resp, err := postJSON(context.Background(), e.curl+path, body)
	if err != nil {
		e.t.Fatalf("INFRA: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		raw, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("POST %s: %d %s", path, resp.StatusCode, raw)
	}
}

func (e *denv) waitRunning() {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		st, found, err := e.connect.Status(context.Background(), e.id)
		if err == nil && found && st.State == "RUNNING" && len(st.Tasks) == 1 && st.Tasks[0].State == "RUNNING" {
			if s, _ := ReadSlot(context.Background(), e.admin, e.version, e.id+"_dbz"); s != nil && s.Active {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	e.t.Fatal("the Debezium connector did not reach RUNNING with an active slot")
}

// waitLc waits for Debezium to commit an offset with lsn_commit and sets
// Params.LSNCommit from it, as the command does from its first read.
func (e *denv) waitLc() {
	e.t.Helper()
	d := DebeziumParams{Connect: e.connect, Server: e.id}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if lc, err := currentLc(context.Background(), d, e.id); err == nil && lc != nil {
			e.p.LSNCommit = *lc
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	e.t.Fatal("Debezium committed no offset with lsn_commit")
}

func (e *denv) cleanup() {
	ctx := context.Background()
	_ = e.connect.Delete(ctx, e.id)
	for _, s := range []string{e.p.ConduitSlot, e.id + "_dbz"} {
		for i := 0; i < 100; i++ {
			if _, err := e.admin.Exec(ctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1", s); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	_, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+e.id+"_pub")
	_, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+e.id+"_dbzpub")
	_, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS "+e.table)
	_ = e.admin.Close(ctx)
}

// commits writes a row every 100 ms until stopped, so Debezium keeps
// committing offsets.
func (e *denv) commits() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := pgx.Connect(ctx, e.url)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		for ctx.Err() == nil {
			_, _ = c.Exec(ctx, "INSERT INTO "+e.table+" (v) VALUES ('w')")
			time.Sleep(100 * time.Millisecond)
		}
	}()
	return func() { cancel(); <-done }
}

func (e *denv) dparams() DebeziumParams {
	return DebeziumParams{
		Connect: e.connect, Server: e.id, StopConnector: true,
		WaitTimeout: 30 * time.Second, StopTimeout: 30 * time.Second, Poll: 200 * time.Millisecond,
	}
}

func (e *denv) mustPrepare() *Prepared {
	e.t.Helper()
	p, err := Prepare(context.Background(), e.p)
	if err != nil {
		e.t.Fatalf("Prepare: %v", err)
	}
	return p
}

func (e *denv) status() connectrest.Status {
	e.t.Helper()
	st, found, err := e.connect.Status(context.Background(), e.id)
	if err != nil || !found {
		e.t.Fatalf("status: %v %v", found, err)
	}
	return st
}

// The whole Debezium side, against a real Debezium: wait until its committed
// offset and its slot pass C, save the config, stop it, observe it.
func TestContinue_Flow(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()

	p := e.mustPrepare()
	defer p.Close(ctx)
	obs, err := p.Continue(ctx, e.dparams())
	is.NoErr(err)
	stop()

	is.True(obs.Lc >= p.C)
	is.True(obs.FStop >= p.C)
	is.True(obs.FlushAtWait >= p.C)
	st := e.status()
	is.Equal(st.State, "STOPPED")
	is.Equal(len(st.Tasks), 0) // observed stopped: no task left

	// Debezium's slot is inactive, and the final offset parses with the
	// connector's own code and has Lc = obs.Lc.
	s, err := ReadSlot(ctx, e.admin, e.version, e.id+"_dbz")
	is.NoErr(err)
	is.True(s != nil && !s.Active)
	off, err := dbzoffset.ParseOffset(obs.Offset)
	is.NoErr(err)
	is.Equal(off.LSNCommit, obs.Lc)

	// The journal: stopped, the config redacted, the method recorded.
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepStopped)
	is.Equal(j.Debezium.StopMethod, "stop")
	is.True(j.Debezium.Config != nil && j.Debezium.Config.Redacted)
	is.Equal(j.Debezium.Config.Config["database.password"], "<redacted>")
	is.Equal(j.Debezium.Config.Config["database.user"], dbzPGCredential)
	is.Equal(j.Debezium.Stop.FStop, obs.FStop.String())

	// A re-run past stopped only reports, and refuses nothing.
	p.Close(ctx)
	p2 := e.mustPrepare()
	defer p2.Close(ctx)
	obs2, err := p2.Continue(ctx, e.dparams())
	is.NoErr(err)
	is.Equal(obs2.FStop, obs.FStop)
	is.Equal(obs2.Lc, obs.Lc)
}

// An idle database commits nothing: the wait times out with cutover_timeout,
// Debezium is untouched and still running, and once it commits again the re-run
// continues from the journal.
func TestContinue_IdleTimeout_ThenResumes(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	p := e.mustPrepare()
	d := e.dparams()
	d.WaitTimeout = 2 * time.Second
	_, err := p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.cutover_timeout")
	is.True(strings.Contains(suggestion(err), "nothing was stopped"))
	is.Equal(e.status().State, "RUNNING") // Debezium was not touched
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepWaiting)
	p.Close(ctx)

	// Two separate transactions, as the fix text says, then the re-run.
	e.insert(1)
	time.Sleep(300 * time.Millisecond)
	e.insert(1)
	p2 := e.mustPrepare()
	defer p2.Close(ctx)
	d.WaitTimeout = 30 * time.Second
	obs, err := p2.Continue(ctx, d)
	is.NoErr(err)
	is.True(obs.Lc >= p2.C)
	is.Equal(e.status().State, "STOPPED")
}

// Without --stop-connector the cutover never stops Debezium: a running
// connector is connector_running, left running, and the journal is resumable.
func TestContinue_WithoutStopConnector_RefusesARunningConnector(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	defer p.Close(ctx)
	d := e.dparams()
	d.StopConnector = false
	_, err := p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_running")
	stop()
	is.Equal(e.status().State, "RUNNING") // not stopped behind the operator's back
	j, _ := ReadJournal(e.dir, e.p.Pipeline)
	is.Equal(j.Step, StepStopping)

	// The operator stops it by hand: the re-run cannot check a connector it
	// did not stop (round 9 on #3591) and refuses. With --stop-connector it
	// is refused too: the cutover never adopts a stop it did not make.
	is.NoErr(e.connect.Stop(ctx, e.id))
	is.NoErr(e.connect.WaitStopped(ctx, e.id, 30*time.Second, 100*time.Millisecond))
	_, err = p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
	d.StopConnector = true
	_, err = p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
	j, _ = ReadJournal(e.dir, e.p.Pipeline)
	is.Equal(j.Step, StepStopping)
}

// A connector someone resumed after the stop is refused: never two writers.
func TestContinue_RestartedAfterStop_Refused(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	p := e.mustPrepare()
	_, err := p.Continue(ctx, e.dparams())
	stop()
	is.NoErr(err)
	p.Close(ctx)

	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, e.curl+"/connectors/"+e.id+"/resume", nil)
	resp, err := http.DefaultClient.Do(req)
	is.NoErr(err)
	resp.Body.Close()

	p2 := e.mustPrepare()
	defer p2.Close(ctx)
	_, err = p2.Continue(ctx, e.dparams())
	is.Equal(reason(err), "migrate.kafka_connect.connector_running")
}

// The journal says stopping and the connector is STOPPED (the CLI died after
// the stop call): the re-run did not see that stop and refuses it
// (connector_unchecked, round 10 on #3591), and the recovery in the refusal
// finishes the cutover. With the connector still RUNNING (the CLI died before
// the call): the re-run checks it and stops it.
func TestContinue_ResumesAtStopping(t *testing.T) {
	for _, alreadyStopped := range []bool{true, false} {
		t.Run(fmt.Sprintf("already stopped=%v", alreadyStopped), func(t *testing.T) {
			e := newDenv(t)
			is := is.New(t)
			ctx := context.Background()
			stop := e.commits()
			defer stop()
			p := e.mustPrepare()
			_, err := p.Continue(ctx, e.dparams())
			is.NoErr(err)
			stop()
			c := p.C
			j := *p.Journal
			p.Close(ctx)

			// Rewind to what a kill between the journal write and the observation leaves.
			j.Step, j.Debezium.Stop = StepStopping, nil
			is.NoErr(j.Write(e.dir))
			if !alreadyStopped {
				req, _ := http.NewRequestWithContext(ctx, http.MethodPut, e.curl+"/connectors/"+e.id+"/resume", nil)
				resp, err := http.DefaultClient.Do(req)
				is.NoErr(err)
				resp.Body.Close()
				e.waitRunning()

				// The resume started a new task, which a real kill before the
				// stop request does not: the walsender is not the one the wait
				// began with, and the re-run refuses with Debezium running.
				p1 := e.mustPrepare()
				_, err = p1.Continue(ctx, e.dparams())
				is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
				is.Equal(e.status().State, "RUNNING")
				p1.Close(ctx)

				// What the kill leaves: the task the wait began with still streams.
				j.Debezium.WalsenderPID = e.walsender()
				is.NoErr(j.Write(e.dir))
			} else {
				is.True(j.Debezium.StopRequested)
				p1 := e.mustPrepare()
				_, err = p1.Continue(ctx, e.dparams())
				is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
				is.True(strings.Contains(err.Error(), "earlier run"))
				p1.Close(ctx)
				e.recoverUnchecked(err)
				return
			}
			p2 := e.mustPrepare()
			defer p2.Close(ctx)
			obs, err := p2.Continue(ctx, e.dparams())
			is.NoErr(err)
			is.Equal(p2.C, c)
			is.True(obs.FStop >= c)
			is.Equal(e.status().State, "STOPPED")
			j2, err := ReadJournal(e.dir, e.p.Pipeline)
			is.NoErr(err)
			is.Equal(j2.Step, StepStopped)
		})
	}
}

// Invariant 3: a journal from an earlier build that recorded the delete stop
// method, resumed at stopping with the connector running, is refused against a
// real worker: the connector is neither deleted nor stopped.
func TestContinue_ResumedAtStopping_JournalledDeleteRefused(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	_, err := p.Continue(ctx, e.dparams())
	is.NoErr(err)
	stop()
	j := *p.Journal
	p.Close(ctx)

	j.Step, j.Debezium.Stop, j.Debezium.StopMethod = StepStopping, nil, "delete"
	is.NoErr(j.Write(e.dir))
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, e.curl+"/connectors/"+e.id+"/resume", nil)
	resp, err := http.DefaultClient.Do(req)
	is.NoErr(err)
	resp.Body.Close()
	e.waitRunning()

	p2 := e.mustPrepare()
	defer p2.Close(ctx)
	_, err = p2.Continue(ctx, e.dparams())
	is.Equal(reason(err), "migrate.kafka_connect.stop_unsupported")
	st, found, serr := e.connect.Status(ctx, e.id)
	is.NoErr(serr)
	is.True(found)                // not deleted
	is.Equal(st.State, "RUNNING") // not stopped either
	j2, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j2.Step, StepStopping) // the journal did not move
}

// debeziumCaptures starts a filtered-mode Debezium connector with the lists of
// f and returns the tables of its publication, the set Debezium captures. It
// is the reference ResolveTables is compared with: nothing about Debezium's
// pattern syntax is assumed here.
func (e *denv) debeziumCaptures(t *testing.T, name string, tc TableFilter) []Table {
	t.Helper()
	ctx := context.Background()
	cfg := map[string]string{
		"connector.class":   "io.debezium.connector.postgresql.PostgresConnector",
		"database.hostname": "pg", "database.port": "5432", "database.user": dbzPGCredential, "database.password": dbzPGCredential,
		"database.dbname": "inventory", "topic.prefix": name, "plugin.name": "pgoutput",
		"slot.name": name + "_s", "publication.name": name + "_p", "publication.autocreate.mode": "filtered",
		"snapshot.mode": "no_data", "tasks.max": "1",
	}
	for k, v := range map[string]string{
		keySchemaInclude: tc.SchemaInclude, keySchemaExclude: tc.SchemaExclude,
		keyTableInclude: tc.TableInclude, keyTableExclude: tc.TableExclude,
	} {
		if v != "" {
			cfg[k] = v
		}
	}
	e.post("/connectors", map[string]any{"name": name, "config": cfg}, http.StatusCreated)
	t.Cleanup(func() {
		_ = e.connect.Delete(ctx, name)
		for i := 0; i < 100; i++ {
			if _, err := e.admin.Exec(ctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1", name+"_s"); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		_, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+name+"_p")
	})
	var captured []Table
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := e.admin.Query(ctx, "SELECT schemaname, tablename FROM pg_publication_tables WHERE pubname = $1 ORDER BY 1, 2", name+"_p")
		if err != nil {
			t.Fatal(err)
		}
		captured = nil
		for rows.Next() {
			var tb Table
			if err := rows.Scan(&tb.Schema, &tb.Name); err != nil {
				t.Fatal(err)
			}
			captured = append(captured, tb)
		}
		rows.Close()
		if len(captured) > 0 {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	return captured
}

// ResolveTables must select what Debezium captures. The expected set is not
// written down here: a real Debezium 3.2 connector in filtered mode is given
// each list and the tables in its publication are compared with ResolveTables.
// With a mixed-case list the old case-sensitive match returned one table where
// Debezium captured two. CheckCapturedTables accepts the same pairs.
func TestResolveTables_AgreesWithARealDebezium(t *testing.T) {
	e := newDenv(t)
	ctx := context.Background()
	mixed, other := "Mx_"+e.id, e.id+"_items"
	e.exec(`CREATE TABLE public."` + mixed + `" (id int primary key)`)
	e.exec(`CREATE TABLE public.` + other + ` (id int primary key)`)
	e.exec(`CREATE SCHEMA "Sc_` + e.id + `"`)
	e.exec(`CREATE TABLE "Sc_` + e.id + `".t (id int primary key)`)
	// Debezium's SystemTablesPredicate never captures a table named
	// spatial_ref_sys (any case, any schema): the schema-only case below
	// selects t and not this one.
	e.exec(`CREATE TABLE "Sc_` + e.id + `".spatial_ref_sys (id int primary key)`)
	// Debezium trims each entry with Java's String.trim() (code points up to
	// U+0020 only): it captured u and v for `u,v\x1f`, and the table "t\u00a0"
	// for `t\u00a0`, where strings.TrimSpace dropped v and selected t.
	nbsp := e.id + "t\u00a0"
	for _, n := range []string{e.id + "t", nbsp, e.id + "u", e.id + "v"} {
		e.exec(`CREATE TABLE public."` + n + `" (id int primary key)`)
	}
	t.Cleanup(func() {
		_, _ = e.admin.Exec(ctx, `DROP TABLE IF EXISTS public."`+mixed+`", public.`+other)
		_, _ = e.admin.Exec(ctx, `DROP SCHEMA IF EXISTS "Sc_`+e.id+`" CASCADE`)
		_, _ = e.admin.Exec(ctx, `DROP TABLE IF EXISTS public."`+e.id+`t", public."`+nbsp+`", public."`+e.id+`u", public."`+e.id+`v"`)
	})
	for i, tc := range []TableFilter{
		{TableInclude: "PUBLIC." + strings.ToUpper(mixed) + ",public." + strings.ToUpper(other)},
		{TableInclude: "public." + strings.ToLower(mixed) + "|public\\." + e.id + "_.*"},
		{TableInclude: " sc_" + e.id + "\\.T , PUBLIC\\." + strings.ToUpper(other) + " ,"},
		{SchemaInclude: "SC_" + e.id},
		{SchemaInclude: "public", TableInclude: "public\\.(" + mixed + "|" + other + ")"},
		{TableExclude: "(?i)public\\." + e.id + "_orders|sc_" + e.id + ".*|public\\.mx_" + e.id},
		{TableInclude: "public\\." + e.id + "u,public\\." + e.id + "v\x1f"},
		{TableInclude: "\x05public\\." + nbsp},
	} {
		name := fmt.Sprintf("%s_%d", e.id, i)
		captured := e.debeziumCaptures(t, name, tc)
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			is := is.New(t)
			is.True(len(captured) > 0) // Debezium created its filtered publication
			got, err := ResolveTables(ctx, e.admin, tc)
			is.NoErr(err)
			// Debezium's filter sees every table in the database; ours does too.
			// Compare only the tables of this test and the pre-existing ones alike.
			is.Equal(got, captured)
			is.NoErr(CheckCapturedTables(ctx, e.admin, name+"_p", PublicationModeFiltered, got))
		})
	}
	// A list that is set but holds no pattern ("," or "\t,") includes nothing:
	// in filtered mode the task fails with "No table filters found for
	// filtered publication" (PostgresReplicationConnection.
	// createOrUpdatePublicationModeFiltered), so Debezium captures no table.
	// ResolveTables read such a list as unset and selected every table; it now
	// selects none and refuses the empty set.
	for i, tc := range []TableFilter{{TableInclude: ","}, {TableInclude: "\t,"}, {SchemaInclude: ","}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			is := is.New(t)
			name := fmt.Sprintf("%s_e%d", e.id, i)
			e.startConnector(t, name, "filtered", tc)
			is.True(strings.Contains(e.taskTrace(t, name), "No table filters found for filtered publication"))
			got, err := ResolveTables(ctx, e.admin, tc)
			is.Equal(reason(err), "postgres.import.tables_not_captured")
			is.Equal(len(got), 0)
		})
	}
}

// getJSON GETs path from the Connect worker and decodes the body into v.
func (e *denv) getJSON(path string, v any) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, e.curl+path, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return cerrors.Errorf("GET %s: %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

// startConnector starts a Debezium connector named name with the lists of tc
// and the given publication.autocreate.mode, and removes it, its slot and its
// publication at cleanup.
func (e *denv) startConnector(t *testing.T, name, mode string, tc TableFilter) {
	t.Helper()
	ctx := context.Background()
	cfg := map[string]string{
		"connector.class":   "io.debezium.connector.postgresql.PostgresConnector",
		"database.hostname": "pg", "database.port": "5432", "database.user": dbzPGCredential, "database.password": dbzPGCredential,
		"database.dbname": "inventory", "topic.prefix": name, "plugin.name": "pgoutput",
		"slot.name": name + "_s", "publication.name": name + "_p", "publication.autocreate.mode": mode,
		"snapshot.mode": "no_data", "tasks.max": "1",
	}
	for k, v := range map[string]string{
		keySchemaInclude: tc.SchemaInclude, keySchemaExclude: tc.SchemaExclude,
		keyTableInclude: tc.TableInclude, keyTableExclude: tc.TableExclude,
	} {
		if v != "" {
			cfg[k] = v
		}
	}
	e.post("/connectors", map[string]any{"name": name, "config": cfg}, http.StatusCreated)
	t.Cleanup(func() {
		_ = e.connect.Delete(ctx, name)
		for i := 0; i < 100; i++ {
			if _, err := e.admin.Exec(ctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1", name+"_s"); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		_, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+name+"_p")
	})
}

// taskTrace waits for the connector's task to fail and returns its trace.
func (e *denv) taskTrace(t *testing.T, name string) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var st struct {
			Tasks []struct {
				State string `json:"state"`
				Trace string `json:"trace"`
			} `json:"tasks"`
		}
		if err := e.getJSON("/connectors/"+name+"/status", &st); err == nil && len(st.Tasks) == 1 && st.Tasks[0].State == "FAILED" {
			return st.Tasks[0].Trace
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("the task of %s did not fail", name)
	return ""
}

// taskState waits until the connector's task is RUNNING or FAILED and returns
// that state.
func (e *denv) taskState(t *testing.T, name string) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var st struct {
			Tasks []struct {
				State string `json:"state"`
			} `json:"tasks"`
		}
		if err := e.getJSON("/connectors/"+name+"/status", &st); err == nil && len(st.Tasks) == 1 &&
			(st.Tasks[0].State == "RUNNING" || st.Tasks[0].State == "FAILED") {
			return st.Tasks[0].State
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("the task of %s neither ran nor failed", name)
	return ""
}

// topicsOf returns the topics the connector has written, sorted.
func (e *denv) topicsOf(t *testing.T, name string) []string {
	t.Helper()
	var v map[string]struct {
		Topics []string `json:"topics"`
	}
	if err := e.getJSON("/connectors/"+name+"/topics", &v); err != nil {
		t.Fatal(err)
	}
	out := v[name].Topics
	slices.Sort(out)
	return out
}

// CheckCapturedTables must accept exactly when Debezium captures the computed
// set, in every publication.autocreate.mode and whatever publication exists
// before the connector starts (round 6: in all_tables, disabled and no_tables
// modes Debezium uses an existing publication as it is, so a FOR TABLE a
// publication with an a,b include list captured only a). The reference is the
// topics Debezium writes: a row goes into b and then into a, so once a's topic
// exists b's row has been through Debezium's filter. Where Debezium captures
// neither table, the row is given 15 seconds.
//
// Pinned, Debezium 3.2.4.Final on PG 16.16:
//
//	mode        no publication            FOR TABLE a        FOR ALL TABLES
//	all_tables  creates FOR ALL: a, b     used as is: a      a, b
//	disabled    task fails: none          used as is: a      a, b
//	no_tables   creates empty: none       used as is: a      a, b
//	filtered    creates from filter: a,b  rewritten: a, b    task fails: none
func TestCheckCapturedTables_AgreesWithARealDebeziumInEveryMode(t *testing.T) {
	e := newDenv(t)
	ctx := context.Background()
	want := map[string]map[string]int{ // tables captured (of a, b), by mode and publication
		PublicationModeAllTables: {"missing": 2, "narrow": 1, "all": 2},
		PublicationModeDisabled:  {"missing": 0, "narrow": 1, "all": 2},
		PublicationModeNoTables:  {"missing": 0, "narrow": 1, "all": 2},
		PublicationModeFiltered:  {"missing": 2, "narrow": 2, "all": 0},
	}
	i := 0
	for _, mode := range []string{PublicationModeAllTables, PublicationModeDisabled, PublicationModeNoTables, PublicationModeFiltered} {
		for _, pub := range []string{"missing", "narrow", "all"} {
			name := fmt.Sprintf("%s_m%d", e.id, i)
			i++
			t.Run(mode+"/"+pub, func(t *testing.T) {
				is := is.New(t)
				a, b := name+"a", name+"b"
				e.exec("CREATE TABLE " + a + " (id int primary key)")
				e.exec("CREATE TABLE " + b + " (id int primary key)")
				t.Cleanup(func() { _, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS "+a+", "+b) })
				switch pub {
				case "narrow":
					e.exec("CREATE PUBLICATION " + name + "_p FOR TABLE " + a)
				case "all":
					e.exec("CREATE PUBLICATION " + name + "_p FOR ALL TABLES")
				}
				tc := TableFilter{TableInclude: `public\.` + a + `,public\.` + b}
				e.startConnector(t, name, mode, tc)
				state := e.taskState(t, name)
				var topics []string
				if state == "RUNNING" {
					e.exec("INSERT INTO " + b + " VALUES (1)")
					e.exec("INSERT INTO " + a + " VALUES (1)")
					deadline := time.Now().Add(15 * time.Second)
					for time.Now().Before(deadline) {
						if topics = e.topicsOf(t, name); slices.Contains(topics, name+".public."+a) {
							break
						}
						time.Sleep(300 * time.Millisecond)
					}
				}
				t.Logf("mode=%s publication=%s task=%s topics=%v", mode, pub, state, topics)
				is.Equal(len(topics), want[mode][pub]) // the pinned observation above
				captured := len(topics) == 2

				computed, err := ResolveTables(ctx, e.admin, tc)
				is.NoErr(err)
				is.Equal(computed, []Table{{"public", a}, {"public", b}})
				err = CheckCapturedTables(ctx, e.admin, name+"_p", mode, computed)
				if captured {
					is.NoErr(err)
				} else {
					is.Equal(reason(err), "postgres.import.tables_not_captured")
				}
			})
		}
	}
}

// What Debezium 3.2.4.Final captures from a partitioned table, for a pattern
// that names the parent only and one that names the parent and its
// partitions, in all_tables mode (a FOR ALL TABLES publication) and filtered
// mode. A row is inserted through the parent (so it lands in the partition)
// and then into a plain marker table; once the marker's topic exists, the
// partition's row has been through Debezium's filter. The observations are
// logged (go test -v) and pinned below, and ResolveTables refuses both patterns: the
// publication the import creates for the parent streams the partition's rows,
// which is not what Debezium does for the parent-only pattern, and nothing
// here proves the parent-and-partitions case identical either.
func TestResolveTables_PartitionsAgainstARealDebezium(t *testing.T) {
	e := newDenv(t)
	ctx := context.Background()
	parent, plain := e.id+"_pt", e.id+"_pl"
	e.exec("CREATE TABLE public." + parent + " (id int primary key) PARTITION BY RANGE (id)")
	e.exec("CREATE TABLE public." + parent + "_1 PARTITION OF public." + parent + " FOR VALUES FROM (0) TO (1000000)")
	e.exec("CREATE TABLE public." + plain + " (id int primary key)")
	t.Cleanup(func() {
		_, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS public."+parent+" CASCADE")
		_, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS public."+plain)
	})
	row := 0
	for i, pc := range []struct{ desc, list string }{
		{"parent only", `public\.` + parent + `,public\.` + plain},
		{"parent and partitions", `public\.` + parent + `.*,public\.` + plain},
	} {
		for _, mode := range []string{"all_tables", "filtered"} {
			t.Run(pc.desc+"/"+mode, func(t *testing.T) {
				is := is.New(t)
				name := fmt.Sprintf("%s_pa%d%c", e.id, i, mode[0])
				tc := TableFilter{TableInclude: pc.list}
				e.startConnector(t, name, mode, tc)
				deadline := time.Now().Add(60 * time.Second)
				for {
					s, _ := ReadSlot(ctx, e.admin, e.version, name+"_s")
					if s != nil && s.Active {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("the connector's slot did not become active")
					}
					time.Sleep(200 * time.Millisecond)
				}
				row++
				e.exec(fmt.Sprintf("INSERT INTO public.%s VALUES (%d)", parent, row))
				e.exec(fmt.Sprintf("INSERT INTO public.%s VALUES (%d)", plain, row))
				var topics map[string]struct {
					Topics []string `json:"topics"`
				}
				marker := name + ".public." + plain
				deadline = time.Now().Add(60 * time.Second)
				for !slices.Contains(topics[name].Topics, marker) {
					if time.Now().After(deadline) {
						t.Fatalf("Debezium produced no record for the marker table (topics %v)", topics[name].Topics)
					}
					time.Sleep(300 * time.Millisecond)
					topics = nil
					_ = e.getJSON("/connectors/"+name+"/topics", &topics)
				}
				var pub []string
				rows, err := e.admin.Query(ctx, "SELECT schemaname || '.' || tablename FROM pg_publication_tables WHERE pubname = $1 ORDER BY 1", name+"_p")
				is.NoErr(err)
				for rows.Next() {
					var s string
					is.NoErr(rows.Scan(&s))
					pub = append(pub, strings.TrimPrefix(s, "public."+e.id))
				}
				rows.Close()
				var captured []string
				for _, tp := range topics[name].Topics {
					captured = append(captured, strings.TrimPrefix(tp, name+".public."+e.id))
				}
				slices.Sort(captured)
				t.Logf("Debezium 3.2.4.Final, %s, %s: topics %v; its publication lists %d tables, of this test's %v",
					mode, pc.list, captured, len(pub), slices.DeleteFunc(pub, func(s string) bool { return strings.Contains(s, ".") }))

				// Observed on PG 16.16: the parent-only pattern captured
				// nothing from the partition (in filtered mode the publication
				// lists the partition, and Debezium still drops its rows), and
				// the pattern matching the partitions captured the row under
				// the partition's own topic, never the parent's.
				is.True(!slices.Contains(captured, "_pt"))
				is.Equal(slices.Contains(captured, "_pt_1"), i == 1)

				got, err := ResolveTables(ctx, e.admin, tc)
				is.Equal(reason(err), "postgres.import.partitioned_table_unsupported")
				is.Equal(len(got), 0)
			})
		}
	}
}

// Debezium 3.2.4.Final captured rr_cb, rr_ci and rr_cx for
// `public.<id>_rr_cb,public\.<id>_rr_c[a-z&&[^b]]` (Java's intersection class),
// and the RE2 reading of that class matched none of them, so ResolveTables
// returned only rr_cb with no error: in the default all_tables mode nothing
// else catches it, and rr_ci would have left Conduit's publication. The
// pattern is refused instead, and so is the rest of Java's class syntax.
func TestResolveTables_RefusesWhatDebeziumReadsDifferently(t *testing.T) {
	e := newDenv(t)
	ctx := context.Background()
	for _, n := range []string{"cb", "ci", "cx"} {
		e.exec("CREATE TABLE public." + e.id + "_rr_" + n + " (id int primary key)")
	}
	t.Cleanup(func() {
		for _, n := range []string{"cb", "ci", "cx"} {
			_, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS public."+e.id+"_rr_"+n)
		}
	})
	for i, list := range []string{
		"public." + e.id + "_rr_cb,public\\." + e.id + "_rr_c[a-z&&[^b]]",
		"public\\." + e.id + "_rr_c[a-z&&[^b]]",
		"public\\." + e.id + "_rr_c[a[i]]",
	} {
		tc := TableFilter{TableInclude: list}
		t.Run(list, func(t *testing.T) {
			is := is.New(t)
			captured := e.debeziumCaptures(t, fmt.Sprintf("%s_rr%d", e.id, i), tc)
			if i == 0 {
				// The premise: Debezium captures all three.
				is.Equal(len(captured), 3)
			}
			got, err := ResolveTables(ctx, e.admin, tc)
			is.Equal(reason(err), "postgres.import.table_pattern_unsupported")
			is.Equal(len(got), 0)
		})
	}
}

// For the syntax the translator accepts, the tables ResolveTables selects are
// the tables Debezium captures, including the edges where RE2 reads a pattern
// differently: ASCII-only case folding (the Kelvin sign is not k, and [^k]
// matches it), ASCII \d and \w, \W matching non-ASCII, a dot that excludes
// every Java line terminator, and no folding of ss to the sharp s.
func TestResolveTables_AcceptedSyntaxAgreesWithARealDebezium(t *testing.T) {
	e := newDenv(t)
	ctx := context.Background()
	prefix := e.id + "_"
	suffixes := []string{"\u212a", "\u017f", "\u0663", "\u00e9", "B", "b", "k", "7", "a\nb", "a\rb", "a\u0085b", "a\u2028b", "axb", "strasse", "stra\u00dfe"}
	for _, s := range suffixes {
		e.exec(`CREATE TABLE public."` + prefix + s + `" (id int primary key)`)
	}
	t.Cleanup(func() {
		for _, s := range suffixes {
			_, _ = e.admin.Exec(ctx, `DROP TABLE IF EXISTS public."`+prefix+s+`"`)
		}
	})
	for i, pat := range []string{`[^k]`, `k`, `\W`, `\d`, `\w`, `a.b`, `[^b]`, `[a-c]`, `[^\d]`, `(?:a|b)`, `straSSe`, `a.?b`, `[a\-k]`} {
		tc := TableFilter{TableInclude: `public\.` + prefix + pat}
		t.Run(pat, func(t *testing.T) {
			is := is.New(t)
			captured := e.debeziumCaptures(t, fmt.Sprintf("%s_ac%d", e.id, i), tc)
			got, err := ResolveTables(ctx, e.admin, tc)
			is.NoErr(err)
			is.Equal(got, captured)
		})
	}
}

// TestHelperContinue is the child of the crash test.
func TestHelperContinue(t *testing.T) {
	raw := os.Getenv("CUTOVER_CHILD_PARAMS")
	if raw == "" {
		t.Skip("helper process")
	}
	var in struct {
		P Params
		D string
	}
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	cl, err := connectrest.New(in.D, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	p, err := Prepare(ctx, in.P)
	if err != nil {
		fmt.Fprintln(os.Stderr, "child Prepare:", err)
		os.Exit(3)
	}
	if _, err := p.Continue(ctx, DebeziumParams{Connect: cl, Server: in.P.Connector, StopConnector: true, WaitTimeout: 30 * time.Second, StopTimeout: 30 * time.Second, Poll: 100 * time.Millisecond}); err != nil {
		fmt.Fprintln(os.Stderr, "child Continue:", err)
		os.Exit(4)
	}
	time.Sleep(time.Minute)
}

// killSeed seeds the kill instants of TestContinue_KillMinus9_AtRandomInstants.
// Zero (the default) takes the clock, so every run, CI included, probes
// different instants; the seed is logged, and `-seed=<n>` replays a run.
var killSeed = flag.Uint64("seed", 0, "seed of the kill instants in TestContinue_KillMinus9_AtRandomInstants (0: from the clock)")

// killWindow is how long after its start the child may be killed. The child
// needs a few tens of ms to exec; Prepare (preflight, publication, creating
// the slot) and the steps to config_saved take a few hundred ms on a local
// stack, Continue's waiting, stopping and stopped steps the following
// seconds, and a run that has not finished by 5 s is in its tail.
const killWindow = 5 * time.Second

// killDelays draws n kill instants from [0, killWindow): one per stratum, with
// the position inside a stratum random. The strata are quadratically spaced
// (stratum i is [(i/n)^2, ((i+1)/n)^2) of the window), because the early steps
// are packed into the first few hundred ms: even spacing put one stratum there
// and every kill after it in waiting or later. With 12 rounds the first
// three strata end at 35, 139 and 312 ms.
func killDelays(seed uint64, n int) []time.Duration {
	rng := rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15))
	out := make([]time.Duration, n)
	at := func(x float64) float64 { return x * x * float64(killWindow) }
	for i := range out {
		lo, hi := at(float64(i)/float64(n)), at(float64(i+1)/float64(n))
		out[i] = time.Duration(lo + rng.Float64()*(hi-lo))
	}
	return out
}

// SIGKILL at a random instant of Prepare and Continue, then run to completion:
// whatever the kill interrupted, the re-run ends with Debezium stopped, one
// Conduit slot, the same C the first run journalled, and a journal at stopped.
// The instants come from killSeed, one per stratum of the first killWindow.
// In 4 runs (48 kills) the kills landed before the first journal write and in
// publication, slot_created, waiting, stopping and stopped; the step counts of
// each run are logged.
func TestContinue_KillMinus9_AtRandomInstants(t *testing.T) {
	rounds := 12
	if testing.Short() {
		rounds = 3
	}
	seed := *killSeed
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	t.Logf("kill instants seeded with -seed=%d; a failure reproduces with: go test -tags cutover_dbz -run '^TestContinue_KillMinus9_AtRandomInstants$' ./pkg/kcmigrate/cutover -seed=%d", seed, seed)
	hit := map[Step]int{}
	t.Cleanup(func() { t.Logf("seed %d: kills by journal step: %v", seed, hit) })
	for i, delay := range killDelays(seed, rounds) {
		t.Run(fmt.Sprintf("round %d kill after %s", i, delay.Round(time.Millisecond)), func(t *testing.T) {
			t.Logf("seed %d", seed)
			e := newDenv(t)
			is := is.New(t)
			ctx := context.Background()
			stop := e.commits()
			defer stop()

			raw, _ := json.Marshal(map[string]any{"P": e.p, "D": e.curl})
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperContinue$")
			cmd.Env = append(os.Environ(), "CUTOVER_CHILD_PARAMS="+string(raw))
			is.NoErr(cmd.Start())
			time.Sleep(delay)
			is.NoErr(cmd.Process.Signal(syscall.SIGKILL))
			_ = cmd.Wait()

			j1, err := ReadJournal(e.dir, e.p.Pipeline)
			is.NoErr(err) // never a torn journal
			var killedAt Step
			if j1 != nil {
				killedAt = j1.Step
			}

			// Run to completion; a lock the dead session still holds clears as
			// Postgres notices its client is gone.
			var p *Prepared
			var obs *Observed
			deadline := time.Now().Add(60 * time.Second)
			for time.Now().Before(deadline) {
				if p, err = Prepare(ctx, e.p); err == nil {
					if obs, err = p.Continue(ctx, e.dparams()); err == nil || reason(err) == "migrate.kafka_connect.connector_unchecked" {
						break
					}
					p.Close(ctx)
				}
				time.Sleep(300 * time.Millisecond)
			}
			t.Logf("killed with the journal at %q", killedAt)
			hit[killedAt]++
			if reason(err) == "migrate.kafka_connect.connector_unchecked" {
				// Killed after its own PUT /stop, before stopped was
				// journalled: no later run can prove that stop was the
				// cutover's (round 10 on #3591), so the re-run refuses it,
				// and only that. The recovery in the refusal then finishes.
				p.Close(ctx)
				stop()
				refused := err
				j, err := ReadJournal(e.dir, e.p.Pipeline)
				is.NoErr(err)
				is.Equal(j.Step, StepStopping)
				is.True(j.Debezium.StopRequested)
				is.True(j.Debezium.Stop == nil)
				is.Equal(e.status().State, "STOPPED")
				hit["refused after the stop, recovered"]++
				e.recoverUnchecked(refused)
				return
			}
			is.NoErr(err)
			defer p.Close(ctx)
			stop()
			j2, err := ReadJournal(e.dir, e.p.Pipeline)
			is.NoErr(err)
			is.Equal(j2.Step, StepStopped)
			if j1 != nil && j1.Slot.ConsistentPoint != "" {
				is.Equal(j2.Slot.ConsistentPoint, j1.Slot.ConsistentPoint) // C never changes once journalled
			}
			var n int
			is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM pg_replication_slots WHERE slot_name = $1", e.p.ConduitSlot).Scan(&n))
			is.Equal(n, 1)
			st := e.status()
			is.Equal(st.State, "STOPPED")
			is.Equal(len(st.Tasks), 0)
			is.True(obs.Lc >= p.C && obs.FStop >= p.C)
		})
	}
}

// The REST client against a real worker: a connector name that needs escaping,
// a missing connector, the version, the config.
func TestConnectrest_RealWorker(t *testing.T) {
	_, cu := dbzURLs(t)
	is := is.New(t)
	ctx := context.Background()
	cl, err := connectrest.New(cu, nil)
	is.NoErr(err)

	v, err := cl.Version(ctx)
	is.NoErr(err)
	is.True(v != "")
	t.Logf("Kafka Connect %s", v)
	is.NoErr(checkStopSupported(v)) // the stack is a 3.5+ worker

	_, found, err := cl.Status(ctx, "no such connector")
	is.NoErr(err)
	is.True(!found)
	is.NoErr(cl.Delete(ctx, "no such connector")) // already gone counts as deleted
	is.True(cl.Stop(ctx, "no such connector") != nil)

	// A name with a space and a slash-free symbol: created, read, stopped, deleted.
	name := fmt.Sprintf("my conn %d", time.Now().UnixNano()%1_000_000)
	body := map[string]any{"name": name, "config": map[string]string{
		"connector.class": "org.apache.kafka.connect.mirror.MirrorHeartbeatConnector", "tasks.max": "1",
		"source.cluster.alias": "a", "target.cluster.alias": "b", "source.cluster.bootstrap.servers": "kafka:9092", "target.cluster.bootstrap.servers": "kafka:9092",
	}}
	resp, err := postJSON(ctx, cu+"/connectors", body)
	is.NoErr(err)
	resp.Body.Close()
	is.True(resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusConflict)
	defer func() { _ = cl.Delete(ctx, name) }()

	// A created connector's status is not visible at once (observed: an
	// immediate GET can be 404), so poll.
	var st connectrest.Status
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if st, found, err = cl.Status(ctx, name); err != nil || found {
			break
		}
	}
	is.NoErr(err)
	is.True(found && st.State != "")
	cfg, err := cl.Config(ctx, name)
	is.NoErr(err)
	is.Equal(cfg["tasks.max"], "1")
	is.NoErr(cl.Stop(ctx, name))
	is.NoErr(cl.WaitStopped(ctx, name, 30*time.Second, 200*time.Millisecond))
	is.NoErr(cl.Delete(ctx, name))
	// The delete is asynchronous: a status read right after it can still show
	// the connector STOPPED. Once it is gone, it is not "stopped": the cutover
	// cannot check a connector that has no config.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		_, found, err := cl.Status(ctx, name)
		is.NoErr(err)
		if !found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the deleted connector is still listed")
		}
	}
	err = cl.WaitStopped(ctx, name, 2*time.Second, 200*time.Millisecond)
	is.Equal(reason(err), "migrate.kafka_connect.stop_timeout")
}

// Round 7 on #3591: a RUNNING Debezium 3.2.4.Final follows ALTER PUBLICATION
// without a restart (after DROP TABLE, the dropped table's topic received
// nothing more), so the publication Prepare checked can change before the
// stop. A change made after the wait, before the stop request, is refused and
// leaves Debezium running; dropping the table and adding it back lists the
// same tables again and is refused too, by the publication's identity: the
// table was not captured in between.
func TestContinue_PublicationChangedBeforeTheStop_Refused(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(e *denv, pub string)
	}{
		{"drop table", func(e *denv, pub string) { e.exec("ALTER PUBLICATION " + pub + " DROP TABLE " + e.table) }},
		{"drop and add back", func(e *denv, pub string) {
			e.exec("ALTER PUBLICATION " + pub + " DROP TABLE " + e.table)
			e.exec("ALTER PUBLICATION " + pub + " ADD TABLE " + e.table)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDenv(t)
			is := is.New(t)
			ctx := context.Background()
			stop := e.commits()
			defer stop()
			p := e.mustPrepare()
			defer p.Close(ctx)
			d := e.dparams()
			// ValidateConfig runs after the wait and before the stop.
			d.ValidateConfig = func(map[string]string) error {
				tc.alter(e, e.p.DebeziumPublication)
				return nil
			}
			_, err := p.Continue(ctx, d)
			is.Equal(reason(err), "postgres.import.tables_not_captured")
			is.True(strings.Contains(err.Error(), "changed during the cutover"))
			is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
			st := e.status()
			is.Equal(st.State, "RUNNING") // nothing was stopped
			j, err := ReadJournal(e.dir, e.p.Pipeline)
			is.NoErr(err)
			is.True(j.Step.Before(StepStopped))
		})
	}
}

// The same change made once the stop has been requested, while Debezium's
// walsender may still be streaming, is seen only by the check after the
// stop: refused before stopped is journalled.
func TestContinue_PublicationChangedAfterTheStopIssued_Refused(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	defer p.Close(ctx)
	testHookAfterStopIssued = func() {
		e.exec("ALTER PUBLICATION " + e.p.DebeziumPublication + " DROP TABLE " + e.table)
	}
	t.Cleanup(func() { testHookAfterStopIssued = nil })
	_, err := p.Continue(ctx, e.dparams())
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
	is.True(strings.Contains(suggestion(err), "--check-rollback"))
	is.Equal(e.status().State, "STOPPED")
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepStopping)
	is.True(j.Debezium.Stop == nil)

	// A re-run refuses again (here in Prepare's own check, which reads the
	// publication too): the publication is still not the one the cutover
	// began with.
	p.Close(ctx)
	p2, err := Prepare(ctx, e.p)
	if err == nil {
		defer p2.Close(ctx)
		_, err = p2.Continue(ctx, e.dparams())
	}
	is.Equal(reason(err), "postgres.import.tables_not_captured")
}

// Round 7 on #3584: "<n>.x".y and <n>."x.y" share the text <n>.x.y, which
// Debezium's filter matches, but its publication holds relations. With a
// FOR TABLE "<n>.x".y publication in all_tables mode, Debezium captures only
// that table. A row goes into <n>."x.y" and then into a marker table; once
// the marker's topic exists, the first row has been through Debezium, and the
// <n>.x.y topic (both tables would write there) must not exist. A row into
// "<n>.x".y then creates it. CheckCapturedTables must agree.
func TestCheckCapturedTables_DottedNamesAgainstARealDebezium(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	name := e.id + "_dn"
	dotSchema, dotName, marker := Table{name + ".x", "y"}, Table{name, "x.y"}, Table{"public", name + "_m"}
	e.exec(`CREATE SCHEMA "` + name + `.x"`)
	e.exec("CREATE SCHEMA " + name)
	t.Cleanup(func() { _, _ = e.admin.Exec(ctx, `DROP SCHEMA IF EXISTS "`+name+`.x", `+name+" CASCADE") })
	for _, tb := range []Table{dotSchema, dotName, marker} {
		e.exec("CREATE TABLE " + tb.Quoted() + " (id int primary key)")
	}
	t.Cleanup(func() { _, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS "+marker.Quoted()) })
	e.exec("CREATE PUBLICATION " + name + "_p FOR TABLE " + dotSchema.Quoted() + ", " + marker.Quoted())
	tc := TableFilter{TableInclude: name + `\.x\.y,public\.` + marker.Name}
	e.startConnector(t, name, PublicationModeAllTables, tc)
	is.Equal(e.taskState(t, name), "RUNNING")

	waitTopic := func(topic string) []string {
		var topics []string
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if topics = e.topicsOf(t, name); slices.Contains(topics, topic) {
				break
			}
			time.Sleep(300 * time.Millisecond)
		}
		return topics
	}
	dotTopic, markerTopic := name+"."+name+".x.y", name+".public."+marker.Name
	e.exec("INSERT INTO " + dotName.Quoted() + " VALUES (1)")
	e.exec("INSERT INTO " + marker.Quoted() + " VALUES (1)")
	topics := waitTopic(markerTopic)
	t.Logf("after %s and the marker: %v", dotName.Quoted(), topics)
	is.True(slices.Contains(topics, markerTopic))
	is.True(!slices.Contains(topics, dotTopic)) // Debezium did not capture <n>."x.y"
	e.exec("INSERT INTO " + dotSchema.Quoted() + " VALUES (1)")
	topics = waitTopic(dotTopic)
	t.Logf("after %s: %v", dotSchema.Quoted(), topics)
	is.True(slices.Contains(topics, dotTopic)) // it captured "<n>.x".y

	computed, err := ResolveTables(ctx, e.admin, tc)
	is.NoErr(err)
	is.Equal(computed, []Table{dotName, dotSchema, marker}) // the filter selects both, as Debezium's does
	err = CheckCapturedTables(ctx, e.admin, name+"_p", PublicationModeAllTables, computed)
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(err.Error(), quotedInMessage(dotName)))
	is.NoErr(CheckCapturedTables(ctx, e.admin, name+"_p", PublicationModeAllTables, []Table{dotSchema, marker}))
}

// putConfig replaces the connector's config (PUT /connectors/{name}/config).
func (e *denv) putConfig(cfg map[string]string) {
	e.t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, e.curl+"/connectors/"+e.id+"/config", bytes.NewReader(b))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("INFRA: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("PUT config: %d %s", resp.StatusCode, raw)
	}
}

// walsender is the pid streaming Debezium's slot, or 0.
func (e *denv) walsender() int32 {
	e.t.Helper()
	s, err := ReadSlot(context.Background(), e.admin, e.version, e.id+"_dbz")
	if err != nil {
		e.t.Fatal(err)
	}
	if s == nil || !s.Active || s.ActivePID == nil {
		return 0
	}
	return *s.ActivePID
}

// reconfigure PUTs cfg and waits until Kafka Connect has restarted the task
// with it: the task is RUNNING and a new walsender streams Debezium's slot.
func (e *denv) reconfigure(cfg map[string]string) {
	e.t.Helper()
	old := e.walsender()
	e.putConfig(cfg)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		st, found, err := e.connect.Status(context.Background(), e.id)
		if pid := e.walsender(); err == nil && found && st.State == "RUNNING" && len(st.Tasks) == 1 && st.Tasks[0].State == "RUNNING" && pid != 0 && pid != old {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	e.t.Fatal("the task did not restart with the new config")
}

// allTablesDenv is the setup of round 8 on #3591: Debezium in all_tables mode
// on a publication that holds orders and other, with orders in its include
// list, so it captures orders. In all_tables mode the publication is not
// rewritten when the config changes, so a narrower include list changes what
// Debezium captures and nothing in Postgres.
func allTablesDenv(t *testing.T) (*denv, map[string]string) {
	t.Helper()
	e := newDenv(t)
	other := e.id + "_other"
	e.exec("CREATE TABLE " + other + " (id serial primary key, v text)")
	t.Cleanup(func() { _, _ = e.admin.Exec(context.Background(), "DROP TABLE IF EXISTS "+other) })
	e.exec("ALTER PUBLICATION " + e.p.DebeziumPublication + " ADD TABLE " + other)
	cfg, err := e.connect.Config(context.Background(), e.id)
	if err != nil {
		t.Fatal(err)
	}
	cfg["publication.autocreate.mode"] = PublicationModeAllTables
	e.reconfigure(cfg)
	e.p.DebeziumPublicationMode = PublicationModeAllTables
	e.waitLc()
	narrower := maps.Clone(cfg)
	narrower[keyTableInclude] = "public." + other
	return e, narrower
}

// Round 8 on #3591: with Debezium 3.2.4.Final on PG 16, a narrower
// table.include.list PUT after config_saved restarted the task, Continue
// returned nil, and the orders rows between the restart and Lc were in
// neither Kafka nor Conduit's stream: every check read the saved config. The
// live config is now compared with the saved one, before the stop and after
// it, and the task's walsender with the one the wait began with.
func TestContinue_ConnectorConfigChangedBeforeTheStop_Refused(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	defer p.Close(ctx)
	d := e.dparams()
	// ValidateConfig runs after saveConfig has read the config, before the stop.
	d.ValidateConfig = func(map[string]string) error {
		e.reconfigure(narrower)
		return nil
	}
	_, err := p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.True(strings.Contains(err.Error(), keyTableInclude))
	is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
	is.Equal(e.status().State, "RUNNING")
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.True(j.Step.Before(StepStopped))

	// A resumed cutover refuses again: the journal keeps the saved config.
	p.Close(ctx)
	p2 := e.mustPrepare()
	defer p2.Close(ctx)
	_, err = p2.Continue(ctx, e.dparams())
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.Equal(e.status().State, "RUNNING")
}

// The config changed and changed back during the wait: the config compares
// equal, and the task ran with the narrower one in between. Its walsender is
// not the one the wait began with.
func TestContinue_ConnectorConfigChangedAndBack_Refused(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	defer p.Close(ctx)
	d := e.dparams()
	d.ValidateConfig = func(saved map[string]string) error {
		e.reconfigure(narrower)
		e.reconfigure(saved)
		return nil
	}
	_, err := p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.True(strings.Contains(err.Error(), "restarted"))
	is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
	is.Equal(e.status().State, "RUNNING")
}

// The config changed once the stop has been requested is seen by the check
// after the stop (Kafka Connect serves a STOPPED connector's config):
// refused before stopped is journalled.
func TestContinue_ConnectorConfigChangedAfterTheStopIssued_Refused(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	defer p.Close(ctx)
	testHookAfterStopIssued = func() { e.putConfig(narrower) }
	t.Cleanup(func() { testHookAfterStopIssued = nil })
	_, err := p.Continue(ctx, e.dparams())
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.True(strings.Contains(err.Error(), keyTableInclude))
	is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
	is.True(strings.Contains(suggestion(err), "--check-rollback"))
	is.Equal(e.status().State, "STOPPED")
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepStopping)
	is.True(j.Debezium.Stop == nil)
}

// changeAndBack is the reviewer's sequence (round 9 on #3591): the include
// list narrowed to other, a marker row into orders that the narrowed task
// does not capture, then the saved config put back. Both PUTs restart the
// task; the config compares equal afterwards.
func (e *denv) changeAndBack(narrower, saved map[string]string) {
	e.t.Helper()
	e.changeAndBackHolding(narrower, saved, 0)
}

// changeAndBackHolding is changeAndBack with the narrowed task left running
// for hold after the marker, so it commits offsets past the marker before the
// saved config is put back (the round-10 probe on #3591 held 3 s).
func (e *denv) changeAndBackHolding(narrower, saved map[string]string, hold time.Duration) {
	e.t.Helper()
	e.reconfigure(narrower)
	e.exec("INSERT INTO " + e.table + " (v) VALUES ('MARKER')")
	for i := 0; i < 3; i++ {
		e.exec("INSERT INTO " + e.id + "_other (v) VALUES ('o')")
	}
	time.Sleep(hold)
	e.reconfigure(saved)
}

// savedConfig is the connector's config as Kafka Connect holds it now.
func (e *denv) savedConfig() map[string]string {
	e.t.Helper()
	cfg, err := e.connect.Config(context.Background(), e.id)
	if err != nil {
		e.t.Fatal(err)
	}
	return cfg
}

// Round 9 on #3591, case a: the config changed and changed back, then the
// operator stops the connector by hand. Before the fix, stopDebezium took the
// STOPPED connector as already stopped, the walsender was never compared, the
// config compared equal, Continue returned nil, and the marker row (after C,
// before Lc) was in neither Kafka nor Conduit's stream.
func TestContinue_ConfigChangedAndBack_ThenStoppedByHand_Refused(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	defer p.Close(ctx)
	d := e.dparams()
	d.ValidateConfig = func(saved map[string]string) error {
		e.changeAndBack(narrower, saved)
		is.NoErr(e.connect.Stop(ctx, e.id))
		return e.connect.WaitStopped(ctx, e.id, 30*time.Second, 100*time.Millisecond)
	}
	_, err := p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
	is.True(strings.Contains(err.Error(), "did not stop it"))
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.True(j.Step.Before(StepStopped))
	is.True(!j.Debezium.StopRequested)
}

// Case b: the config changed and changed back, then the connector is PAUSED.
// Before the fix the walsender was compared only for a RUNNING connector, and
// the cutover stopped the paused one and returned nil. Now it is refused, and
// nothing is stopped.
func TestContinue_ConfigChangedAndBack_ThenPaused_Refused(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	defer p.Close(ctx)
	d := e.dparams()
	d.ValidateConfig = func(saved map[string]string) error {
		e.changeAndBack(narrower, saved)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, e.curl+"/connectors/"+e.id+"/pause", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		for deadline := time.Now().Add(30 * time.Second); e.status().State != "PAUSED"; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the connector did not pause")
			}
		}
		return nil
	}
	_, err := p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
	is.True(strings.Contains(err.Error(), "PAUSED"))
	is.Equal(e.status().State, "PAUSED") // nothing was stopped
}

// Case c: a run killed after Prepare, the config changed and changed back,
// then the cutover resumed. Before the fix the resumed Continue recorded the
// walsender after both restarts and returned nil. The walsender is now
// recorded by the first Prepare, before C, and never again.
func TestContinue_ConfigChangedAndBack_BetweenPrepareAndResume_Refused(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	recorded := p.Journal.Debezium.WalsenderPID
	is.True(recorded != 0)
	p.Close(ctx) // the run dies here

	e.changeAndBack(narrower, e.savedConfig())

	p2 := e.mustPrepare()
	defer p2.Close(ctx)
	is.Equal(p2.Journal.Debezium.WalsenderPID, recorded) // not recorded again
	_, err := p2.Continue(ctx, e.dparams())
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.True(strings.Contains(err.Error(), "restarted"))
	is.Equal(e.status().State, "RUNNING") // nothing was stopped
}

// resume resumes the connector and waits until its task streams Debezium's
// slot again.
func (e *denv) resume() {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPut, e.curl+"/connectors/"+e.id+"/resume", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("INFRA: %v", err)
	}
	resp.Body.Close()
	e.waitRunning()
}

// stopByHand is the operator's PUT /stop, and the wait for STOPPED.
func (e *denv) stopByHand() {
	e.t.Helper()
	ctx := context.Background()
	if err := e.connect.Stop(ctx, e.id); err != nil {
		e.t.Fatal(err)
	}
	if err := e.connect.WaitStopped(ctx, e.id, 30*time.Second, 100*time.Millisecond); err != nil {
		e.t.Fatal(err)
	}
}

// recoverUnchecked is the recovery connector_unchecked prescribes, run as the
// operator would, on the real stack: resume the connector, reset the cutover
// (drop Conduit's slot and publication, archive the journal), and run the
// cutover again from Prepare. No other writer may run. It checks that the new
// cutover finishes and that its handoff loses and duplicates nothing beyond
// at-least-once: Debezium's committed offset Lc is at or past the new C, so
// every row before C is at or below Lc and in Kafka, and Conduit's slot holds
// every row committed after C, each once.
func (e *denv) recoverUnchecked(refusal error) {
	e.t.Helper()
	t, ctx := e.t, context.Background()
	is := is.New(t)

	// (1) Resume.
	if st := e.status(); st.State == "STOPPED" || st.State == "PAUSED" {
		e.resume()
	}
	// (2) Reset before the stop: Conduit's slot and publication, never
	// Debezium's, then the journal archived. The SQL is the SQL the refusal
	// prints, run as it is.
	is.True(e.p.ConduitSlot != e.p.DebeziumSlot && e.p.ConduitPublication != e.p.DebeziumPublication)
	m := recoverySQL.FindStringSubmatch(suggestion(refusal))
	if m == nil {
		t.Fatalf("the refusal prints no recovery SQL: %q", suggestion(refusal))
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		_, err := e.admin.Exec(ctx, m[1])
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("drop Conduit's slot with %q: %v", m[1], err)
		}
	}
	e.exec(m[2])
	path, err := JournalPath(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.NoErr(os.Rename(path, path+".archived"))

	// (3) The cutover again, from Prepare: k rows after C, each its own
	// transaction, so Debezium commits past C.
	e.waitLc()
	var before int
	is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM "+e.table).Scan(&before))
	p := e.mustPrepare()
	const k = 5
	for i := 0; i < k; i++ {
		e.exec("INSERT INTO " + e.table + " (v) VALUES ('after-c')")
		time.Sleep(150 * time.Millisecond)
	}
	obs, err := p.Continue(ctx, e.dparams())
	is.NoErr(err)
	c := p.C
	p.Close(ctx)

	is.True(obs.Lc >= c && obs.FStop >= c)
	st := e.status()
	is.Equal(st.State, "STOPPED")
	is.Equal(len(st.Tasks), 0)
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepStopped)
	is.Equal(j.Slot.ConsistentPoint, c.String())
	var n int
	is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM pg_replication_slots WHERE slot_name = $1", e.p.ConduitSlot).Scan(&n))
	is.Equal(n, 1)

	// Conduit's slot, read without consuming it: exactly the k rows written
	// after C, none twice. pgoutput's insert message starts with 'I'.
	var inserts int
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		err = e.admin.QueryRow(ctx, `SELECT count(*) FROM pg_logical_slot_peek_binary_changes($1, NULL, NULL,
			'proto_version', '1', 'publication_names', $2) WHERE substr(data, 1, 1) = 'I'::bytea`,
			e.p.ConduitSlot, e.p.ConduitPublication).Scan(&inserts)
		if err == nil || time.Now().After(deadline) {
			break
		}
	}
	is.NoErr(err)
	is.Equal(inserts, k)
	var total int
	is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM "+e.table).Scan(&total))
	is.Equal(total, before+k)
	t.Logf("recovered: C %s, Lc %s, F_stop %s; %d rows before C (at or below Lc), %d after C in Conduit's slot", c, obs.Lc, obs.FStop, before, inserts)
}

// recoverySQL finds the two statements connector_unchecked's suggestion
// prints.
var recoverySQL = regexp.MustCompile(`\((SELECT pg_drop_replication_slot\(.*?\)); (DROP PUBLICATION IF EXISTS .*?);\)`)

// Round 10 on #3591, window 1: a run killed right after it journalled
// stopRequested, before PUT /stop. Before the re-run, the operator changes the
// config, changes it back (the narrowed task commits offsets past the marker)
// and stops the connector by hand. At d6cd6a4c the re-run took that stop as
// its own and returned nil, with the marker after C and before Lc in neither
// Kafka nor Conduit's slot. No run can prove a stop it did not see: refused,
// and the recovery in the refusal finishes the cutover.
func TestContinue_KilledAfterStopRequested_ThenChangedAndStoppedByHand_Refused(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	d := e.dparams()
	d.StopConnector = false // reaches stopping, checks, and stops nothing
	_, err := p.Continue(ctx, d)
	is.Equal(reason(err), "migrate.kafka_connect.connector_running")
	p.Close(ctx)

	// What a kill right after the stopRequested journal write leaves.
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepStopping)
	j.Debezium.StopRequested = true
	is.NoErr(j.Write(e.dir))

	e.changeAndBackHolding(narrower, e.savedConfig(), 3*time.Second)
	e.stopByHand()

	p2 := e.mustPrepare()
	_, err = p2.Continue(ctx, e.dparams())
	p2.Close(ctx)
	is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
	is.True(strings.Contains(err.Error(), "earlier run"))
	is.True(strings.Contains(suggestion(err), "/resume"))
	refused := err
	j, err = ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepStopping)
	is.True(j.Debezium.Stop == nil)
	is.Equal(e.status().State, "STOPPED") // nothing resumed or stopped by the re-run

	stop()
	e.recoverUnchecked(refused)
}

// Round 10 on #3591, window 2: a run killed after its own PUT /stop, before
// stopped is journalled (here: its context is cancelled as the request
// returns). Before the re-run, the operator resumes the connector, changes the
// config and changes it back, and stops it by hand. At d6cd6a4c the re-run
// took that stop as the cutover's and returned nil. Refused, and recovered.
func TestContinue_KilledAfterItsOwnStop_ThenResumedChangedAndStoppedByHand_Refused(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()
	p := e.mustPrepare()
	runCtx, kill := context.WithCancel(ctx)
	defer kill()
	testHookAfterStopIssued = kill
	t.Cleanup(func() { testHookAfterStopIssued = nil })
	_, err := p.Continue(runCtx, e.dparams())
	testHookAfterStopIssued = nil
	is.True(err != nil) // the run died before it saw the stop
	p.Close(ctx)
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepStopping)
	is.True(j.Debezium.StopRequested)
	is.True(j.Debezium.Stop == nil)
	is.NoErr(e.connect.WaitStopped(ctx, e.id, 30*time.Second, 100*time.Millisecond)) // the cutover's own stop

	// The operator, while the cutover is down.
	e.resume()
	e.changeAndBackHolding(narrower, e.savedConfig(), 3*time.Second)
	e.stopByHand()

	p2 := e.mustPrepare()
	_, err = p2.Continue(ctx, e.dparams())
	p2.Close(ctx)
	is.Equal(reason(err), "migrate.kafka_connect.connector_unchecked")
	is.True(strings.Contains(err.Error(), "earlier run"))
	refused := err
	j, err = ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepStopping)
	is.True(j.Debezium.Stop == nil)
	is.Equal(e.status().State, "STOPPED")

	stop()
	e.recoverUnchecked(refused)
}

// Round 11 on #3591, no kill: while this run waits for its own stop, the
// operator resumes the connector right after PUT /stop returns, narrows its
// include list, writes the marker row, holds, puts the saved config back and
// stops it by hand. At ca559480 the stop wait ignored every state but
// STOPPED with no task for the whole StopTimeout, the config compared equal
// afterwards, and Continue returned nil with the marker after C and at or
// below Lc in neither Kafka nor Conduit's slot. The production poll (1 s) and
// StopTimeout (2 min) are used: the stop wait polls every 100 ms whatever
// Poll is. "burst" sends the same REST calls back to back, with no wait at
// all, the fastest an operator can be.
func TestContinue_ResumedChangedAndStoppedByHandDuringItsOwnStop_Refused(t *testing.T) {
	for _, burst := range []bool{false, true} {
		t.Run(fmt.Sprintf("burst=%v", burst), func(t *testing.T) {
			e, narrower := allTablesDenv(t)
			is := is.New(t)
			ctx := context.Background()
			stop := e.commits()
			defer stop()
			saved := e.savedConfig()
			p := e.mustPrepare()
			defer p.Close(ctx)
			d := e.dparams()
			d.Poll, d.StopTimeout = defaultPoll, DefaultStopTimeout

			var put time.Time
			done := make(chan time.Duration, 1)
			testHookAfterStopIssued = func() {
				put = time.Now()
				go func() {
					defer func() { done <- time.Since(put) }()
					if burst {
						e.rest(http.MethodPut, "/connectors/"+e.id+"/resume")
						e.putConfig(narrower)
						e.exec("INSERT INTO " + e.table + " (v) VALUES ('MARKER')")
						e.putConfig(saved)
						e.rest(http.MethodPut, "/connectors/"+e.id+"/stop")
						is.NoErr(e.connect.WaitStopped(ctx, e.id, 30*time.Second, 100*time.Millisecond))
						return
					}
					e.resume()
					e.changeAndBackHolding(narrower, saved, 3*time.Second)
					e.stopByHand()
				}()
			}
			t.Cleanup(func() { testHookAfterStopIssued = nil })
			_, err := p.Continue(ctx, d)
			refusedAfter := time.Since(put)
			testHookAfterStopIssued = nil
			operator := <-done
			t.Logf("Continue returned %v after PUT /stop; the operator's sequence ended %v after it: %v", refusedAfter, operator, err)
			// Which check refuses depends on where the resume lands: inside
			// the stop wait it is connector_unchecked; when our own stop
			// completed between two polls just before the resume showed,
			// the narrowed config is seen by the check after the stop
			// (connector_changed). Both refuse, and stopped is not journalled.
			switch reason(err) {
			case "migrate.kafka_connect.connector_unchecked":
				is.True(strings.Contains(suggestion(err), "This run asked the connector to stop"))
			case "migrate.kafka_connect.connector_changed":
				is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
			default:
				t.Fatalf("not refused: %v", err)
			}
			j, jerr := ReadJournal(e.dir, e.p.Pipeline)
			is.NoErr(jerr)
			is.Equal(j.Step, StepStopping)
			is.True(j.Debezium.Stop == nil)
			is.Equal(e.status().State, "STOPPED")

			stop()
			p.Close(ctx)
			if reason(err) != "migrate.kafka_connect.connector_unchecked" {
				err = connectorUnchecked(e.p, "") // the same reset, from the before-the-stop recovery
			}
			e.recoverUnchecked(err)
		})
	}
}

// rest sends a bodiless request to the worker.
func (e *denv) rest(method, path string) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, e.curl+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("INFRA: %v", err)
	}
	resp.Body.Close()
}
