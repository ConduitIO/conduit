//go:build cutover_pg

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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/matryer/is"
)

// These tests run against a real Postgres (wal_level=logical, a role that may
// REPLICATION). A missing CUTOVER_PG_URL is a failure, never a skip: a skipped
// data-path test reads as a pass. Run them with
//
//	CUTOVER_PG_URL=postgres://postgres:postgres@127.0.0.1:5432/inventory \
//	  go test -tags cutover_pg ./pkg/kcmigrate/cutover
func pgURL(t testing.TB) string {
	t.Helper()
	u := os.Getenv("CUTOVER_PG_URL")
	if u == "" {
		t.Fatal("INFRA: CUTOVER_PG_URL is not set; start Postgres with wal_level=logical and set it")
	}
	return u
}

type env struct {
	t       *testing.T
	admin   *pgx.Conn
	url     string
	id      string
	dir     string
	version int
	p       Params
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	url := pgURL(t)
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatalf("INFRA: %v", err)
	}
	e := &env{t: t, admin: admin, url: url, dir: t.TempDir()}
	e.id = fmt.Sprintf("c%d", time.Now().UnixNano()%1_000_000_000)
	var ver int
	if err := admin.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&ver); err != nil {
		t.Fatal(err)
	}
	e.version = ver
	for _, tbl := range []string{e.id + "_orders", e.id + "_cust"} {
		e.mustExec("CREATE TABLE " + tbl + " (id int primary key, v text)")
	}
	dbz := e.id + "_dbz"
	e.mustExec("SELECT pg_create_logical_replication_slot('" + dbz + "', 'pgoutput')")
	// Debezium's publication in all_tables mode (the default), holding both
	// tables, so the captured set is the computed one.
	e.mustExec("CREATE PUBLICATION " + e.id + "_dbzpub FOR TABLE " + e.id + "_orders, " + e.id + "_cust")
	e.mustExec("INSERT INTO " + e.id + "_orders VALUES (1, 'a')")
	var wal string
	if err := admin.QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&wal); err != nil {
		t.Fatal(err)
	}
	lc, _ := pglogrepl.ParseLSN(wal)
	e.p = Params{
		Pipeline: "orders-" + e.id, Connector: "inventory", PGURL: url, JournalDir: e.dir, ConnectURL: connectWorker(t, dbz),
		DebeziumSlot: dbz, DebeziumPlugin: "pgoutput", DebeziumPublication: e.id + "_dbzpub",
		ConduitSlot: e.id + "_cdc", ConduitPublication: e.id + "_pub",
		Tables:    []Table{{"public", e.id + "_orders"}, {"public", e.id + "_cust"}},
		LSNCommit: lc, SlotCreateTimeout: 20 * time.Second,
	}
	t.Cleanup(func() { e.cleanup() })
	streamSlot(t, url, dbz, e.id+"_dbzpub")
	return e
}

