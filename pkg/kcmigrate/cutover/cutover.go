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
	"slices"
	"strings"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
)

// DefaultSlotCreateTimeout bounds CREATE_REPLICATION_SLOT, which waits for
// open and prepared transactions (--slot-create-timeout).
const DefaultSlotCreateTimeout = 5 * time.Minute

// Params is what Prepare needs; the command builds it from the flags and the
// Debezium connector's config.
type Params struct {
	// Pipeline names the journal. Connector is the Kafka Connect connector.
	Pipeline, Connector string
	// PGURL is the connection string of the source database, password
	// included. The journal keeps it without the password.
	PGURL string
	// JournalDir holds <pipeline>.cutover.json. It must outlive the run.
	JournalDir string
	// ConnectURL is the Kafka Connect worker's REST URL (--connect-url).
	// Prepare reads the worker's version from it (GET /) and refuses a worker
	// that cannot stop a connector and keep it (checkStopSupported), and
	// reads the connector's config between two reads of its walsender's
	// identity (readDebeziumAtPrepare).
	ConnectURL string
	// EmitCutoverMarker writes a logical message with MarkerPrefix on every
	// poll of the wait (--emit-cutover-marker), so an idle database still
	// moves Debezium's offset. Prepare refuses it when markers cannot end
	// the wait (checkMarkerSupported).
	EmitCutoverMarker bool

	// DebeziumSlot is slot.name, DebeziumPlugin is plugin.name (pgoutput or
	// decoderbufs; empty skips the plugin comparison).
	DebeziumSlot, DebeziumPlugin string
	// ConduitSlot and ConduitPublication are logrepl.slotName and
	// logrepl.publicationName of the new pipeline.
	ConduitSlot, ConduitPublication string
	// Tables are the pipeline's tables (ResolveTables).
	Tables []Table
	// DebeziumPublication and DebeziumPublicationMode are publication.name
	// and publication.autocreate.mode as the connector config holds them;
	// empty is Debezium's default (dbz_publication, all_tables). Set them
	// whatever the mode: unless Debezium's slot uses decoderbufs, Prepare
	// checks Tables against the publication in every mode
	// (CheckCapturedTables), since an existing publication narrows what
	// Debezium captures in all of them.
	DebeziumPublication, DebeziumPublicationMode string
	// LSNCommit is Lc, Debezium's committed lsn_commit.
	LSNCommit pglogrepl.LSN

	// SlotCreateTimeout defaults to DefaultSlotCreateTimeout.
	SlotCreateTimeout time.Duration
}

// Prepared is a cutover that reached slot_created. It still holds the lock
// session; Close releases it.
type Prepared struct {
	// Journal is the journal as written at slot_created (or later, on a
	// re-run past it).
	Journal *Journal
	// C is the slot's consistent point.
	C pglogrepl.LSN
	// Server is what the preflight read.
	Server ServerInfo
	// PublicationVerified is true: the preflight read the publication Debezium
	// streams and found no column list and no row filter on the pipeline's
	// tables (or Postgres is before 15, or Debezium's slot is decoderbufs and
	// reads no publication). The migration report's kc.publication_unverified
	// note is cleared for the connector by this (migrate.Request
	// VerifiedPublications).
	PublicationVerified bool
	// Q is the regular connection the preflight used; Session holds the locks.
	Q       *pgx.Conn
	Session *Session

	params Params
	// reads, when set, replaces Q for the Debezium-side reads of Continue;
	// only unit tests set it.
	reads Querier
	// markers counts the cutover markers this run wrote.
	markers int
}

// querier is the connection the Debezium-side reads of Continue use.
func (p *Prepared) querier() Querier {
	if p.reads != nil {
		return p.reads
	}
	return p.Q
}

// Close ends the lock session (which drops the locks) and the connection.
func (p *Prepared) Close(ctx context.Context) {
	p.Session.Close(ctx)
	_ = p.Q.Close(ctx)
}

// connectStopSupported reads the worker's version and checks it can stop a
// connector and keep it. A worker that cannot be read is refused as well.
func connectStopSupported(ctx context.Context, connectURL string) (*connectrest.Client, error) {
	cl, err := connectrest.New(connectURL, nil)
	if err != nil {
		return nil, err
	}
	v, err := cl.Version(ctx)
	if err != nil {
		return nil, err
	}
	return cl, checkStopSupported(v)
}

