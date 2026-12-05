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
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/goccy/go-json"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/matryer/is"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// These tests run against a real Postgres, a real Kafka and real Kafka
// Connect workers with Debezium (testdata/docker-compose.yml, or any stack
// with Debezium 2.7 or later). A missing variable is a failure, never a skip.
//
//	CUTOVER_PG_URL=postgres://postgres:postgres@127.0.0.1:<port>/inventory
//	CUTOVER_CONNECT_URL=http://127.0.0.1:<port>                 # the "connect" service
//	CUTOVER_CONNECT_ACKS0_URL=http://127.0.0.1:<port>           # "connect-acks0": producer.acks=0
//	CUTOVER_CONNECT_NONE_URL=http://127.0.0.1:<port>            # "connect-none": override policy None
//	CUTOVER_CONNECT_PRINCIPAL_URL=http://127.0.0.1:<port>       # "connect-principal": override policy Principal
//	CUTOVER_KAFKA_ADDR=127.0.0.1:56430                          # Kafka's host listener
//	CUTOVER_CONNECT_CONTAINER=<container of the "connect" service>  # killed by one test
//	go test -tags cutover_dbz ./pkg/kcmigrate/cutover
func dbzURLs(t testing.TB) (pg, connect string) {
	t.Helper()
	return mustEnv(t, "CUTOVER_PG_URL"), mustEnv(t, "CUTOVER_CONNECT_URL")
}