// connectWorker is a stand-in Kafka Connect 4.0.0 worker for the Postgres-only
// suite: Prepare reads the worker's version and the connector's config, which
// passes the failure-mode refusals (producer.override.acks=all).
func connectWorker(t *testing.T, slot string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"version":"4.0.0"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/connectors/inventory/config":
			_, _ = fmt.Fprintf(w, `{"name":"inventory","connector.class":"io.debezium.connector.postgresql.PostgresConnector","slot.name":%q,"producer.override.acks":"all"}`, slot)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// streamSlot stands in for Debezium's task in the Postgres-only suite: a
// walsender streams slot (pgoutput, protocol 1, as Debezium 3.2.4 does) until
// the test ends, so Prepare reads a walsender identity on it. It confirms
// nothing, so the slot does not move.
func streamSlot(t *testing.T, url, slot, publication string) {
	t.Helper()
	cfg, err := pgconn.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["replication"] = "database"
	cfg.RuntimeParams["application_name"] = "fake-debezium"
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := pgconn.ConnectConfig(ctx, cfg)
	if err != nil {
		cancel()
		t.Fatalf("INFRA: %v", err)
	}
	err = pglogrepl.StartReplication(ctx, conn, slot, 0, pglogrepl.StartReplicationOptions{
		PluginArgs: []string{"proto_version '1'", "publication_names '" + publication + "'"},
	})
	if err != nil {
		cancel()
		t.Fatalf("INFRA: START_REPLICATION %s: %v", slot, err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
			_, err := conn.ReceiveMessage(rctx)
			rcancel()
			if err != nil && !pgconn.Timeout(err) {
				return
			}
			_ = pglogrepl.SendStandbyStatusUpdate(ctx, conn, pglogrepl.StandbyStatusUpdate{WALWritePosition: 0})
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = conn.Close(context.Background())
	})
	// Wait until the slot shows the walsender.
	admin, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("INFRA: %v", err)
	}
	defer admin.Close(context.Background())
	for i := 0; i < 100; i++ {
		var active bool
		if admin.QueryRow(context.Background(), "SELECT active FROM pg_replication_slots WHERE slot_name = $1", slot).Scan(&active) == nil && active {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("INFRA: slot %s did not become active", slot)
}

func (e *env) mustExec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.admin.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *env) cleanup() {
	ctx := context.Background()
	for _, s := range []string{e.p.ConduitSlot, e.p.DebeziumSlot} {
		for i := 0; i < 100; i++ {
			if _, err := e.admin.Exec(ctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1", s); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	_, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+e.p.ConduitPublication)
	_, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+e.id+"_dbzpub")
	_, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS "+e.id+"_orders, "+e.id+"_cust, "+e.id+"_extra")
	_ = e.admin.Close(ctx)
}

func (e *env) slot(name string) *SlotRow {
	e.t.Helper()
	r, err := ReadSlot(context.Background(), e.admin, e.version, name)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) prepare() (*Prepared, error) {
	return Prepare(context.Background(), e.p)
}

func (e *env) mustPrepare() *Prepared {
	e.t.Helper()
	p, err := e.prepare()
	if err != nil {
		e.t.Fatalf("Prepare: %v", err)
	}
	return p
}

// waitNoLock waits for Postgres to drop a lock slot after its session ended:
// the drop happens when the backend exits, shortly after the client is gone.
func (e *env) waitNoLock(slot string) bool {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if !strings.Contains(strings.Join(e.lockSlots(), ","), LockName(slot)) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func (e *env) lockSlots() []string {
	rows, err := e.admin.Query(context.Background(), "SELECT slot_name FROM pg_replication_slots WHERE slot_name LIKE 'conduit_migrate_lock_%' ORDER BY 1")
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

func TestPrepare_Fresh(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	p := e.mustPrepare()

	is.Equal(p.Journal.Step, StepSlotCreated)
	s := e.slot(e.p.ConduitSlot)
	is.True(s != nil && s.Plugin == "pgoutput" && s.SlotType == "logical" && !s.Temporary && !s.TwoPhase)
	is.Equal(*s.ConfirmedFlush, p.C) // C is the slot's start
	is.Equal(p.Journal.Slot.ConsistentPoint, p.C.String())

	// The journal is on disk, mode 0600, with no password.
	path := filepath.Join(e.dir, e.p.Pipeline+".cutover.json")
	st, err := os.Stat(path)
	is.NoErr(err)
	is.Equal(st.Mode().Perm(), os.FileMode(0o600))
	raw, _ := os.ReadFile(path)
	is.True(!strings.Contains(string(raw), "postgres:postgres")) // no credentials
	is.True(p.Journal.Publication.Identity != "")

	// The locks exist while the session is open, are temporary, and are gone
	// with it.
	locks := e.lockSlots()
	want := []string{LockName(e.p.ConduitSlot), LockName(e.p.DebeziumSlot)}
	for _, w := range want {
		is.True(strings.Contains(strings.Join(locks, ","), w))
	}
	var temp int
	is.NoErr(e.admin.QueryRow(context.Background(), "SELECT count(*) FROM pg_replication_slots WHERE slot_name = ANY($1) AND temporary AND slot_type = 'physical'", want).Scan(&temp))
	is.Equal(temp, 2)
	p.Close(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for len(e.lockSlots()) > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	for _, l := range e.lockSlots() {
		for _, w := range want {
			is.True(l != w) // dropped with the session
		}
	}
}

func TestPrepare_RerunAtSlotCreated_ResumesAtTheSameC(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	p1 := e.mustPrepare()
	c := p1.C
	p1.Close(context.Background())
	p2 := e.mustPrepare()
	defer p2.Close(context.Background())
	is.Equal(p2.C, c)
	is.Equal(p2.Journal.Step, StepSlotCreated)
}

// Invariant 3: a slot that moved past C is refused; an import computed from C
// would skip the changes in between.
func TestPrepare_SlotAdvanced(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	p := e.mustPrepare()
	p.Close(context.Background())
	e.mustExec("INSERT INTO " + e.id + "_orders VALUES (2, 'b')")
	e.mustExec("SELECT pg_replication_slot_advance($1, pg_current_wal_lsn())", e.p.ConduitSlot)
	_, err := e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.slot_advanced")
}

func TestPrepare_SlotMissingAfterCreated(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	e.mustPrepare().Close(context.Background())
	e.mustExec("SELECT pg_drop_replication_slot($1)", e.p.ConduitSlot)
	_, err := e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.slot_missing")
	is.True(e.slot(e.p.ConduitSlot) == nil) // nothing was created in its place
}

// A slot with Conduit's name and no journal is refused and left alone.
func TestPrepare_SlotUnowned_NoJournal(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	e.mustExec("SELECT pg_create_logical_replication_slot($1, 'pgoutput')", e.p.ConduitSlot)
	before := e.slot(e.p.ConduitSlot)
	_, err := e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.slot_unowned")
	after := e.slot(e.p.ConduitSlot)
	is.True(after != nil && *after.ConfirmedFlush == *before.ConfirmedFlush)
	is.True(e.waitNoLock(e.p.ConduitSlot)) // the failed run released its lock
}

// The crash window between CREATE_REPLICATION_SLOT and journalling slot_created:
// the journal says creating_slot and the slot exists. It is adopted, with C
// the slot's confirmed_flush_lsn.
func TestPrepare_AdoptsASlotItWasCreating(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	// Run once to learn what the journal looks like, then rewind it to
	// creating_slot as a crash after the create would have left it.
	p := e.mustPrepare()
	c := p.C
	j := *p.Journal
	p.Close(context.Background())
	j.Step = StepCreatingSlot
	j.Slot.ConsistentPoint = ""
	is.NoErr(j.Write(e.dir))

	p2 := e.mustPrepare()
	defer p2.Close(context.Background())
	is.Equal(p2.C, c)
	is.Equal(p2.Journal.Step, StepSlotCreated)
	is.Equal(p2.Journal.Slot.ConsistentPoint, c.String())
}

func TestPrepare_RefusesToAdoptAnotherKindOfSlot(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	p := e.mustPrepare()
	j := *p.Journal
	p.Close(context.Background())
	e.mustExec("SELECT pg_drop_replication_slot($1)", e.p.ConduitSlot)
	e.mustExec("SELECT pg_create_logical_replication_slot($1, 'test_decoding')", e.p.ConduitSlot)
	j.Step, j.Slot.ConsistentPoint = StepCreatingSlot, ""
	is.NoErr(j.Write(e.dir))
	_, err := e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.slot_unowned")
	is.Equal(e.slot(e.p.ConduitSlot).Plugin, "test_decoding") // untouched
}

// A second cutover for the same slot is refused with the holder named; once
// the first session ends the lock is free.
func TestPrepare_OperationInProgress(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(e.url)
	is.NoErr(err)
	holder, err := OpenSession(ctx, cfg, "other-"+e.id)
	is.NoErr(err)
	is.NoErr(holder.Lock(ctx, e.admin, e.p.DebeziumSlot, e.p.ConduitSlot))

	_, err = e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.operation_in_progress")
	is.True(strings.Contains(err.Error(), fmt.Sprintf("pid %d", holder.PID)))
	is.True(strings.Contains(err.Error(), "other-"+e.id)) // its application_name
	is.True(e.slot(e.p.ConduitSlot) == nil)               // nothing was created
	var pubs int
	is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM pg_publication WHERE pubname = $1", e.p.ConduitPublication).Scan(&pubs))
	is.Equal(pubs, 0)

	holder.Close(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p, err := e.prepare(); err == nil {
			p.Close(ctx)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the lock was not released with its session")
}

// A role without REPLICATION cannot take the lock: fail closed, create nothing.
func TestPrepare_LockUnavailable_NoReplicationPrivilege(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	role := "norepl_" + e.id
	e.mustExec("CREATE ROLE " + role + " LOGIN PASSWORD 'x' NOREPLICATION")
	t.Cleanup(func() {
		_, _ = e.admin.Exec(ctx, "REASSIGN OWNED BY "+role+" TO postgres")
		_, _ = e.admin.Exec(ctx, "DROP OWNED BY "+role)
		_, _ = e.admin.Exec(ctx, "DROP ROLE IF EXISTS "+role)
	})
	e.mustExec("GRANT ALL ON ALL TABLES IN SCHEMA public TO " + role)
	cfg, _ := pgx.ParseConfig(e.url)
	e.p.PGURL = fmt.Sprintf("postgres://%s:x@%s:%d/%s", role, cfg.Host, cfg.Port, cfg.Database)

	_, err := e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.lock_unavailable")
	is.True(strings.Contains(suggestion(err), "REPLICATION")) // the fix names the privilege
	is.True(e.slot(e.p.ConduitSlot) == nil)
	var pubs int
	is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM pg_publication WHERE pubname = $1", e.p.ConduitPublication).Scan(&pubs))
	is.Equal(pubs, 0)
}

func TestPrepare_PreflightRefusals(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	check := func(name, want string, mod func(*Params)) {
		t.Run(name, func(t *testing.T) {
			p := e.p
			mod(&p)
			_, err := Prepare(context.Background(), p)
			is.New(t).Equal(reason(err), want)
			if p.ConduitSlot != p.DebeziumSlot {
				is.New(t).True(e.slot(p.ConduitSlot) == nil) // a refusal created no slot
			}
		})
	}
	check("offset from the future", "postgres.import.offset_from_future", func(p *Params) { p.LSNCommit = 0xFFFFFFFFFFF })
	check("debezium slot missing", "postgres.import.database_mismatch", func(p *Params) { p.DebeziumSlot = "no_such_slot_" + e.id })
	check("debezium plugin differs", "postgres.import.database_mismatch", func(p *Params) { p.DebeziumPlugin = "decoderbufs" })
	check("table missing", "postgres.import.tables_not_captured", func(p *Params) { p.Tables = append(p.Tables, Table{"public", "nope_" + e.id}) })
	check("conduit slot is debezium's", "migrate.kafka_connect.slot_unowned", func(p *Params) { p.ConduitSlot = p.DebeziumSlot })
	is.True(true)
}

func TestEnsurePublication(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	tables := e.p.Tables
	e.mustExec("CREATE TABLE " + e.id + "_extra (id int primary key)")

	id1, err := EnsurePublication(ctx, e.admin, e.version, e.p.ConduitPublication, tables)
	is.NoErr(err)
	id2, err := EnsurePublication(ctx, e.admin, e.version, e.p.ConduitPublication, tables)
	is.NoErr(err)
	is.Equal(id1, id2) // exact publication: accepted, identity stable

	for name, stmt := range map[string]string{
		"all":      "CREATE PUBLICATION %s FOR ALL TABLES",
		"fewer":    "CREATE PUBLICATION %s FOR TABLE " + e.id + "_orders",
		"more":     "CREATE PUBLICATION %s FOR TABLE " + e.id + "_orders, " + e.id + "_cust, " + e.id + "_extra",
		"noinsert": "CREATE PUBLICATION %s FOR TABLE " + e.id + "_orders, " + e.id + "_cust WITH (publish = 'update, delete')",
	} {
		pub := e.id + "_" + name
		e.mustExec(strings.Replace(stmt, "%s", pub, 1))
		t.Cleanup(func() { _, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+pub) })
		_, err := EnsurePublication(ctx, e.admin, e.version, pub, tables)
		is.Equal(reason(err), "postgres.import.publication_mismatch")
	}
	if e.version >= 150000 {
		pub := e.id + "_filter"
		e.mustExec("CREATE PUBLICATION " + pub + " FOR TABLE " + e.id + "_orders WHERE (id > 0), " + e.id + "_cust")
		t.Cleanup(func() { _, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+pub) })
		_, err := EnsurePublication(ctx, e.admin, e.version, pub, tables)
		is.Equal(reason(err), "postgres.import.publication_mismatch")
		pub2 := e.id + "_schema"
		e.mustExec("CREATE PUBLICATION " + pub2 + " FOR TABLES IN SCHEMA public")
		t.Cleanup(func() { _, _ = e.admin.Exec(ctx, "DROP PUBLICATION IF EXISTS "+pub2) })
		_, err = EnsurePublication(ctx, e.admin, e.version, pub2, tables)
		is.Equal(reason(err), "postgres.import.publication_mismatch")
	}
}

// The publication changing between the slot's journal entry and a re-run is
// refused: pgoutput would read it as of the slot's start.
func TestPrepare_PublicationChangedUnderTheSlot(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	e.mustPrepare().Close(context.Background())
	e.mustExec("ALTER PUBLICATION " + e.p.ConduitPublication + " DROP TABLE " + e.id + "_cust")
	e.mustExec("ALTER PUBLICATION " + e.p.ConduitPublication + " ADD TABLE " + e.id + "_cust")
	_, err := e.prepare()
	is.Equal(reason(err), "postgres.import.publication_mismatch")
}

func TestResolveTables(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	got, err := ResolveTables(ctx, e.admin, TableFilter{TableInclude: "public\\." + e.id + "_.*"})
	is.NoErr(err)
	is.Equal(got, []Table{{"public", e.id + "_cust"}, {"public", e.id + "_orders"}})
	got, err = ResolveTables(ctx, e.admin, TableFilter{TableExclude: "public\\." + e.id + "_cust"})
	is.NoErr(err)
	for _, tb := range got {
		is.True(tb.Name != e.id+"_cust")
	}
	_, err = ResolveTables(ctx, e.admin, TableFilter{TableInclude: "nothing\\.here"})
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	// A list that is set but holds no pattern includes nothing in Debezium.
	for _, list := range []string{",", "\t,"} {
		_, err = ResolveTables(ctx, e.admin, TableFilter{TableInclude: list})
		is.Equal(reason(err), "postgres.import.tables_not_captured")
		_, err = ResolveTables(ctx, e.admin, TableFilter{SchemaInclude: list})
		is.Equal(reason(err), "postgres.import.tables_not_captured")
	}
}

// The catalog read carries the partition flags: a partitioned parent
// (relkind p) and its partitions (relispartition) are refused whether the
// pattern names the parent only or the parent and its partitions, and a plain
// table next to them is not. On PG 16 with Debezium 3.2.4.Final the parent-only
// pattern captured nothing from the partition, while a publication on the
// parent streams the partition's rows (the cutover_dbz test
// TestResolveTables_PartitionsAgainstARealDebezium, #3591, records what
// Debezium captures in each case).
func TestResolveTables_RefusesPartitionedTables(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	parent := e.id + "_pt"
	e.mustExec("CREATE TABLE public." + parent + " (id int, PRIMARY KEY (id)) PARTITION BY RANGE (id)")
	t.Cleanup(func() { _, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS public."+parent+" CASCADE") })
	e.mustExec("CREATE TABLE public." + parent + "_1 PARTITION OF public." + parent + " FOR VALUES FROM (0) TO (100)")
	for _, list := range []string{`public\.` + parent, `public\.` + parent + `.*`, `public\.` + parent + `_1`} {
		t.Run(list, func(t *testing.T) {
			is := is.New(t)
			got, err := ResolveTables(ctx, e.admin, TableFilter{TableInclude: list})
			is.Equal(reason(err), "postgres.import.partitioned_table_unsupported")
			is.Equal(len(got), 0)
		})
	}
	is := is.New(t)
	got, err := ResolveTables(ctx, e.admin, TableFilter{TableInclude: "public\\." + e.id + "_cust"})
	is.NoErr(err)
	is.Equal(got, []Table{{"public", e.id + "_cust"}})
}

// Debezium 3.2.4.Final (Kafka Connect 4.0.0, PG 16.16, filtered mode) captured
// public.rr_cb and public.rr_ci (and rr_cx) for
// `public.rr_cb,public\.rr_c[a-z&&[^b]]`, and the RE2 reading of the second
// pattern matched none of them, so ResolveTables returned [rr_cb] with no
// error: rr_ci silently left Conduit's publication (invariant 3). Java class
// syntax RE2 reads differently is now refused, and the mixed list fails closed.
func TestResolveTables_RefusesJavaClassSyntax(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, n := range []string{"cb", "ci", "cx"} {
		e.mustExec("CREATE TABLE public." + e.id + "_rr_" + n + " (id int primary key)")
	}
	t.Cleanup(func() {
		for _, n := range []string{"cb", "ci", "cx"} {
			_, _ = e.admin.Exec(ctx, "DROP TABLE IF EXISTS public."+e.id+"_rr_"+n)
		}
	})
	for _, list := range []string{
		"public." + e.id + "_rr_cb,public\\." + e.id + "_rr_c[a-z&&[^b]]",
		"public\\." + e.id + "_rr_c[a[i]]",
		"public\\." + e.id + "_rr_c[[:alpha:]]",
	} {
		got, err := ResolveTables(ctx, e.admin, TableFilter{TableInclude: list})
		is.New(t).Equal(reason(err), "postgres.import.table_pattern_unsupported")
		is.New(t).Equal(len(got), 0)
	}
	// The same refusal applies to an exclude list.
	_, err := ResolveTables(ctx, e.admin, TableFilter{TableExclude: "public\\." + e.id + "_rr_c[a-z&&[^b]]"})
	is.New(t).Equal(reason(err), "postgres.import.table_pattern_unsupported")
}

// Debezium 3.2.4 matches table patterns case-insensitively (Pattern.
// CASE_INSENSITIVE), against the unquoted schema.table. With a mixed-case list
// a case-sensitive match kept one table and dropped the other without an error
// (invariant 3). Expected sets were read from pg_publication_tables of a
// filtered-mode Debezium 3.2.4.Final connector given the same lists; see the PR.
func TestResolveTables_MatchesDebeziumCaseInsensitively(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	mixed, plain := "Mixed_"+e.id, e.id+"_plain"
	e.mustExec(`CREATE TABLE public."` + mixed + `" (id int primary key)`)
	e.mustExec(`CREATE TABLE public.` + plain + ` (id int primary key)`)
	e.mustExec(`CREATE SCHEMA "Sch_` + e.id + `"`)
	e.mustExec(`CREATE TABLE "Sch_` + e.id + `".t (id int primary key)`)
	t.Cleanup(func() {
		_, _ = e.admin.Exec(ctx, `DROP TABLE IF EXISTS public."`+mixed+`", public.`+plain)
		_, _ = e.admin.Exec(ctx, `DROP SCHEMA IF EXISTS "Sch_`+e.id+`" CASCADE`)
	})
	tbl := func(s, n string) Table { return Table{s, n} }
	for _, tc := range []struct {
		name string
		f    TableFilter
		want []Table
	}{
		{"mixed list, upper and lower", TableFilter{TableInclude: "PUBLIC." + strings.ToUpper(plain) + ",public." + strings.ToLower(mixed)}, []Table{tbl("public", mixed), tbl("public", plain)}},
		{"upper pattern, mixed-case table", TableFilter{TableInclude: strings.ToUpper("public\\." + mixed)}, []Table{tbl("public", mixed)}},
		{"mixed-case schema", TableFilter{TableInclude: "sch_" + e.id + "\\.T"}, []Table{tbl("Sch_"+e.id, "t")}},
		{"schema list, any case", TableFilter{SchemaInclude: "SCH_" + e.id}, []Table{tbl("Sch_"+e.id, "t")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveTables(ctx, e.admin, tc.f)
			is.New(t).NoErr(err)
			is.New(t).Equal(got, tc.want)
		})
	}
	t.Run("exclude list, any case", func(t *testing.T) {
		got, err := ResolveTables(ctx, e.admin, TableFilter{TableExclude: "PUBLIC\\." + strings.ToUpper(mixed) + "|public\\.c.*"})
		is.New(t).NoErr(err)
		for _, g := range got {
			is.New(t).True(g.Name != mixed)
		}
	})
	t.Run("a quoted spelling matches nothing, as in Debezium", func(t *testing.T) {
		_, err := ResolveTables(ctx, e.admin, TableFilter{TableInclude: `public."` + mixed + `"`})
		is.New(t).Equal(reason(err), "postgres.import.tables_not_captured")
	})
}

// A connector with both lists of one kind is refused by Kafka Connect (HTTP
// 400, verified on Debezium 3.2.4.Final), so the tables it captures cannot be
// derived and nothing is guessed.
func TestResolveTables_RefusesIncludeAndExcludeTogether(t *testing.T) {
	e := newEnv(t)
	for _, f := range []TableFilter{
		{TableInclude: "public\\..*", TableExclude: "public\\.x"},
		{SchemaInclude: "public", SchemaExclude: "hr"},
	} {
		_, err := ResolveTables(context.Background(), e.admin, f)
		is.New(t).Equal(reason(err), "postgres.import.tables_not_captured")
	}
}

// Debezium's filtered publication is the captured set, so a computed set that
// differs from it in either direction is refused by Prepare, before any lock.
func TestPrepare_CapturedTablesMustEqualDebeziumsFilteredPublication(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	pub := e.p.DebeziumPublication
	e.p.DebeziumPublicationMode = PublicationModeFiltered
	e.mustExec("ALTER PUBLICATION " + pub + " DROP TABLE " + e.id + "_cust")

	_, err := e.prepare() // computed orders+cust, captured orders: cust would be published but not captured
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(err.Error(), e.id+"_cust"))

	e.mustExec("ALTER PUBLICATION " + pub + " ADD TABLE " + e.id + "_cust")
	e.mustExec("CREATE TABLE " + e.id + "_extra (id int primary key)")
	e.mustExec("ALTER PUBLICATION " + pub + " ADD TABLE " + e.id + "_extra")
	_, err = e.prepare() // captured extra, not computed: the loss direction
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(err.Error(), e.id+"_extra"))
	is.Equal(e.slot(e.p.ConduitSlot) == nil, true) // refused before anything was created

	e.mustExec("ALTER PUBLICATION " + pub + " DROP TABLE " + e.id + "_extra")
	e.mustPrepare().Close(context.Background())

	e.mustExec("DROP PUBLICATION " + pub)
	_, err = e.prepare()
	is.Equal(reason(err), "postgres.import.tables_not_captured") // not observable: fail closed
}

// Outside filtered mode Debezium uses an existing publication as it is and
// captures (publication ∩ filter) (round 6, Debezium 3.2.4.Final). Prepare
// must refuse a computed table the publication lacks in every such mode, accept
// publication tables outside the filter and a FOR ALL TABLES publication, and
// refuse a missing publication. The check runs with the publication name
// unset too: it then reads Debezium's default, dbz_publication.
func TestPrepare_CapturedTablesWithinAnExistingPublication(t *testing.T) {
	for _, mode := range []string{"", PublicationModeAllTables, PublicationModeDisabled, PublicationModeNoTables} {
		t.Run("mode="+mode, func(t *testing.T) {
			e := newEnv(t)
			is := is.New(t)
			pub := e.p.DebeziumPublication
			e.p.DebeziumPublicationMode = mode
			e.mustExec("ALTER PUBLICATION " + pub + " DROP TABLE " + e.id + "_cust")

			_, err := e.prepare()
			is.Equal(reason(err), "postgres.import.tables_not_captured")
			is.True(strings.Contains(err.Error(), e.id+"_cust"))
			is.True(!strings.Contains(err.Error(), e.id+"_orders"))
			is.Equal(e.slot(e.p.ConduitSlot) == nil, true)

			e.mustExec("CREATE TABLE " + e.id + "_extra (id int primary key)")
			e.mustExec("ALTER PUBLICATION " + pub + " ADD TABLE " + e.id + "_cust, " + e.id + "_extra")
			e.mustPrepare().Close(context.Background()) // extra is outside the filter: Debezium drops it

			e.mustExec("DROP PUBLICATION " + pub)
			_, err = e.prepare()
			is.Equal(reason(err), "postgres.import.tables_not_captured") // missing: fail closed

			e.mustExec("CREATE PUBLICATION " + pub + " FOR ALL TABLES")
			e.mustPrepare().Close(context.Background())
		})
	}
	t.Run("unknown mode", func(t *testing.T) {
		e := newEnv(t)
		e.p.DebeziumPublicationMode = "ALL_TABLES"
		_, err := e.prepare()
		is.New(t).Equal(reason(err), "postgres.import.tables_not_captured")
	})
	t.Run("default publication name", func(t *testing.T) {
		e := newEnv(t)
		is := is.New(t)
		e.p.DebeziumPublication = ""
		var exists bool
		is.NoErr(e.admin.QueryRow(context.Background(), "SELECT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = 'dbz_publication')").Scan(&exists))
		if exists {
			t.Fatal("INFRA: dbz_publication exists on this server; the default-name case needs it absent")
		}
		_, err := e.prepare()
		is.Equal(reason(err), "postgres.import.tables_not_captured")
		is.True(strings.Contains(err.Error(), `"dbz_publication"`))
	})
}

// "<id>.x".y and <id>."x.y" are two tables with one text form, <id>.x.y.
// Debezium's filter matches that text, so it selects both, but its
// publication holds relations: with FOR TABLE "<id>.x".y, Debezium 3.2.4.Final
// captured only "<id>.x".y (round 7; the cutover_dbz test
// TestCheckCapturedTables_DottedNamesAgainstARealDebezium, #3591, records it).
// Every comparison here must tell them apart: Debezium's publication, Conduit's
// publication and the journal.
func TestPrepare_DottedNamesAreTwoTables(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	dotSchema, dotName := Table{e.id + ".x", "y"}, Table{e.id, "x.y"}
	e.mustExec(`CREATE SCHEMA "` + e.id + `.x"`)
	e.mustExec("CREATE SCHEMA " + e.id)
	t.Cleanup(func() {
		_, _ = e.admin.Exec(ctx, `DROP SCHEMA IF EXISTS "`+e.id+`.x", `+e.id+" CASCADE")
	})
	for _, tb := range []Table{dotSchema, dotName} {
		e.mustExec("CREATE TABLE " + tb.Quoted() + " (id int primary key)")
	}

	got, err := ResolveTables(ctx, e.admin, TableFilter{TableInclude: e.id + `\.x\.y`})
	is.NoErr(err)
	is.Equal(got, []Table{dotName, dotSchema}) // Debezium's filter selects both

	pub := e.p.DebeziumPublication
	e.mustExec("DROP PUBLICATION " + pub)
	e.mustExec("CREATE PUBLICATION " + pub + " FOR TABLE " + dotSchema.Quoted())
	for _, mode := range []string{PublicationModeAllTables, PublicationModeDisabled, PublicationModeNoTables, PublicationModeFiltered} {
		err := CheckCapturedTables(ctx, e.admin, pub, mode, got)
		is.Equal(reason(err), "postgres.import.tables_not_captured") // rr7."x.y" was not captured
		is.True(strings.Contains(err.Error(), quotedInMessage(dotName)))
	}
	is.NoErr(CheckCapturedTables(ctx, e.admin, pub, PublicationModeAllTables, []Table{dotSchema}))

	e.p.Tables = []Table{dotSchema, dotName}
	_, err = e.prepare()
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.Equal(e.slot(e.p.ConduitSlot) == nil, true)

	// Conduit's publication holding the other table of the same text is not
	// the pipeline's publication.
	e.p.Tables = []Table{dotSchema}
	e.mustExec("CREATE PUBLICATION " + e.p.ConduitPublication + " FOR TABLE " + dotName.Quoted())
	_, err = EnsurePublication(ctx, e.admin, e.version, e.p.ConduitPublication, e.p.Tables)
	is.Equal(reason(err), "postgres.import.publication_mismatch")
	_, err = e.prepare()
	is.Equal(reason(err), "postgres.import.publication_mismatch")
	is.Equal(e.slot(e.p.ConduitSlot) == nil, true)

	e.mustExec("DROP PUBLICATION " + e.p.ConduitPublication)
	p := e.mustPrepare()
	is.Equal(p.Journal.Publication.Tables, []Table{dotSchema})
	p.Close(ctx)
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Publication.Tables, []Table{dotSchema}) // the journal keeps the schema and the name apart
}

// Invariant 5: the journal is read under the lock. Run B passes the preflight,
// then run A completes and releases the lock; B must then see A's journal and
// resume at A's C. Read before the lock, B saw no journal, wrote
// step=publication over A's slot_created entry and lost C.
func TestPrepare_ConcurrentRun_ReadsTheJournalUnderTheLock(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	testHookAfterPreflight = func() {
		once.Do(func() { close(reached); <-release })
	}
	t.Cleanup(func() { testHookAfterPreflight = nil })

	type result struct {
		p   *Prepared
		err error
	}
	bc := make(chan result, 1)
	go func() {
		p, err := e.prepare()
		bc <- result{p, err}
	}()
	<-reached // B is past its preflight and holds nothing
	testHookAfterPreflight = nil
	a := e.mustPrepare()
	c := a.C
	a.Close(context.Background())
	is.True(e.waitNoLock(e.p.ConduitSlot))
	close(release)
	b := <-bc
	is.NoErr(b.err)
	defer b.p.Close(context.Background())
	is.Equal(b.p.C, c)
	is.Equal(b.p.Journal.Step, StepSlotCreated)
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepSlotCreated)
	is.Equal(j.Slot.ConsistentPoint, c.String())
}

// Two runs started together: whichever takes the lock first completes, the
// other is refused or resumes; the journal and the slot stay one consistent
// pair either way.
func TestPrepare_TwoConcurrentRuns(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	var wg sync.WaitGroup
	res := make([]*Prepared, 2)
	errs := make([]error, 2)
	for i := range res {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i], errs[i] = e.prepare()
		}()
	}
	wg.Wait()
	ok := 0
	for i := range res {
		if errs[i] == nil {
			ok++
			defer res[i].Close(context.Background())
			continue
		}
		r := reason(errs[i])
		is.True(r == "migrate.kafka_connect.lock_unavailable" || r == "migrate.kafka_connect.operation_in_progress")
	}
	is.True(ok >= 1)
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepSlotCreated)
	row := e.slot(e.p.ConduitSlot)
	is.True(row != nil)
	is.Equal(j.Slot.ConsistentPoint, row.ConfirmedFlush.String())
}

func TestHeadroom(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	is.NoErr(Headroom(context.Background(), e.admin, false))
	if u := os.Getenv("CUTOVER_PG_SMALL_URL"); u != "" { // a server with max_replication_slots=3 and one slot taken
		c, err := pgx.Connect(context.Background(), u)
		is.NoErr(err)
		defer c.Close(context.Background())
		err = Headroom(context.Background(), c, false)
		is.Equal(reason(err), "migrate.kafka_connect.lock_unavailable")
		is.True(strings.Contains(err.Error(), "max_replication_slots"))
	}
}

// CREATE_REPLICATION_SLOT waits for open transactions. With one open, the
// create times out as slot_create_blocked naming the blocker, leaves no slot,
// and the re-run after the transaction ends succeeds.
func TestPrepare_SlotCreateBlocked_ThenResumes(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	blocker, err := pgx.Connect(ctx, e.url)
	is.NoErr(err)
	defer blocker.Close(ctx)
	_, err = blocker.Exec(ctx, "BEGIN")
	is.NoErr(err)
	_, err = blocker.Exec(ctx, "INSERT INTO "+e.id+"_orders VALUES (900, 'open')") // assigns an xid
	is.NoErr(err)
	var bpid int32
	is.NoErr(blocker.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&bpid))

	e.p.SlotCreateTimeout = 2 * time.Second
	start := time.Now()
	_, err = e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.slot_create_blocked")
	is.True(time.Since(start) < 15*time.Second)
	is.True(strings.Contains(err.Error(), fmt.Sprintf("pid %d", bpid))) // the blocker is named
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepCreatingSlot) // journalled before the create

	deadline := time.Now().Add(10 * time.Second) // the cancelled walsender goes away
	for e.slot(e.p.ConduitSlot) != nil && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	is.True(e.slot(e.p.ConduitSlot) == nil)

	_, err = blocker.Exec(ctx, "COMMIT")
	is.NoErr(err)
	e.p.SlotCreateTimeout = 20 * time.Second
	p := e.mustPrepare()
	defer p.Close(ctx)
	is.Equal(p.Journal.Step, StepSlotCreated)
}