// testHookAfterPreflight, when set by a test, runs between the preflight and
// the lock: the window in which another run can finish. testHookAfterSlotCreate
// runs once CREATE_REPLICATION_SLOT has returned, before C is journalled
// (TestCutover_KillMinus9_AfterSlotCreatedBeforeCJournalled).
var (
	testHookAfterPreflight  func()
	testHookAfterSlotCreate func()
)

// Prepare runs the cutover's steps up to slot_created (design: "Crash-safe
// cutover"): preflight, the locks, the publication, Conduit's slot. Every step
// is journalled before it changes anything, so a killed CLI is resumed by
// running Prepare again.
//
// Nothing here can lose a record: Debezium keeps running. The risks are a
// later step trusting a slot that is not Conduit's, or a start position that
// moved; hence slot_unowned, slot_advanced and the publication identity check.
func Prepare(ctx context.Context, p Params) (_ *Prepared, err error) {
	if p.SlotCreateTimeout == 0 {
		p.SlotCreateTimeout = DefaultSlotCreateTimeout
	}
	// Invariant 3: refused before any connection or lock. Stop and Delete would
	// send the name in a request path; it must not climb out of /connectors.
	// guard: cutover-connector-name-one-segment tests=^TestPrepare_RefusesUnsafeConnectorNames$
	if err := connectrest.CheckName(p.Connector); err != nil {
		return nil, err
	}
	if p.ConduitSlot == p.DebeziumSlot {
		ce := conduiterr.New(kcmigrate.CodeSlotUnowned, fmt.Sprintf("Conduit's slot %q is Debezium's slot; reusing it is not supported by the fresh strategy", p.ConduitSlot))
		ce.Suggestion = "choose another logrepl.slotName"
		return nil, ce
	}
	// Refused before any connection to Postgres or anything is created: a
	// worker that can only stop by DELETE leaves the scope check no config.
	cl, err := connectStopSupported(ctx, p.ConnectURL)
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(p.PGURL)
	if err != nil {
		ce := conduiterr.New(kcmigrate.CodePostgresUnreachable, "the Postgres connection string does not parse")
		ce.Suggestion = "pass a postgres:// URL or a key=value connection string"
		return nil, ce
	}
	qcfg := cfg.Copy()
	if qcfg.RuntimeParams == nil {
		qcfg.RuntimeParams = map[string]string{}
	}
	qcfg.RuntimeParams["application_name"] = "conduit-migrate:" + p.Pipeline
	q, err := pgx.ConnectConfig(ctx, qcfg)
	if err != nil {
		return nil, pgErr("cannot connect to Postgres", err)
	}
	defer func() {
		if err != nil {
			_ = q.Close(context.WithoutCancel(ctx))
		}
	}()

	si, dbzPlugin, err := serverPreflight(ctx, q, p)
	if err != nil {
		return nil, err
	}
	// Before the lock: Debezium's walsender identity, its config, the
	// identity again. They are decided on once the journal is read under the
	// lock (acceptDebeziumAtPrepare), before anything is written.
	dbzReads := readDebeziumAtPrepare(ctx, q, cl, p)

	if testHookAfterPreflight != nil {
		testHookAfterPreflight()
	}

	sess, err := OpenSession(ctx, cfg, p.Pipeline)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			sess.Close(context.WithoutCancel(ctx))
		}
	}()
	if err := sess.Lock(ctx, q, p.ConduitSlot, p.DebeziumSlot); err != nil {
		return nil, err
	}
	sess.KeepAlive(10 * time.Second)

	// Invariant 5: the journal is read only now that the lock is held. Read
	// before it, a run that waited for the lock would act on a journal another
	// run has since advanced or created, and write over its step.
	// Held by TestPrepare_ConcurrentRun_ReadsTheJournalUnderTheLock; it is an
	// assignment, which guardmut cannot mutate, so it carries no guard marker.
	journal, err := ReadJournal(p.JournalDir, p.Pipeline)
	if err != nil {
		return nil, err
	}

	ident, err := sess.IdentifySystem(ctx)
	if err != nil {
		return nil, lockUnavailable("IDENTIFY_SYSTEM failed on the replication connection: "+redactErr(err), "re-run")
	}
	if journal != nil {
		if err := matchJournal(journal, p, si, ident.SystemID); err != nil {
			return nil, err
		}
	} else {
		journal = newJournal(p, cfg, si, ident.SystemID, ident.Timeline)
	}
	pr := &Prepared{Journal: journal, Server: si, Q: q, Session: sess, params: p, PublicationVerified: true}
	if err := pr.acceptDebeziumAtPrepare(ctx, cl, dbzReads, dbzPlugin); err != nil {
		return nil, err
	}

	if err := pr.run(ctx); err != nil {
		return nil, err
	}
	return pr, nil
}