func mustEnv(t testing.TB, k string) string {
	t.Helper()
	v := os.Getenv(k)
	if v == "" {
		t.Fatalf("INFRA: %s must be set (see testdata/docker-compose.yml)", k)
	}
	return v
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

// dbzConfig is the connector config every test starts from: pgoutput, a
// filtered publication on the test's table, no snapshot, and
// producer.override.acks=all, without which the cutover refuses the
// connector (Decision 5 (a)).
func (e *denv) dbzConfig() map[string]string {
	return map[string]string{
		"connector.class":   "io.debezium.connector.postgresql.PostgresConnector",
		"database.hostname": "pg", "database.port": "5432", "database.user": dbzPGCredential, "database.password": dbzPGCredential,
		"database.dbname": "inventory", "topic.prefix": e.id, "plugin.name": "pgoutput",
		"slot.name": e.id + "_dbz", "publication.name": e.id + "_dbzpub", "publication.autocreate.mode": "filtered",
		keyTableInclude: "public." + e.table, "snapshot.mode": "never", "tasks.max": "1",
		keyProducerOverrideAcks: "all",
	}
}

func newDenv(t *testing.T) *denv {
	t.Helper()
	return newDenvWith(t, os.Getenv("CUTOVER_CONNECT_URL"), nil)
}

// newDenvWith starts a Debezium connector on the worker at cu, with the
// default config changed by edit (nil: unchanged), and waits until it has an
// offset with lsn_commit. A reference slot (test_decoding) is created before
// anything is written, so the union check knows the commit LSN of every row.
func newDenvWith(t *testing.T, cu string, edit func(map[string]string)) *denv {
	t.Helper()
	ctx := context.Background()
	pgu, _ := dbzURLs(t)
	if cu == "" {
		t.Fatal("INFRA: no Kafka Connect URL")
	}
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
	e.exec("SELECT pg_create_logical_replication_slot($1, 'test_decoding')", e.refSlot())
	t.Cleanup(e.cleanup)

	cfg := e.dbzConfig()
	if edit != nil {
		edit(cfg)
	}
	e.post("/connectors", map[string]any{"name": e.id, "config": cfg}, http.StatusCreated)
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

func (e *denv) refSlot() string { return e.id + "_ref" }

// dbzPGCredential is the user and password of the compose stack's Postgres.
const dbzPGCredential = "postgres"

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

// run is Prepare and Continue in one go, closing the session.
func (e *denv) run(d DebeziumParams) (*Observed, error) {
	ctx := context.Background()
	p, err := Prepare(ctx, e.p)
	if err != nil {
		return nil, err
	}
	defer p.Close(ctx)
	return p.Continue(ctx, d)
}

// runToHandoff re-runs the cutover until it reaches handed_off, as an
// operator would after a kill: a lock the dead session held clears once
// Postgres notices its client is gone.
func (e *denv) runToHandoff() *Observed {
	e.t.Helper()
	var obs *Observed
	var err error
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		if obs, err = e.run(e.dparams()); err == nil {
			return obs
		}
	}
	e.t.Fatalf("the cutover did not reach handed_off: %v", err)
	return nil
}

func (e *denv) status() connectrest.Status {
	e.t.Helper()
	st, found, err := e.connect.Status(context.Background(), e.id)
	if err != nil || !found {
		e.t.Fatalf("status: %v %v", found, err)
	}
	return st
}

func (e *denv) journal() *Journal {
	e.t.Helper()
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

// nothingCreated checks that a refusal at Prepare left no journal, no
// Conduit slot and no Conduit publication.
func (e *denv) nothingCreated() {
	e.t.Helper()
	is := is.New(e.t)
	j, err := ReadJournal(e.dir, e.p.Pipeline)
	is.NoErr(err)
	is.True(j == nil)
	var n int
	is.NoErr(e.admin.QueryRow(context.Background(), "SELECT (SELECT count(*) FROM pg_replication_slots WHERE slot_name = $1) + (SELECT count(*) FROM pg_publication WHERE pubname = $2)",
		e.p.ConduitSlot, e.p.ConduitPublication).Scan(&n))
	is.Equal(n, 0)
}

// ---- The union check (design doc 20261204, (f)) ----

// event is one change as a stream carries it: the change's LSN (Debezium's
// source.lsn), the row's key and the operation.
type event struct {
	lsn uint64
	id  int64
	op  string
}

// unionCheck checks what the overlap promises after a handoff, on the
// test's table: no committed row is missing from both Debezium's topic and
// Conduit's slot; every row committed before C is in the topic; Conduit's
// slot holds exactly the rows committed at or after C (premise (a)); and the
// dedupe rule from "What the report says about duplicates" (drop a Conduit
// event when Debezium's topic has the same (source.lsn, key, op)) drops only
// events whose row is in the topic and whose commit is inside the reported
// range [C, commit of O.txId]. It returns the number of duplicates.
//
// The commit LSN of each row comes from the reference slot (test_decoding,
// created before any row): a transaction is in a slot created at C exactly
// when its commit record ends after C. Conduit's slot is peeked, never
// consumed.
func (e *denv) unionCheck(c pglogrepl.LSN, obs *Observed) (duplicates int) {
	e.t.Helper()
	t := e.t
	rows := e.tableIDs()
	commitOf, commitOfXid := e.refCommits()
	conduit := e.conduitEvents()
	kafka := e.topicEvents(e.id + ".public." + e.table)
	inKafka, inConduit := idsOf(kafka), idsOf(conduit)

	var lost, preCMissing, postCMissing, preCInConduit []int64
	for id := range rows {
		end, ok := commitOf[id]
		if !ok {
			t.Fatalf("row %d is not in the reference slot", id)
		}
		switch {
		case !inKafka[id] && !inConduit[id]:
			lost = append(lost, id)
		case end <= uint64(c) && !inKafka[id]:
			preCMissing = append(preCMissing, id)
		case end > uint64(c) && !inConduit[id]:
			postCMissing = append(postCMissing, id)
		}
	}
	for id := range inConduit {
		if commitOf[id] <= uint64(c) {
			preCInConduit = append(preCInConduit, id)
		}
	}
	t.Logf("union check: %d rows, %d in Debezium's topic, %d in Conduit's slot, C %s", len(rows), len(inKafka), len(inConduit), c)
	if len(lost)+len(preCMissing)+len(postCMissing)+len(preCInConduit) > 0 {
		slices.Sort(lost)
		slices.Sort(preCMissing)
		slices.Sort(postCMissing)
		slices.Sort(preCInConduit)
		t.Fatalf("union check failed: lost (in neither) %v; before C and not in Kafka %v; after C and not in Conduit's slot %v; before C and in Conduit's slot %v",
			lost, preCMissing, postCMissing, preCInConduit)
	}
	duplicates = e.checkDedupe(c, obs, conduit, kafka, commitOf, commitOfXid)
	t.Logf("union check: %d duplicates (the dedupe rule drops them; every one is in the topic and in the reported range)", duplicates)
	return duplicates
}

// checkDedupe applies the dedupe rule (drop a Conduit event when Debezium's
// topic has the same (source.lsn, key, op)) and checks that every dropped
// event's row is in the topic and commits inside [C, commit of O.txId].
func (e *denv) checkDedupe(c pglogrepl.LSN, obs *Observed, conduit, kafka []event, commitOf, commitOfXid map[int64]uint64) (dropped int) {
	e.t.Helper()
	kafkaEvents := map[event]bool{}
	for _, ev := range kafka {
		kafkaEvents[ev] = true
	}
	inKafka := idsOf(kafka)
	var rangeEnd uint64
	if obs != nil && obs.HasTxID {
		rangeEnd = commitOfXid[int64(obs.TxID)]
	}
	for _, ev := range conduit {
		if !kafkaEvents[ev] {
			continue
		}
		dropped++
		if !inKafka[ev.id] {
			e.t.Fatalf("the dedupe rule dropped row %d, which is not in the topic", ev.id)
		}
		if obs == nil || !obs.HasTxID {
			continue
		}
		if end := commitOf[ev.id]; end <= uint64(c) || rangeEnd == 0 || end > rangeEnd {
			e.t.Fatalf("duplicate of row %d commits at %X, outside the reported range [%s, commit of txId %d at %X]", ev.id, end, c, obs.TxID, rangeEnd)
		}
	}
	return dropped
}

func idsOf(evs []event) map[int64]bool {
	out := map[int64]bool{}
	for _, ev := range evs {
		out[ev.id] = true
	}
	return out
}

// tableIDs is the ids of the rows of the test's table.
func (e *denv) tableIDs() map[int64]bool {
	e.t.Helper()
	rows := map[int64]bool{}
	r, err := e.admin.Query(context.Background(), "SELECT id FROM "+e.table)
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Close()
	for r.Next() {
		var id int64
		if err := r.Scan(&id); err != nil {
			e.t.Fatal(err)
		}
		rows[id] = true
	}
	if err := r.Err(); err != nil {
		e.t.Fatal(err)
	}
	return rows
}

// refCommits reads the reference slot: the commit-record end of every row of
// the test's table, by id, and of every transaction, by xid.
func (e *denv) refCommits() (byID, byXid map[int64]uint64) {
	e.t.Helper()
	ctx := context.Background()
	r, err := e.admin.Query(ctx, "SELECT lsn::text, xid::text::bigint, data FROM pg_logical_slot_peek_changes($1, NULL, NULL)", e.refSlot())
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Close()
	byID, byXid = map[int64]uint64{}, map[int64]uint64{}
	insert := regexp.MustCompile(`^table public\.` + regexp.QuoteMeta(e.table) + `: INSERT: id\[integer\]:(\d+) `)
	var pending []int64
	for r.Next() {
		var lsnText, data string
		var xid int64
		if err := r.Scan(&lsnText, &xid, &data); err != nil {
			e.t.Fatal(err)
		}
		switch {
		case strings.HasPrefix(data, "BEGIN"):
			pending = pending[:0]
		case strings.HasPrefix(data, "COMMIT"):
			l, err := pglogrepl.ParseLSN(lsnText)
			if err != nil {
				e.t.Fatal(err)
			}
			for _, id := range pending {
				byID[id] = uint64(l)
			}
			byXid[xid] = uint64(l)
		default:
			if m := insert.FindStringSubmatch(data); m != nil {
				var id int64
				_, _ = fmt.Sscan(m[1], &id)
				pending = append(pending, id)
			}
		}
	}
	if err := r.Err(); err != nil {
		e.t.Fatal(err)
	}
	return byID, byXid
}

// conduitEvents peeks Conduit's slot (pgoutput, protocol 1, Conduit's
// publication) and returns its changes to the test's table.
func (e *denv) conduitEvents() []event {
	e.t.Helper()
	ctx := context.Background()
	r, err := e.admin.Query(ctx, "SELECT lsn::text, data FROM pg_logical_slot_peek_binary_changes($1, NULL, NULL, 'proto_version', '1', 'publication_names', $2)",
		e.p.ConduitSlot, e.p.ConduitPublication)
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Close()
	rel := map[uint32]string{}
	var out []event
	for r.Next() {
		var lsnText string
		var data []byte
		if err := r.Scan(&lsnText, &data); err != nil {
			e.t.Fatal(err)
		}
		l, _ := pglogrepl.ParseLSN(lsnText)
		msg, err := pglogrepl.Parse(data)
		if err != nil {
			e.t.Fatal(err)
		}
		switch m := msg.(type) {
		case *pglogrepl.RelationMessage:
			rel[m.RelationID] = m.RelationName
		case *pglogrepl.InsertMessage:
			if rel[m.RelationID] != e.table {
				continue
			}
			var id int64
			_, _ = fmt.Sscan(string(m.Tuple.Columns[0].Data), &id)
			out = append(out, event{lsn: uint64(l), id: id, op: "c"})
		}
	}
	if err := r.Err(); err != nil {
		e.t.Fatal(err)
	}
	return out
}

// kafkaClient is a client of the stack's Kafka (CUTOVER_KAFKA_ADDR).
func kafkaClient(t testing.TB, opts ...kgo.Opt) *kgo.Client {
	t.Helper()
	cl, err := kgo.NewClient(append([]kgo.Opt{kgo.SeedBrokers(mustEnv(t, "CUTOVER_KAFKA_ADDR"))}, opts...)...)
	if err != nil {
		t.Fatalf("INFRA: %v", err)
	}
	t.Cleanup(cl.Close)
	return cl
}

// topicRecords reads a topic from the start until it is idle for 3 s. Read
// once Debezium has stopped, the topic is final.
func topicRecords(t testing.TB, topic string) []*kgo.Record {
	t.Helper()
	cl := kafkaClient(t, kgo.ConsumeTopics(topic), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.FetchMaxWait(500*time.Millisecond))
	var out []*kgo.Record
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		fs := cl.PollFetches(ctx)
		cancel()
		n := 0
		fs.EachRecord(func(r *kgo.Record) { out = append(out, r); n++ })
		if n == 0 {
			return out
		}
	}
}

// topicEvents reads Debezium's topic for a table: JSON values with or
// without the schema envelope; tombstones are skipped (a tombstone goes with
// its delete).
func (e *denv) topicEvents(topic string) []event {
	e.t.Helper()
	var out []event
	for _, r := range topicRecords(e.t, topic) {
		if len(r.Value) == 0 {
			continue
		}
		var v struct {
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(r.Value, &v); err != nil {
			e.t.Fatal(err)
		}
		body := r.Value
		if len(v.Payload) > 0 {
			body = v.Payload
		}
		var p struct {
			Op    string `json:"op"`
			After *struct {
				ID int64 `json:"id"`
			} `json:"after"`
			Before *struct {
				ID int64 `json:"id"`
			} `json:"before"`
			Source struct {
				LSN uint64 `json:"lsn"`
			} `json:"source"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			e.t.Fatal(err)
		}
		ev := event{lsn: p.Source.LSN, op: p.Op}
		switch {
		case p.After != nil:
			ev.id = p.After.ID
		case p.Before != nil:
			ev.id = p.Before.ID
		}
		out = append(out, ev)
	}
	return out
}

// createTopic creates a topic with one partition and the given configs.
func createTopic(t testing.TB, name string, configs map[string]string) {
	t.Helper()
	cl := kafkaClient(t)
	req := kmsg.NewPtrCreateTopicsRequest()
	rt := kmsg.NewCreateTopicsRequestTopic()
	rt.Topic, rt.NumPartitions, rt.ReplicationFactor = name, 1, 1
	for k, v := range configs {
		c := kmsg.NewCreateTopicsRequestTopicConfig()
		c.Name, c.Value = k, kmsg.StringPtr(v)
		rt.Configs = append(rt.Configs, c)
	}
	req.Topics = append(req.Topics, rt)
	resp, err := req.RequestWith(context.Background(), cl)
	if err != nil {
		t.Fatalf("INFRA: %v", err)
	}
	if ec := resp.Topics[0].ErrorCode; ec != 0 {
		t.Fatalf("INFRA: create topic %s: error code %d", name, ec)
	}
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

// changeAndBack is the reviewer's sequence (round 9 on #3591): the include
// list narrowed to other, a marker row into orders that the narrowed task
// does not capture, then the saved config put back. Both PUTs restart the
// task; the config compares equal afterwards. The narrowed task runs for 3 s
// after the marker, so it commits offsets past it: with no hold, the
// restored task can restart from an offset before the marker and deliver it
// after all (seen on this stack), and the sequence would test nothing.
func (e *denv) changeAndBack(narrower, saved map[string]string) {
	e.t.Helper()
	e.changeAndBackHolding(narrower, saved, 3*time.Second)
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

func (e *denv) cleanup() {
	ctx := context.Background()
	_ = e.connect.Delete(ctx, e.id)
	for _, s := range []string{e.p.ConduitSlot, e.id + "_dbz", e.refSlot()} {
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

// ---- The handoff, against a real Debezium ----

// The whole Debezium side: wait until Debezium's committed offset and its
// slot pass C, check the pass, stop it, check the scope, record O. Then the
// union check: nothing is in neither stream.
func TestContinue_Flow(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	stop := e.commits()
	defer stop()

	p := e.mustPrepare()
	defer p.Close(ctx)
	j := e.journal()
	is.True(j.Debezium.Walsender != nil && j.Debezium.Walsender.BackendStart != "") // Prepare's identity
	is.Equal(j.Debezium.Config.Config["database.password"], "<redacted>")
	is.Equal(j.Debezium.Config.Config["database.user"], dbzPGCredential)

	obs, err := p.Continue(ctx, e.dparams())
	is.NoErr(err)
	stop()

	is.True(obs.Lc >= p.C)
	is.True(obs.FStop != nil && *obs.FStop >= p.C)
	is.Equal(obs.StoppedBy, "cli")
	st := e.status()
	is.Equal(st.State, "STOPPED")
	is.Equal(len(st.Tasks), 0)
	s, err := ReadSlot(ctx, e.admin, e.version, e.id+"_dbz")
	is.NoErr(err)
	is.True(s != nil && !s.Active)

	j = e.journal()
	is.Equal(j.Step, StepHandedOff)
	is.True(j.Debezium.Waited != nil)
	is.Equal(j.Debezium.HandedOff.StoppedBy, "cli")
	e.unionCheck(p.C, obs)

	// A re-run past handed_off only reports.
	p.Close(ctx)
	obs2, err := e.run(e.dparams())
	is.NoErr(err)
	is.Equal(obs2.Lc, obs.Lc)
	is.Equal(*obs2.FStop, *obs.FStop)
}

// Without --stop-connector the cutover never stops Debezium: the handoff
// waits for the operator, and a stop by hand is accepted.
func TestContinue_StoppedByTheOperator(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	stop := e.commits()
	defer stop()
	d := e.dparams()
	d.StopConnector = false
	d.StopTimeout = 2 * time.Second
	_, err := e.run(d)
	is.Equal(reason(err), "migrate.kafka_connect.stop_timeout")
	is.Equal(e.status().State, "RUNNING") // not stopped behind the operator's back
	is.Equal(e.journal().Step, StepHandingOff)

	e.stopByHand()
	stop()
	d.StopTimeout = 30 * time.Second
	obs, err := e.run(d)
	is.NoErr(err)
	is.Equal(obs.StoppedBy, "operator")
	is.Equal(e.journal().Step, StepHandedOff)
	e.unionCheck(e.mustC(), obs)
}

// An idle database commits nothing: the wait times out with cutover_timeout,
// Debezium is untouched, and once it commits again the re-run continues.
func TestContinue_IdleTimeout_ThenResumes(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	d := e.dparams()
	d.WaitTimeout = 2 * time.Second
	_, err := e.run(d)
	is.Equal(reason(err), "migrate.kafka_connect.cutover_timeout")
	is.True(strings.Contains(suggestion(err), "nothing was stopped"))
	is.Equal(e.status().State, "RUNNING")
	is.Equal(e.journal().Step, StepWaiting)

	// Two separate transactions, as the fix text says, then the re-run.
	e.insert(1)
	time.Sleep(300 * time.Millisecond)
	e.insert(1)
	d.WaitTimeout = 30 * time.Second
	obs, err := e.run(d)
	is.NoErr(err)
	is.Equal(e.status().State, "STOPPED")
	e.unionCheck(e.mustC(), obs)
}

func (e *denv) mustC() pglogrepl.LSN {
	e.t.Helper()
	c, err := pglogrepl.ParseLSN(e.journal().Slot.ConsistentPoint)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// --emit-cutover-marker on an idle database (premise (c)): with a heartbeat
// one marker ends the wait, excluded prefix or not (cases B and C); without
// one, markers end it when the prefix is not excluded (case D2). An excluded
// prefix and no heartbeat is refused before anything is created.
func TestContinue_Markers(t *testing.T) {
	for name, tc := range map[string]struct {
		edit     func(map[string]string)
		refused  bool
		messages bool // marker records reach <topic.prefix>.message
	}{
		"B heartbeat": {func(c map[string]string) { c[keyHeartbeatInterval] = "1000" }, false, true},
		"C heartbeat, prefix excluded": {func(c map[string]string) {
			c[keyHeartbeatInterval] = "1000"
			c[keyMessagePrefixExclude] = `conduit\.migrate\.cutover`
		}, false, false},
		"D2 no heartbeat":               {nil, false, true},
		"no heartbeat, prefix excluded": {func(c map[string]string) { c[keyMessagePrefixExclude] = `conduit\.migrate\.cutover` }, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newDenvWith(t, os.Getenv("CUTOVER_CONNECT_URL"), tc.edit)
			is := is.New(t)
			e.p.EmitCutoverMarker = true
			d := e.dparams()
			obs, err := e.run(d)
			if tc.refused {
				is.Equal(reason(err), "migrate.kafka_connect.cutover_marker_unsupported")
				e.nothingCreated()
				return
			}
			is.NoErr(err)
			is.True(obs.MarkersSent >= 1)
			t.Logf("%d markers", obs.MarkersSent)
			msgs := topicRecords(t, e.id+".message")
			is.Equal(len(msgs) > 0, tc.messages)
			e.unionCheck(e.mustC(), obs)
		})
	}
}

// A connector someone resumed after the handoff is refused: never two writers.
func TestContinue_RestartedAfterStop_Refused(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	stop := e.commits()
	_, err := e.run(e.dparams())
	stop()
	is.NoErr(err)
	e.resume()
	_, err = e.run(e.dparams())
	is.Equal(reason(err), "migrate.kafka_connect.connector_running")
}

// ---- Failure-mode refusals on real workers (design doc 20261204) ----

// Every setting under which Debezium skips a record and moves its offset is
// refused at Prepare, before anything is created: errors.tolerance=all, a
// skipping failure mode (and its legacy name), producer.override.acks 0 or
// 1, and no override at all (Decision 5 (a)).
func TestPrepare_RefusesWhatSkipsRecords(t *testing.T) {
	for name, edit := range map[string]func(map[string]string){
		"errors.tolerance all":  func(c map[string]string) { c[keyErrorsTolerance] = "all" },
		"failure mode skip":     func(c map[string]string) { c[keyFailureMode] = "skip" },
		"legacy failure mode":   func(c map[string]string) { c[keyFailureModeLegacy] = "warn" },
		"acks 0":                func(c map[string]string) { c[keyProducerOverrideAcks] = "0" },
		"acks 1":                func(c map[string]string) { c[keyProducerOverrideAcks] = "1" },
		"no acks override (5a)": func(c map[string]string) { delete(c, keyProducerOverrideAcks) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newDenvWith(t, os.Getenv("CUTOVER_CONNECT_URL"), edit)
			is := is.New(t)
			_, err := Prepare(context.Background(), e.p)
			is.Equal(reason(err), "migrate.kafka_connect.failure_skips_records")
			e.nothingCreated()
			is.Equal(e.status().State, "RUNNING")
		})
	}
}

// Round-4 review of #3614: the default path. A connector with no override on
// a worker started with producer.acks=0 is refused; the same connector with
// producer.override.acks=all on that worker passes Prepare (the override is
// applied after the worker's settings).
func TestPrepare_RefusesNoOverrideOnAnAcks0Worker(t *testing.T) {
	cu := mustEnv(t, "CUTOVER_CONNECT_ACKS0_URL")
	is := is.New(t)
	e := newDenvWith(t, cu, func(c map[string]string) { delete(c, keyProducerOverrideAcks) })
	_, err := Prepare(context.Background(), e.p)
	is.Equal(reason(err), "migrate.kafka_connect.failure_skips_records")
	is.True(strings.Contains(err.Error(), "producer.override.acks is not set"))
	e.nothingCreated()

	cfg := e.savedConfig()
	cfg[keyProducerOverrideAcks] = "all"
	e.reconfigure(cfg)
	p := e.mustPrepare()
	p.Close(context.Background())
}

// Round-4 review of #3614: a worker whose
// connector.client.config.override.policy rejects acks cannot hold the
// override (creating the connector with it is a 400), so the connector is
// refused, and the refusal carries the worker's own words, which name the
// policy (PUT /connector-plugins/<class>/config/validate).
func TestPrepare_RefusesAWorkerWhosePolicyRejectsTheOverride(t *testing.T) {
	for _, tc := range []struct{ env, policy string }{
		{"CUTOVER_CONNECT_NONE_URL", "None"},
		{"CUTOVER_CONNECT_PRINCIPAL_URL", "Principal"},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			cu := mustEnv(t, tc.env)
			is := is.New(t)
			e := newDenvWith(t, cu, func(c map[string]string) { delete(c, keyProducerOverrideAcks) })
			// The worker refuses the override outright.
			cfg := e.savedConfig()
			cfg[keyProducerOverrideAcks] = "all"
			b, _ := json.Marshal(cfg)
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, cu+"/connectors/"+e.id+"/config", bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			is.NoErr(err)
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			is.Equal(resp.StatusCode, http.StatusBadRequest)
			t.Logf("PUT config with the override: %d %s", resp.StatusCode, raw)

			_, err = Prepare(context.Background(), e.p)
			is.Equal(reason(err), "migrate.kafka_connect.failure_skips_records")
			is.True(strings.Contains(err.Error(), "The '"+tc.policy+"' policy does not allow 'acks'"))
			is.True(strings.Contains(suggestion(err), "connector.client.config.override.policy=All"))
			e.nothingCreated()
		})
	}
}

// No walsender streams Debezium's slot (the connector is STOPPED, so it has
// no task): there is no identity to compare at the pass, so Prepare refuses
// before anything is created. A PAUSED connector is not this case: on Kafka
// Connect 4.0.0 with Debezium 3.2.4 its task keeps the walsender (the same
// active_pid before and 12 s after PUT /pause), so its identity is read and
// compared as a RUNNING one's; while paused its offset does not move and the
// wait does not pass.
func TestPrepare_RefusesAConnectorThatIsNotStreaming(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	e.stopByHand()
	for deadline := time.Now().Add(30 * time.Second); e.walsender() != 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the walsender did not exit")
		}
	}
	_, err := Prepare(context.Background(), e.p)
	is.Equal(reason(err), "migrate.kafka_connect.connector_not_streaming")
	e.nothingCreated()
}

// A role without pg_read_all_stats sees Debezium's walsender pid and a NULL
// backend_start (PG 16.16), so the identity cannot be read: refused.
func TestPrepare_RefusesAWalsenderIdentityItCannotRead(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	role := e.id + "_repl"
	e.exec("CREATE ROLE " + role + " LOGIN REPLICATION PASSWORD 'x'")
	t.Cleanup(func() { _, _ = e.admin.Exec(ctx, "DROP ROLE IF EXISTS "+role) })
	cfg, err := pgx.ParseConfig(e.url)
	is.NoErr(err)
	cfg.User, cfg.Password = role, "x"
	q, err := pgx.ConnectConfig(ctx, cfg)
	is.NoErr(err)
	defer q.Close(ctx)
	_, err = readWalsender(ctx, q, e.p.DebeziumSlot)
	is.Equal(reason(err), "migrate.kafka_connect.walsender_identity_unreadable")
	e.exec("GRANT pg_read_all_stats TO " + role)
	w, err := readWalsender(ctx, q, e.p.DebeziumSlot)
	is.NoErr(err)
	is.True(w != nil && w.PID == e.walsender())
}

// bigTable adds a table to Debezium's capture whose topic takes no record
// over 300 bytes, so one row there fails its send (RecordTooLargeException),
// as in premise (b). Conduit's tables follow.
func (e *denv) bigTable() string {
	e.t.Helper()
	big := e.id + "_big"
	e.exec("CREATE TABLE " + big + " (id serial primary key, v text)")
	e.t.Cleanup(func() { _, _ = e.admin.Exec(context.Background(), "DROP TABLE IF EXISTS "+big) })
	createTopic(e.t, e.id+".public."+big, map[string]string{"max.message.bytes": "300"})
	cfg := e.savedConfig()
	cfg[keyTableInclude] = "public." + e.table + ",public." + big
	e.reconfigure(cfg)
	e.p.Tables = []Table{{"public", big}, {"public", e.table}}
	e.waitLc()
	return big
}

// skipOversizedRow is the reviewer's sequence (review of def34727): with
// errors.tolerance=all, a row too large for its topic is acked and skipped
// and the offset passes it; then the setting is reverted. It returns the
// row's text. Each PUT restarts the task.
func (e *denv) skipOversizedRow(big string) string {
	e.t.Helper()
	saved := e.savedConfig()
	tolerant := maps.Clone(saved)
	tolerant[keyErrorsTolerance] = "all"
	e.reconfigure(tolerant)
	marker := "OVERSIZED-" + strings.Repeat("x", 2000)
	e.exec("INSERT INTO "+big+" (v) VALUES ($1)", marker)
	e.insert(1)
	time.Sleep(300 * time.Millisecond)
	e.insert(1)
	time.Sleep(2 * time.Second) // the offset passes the skipped row
	e.reconfigure(saved)
	return marker
}

// The change-and-revert case at Prepare: errors.tolerance=all, a row skipped,
// the setting reverted, all between Prepare's first walsender read and its
// config read. The config read sees the reverted config; the second identity
// read sees the restarted task: connector_changed, nothing created.
func TestPrepare_ChangedAndRevertedDuringItsReads_Refused(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	big := e.bigTable()
	testHookBetweenIdentityAndConfig = func() {
		testHookBetweenIdentityAndConfig = nil
		e.skipOversizedRow(big)
	}
	t.Cleanup(func() { testHookBetweenIdentityAndConfig = nil })
	_, err := Prepare(context.Background(), e.p)
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.True(strings.Contains(err.Error(), "restarted at Prepare"))
	e.nothingCreated()
}

// The change-and-revert case before the pass (design doc 20261204, row 8):
// once Prepare has read Debezium and before C exists, errors.tolerance=all, a
// row before C skipped (in neither Kafka nor Conduit's slot), the setting
// reverted. The config at the pass equals Prepare's; the walsender does not:
// connector_changed, and nothing is stopped.
func TestContinue_ChangedAndRevertedBeforeThePass_Refused(t *testing.T) {
	e := newDenv(t)
	is := is.New(t)
	ctx := context.Background()
	big := e.bigTable()
	testHookAfterPreflight = func() {
		testHookAfterPreflight = nil
		e.skipOversizedRow(big)
	}
	t.Cleanup(func() { testHookAfterPreflight = nil })
	p := e.mustPrepare()
	defer p.Close(ctx)
	stop := e.commits()
	defer stop()
	_, err := p.Continue(ctx, e.dparams())
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.True(strings.Contains(err.Error(), "between Prepare and the pass"))
	is.Equal(e.status().State, "RUNNING") // nothing stopped
	is.True(e.journal().Step.Before(StepWaited))
	// The row the refusal is about: committed before C and in neither stream.
	var n int
	is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM "+big+" WHERE v LIKE 'OVERSIZED-%'").Scan(&n))
	is.Equal(n, 1)
	is.Equal(len(topicRecords(t, e.id+".public."+big)), 0)
}

// ---- Flipped: operator sequences that lost rows under the no-overlap
// design now cost duplicates only (design doc 20261204, "Keep the sequence,
// flip the assertion") ----

// The config narrowed and put back after the pass, while the CLI is about to
// stop Debezium: rows Debezium skipped meanwhile are in Conduit's slot.
func TestContinue_ConnectorConfigChangedAndBack_Accepted(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	stop := e.commits()
	defer stop()
	saved := e.savedConfig()
	testHookBeforeStop = func() {
		testHookBeforeStop = nil
		e.changeAndBack(narrower, saved)
	}
	t.Cleanup(func() { testHookBeforeStop = nil })
	obs, err := e.run(e.dparams())
	is.NoErr(err)
	stop()
	e.unionCheck(e.mustC(), obs)
	e.markerOnlyInConduit()
}

// markerOnlyInConduit checks that the MARKER row changeAndBack writes while
// Debezium is narrowed is not in Debezium's topic and is in Conduit's slot:
// the sequence exercised the gap.
func (e *denv) markerOnlyInConduit() {
	e.t.Helper()
	var id int64
	if err := e.admin.QueryRow(context.Background(), "SELECT id FROM "+e.table+" WHERE v = 'MARKER'").Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	for _, ev := range e.topicEvents(e.id + ".public." + e.table) {
		if ev.id == id {
			e.t.Fatalf("the marker row %d is in Debezium's topic: the narrowed config did not skip it", id)
		}
	}
	for _, ev := range e.conduitEvents() {
		if ev.id == id {
			return
		}
	}
	e.t.Fatalf("the marker row %d is not in Conduit's slot", id)
}

// The config changed and changed back after the pass, then the operator
// stops Debezium by hand: accepted.
func TestContinue_ConfigChangedAndBack_ThenStoppedByHand_Accepted(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	stop := e.commits()
	defer stop()
	saved := e.savedConfig()
	d := e.dparams()
	d.StopConnector = false
	d.StopTimeout = 2 * time.Second
	_, err := e.run(d) // passes, then waits for the operator
	is.Equal(reason(err), "migrate.kafka_connect.stop_timeout")
	is.Equal(e.journal().Step, StepHandingOff)

	e.changeAndBack(narrower, saved)
	e.stopByHand()
	stop()
	d.StopTimeout = 30 * time.Second
	obs, err := e.run(d)
	is.NoErr(err)
	is.Equal(obs.StoppedBy, "operator")
	e.unionCheck(e.mustC(), obs)
	e.markerOnlyInConduit()
}

// The config changed and changed back between a run that passed and the
// re-run that stops Debezium: accepted.
func TestContinue_ConfigChangedAndBack_BetweenPassAndResume_Accepted(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	stop := e.commits()
	defer stop()
	saved := e.savedConfig()
	d := e.dparams()
	d.StopConnector = false
	d.StopTimeout = time.Second
	_, err := e.run(d)
	is.Equal(reason(err), "migrate.kafka_connect.stop_timeout")
	e.changeAndBack(narrower, saved)
	obs, err := e.run(e.dparams())
	is.NoErr(err)
	stop()
	e.unionCheck(e.mustC(), obs)
	e.markerOnlyInConduit()
}

// The config changed and changed back after the pass, then the connector
// PAUSED before the handoff looks at it: a PAUSED connector is not stopped,
// and the CLI stops only a RUNNING one, so the handoff waits and ends in
// stop_timeout. Nothing is lost.
func TestContinue_ConfigChangedAndBack_ThenPaused_StopTimeout(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	stop := e.commits()
	defer stop()
	saved := e.savedConfig()
	testHookBeforeWaited = func() {
		testHookBeforeWaited = nil
		e.changeAndBack(narrower, saved)
		e.rest(http.MethodPut, "/connectors/"+e.id+"/pause")
		for deadline := time.Now().Add(30 * time.Second); e.status().State != "PAUSED"; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the connector did not pause")
			}
		}
	}
	t.Cleanup(func() { testHookBeforeWaited = nil })
	d := e.dparams()
	d.StopTimeout = 3 * time.Second
	_, err := e.run(d)
	is.Equal(reason(err), "migrate.kafka_connect.stop_timeout")
	is.Equal(e.status().State, "PAUSED")
	is.Equal(e.journal().Step, StepHandingOff)
}

// Round 11 on #3591, flipped: during the cutover's own stop, the operator
// resumes the connector, narrows its include list, writes the marker row,
// puts the config back and stops it by hand; "burst" sends the calls back to
// back. The CLI stops a RUNNING connector again on its next poll (design doc
// 20261204, (f)), so the operator and the CLI can interleave in any order;
// the operator's calls here therefore never fail the test, and the sequence
// always ends with the saved config and a stop. Whatever the cutover sees,
// nothing is lost: a scope check that saw the narrowed config refuses, and
// the re-run, with the config back, completes.
func TestContinue_ResumedChangedAndStoppedByHandDuringItsOwnStop_Accepted(t *testing.T) {
	for _, burst := range []bool{false, true} {
		t.Run(fmt.Sprintf("burst=%v", burst), func(t *testing.T) {
			e, narrower := allTablesDenv(t)
			ctx := context.Background()
			stop := e.commits()
			defer stop()
			saved := e.savedConfig()
			pause := func(d time.Duration) {
				if !burst {
					time.Sleep(d)
				}
			}
			done := make(chan struct{})
			testHookAfterStop = func() {
				testHookAfterStop = nil
				go func() {
					defer close(done)
					e.operator(http.MethodPut, "/connectors/"+e.id+"/resume", nil)
					pause(2 * time.Second)
					e.operator(http.MethodPut, "/connectors/"+e.id+"/config", narrower)
					pause(time.Second)
					_, _ = e.admin.Exec(ctx, "INSERT INTO "+e.table+" (v) VALUES ('MARKER')")
					pause(3 * time.Second)
					e.operator(http.MethodPut, "/connectors/"+e.id+"/config", saved)
					pause(2 * time.Second)
					e.operator(http.MethodPut, "/connectors/"+e.id+"/stop", nil)
					_ = e.connect.WaitStopped(ctx, e.id, 60*time.Second, 100*time.Millisecond)
				}()
			}
			t.Cleanup(func() { testHookAfterStop = nil })
			d := e.dparams()
			d.Poll, d.StopTimeout = defaultPoll, DefaultStopTimeout
			obs, err := e.run(d)
			<-done
			stop()
			t.Logf("first run: %v", err)
			switch reason(err) {
			case "":
			case "migrate.kafka_connect.connector_changed", "postgres.import.tables_not_captured":
				is.New(t).True(strings.Contains(suggestion(err), "nothing is lost"))
			default:
				t.Fatalf("unexpected: %v", err)
			}
			if err != nil {
				obs = e.runToHandoff()
			} else if st := e.status(); st.State != "STOPPED" || len(st.Tasks) > 0 {
				t.Fatalf("handed off, then the operator's sequence left %s", st.State)
			}
			e.unionCheck(e.mustC(), obs)
		})
	}
}

// operator sends one REST call as an operator would, logging the answer and
// never failing the test: under the overlap the CLI may stop the connector
// in between, and nothing the operator does here can lose a row.
func (e *denv) operator(method, path string, body map[string]string) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, e.curl+path, rd)
	if err != nil {
		e.t.Logf("operator %s %s: %v", method, path, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Logf("operator %s %s: %v", method, path, err)
		return
	}
	resp.Body.Close()
	e.t.Logf("operator %s %s: %d", method, path, resp.StatusCode)
}

// Round 7 on #3591, flipped: Debezium's publication changed after the pass.
// A drop and re-add is accepted (Conduit's slot has the rows Debezium missed);
// a drop left in place is refused by the scope check after the stop, and
// nothing is lost.
func TestContinue_PublicationChanged(t *testing.T) {
	for _, readd := range []bool{true, false} {
		t.Run(fmt.Sprintf("re-added=%v", readd), func(t *testing.T) {
			e := newDenv(t)
			is := is.New(t)
			stop := e.commits()
			defer stop()
			testHookBeforeStop = func() {
				testHookBeforeStop = nil
				e.exec("ALTER PUBLICATION " + e.p.DebeziumPublication + " DROP TABLE " + e.table)
				e.exec("INSERT INTO " + e.table + " (v) VALUES ('MARKER')")
				time.Sleep(time.Second)
				if readd {
					e.exec("ALTER PUBLICATION " + e.p.DebeziumPublication + " ADD TABLE " + e.table)
				}
			}
			t.Cleanup(func() { testHookBeforeStop = nil })
			obs, err := e.run(e.dparams())
			stop()
			if readd {
				is.NoErr(err)
				e.unionCheck(e.mustC(), obs)
				return
			}
			is.Equal(reason(err), "postgres.import.tables_not_captured")
			is.True(strings.Contains(suggestion(err), "nothing is lost"))
			is.Equal(e.status().State, "STOPPED")
			is.Equal(e.journal().Step, StepHandingOff)
			e.unionCheck(e.mustC(), nil)
		})
	}
}

// ---- kill -9 (design doc 20261204, "Required crash tests") ----

// TestHelperContinue is the child of the crash tests. CUTOVER_KILL_AT names a
// hook at which it SIGKILLs itself; without it the parent kills it.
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
	die := func() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL); select {} }
	switch os.Getenv("CUTOVER_KILL_AT") {
	case "":
	case "after-slot-create":
		testHookAfterSlotCreate = die
	case "before-waited":
		testHookBeforeWaited = die
	case "before-stop":
		testHookBeforeStop = die
	case "after-stop":
		testHookAfterStop = die
	default:
		t.Fatal("unknown CUTOVER_KILL_AT")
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

// child starts the helper with e's parameters; at, when set, is the hook at
// which it kills itself.
func (e *denv) child(ctx context.Context, at string) *exec.Cmd {
	e.t.Helper()
	raw, _ := json.Marshal(map[string]any{"P": e.p, "D": e.curl})
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperContinue$")
	cmd.Env = append(os.Environ(), "CUTOVER_CHILD_PARAMS="+string(raw), "CUTOVER_KILL_AT="+at)
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	return cmd
}

// The named crash points of rows 5a: the child kills itself with SIGKILL at
// the hook; the journal is at the expected step; the re-run reaches
// handed_off with the C the first run journalled; the union check holds.
func TestCutover_KillMinus9_NamedPoints(t *testing.T) {
	for _, tc := range []struct {
		name, at string
		step     Step
	}{
		// CREATE_REPLICATION_SLOT returned, C not journalled: the re-run adopts
		// the unconsumed slot.
		{"TestCutover_KillMinus9_AfterSlotCreatedBeforeCJournalled", "after-slot-create", StepCreatingSlot},
		// The wait passed and was checked, waited not journalled: the re-run
		// polls and checks the pass again.
		{"TestCutover_KillMinus9_AfterPassBeforeWaited", "before-waited", StepWaiting},
		// handing_off journalled, PUT /stop not sent.
		{"TestCutover_KillMinus9_HandingOffBeforeStop", "before-stop", StepHandingOff},
		// PUT /stop sent, STOPPED not yet observed: the re-run accepts the stop.
		{"TestCutover_KillMinus9_HandingOffAfterStop", "after-stop", StepHandingOff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDenv(t)
			is := is.New(t)
			stop := e.commits()
			defer stop()
			cmd := e.child(context.Background(), tc.at)
			err := cmd.Wait()
			var ee *exec.ExitError
			is.True(cerrors.As(err, &ee))
			ws, _ := ee.Sys().(syscall.WaitStatus)
			is.True(ws.Signaled() && ws.Signal() == syscall.SIGKILL) // killed at the hook, not failed
			j1 := e.journal()
			is.Equal(j1.Step, tc.step)

			obs := e.runToHandoff()
			stop()
			j2 := e.journal()
			is.Equal(j2.Step, StepHandedOff)
			if j1.Slot.ConsistentPoint != "" {
				is.Equal(j2.Slot.ConsistentPoint, j1.Slot.ConsistentPoint) // C never changes once journalled
			}
			st := e.status()
			is.Equal(st.State, "STOPPED")
			is.Equal(len(st.Tasks), 0)
			e.unionCheck(e.mustC(), obs)
		})
	}
}

// Flipped from #3591: a run killed right after its own PUT /stop; the
// operator then resumes the connector, changes its config and back, and
// stops it by hand. The re-run accepts the stop: nothing is lost.
func TestContinue_KilledAfterItsOwnStop_ThenResumedChangedAndStoppedByHand_Accepted(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	stop := e.commits()
	defer stop()
	saved := e.savedConfig()
	_ = e.child(context.Background(), "after-stop").Wait()
	is.Equal(e.journal().Step, StepHandingOff)
	_ = e.connect.WaitStopped(context.Background(), e.id, 30*time.Second, 100*time.Millisecond)
	e.resume()
	e.changeAndBack(narrower, saved)
	e.stopByHand()
	stop()
	obs := e.runToHandoff()
	e.unionCheck(e.mustC(), obs)
	e.markerOnlyInConduit()
}

// Flipped from #3591: a run killed after handing_off and before its own stop
// request; the operator changes the config and back and stops by hand.
func TestContinue_KilledBeforeItsOwnStop_ThenChangedAndStoppedByHand_Accepted(t *testing.T) {
	e, narrower := allTablesDenv(t)
	is := is.New(t)
	stop := e.commits()
	defer stop()
	saved := e.savedConfig()
	_ = e.child(context.Background(), "before-stop").Wait()
	is.Equal(e.journal().Step, StepHandingOff)
	is.Equal(e.status().State, "RUNNING")
	e.changeAndBack(narrower, saved)
	e.stopByHand()
	stop()
	obs := e.runToHandoff()
	e.unionCheck(e.mustC(), obs)
	e.markerOnlyInConduit()
}

// workerURL is the REST URL of a worker container, read from Docker: a
// container started again gets a new host port.
func workerURL(t testing.TB, container string) string {
	t.Helper()
	out, err := exec.CommandContext(context.Background(), "docker", "port", container, "8083").Output()
	if err != nil {
		t.Fatalf("INFRA: docker port %s: %v", container, err)
	}
	return "http://" + strings.TrimSpace(strings.Split(string(out), "\n")[0])
}

// The Kafka Connect worker is killed with SIGKILL between the pass and the
// stop (a worker of its own, CUTOVER_CONNECT_CRASH_CONTAINER). The cutover
// cannot stop Debezium while the worker is down and does not hand off; once
// the worker is back, Debezium resumes from its committed offset
// (duplicates), and the re-run stops it and hands off. Conduit is never
// handed off while Debezium has a task.
func TestCutover_KillMinus9_ConnectWorkerBetweenPassAndStop(t *testing.T) {
	container := mustEnv(t, "CUTOVER_CONNECT_CRASH_CONTAINER")
	e := newDenvWith(t, workerURL(t, container), nil)
	is := is.New(t)
	stop := e.commits()
	defer stop()
	testHookBeforeStop = func() {
		testHookBeforeStop = nil
		out, err := exec.CommandContext(context.Background(), "docker", "kill", "--signal", "KILL", container).CombinedOutput()
		if err != nil {
			t.Fatalf("INFRA: docker kill: %v %s", err, out)
		}
	}
	t.Cleanup(func() { testHookBeforeStop = nil })
	_, err := e.run(e.dparams())
	t.Logf("with the worker killed: %v", err)
	is.True(err != nil) // the worker is gone: no handoff
	is.Equal(e.journal().Step, StepHandingOff)

	if out, err := exec.CommandContext(context.Background(), "docker", "start", container).CombinedOutput(); err != nil {
		t.Fatalf("INFRA: docker start: %v %s", err, out)
	}
	e.curl = workerURL(t, container)
	cl, err := connectrest.New(e.curl, nil)
	is.NoErr(err)
	e.connect = cl
	e.p.ConnectURL = e.curl
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(time.Second) {
		if st, found, err := e.connect.Status(context.Background(), e.id); err == nil && found && st.State == "RUNNING" && len(st.Tasks) == 1 && st.Tasks[0].State == "RUNNING" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("INFRA: the worker and the connector did not come back")
		}
	}
	time.Sleep(2 * time.Second) // Debezium re-delivers from its committed offset
	obs := e.runToHandoff()
	stop()
	st := e.status()
	is.Equal(st.State, "STOPPED")
	is.Equal(len(st.Tasks), 0)
	t.Logf("final offset %s, txId %d", obs.Lc, obs.TxID)
	// No range check here: records the killed worker had sent but whose
	// offsets it had not committed are in Kafka past O, so duplicates can
	// commit after O's transaction (seen on this stack: a duplicate at
	// 0/226ECC8 with O's transaction committed at 0/2268BD8). The per-event
	// rule still drops only rows that are in the topic, and nothing is lost.
	e.unionCheck(e.mustC(), nil)
}

// killSeed seeds the kill instants of TestContinue_KillMinus9_AtRandomInstants.
// Zero (the default) takes the clock, so every run, CI included, probes
// different instants; the seed is logged, and `-seed=<n>` replays a run.
var killSeed = flag.Uint64("seed", 0, "seed of the kill instants in TestContinue_KillMinus9_AtRandomInstants (0: from the clock)")

// killWindow is how long after its start the child may be killed. The child
// needs a few tens of ms to exec; Prepare takes a few hundred ms on a local
// stack, the wait and the handoff the following seconds, and a run that has
// not finished by 5 s is in its tail.
const killWindow = 5 * time.Second

// SIGKILL at a random instant of Prepare and Continue, then run to
// completion: whatever the kill interrupted, the re-run ends with Debezium
// stopped, one Conduit slot, the C the first run journalled, a journal at
// handed_off, and the union check holds. The instants come from killSeed,
// one per stratum of the first killWindow.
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
	var mu sync.Mutex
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

			cmd := e.child(ctx, "")
			time.Sleep(delay)
			is.NoErr(cmd.Process.Signal(syscall.SIGKILL))
			_ = cmd.Wait()

			j1, err := ReadJournal(e.dir, e.p.Pipeline)
			is.NoErr(err) // never a torn journal
			var killedAt Step
			if j1 != nil {
				killedAt = j1.Step
			}
			mu.Lock()
			hit[killedAt]++
			mu.Unlock()
			t.Logf("killed with the journal at %q", killedAt)

			obs := e.runToHandoff()
			stop()
			j2 := e.journal()
			is.Equal(j2.Step, StepHandedOff)
			if j1 != nil && j1.Slot.ConsistentPoint != "" {
				is.Equal(j2.Slot.ConsistentPoint, j1.Slot.ConsistentPoint)
			}
			var n int
			is.NoErr(e.admin.QueryRow(ctx, "SELECT count(*) FROM pg_replication_slots WHERE slot_name = $1", e.p.ConduitSlot).Scan(&n))
			is.Equal(n, 1)
			st := e.status()
			is.Equal(st.State, "STOPPED")
			is.Equal(len(st.Tasks), 0)
			e.unionCheck(e.mustC(), obs)
		})
	}
}