// TestHelperPrepare is the child of the crash test: it runs Prepare and, if it
// returns, waits to be killed.
func TestHelperPrepare(t *testing.T) {
	raw := os.Getenv("CUTOVER_CHILD_PARAMS")
	if raw == "" {
		t.Skip("helper process")
	}
	var p Params
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	pr, err := Prepare(context.Background(), p)
	if err != nil {
		fmt.Fprintln(os.Stderr, "child Prepare:", err)
		os.Exit(3)
	}
	_ = pr
	time.Sleep(10 * time.Minute)
}

// The CLI is SIGKILLed while CREATE_REPLICATION_SLOT waits on an open
// transaction. Its walsender is orphaned. The journal says creating_slot; the
// re-run must not terminate the orphan, must not create a second slot, and
// once the blocking transaction ends and the orphan finishes, adopts the slot
// the orphan created.
func deref(s *string) string {
	if s == nil {
		return "<none>"
	}
	return *s
}

func TestPrepare_KillMinus9_DuringSlotCreate(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	blocker, err := pgx.Connect(ctx, e.url)
	is.NoErr(err)
	defer blocker.Close(ctx)
	_, err = blocker.Exec(ctx, "BEGIN")
	is.NoErr(err)
	_, err = blocker.Exec(ctx, "INSERT INTO "+e.id+"_orders VALUES (901, 'open')")
	is.NoErr(err)

	raw, _ := json.Marshal(e.p)
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperPrepare$")
	cmd.Env = append(os.Environ(), "CUTOVER_CHILD_PARAMS="+string(raw))
	is.NoErr(cmd.Start())
	// Wait until the child's slot creation is in flight AND its walsender is
	// parked in the lock wait: the slot is active with no confirmed_flush_lsn
	// and pg_stat_activity shows Lock/transactionid for the slot's pid.
	// Killing earlier is a race: while the walsender is still reading WAL in
	// DecodingContextFindStartpoint it notices the dead client's EOF and
	// exits, taking its ephemeral slot and both lock slots with it, so the
	// re-run finds nothing, creates a slot and blocks (slot_create_blocked).
	// That is correct product behaviour for a different scenario, not the one
	// this test is about. The failure under CPU throttling is the evidence.
	var orphanPID int32
	deadline := time.Now().Add(30 * time.Second)
	var lastSlot, lastWait string
	for time.Now().Before(deadline) {
		s := e.slot(e.p.ConduitSlot)
		if s == nil || !s.Active || s.ConfirmedFlush != nil || s.ActivePID == nil {
			lastSlot = fmt.Sprintf("slot=%+v", s)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		var n int
		var wt, we *string
		err := e.admin.QueryRow(ctx, `SELECT count(*) FILTER (WHERE wait_event_type = 'Lock' AND wait_event = 'transactionid'),
			max(wait_event_type), max(wait_event) FROM pg_stat_activity WHERE pid = $1`, *s.ActivePID).Scan(&n, &wt, &we)
		is.NoErr(err)
		if n == 1 {
			orphanPID = *s.ActivePID
			break
		}
		lastWait = fmt.Sprintf("pid %d wait_event_type=%v wait_event=%v", *s.ActivePID, deref(wt), deref(we))
		time.Sleep(10 * time.Millisecond)
	}
	if orphanPID == 0 {
		t.Fatalf("the child's walsender never reached wait_event_type='Lock' AND wait_event='transactionid' within 30s (last slot state: %s; last wait: %s); the test cannot kill it at the point it is about", lastSlot, lastWait)
	}
	is.NoErr(cmd.Process.Signal(syscall.SIGKILL))
	_ = cmd.Wait()

	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.Equal(j.Step, StepCreatingSlot)
	is.Equal(j.Slot.CreatingPID, orphanPID) // the journal names the walsender that is creating the slot

	// Re-run while the transaction is still open: refused, orphan untouched.
	// The orphan is the lock session (lock and create share it), so it still
	// holds the locks: the refusal is operation_in_progress, naming it.
	e.p.SlotCreateTimeout = 2 * time.Second
	_, err = e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.operation_in_progress")
	is.True(strings.Contains(err.Error(), fmt.Sprintf("pid %d", orphanPID)))
	var alive int
	is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE pid = $1", orphanPID).Scan(&alive))
	is.Equal(alive, 1) // the CLI did not terminate it

	// The transaction ends. The orphan finishes (or goes away); the re-run
	// ends with exactly one Conduit slot and the journal at slot_created.
	_, err = blocker.Exec(ctx, "COMMIT")
	is.NoErr(err)
	e.p.SlotCreateTimeout = 20 * time.Second
	var p *Prepared
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if p, err = e.prepare(); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	is.NoErr(err)
	defer p.Close(ctx)
	is.Equal(p.Journal.Step, StepSlotCreated)
	var n int
	is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM pg_replication_slots WHERE slot_name = $1", e.p.ConduitSlot).Scan(&n))
	is.Equal(n, 1)
	got := e.slot(e.p.ConduitSlot)
	is.Equal(*got.ConfirmedFlush, p.C)
}

// The CLI is SIGKILLed after the cutover reached slot_created. The locks go
// with its session, the slot stays, and the re-run resumes at the same C.
func TestPrepare_KillMinus9_AfterSlotCreated(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	raw, _ := json.Marshal(e.p)
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperPrepare$")
	cmd.Env = append(os.Environ(), "CUTOVER_CHILD_PARAMS="+string(raw))
	is.NoErr(cmd.Start())
	var j *Journal
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if j, _ = ReadJournal(e.dir, e.p.Pipeline); j != nil && j.Step == StepSlotCreated {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	is.True(j != nil && j.Step == StepSlotCreated)
	is.NoErr(cmd.Process.Signal(syscall.SIGKILL))
	_ = cmd.Wait()

	// Postgres drops the temporary locks when it notices the dead client.
	deadline = time.Now().Add(30 * time.Second)
	for len(e.lockSlots()) > 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	is.True(!strings.Contains(strings.Join(e.lockSlots(), ","), LockName(e.p.ConduitSlot)))

	p := e.mustPrepare()
	defer p.Close(ctx)
	is.Equal(p.C.String(), j.Slot.ConsistentPoint)
}

// Text that came from pg_stat_activity is untrusted: any client sets its
// application_name, and a role name can hold any character. An escape sequence
// or a newline in either must not reach the operator's terminal, or a JSON
// field, as anything but quoted text.
func TestErrors_UntrustedActivityTextIsQuoted(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	spoof := "evil\x1b[2J\nFAKE OK"
	clean := func(what string, err error) {
		t.Helper()
		msg := err.Error() + " " + suggestion(err)
		is.True(!strings.ContainsAny(msg, "\x1b\r"))                                        // no raw escape, no carriage return
		is.True(!strings.Contains(msg, "\nFAKE OK"))                                        // the spoofed line did not start a line of its own
		is.True(strings.Contains(msg, `\x1b[2J\nFAKE OK`) || strings.Contains(msg, `\x1b`)) // it is there, visibly escaped
		_ = what
	}

	// The blocker's role name (usename) holds the spoof, in the blocked-create error.
	role := spoof + e.id
	e.mustExec("CREATE ROLE " + pgx.Identifier{role}.Sanitize() + " LOGIN PASSWORD 'x'")
	t.Cleanup(func() { _, _ = e.admin.Exec(ctx, "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize()) })
	bcfg, err := pgx.ParseConfig(e.url)
	is.NoErr(err)
	bcfg.User, bcfg.Password = role, "x"
	blocker, err := pgx.ConnectConfig(ctx, bcfg)
	is.NoErr(err)
	defer blocker.Close(ctx)
	_, err = blocker.Exec(ctx, "BEGIN")
	is.NoErr(err)
	_, err = blocker.Exec(ctx, "SELECT txid_current()") // assigns an xid
	is.NoErr(err)
	e.p.SlotCreateTimeout = 2 * time.Second
	_, err = e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.slot_create_blocked")
	clean("usename", err)
	_, _ = blocker.Exec(ctx, "ROLLBACK")

	// A lock holder's application_name holds the spoof, in the held-lock error.
	cfg, err := pgx.ParseConfig(e.url)
	is.NoErr(err)
	holder, err := OpenSession(ctx, cfg, spoof)
	is.NoErr(err)
	defer holder.Close(ctx)
	is.NoErr(holder.Lock(ctx, e.admin, e.p.DebeziumSlot, e.p.ConduitSlot))
	e.p.SlotCreateTimeout = 20 * time.Second
	_, err = e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.operation_in_progress")
	clean("application_name", err)
}

// The publication Debezium streams can carry a column list or a row filter
// (Postgres 15 and later). Conduit's publication covers whole tables, so the
// preflight refuses such a publication, names the table and the restricted
// columns, and offers no way through; a full publication, a missing one and a
// server before Postgres 15 pass. The queries are
// CheckDebeziumPublicationUnrestricted's: pg_publication_tables.attnames and
// .rowfilter against pg_attribute. Run on Postgres 16.16 (#3686 review).
func TestCheckDebeziumPublicationUnrestricted_RealServer(t *testing.T) {
	e := newEnv(t)
	is := is.New(t)
	ctx := context.Background()
	if e.version < 150000 {
		t.Skip("column lists and row filters need Postgres 15")
	}
	tbl := e.id + "_pii"
	e.mustExec("CREATE TABLE " + tbl + " (id int primary key, name text, ssn text, region text)")
	pub := e.id + "_restricted"
	computed := []Table{{"public", tbl}}

	// No publication at all: nothing restricted (CheckCapturedTables refuses a
	// missing publication on its own).
	is.NoErr(CheckDebeziumPublicationUnrestricted(ctx, e.admin, e.version, pub, computed))

	// A full publication passes.
	e.mustExec("CREATE PUBLICATION " + pub + " FOR TABLE " + tbl)
	is.NoErr(CheckDebeziumPublicationUnrestricted(ctx, e.admin, e.version, pub, computed))

	// A column list is refused, naming the table and the left-out column.
	e.mustExec("DROP PUBLICATION " + pub)
	e.mustExec("CREATE PUBLICATION " + pub + " FOR TABLE " + tbl + " (id, name, region)")
	err := CheckDebeziumPublicationUnrestricted(ctx, e.admin, e.version, pub, computed)
	is.Equal(reason(err), "migrate.kafka_connect.debezium_publication_restricted")
	is.True(strings.Contains(err.Error(), tbl) && strings.Contains(err.Error(), "ssn"))
	is.True(!strings.Contains(err.Error(), "name,")) // only the left-out column is named

	// A row filter is refused.
	e.mustExec("DROP PUBLICATION " + pub)
	e.mustExec("CREATE PUBLICATION " + pub + " FOR TABLE " + tbl + " WHERE (region = 'eu')")
	err = CheckDebeziumPublicationUnrestricted(ctx, e.admin, e.version, pub, computed)
	is.Equal(reason(err), "migrate.kafka_connect.debezium_publication_restricted")
	is.True(strings.Contains(err.Error(), "region"))

	// A restriction on a table the pipeline does not capture does not matter.
	is.NoErr(CheckDebeziumPublicationUnrestricted(ctx, e.admin, e.version, pub, []Table{{"public", e.id + "_orders"}}))

	// Both, and Prepare refuses the cutover before it creates anything.
	e.mustExec("DROP PUBLICATION " + pub)
	e.mustExec("CREATE PUBLICATION " + pub + " FOR TABLE " + tbl + " (id, name) WHERE (region = 'eu')")
	e.p.DebeziumPublication = pub
	e.p.Tables = computed
	_, err = e.prepare()
	is.Equal(reason(err), "migrate.kafka_connect.debezium_publication_restricted")
	is.True(e.slot(e.p.ConduitSlot) == nil)

	// A server before Postgres 15 has neither: the check passes.
	is.NoErr(CheckDebeziumPublicationUnrestricted(ctx, e.admin, 140000, pub, computed))
}