// serverPreflight runs the checks that need only the server, before any lock or
// object exists: the version, a primary, Lc not ahead of the WAL, Debezium's
// slot on this server, the tables, and room for the locks and the slot. It
// returns the plugin of Debezium's slot.
func serverPreflight(ctx context.Context, q *pgx.Conn, p Params) (ServerInfo, string, error) {
	si, err := ReadServerInfo(ctx, q)
	if err != nil {
		return si, "", err
	}
	if err := CheckServer(si, p.LSNCommit); err != nil {
		return si, "", err
	}
	dbz, err := CheckDebeziumSlot(ctx, q, si, p.DebeziumSlot, p.DebeziumPlugin)
	if err != nil {
		return si, "", err
	}
	for _, t := range p.Tables {
		var found bool
		if err := q.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", t.Quoted()).Scan(&found); err != nil {
			return si, "", pgErr("cannot look up table "+t.String(), err)
		}
		if !found {
			ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf("table %s does not exist in database %q", t, si.Database))
			ce.Suggestion = "check the table list against the catalog"
			return si, "", ce
		}
	}
	// Invariant 3: the computed set must be the set Debezium captures. With
	// decoderbufs Debezium reads no publication and captures its filter; any
	// other plugin is checked, so an unexpected one fails closed.
	// (compareCaptured and decideCaptured hold the guards;
	// TestPrepare_CapturedTables... holds this call.)
	if dbz.Plugin != pluginDecoderbufs {
		if err := CheckCapturedTables(ctx, q, p.DebeziumPublication, p.DebeziumPublicationMode, p.Tables); err != nil {
			return si, "", err
		}
	}
	// Invariant 6: and what it restricts. Conduit's publication covers whole
	// tables; a Debezium publication with a column list or a row filter would
	// make the pipeline publish what Debezium never wrote.
	if dbz.Plugin != pluginDecoderbufs {
		if err := CheckDebeziumPublicationUnrestricted(ctx, q, si.VersionNum, p.DebeziumPublication, p.Tables); err != nil {
			return si, "", err
		}
	}
	existing, err := ReadSlot(ctx, q, si.VersionNum, p.ConduitSlot)
	if err != nil {
		return si, "", err
	}
	return si, dbz.Plugin, Headroom(ctx, q, existing != nil)
}

func newJournal(p Params, cfg *pgx.ConnConfig, si ServerInfo, systemID string, timeline int32) *Journal {
	tables := slices.Clone(p.Tables)
	return &Journal{
		Pipeline: p.Pipeline, Step: StepPreflight,
		Postgres:    JournalPostgres{URL: RedactedURL(cfg), Database: si.Database, SystemIdentifier: systemID, Timeline: timeline},
		Debezium:    JournalDebezium{Connector: p.Connector, SlotName: p.DebeziumSlot, PublicationName: debeziumPublicationName(p.DebeziumPublication)},
		Slot:        JournalSlot{Name: p.ConduitSlot},
		Publication: JournalPublication{Name: p.ConduitPublication, Tables: tables},
	}
}

// matchJournal refuses a journal that belongs to another cutover. A journal
// is a promise about what exists in one database; read against another it
// would make the cutover trust slots it never created.
func matchJournal(j *Journal, p Params, si ServerInfo, systemID string) error {
	var diff []string
	add := func(what, have, want string) {
		if have != want {
			diff = append(diff, fmt.Sprintf("%s is %q in the journal and %q now", what, have, want))
		}
	}
	add("the database", j.Postgres.Database, si.Database)
	add("the system identifier", j.Postgres.SystemIdentifier, systemID)
	add("Conduit's slot", j.Slot.Name, p.ConduitSlot)
	add("Conduit's publication", j.Publication.Name, p.ConduitPublication)
	add("Debezium's slot", j.Debezium.SlotName, p.DebeziumSlot)
	add("the connector", j.Debezium.Connector, p.Connector)
	// The set of tables, not the order they were listed in, compared as
	// (schema, name): "a.b".c and a."b.c" have one String.
	want := slices.Clone(p.Tables)
	have := slices.Clone(j.Publication.Tables)
	slices.SortFunc(want, compareTables)
	slices.SortFunc(have, compareTables)
	if !slices.Equal(have, want) {
		add("the table list", quotedList(have), quotedList(want))
	}
	if len(diff) == 0 {
		return nil
	}
	return invalidJournal(p.JournalDir+"/"+p.Pipeline+".cutover.json", "does not match this run: "+strings.Join(diff, "; "))
}

// run advances the journal from its step to slot_created.
func (p *Prepared) run(ctx context.Context) error {
	j, q, pp := p.Journal, p.Q, p.params
	if !j.Step.Before(StepSlotCreated) && j.Step != StepSlotCreated {
		// Past slot_created: verifying the slot is all this part does.
		return p.verifyCreated(ctx)
	}

	// publication
	if j.Step.Before(StepPublication) {
		if err := p.Session.Verify(ctx, q); err != nil {
			return err
		}
		id, err := EnsurePublication(ctx, q, p.Server.VersionNum, pp.ConduitPublication, pp.Tables)
		if err != nil {
			return err
		}
		j.Publication.Identity = id
		j.Step = StepPublication
		if err := j.Write(pp.JournalDir); err != nil {
			return err
		}
	} else if err := p.checkPublicationUnchanged(ctx); err != nil {
		return err
	}

	slot, err := ReadSlot(ctx, q, p.Server.VersionNum, pp.ConduitSlot)
	if err != nil {
		return err
	}
	switch {
	case j.Step == StepSlotCreated:
		return p.verifyCreated(ctx)
	case slot == nil:
		return p.createSlot(ctx)
	default:
		return p.adoptSlot(ctx, slot)
	}
}

func (p *Prepared) checkPublicationUnchanged(ctx context.Context) error {
	id, err := EnsurePublication(ctx, p.Q, p.Server.VersionNum, p.params.ConduitPublication, p.params.Tables)
	if err != nil {
		return err
	}
	return checkPublicationIdentity(p.params.ConduitPublication, id, p.Journal.Publication.Identity)
}

// checkPublicationIdentity compares the publication's identity now with the
// one the journal recorded before the slot was created. pgoutput reads
// publication membership through the historic catalog, so a publication that
// changed after the slot's start would silently lose its tables' earlier WAL
// (B3); the connector compares the same identity at Open.
func checkPublicationIdentity(name, now, journalled string) error {
	// Invariant 3: refuse a publication that changed under the slot.
	// guard: cutover-publication-identity tests=^TestCheckPublicationIdentity$
	if now != journalled {
		return pubMismatch(name, "changed since the journal recorded it, and pgoutput reads the publication as of the slot's start")
	}
	return nil
}

// createSlot journals the creating backend before CREATE_REPLICATION_SLOT, so
// a re-run can recognize an orphaned walsender of a killed CLI, creates the
// slot on the lock session, and journals slot_created with C.
func (p *Prepared) createSlot(ctx context.Context) error {
	j, pp := p.Journal, p.params
	if err := p.Session.Verify(ctx, p.Q); err != nil {
		return err
	}
	var start string
	if err := p.Q.QueryRow(ctx, "SELECT backend_start::text FROM pg_stat_activity WHERE pid = $1", int32(p.Session.PID)).Scan(&start); err != nil { //nolint:gosec // pid fits
		return pgErr("cannot read the session's backend_start", err)
	}
	j.Slot.CreatingPID, j.Slot.CreatingBackendStart = int32(p.Session.PID), start //nolint:gosec // pid fits
	// Invariant 3: Debezium's walsender identity and config, read by Prepare,
	// are journalled with this step, before C exists, and never replaced
	// after it (acceptDebeziumAtPrepare): the pass compares with them.
	j.Step = StepCreatingSlot
	if err := j.Write(pp.JournalDir); err != nil {
		return err
	}

	cctx, cancel := context.WithTimeout(ctx, pp.SlotCreateTimeout)
	defer cancel()
	rows, err := p.Session.exec(cctx, "CREATE_REPLICATION_SLOT "+pgx.Identifier{pp.ConduitSlot}.Sanitize()+" LOGICAL pgoutput NOEXPORT_SNAPSHOT")
	if err != nil {
		if cerrors.Is(cctx.Err(), context.DeadlineExceeded) {
			return p.blocked(ctx, fmt.Sprintf("CREATE_REPLICATION_SLOT did not finish within %s", pp.SlotCreateTimeout))
		}
		return lockUnavailable("CREATE_REPLICATION_SLOT failed: "+redactErr(err), "check the role's REPLICATION privilege and that wal_level is logical")
	}
	if len(rows) != 1 || len(rows[0]) < 2 {
		return lockUnavailable("CREATE_REPLICATION_SLOT returned an unexpected answer", "re-run")
	}
	c, err := pglogrepl.ParseLSN(string(rows[0][1]))
	if err != nil {
		return lockUnavailable("CREATE_REPLICATION_SLOT returned an unparsable consistent point", "re-run")
	}
	if testHookAfterSlotCreate != nil {
		testHookAfterSlotCreate()
	}
	return p.recordCreated(ctx, c)
}

// recordCreated checks that the publication did not change while the slot was
// created, then journals slot_created with C.
func (p *Prepared) recordCreated(ctx context.Context, c pglogrepl.LSN) error {
	if err := p.checkPublicationUnchanged(ctx); err != nil {
		return err
	}
	p.C = c
	p.Journal.Slot.ConsistentPoint = c.String()
	p.Journal.Step = StepSlotCreated
	return p.Journal.Write(p.params.JournalDir)
}

// blocked builds slot_create_blocked with what blocks a slot's creation: the
// oldest open transactions and the prepared ones. The CLI never terminates
// any of them.
func (p *Prepared) blocked(ctx context.Context, why string) error {
	// The session is gone when the create timed out, so ask on the regular
	// connection.
	var lines []string
	rows, err := p.Q.Query(ctx, `SELECT pid, COALESCE(usename, ''), COALESCE(application_name, ''), xact_start::text, state
		FROM pg_stat_activity WHERE xact_start IS NOT NULL AND pid <> pg_backend_pid() ORDER BY xact_start LIMIT 5`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var pid int32
			var user, app, started, state string
			if rows.Scan(&pid, &user, &app, &started, &state) == nil {
				lines = append(lines, fmt.Sprintf("pid %d user %s application_name %s transaction since %s (%s)", pid, display(user), display(app), display(started), display(state)))
			}
		}
	}
	prows, err := p.Q.Query(ctx, "SELECT gid, prepared::text, owner FROM pg_prepared_xacts ORDER BY prepared LIMIT 5")
	if err == nil {
		defer prows.Close()
		for prows.Next() {
			var gid, prepared, owner string
			if prows.Scan(&gid, &prepared, &owner) == nil {
				lines = append(lines, fmt.Sprintf("prepared transaction %s by %s since %s", display(gid), display(owner), display(prepared)))
			}
		}
	}
	msg := why
	if len(lines) > 0 {
		msg += "; oldest transactions: " + strings.Join(lines, "; ")
	}
	ce := conduiterr.New(kcmigrate.CodeSlotCreateBlocked, msg)
	ce.Suggestion = "end or wait for the transactions above (COMMIT PREPARED or ROLLBACK PREPARED for prepared ones), then re-run; the CLI never terminates a backend. " +
		"Debezium is still running and nothing is lost"
	return ce
}

// verdict is what a slot with Conduit's name means to the cutover.
type verdict int

const (
	verdictOK       verdict = iota // the slot is Conduit's, as the journal says
	verdictAdopt                   // a slot this cutover may adopt: C is its confirmed_flush_lsn
	verdictLost                    // invalidated: drop it and create it again (before slot_created only)
	verdictUnowned                 // not a slot this cutover created
	verdictInUse                   // streamed from by someone
	verdictOrphan                  // still being created, by a walsender that is not this session
	verdictAdvanced                // not where the journal says it started
)

// classifyAdoption decides what a slot with Conduit's name that exists at
// step creating_slot or earlier means. Debezium is still running, so nothing
// here can lose data; the point is to adopt only a slot this cutover created
// and that is exactly what it would have created.
//
// Pure, so the table test and the guard mutants need no database.
func classifyAdoption(step Step, s *SlotRow, database string) (verdict, string) {
	// Invariant 3: a slot the journal does not say this cutover was creating is
	// never taken for Conduit's: its start is unknown, so the import could not
	// prove it holds everything since Debezium's offset.
	// guard: cutover-slot-needs-journal tests=^TestClassifyAdoption_
	if step != StepCreatingSlot {
		return verdictUnowned, "exists, and the journal does not record that this cutover created it"
	}
	if s.Active && s.ConfirmedFlush == nil {
		return verdictOrphan, ""
	}
	if s.Active {
		return verdictInUse, ""
	}
	if s.Lost() {
		return verdictLost, ""
	}
	// guard: cutover-adopt-exact tests=^TestClassifyAdoption_
	if s.Plugin != pluginPGOutput || s.SlotType != slotTypeLogical || s.TwoPhase || s.Temporary || s.Database != database || s.ConfirmedFlush == nil {
		return verdictUnowned, fmt.Sprintf("exists but is not what this cutover creates (plugin %q, type %s, two_phase %v, temporary %v, database %q)",
			s.Plugin, s.SlotType, s.TwoPhase, s.Temporary, s.Database)
	}
	return verdictAdopt, ""
}

// classifyCreated decides what the slot means on a re-run at slot_created or
// later: it must exist, be Conduit's and still sit at C, the consistent point
// the journal recorded. A nil slot is verdictAdvanced here only in the sense
// of "not where it was"; the caller handles a missing slot before.
func classifyCreated(s *SlotRow, c pglogrepl.LSN, database string) (verdict, string) {
	if s.Lost() {
		return verdictAdvanced, "was invalidated by Postgres"
	}
	if s.Plugin != pluginPGOutput || s.SlotType != slotTypeLogical || s.Database != database {
		return verdictUnowned, "is no longer the logical pgoutput slot this cutover created"
	}
	if s.Active {
		return verdictInUse, ""
	}
	// Invariant 3: a slot that moved past C started later than the journal
	// says, so an import computed from C would skip changes.
	// guard: cutover-slot-must-be-at-c tests=^TestClassifyCreated_
	if s.ConfirmedFlush == nil || *s.ConfirmedFlush != c {
		got := "NULL"
		if s.ConfirmedFlush != nil {
			got = s.ConfirmedFlush.String()
		}
		return verdictAdvanced, fmt.Sprintf("is at %s and the journal says it started at %s, so something consumed it", got, c)
	}
	return verdictOK, ""
}

// adoptSlot applies classifyAdoption.
func (p *Prepared) adoptSlot(ctx context.Context, s *SlotRow) error {
	pp := p.params
	v, why := classifyAdoption(p.Journal.Step, s, p.Server.Database)
	switch v {
	case verdictOrphan:
		return p.orphan(ctx, s)
	case verdictInUse:
		return inUse(s)
	case verdictLost:
		// A lost slot holds nothing: drop it and create it again.
		if _, err := p.Q.Exec(ctx, "SELECT pg_drop_replication_slot($1)", pp.ConduitSlot); err != nil {
			return pgErr("cannot drop the lost slot "+pp.ConduitSlot, err)
		}
		return p.createSlot(ctx)
	case verdictUnowned:
		return unowned(pp.ConduitSlot, why)
	case verdictAdopt:
		return p.recordCreated(ctx, *s.ConfirmedFlush)
	case verdictOK, verdictAdvanced:
		// classifyAdoption never returns these.
		return unowned(pp.ConduitSlot, "has an unexpected state")
	}
	return unowned(pp.ConduitSlot, "has an unexpected state")
}

// verifyCreated is the re-run at slot_created or later.
func (p *Prepared) verifyCreated(ctx context.Context) error {
	pp, j := p.params, p.Journal
	c, err := pglogrepl.ParseLSN(j.Slot.ConsistentPoint)
	if err != nil {
		return invalidJournal(pp.JournalDir+"/"+pp.Pipeline+".cutover.json", "has no valid consistent point")
	}
	s, err := ReadSlot(ctx, p.Q, p.Server.VersionNum, pp.ConduitSlot)
	if err != nil {
		return err
	}
	if s == nil {
		ce := conduiterr.New(kcmigrate.CodeSlotMissing, fmt.Sprintf("Conduit's slot %q was created by this cutover and no longer exists", pp.ConduitSlot))
		ce.Suggestion = "Debezium has not been stopped, so nothing is lost. Delete " + pp.JournalDir + "/" + pp.Pipeline + ".cutover.json and re-run --cutover to start over"
		return ce
	}
	v, why := classifyCreated(s, c, p.Server.Database)
	switch v {
	case verdictOK:
	case verdictInUse:
		return inUse(s)
	case verdictUnowned:
		return unowned(pp.ConduitSlot, why)
	case verdictAdvanced, verdictAdopt, verdictLost, verdictOrphan:
		return advanced(pp.ConduitSlot, why)
	}
	if err := p.checkPublicationUnchanged(ctx); err != nil {
		return err
	}
	p.C = c
	return nil
}

func unowned(slot, why string) error {
	ce := conduiterr.New(kcmigrate.CodeSlotUnowned, fmt.Sprintf("a slot named %q %s", slot, why))
	ce.Suggestion = "restore the journal from the earlier --journal-dir (use a persistent one in CI). Otherwise drop the slot by hand only when no pipeline uses it " +
		"or that pipeline has no position, its confirmed_flush_lsn is at or below Debezium's committed lsn_commit, and Debezium's slot is valid and Debezium is running and streaming"
	return ce
}

func advanced(slot, why string) error {
	ce := conduiterr.New(kcmigrate.CodeSlotAdvanced, fmt.Sprintf("Conduit's slot %q %s", slot, why))
	ce.Suggestion = "Debezium has not been stopped, so nothing is lost: drop the slot, delete the journal, and start over with --cutover"
	return ce
}

func inUse(s *SlotRow) error {
	holder := "an unknown client"
	if s.ActivePID != nil {
		holder = fmt.Sprintf("pid %d", *s.ActivePID)
	}
	ce := conduiterr.New(kcmigrate.CodeSlotInUse, fmt.Sprintf("Conduit's slot %q is being streamed from by %s", s.Name, holder))
	ce.Suggestion = "stop that consumer, or let the pipeline that holds the slot finish, then re-run"
	return ce
}

// orphan is an active slot whose confirmed_flush_lsn is NULL: a slot still
// being created, usually by an orphaned walsender of a killed CLI. The CLI
// never terminates it (decided by DeVaris, 2026-10-12).
//
// In practice the orphan is the killed CLI's lock session, which creates the
// slot on the connection that holds the locks, so while it lives the lock is
// held and the re-run is refused earlier as operation_in_progress, naming the
// same pid. This branch covers a slot being created by something else, or a
// session whose locks are gone.
func (p *Prepared) orphan(ctx context.Context, s *SlotRow) error {
	var app, start, addr string
	if s.ActivePID != nil {
		_ = p.Q.QueryRow(ctx, `SELECT COALESCE(application_name, ''), COALESCE(backend_start::text, ''), COALESCE(client_addr::text, '')
			FROM pg_stat_activity WHERE pid = $1`, *s.ActivePID).Scan(&app, &start, &addr)
	}
	pid := int32(0)
	if s.ActivePID != nil {
		pid = *s.ActivePID
	}
	j := p.Journal.Slot
	return p.blocked(ctx, fmt.Sprintf("slot %q is still being created by pid %d (application_name %s, backend_start %s, client_addr %s); the journal recorded pid %d, backend_start %s",
		s.Name, pid, display(app), display(start), display(addr), j.CreatingPID, display(j.CreatingBackendStart)))
}
