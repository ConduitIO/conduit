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
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
)

// firstFixedRelease is the first minor release of each major that carries
// "Fix possibility of logical decoding partial transaction changes"
// (2024-07-11): 14.13, 15.8, 16.4, 17.0. Postgres 18 has it in every release.
// Below that a new slot created while Debezium's slot exists can start in the
// middle of a transaction and lose its head (B1). Postgres 13 is refused by
// policy: it is end of life and outside the test matrix.
var firstFixedRelease = map[int]int{14: 140013, 15: 150008, 16: 160004, 17: 170000}

// CheckServerVersion refuses a server that cannot be proven to carry the fix,
// with the connector's own codes (the connector repeats the check at Open).
func CheckServerVersion(versionNum int) error {
	major := versionNum / 10000
	if major < 14 {
		ce := conduiterr.New(kcmigrate.CodeServerUnsupported, fmt.Sprintf("Postgres %d (server_version_num %d) is not supported for an import", major, versionNum))
		ce.Suggestion = "Upgrade Postgres to 14.13 or later."
		return ce
	}
	if first, ok := firstFixedRelease[major]; ok && versionNum < first {
		ce := conduiterr.New(kcmigrate.CodeServerUnpatched, fmt.Sprintf("Postgres server_version_num %d predates the fix for partially decoded transactions (first fixed: %d); a new slot could start mid-transaction and lose its head", versionNum, first))
		ce.Suggestion = "Upgrade Postgres to at least 14.13, 15.8, 16.4 or 17.0 (whichever is your major), then redo the cutover."
		return ce
	}
	return nil
}

// Names Postgres and the connector agree on.
const (
	pluginPGOutput  = "pgoutput"
	slotTypeLogical = "logical"
	walStatusLost   = "lost"
)

// Table is a schema-qualified table.
type Table struct{ Schema, Name string }

func (t Table) String() string { return t.Schema + "." + t.Name }

// Quoted is the table as a safely quoted SQL identifier.
func (t Table) Quoted() string { return pgx.Identifier{t.Schema, t.Name}.Sanitize() }

func pgErr(msg string, err error) error {
	ce := conduiterr.Wrap(kcmigrate.CodePostgresUnreachable, fmt.Sprintf("%s: %s", msg, redactErr(err)), err)
	ce.Suggestion = "check the connection string, the role's privileges and that the server is up"
	return ce
}

// ServerInfo is what the preflight reads once.
type ServerInfo struct {
	VersionNum int
	Database   string
	InRecovery bool
	WALEnd     pglogrepl.LSN
}

// ReadServerInfo reads the server's version, database, recovery state and WAL
// end (null on a standby, which InRecovery then reports).
func ReadServerInfo(ctx context.Context, q Querier) (ServerInfo, error) {
	var si ServerInfo
	var walEnd *string
	err := q.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, current_database(), pg_is_in_recovery(),
		CASE WHEN pg_is_in_recovery() THEN NULL ELSE pg_current_wal_lsn()::text END`).Scan(&si.VersionNum, &si.Database, &si.InRecovery, &walEnd)
	if err != nil {
		return si, pgErr("cannot read the server's version", err)
	}
	if walEnd != nil {
		lsn, err := pglogrepl.ParseLSN(*walEnd)
		if err != nil {
			return si, pgErr("cannot parse pg_current_wal_lsn", err)
		}
		si.WALEnd = lsn
	}
	return si, nil
}

// CheckServer runs the checks that need only the server: the version, not a
// standby (a PG 17 sync_replication_slots copy of Debezium's slot lives on a
// standby), and Lc not ahead of the server's WAL (an offset from another
// server, or one restored from a backup). All three run before any slot is
// created.
func CheckServer(si ServerInfo, lc pglogrepl.LSN) error {
	if err := CheckServerVersion(si.VersionNum); err != nil {
		return err
	}
	if si.InRecovery {
		ce := conduiterr.New(kcmigrate.CodeOffsetFromFuture, "the server is a standby (pg_is_in_recovery), so it cannot be the primary Debezium read from")
		ce.Suggestion = "Point the connection string at the primary Debezium read from."
		return ce
	}
	if lc > si.WALEnd {
		ce := conduiterr.New(kcmigrate.CodeOffsetFromFuture, fmt.Sprintf("Debezium's lsn_commit %s is ahead of this server's WAL end %s", lc, si.WALEnd))
		ce.Suggestion = "The offset is from another server, or from one restored from a backup. Point the connection string at the primary Debezium read from."
		return ce
	}
	return nil
}

// SlotRow is a row of pg_replication_slots.
type SlotRow struct {
	Name, Plugin, SlotType, Database string
	Temporary, Active, TwoPhase      bool
	ActivePID                        *int32
	ConfirmedFlush, RestartLSN       *pglogrepl.LSN
	WALStatus, InvalidationReason    string
}

// Lost reports whether Postgres invalidated the slot.
func (r SlotRow) Lost() bool { return r.WALStatus == walStatusLost || r.InvalidationReason != "" }

// ReadSlot reads one slot, or (nil, nil) when it does not exist. It names only
// the columns the server has: two_phase from 14, wal_status from 13,
// invalidation_reason from 17.
func ReadSlot(ctx context.Context, q Querier, versionNum int, name string) (*SlotRow, error) {
	twoPhase, walStatus, reason := "false", "NULL::text", "NULL::text"
	if versionNum >= 140000 {
		twoPhase = "two_phase"
	}
	if versionNum >= 130000 {
		walStatus = "wal_status"
	}
	if versionNum >= 170000 {
		reason = "invalidation_reason"
	}
	var r SlotRow
	var plugin, db, ws, ir, cf, rl *string
	err := q.QueryRow(ctx, "SELECT slot_name, plugin, slot_type, database, temporary, active, "+twoPhase+", active_pid, confirmed_flush_lsn::text, restart_lsn::text, "+walStatus+", "+reason+
		" FROM pg_replication_slots WHERE slot_name = $1", name).
		Scan(&r.Name, &plugin, &r.SlotType, &db, &r.Temporary, &r.Active, &r.TwoPhase, &r.ActivePID, &cf, &rl, &ws, &ir)
	if cerrors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // absence is the answer
	}
	if err != nil {
		return nil, pgErr(fmt.Sprintf("cannot read slot %q", name), err)
	}
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	r.Plugin, r.Database, r.WALStatus, r.InvalidationReason = deref(plugin), deref(db), deref(ws), deref(ir)
	if r.ConfirmedFlush, err = parseOptLSN(cf, name); err != nil {
		return nil, err
	}
	if r.RestartLSN, err = parseOptLSN(rl, name); err != nil {
		return nil, err
	}
	return &r, nil
}

func parseOptLSN(s *string, slot string) (*pglogrepl.LSN, error) {
	if s == nil {
		return nil, nil //nolint:nilnil // NULL is the answer
	}
	l, err := pglogrepl.ParseLSN(*s)
	if err != nil {
		return nil, pgErr("cannot parse an LSN of slot "+slot, err)
	}
	return &l, nil
}

// CheckDebeziumSlot checks that Debezium's slot is on this server, in this
// database, with Debezium's plugin and usable: the first half of the identity
// proof (a clone or a promoted standby has the same system identifier and not
// the slot). The rest of the proof is the wait and the stop.
func CheckDebeziumSlot(ctx context.Context, q Querier, si ServerInfo, name, plugin string) error {
	r, err := ReadSlot(ctx, q, si.VersionNum, name)
	if err != nil {
		return err
	}
	fail := func(why string) error {
		ce := conduiterr.New(kcmigrate.CodeDatabaseMismatch, fmt.Sprintf("Debezium's slot %q %s", name, why))
		ce.Suggestion = "Point the connection string at the database Debezium reads, and check slot.name in the connector config."
		return ce
	}
	switch {
	case r == nil:
		return fail("does not exist on this server")
	case r.SlotType != slotTypeLogical || r.Database != si.Database:
		return fail(fmt.Sprintf("is a %s slot of database %q, not a logical slot of %q", r.SlotType, r.Database, si.Database))
	case plugin != "" && r.Plugin != plugin:
		return fail(fmt.Sprintf("uses plugin %q, but the connector config says %q", r.Plugin, plugin))
	case r.Lost():
		return fail("is lost or invalidated, so it no longer holds Debezium's WAL")
	}
	return nil
}

// Headroom checks that the server has the walsenders and replication slots the
// cutover needs: two free walsenders (the lock session, plus one for a
// Debezium reconnect while its old walsender is still exiting) and free
// replication slots for the two lock slots and, unless it exists, Conduit's
// slot.
func Headroom(ctx context.Context, q Querier, conduitSlotExists bool) error {
	var maxSenders, senders, maxSlots, slots int
	err := q.QueryRow(ctx, `SELECT current_setting('max_wal_senders')::int,
		(SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'walsender'),
		current_setting('max_replication_slots')::int, (SELECT count(*) FROM pg_replication_slots)`).Scan(&maxSenders, &senders, &maxSlots, &slots)
	if err != nil {
		return pgErr("cannot read the server's walsender and slot limits", err)
	}
	needSlots := 2
	if !conduitSlotExists {
		needSlots++
	}
	if free := maxSenders - senders; free < 2 {
		return lockUnavailable(fmt.Sprintf("only %d free walsenders (max_wal_senders %d, %d in use); the cutover needs 2", free, maxSenders, senders),
			"raise max_wal_senders, or stop another replication client")
	}
	if free := maxSlots - slots; free < needSlots {
		return lockUnavailable(fmt.Sprintf("only %d free replication slots (max_replication_slots %d, %d in use); the cutover needs %d", free, maxSlots, slots, needSlots),
			"raise max_replication_slots, or drop a slot nothing uses")
	}
	return nil
}

// TableFilter is the table selection of a Debezium connector: its
// schema.include.list, schema.exclude.list, table.include.list and
// table.exclude.list, each a comma-separated list of regular expressions, and
// its table.ignore.builtin, all as the raw strings of the connector config.
type TableFilter struct {
	SchemaInclude, SchemaExclude string
	TableInclude, TableExclude   string
	// IgnoreBuiltin is table.ignore.builtin. Empty means unset, which is
	// Debezium's default, true.
	IgnoreBuiltin string
}

// The Debezium connector config keys of the four filter lists.
const (
	keySchemaInclude = "schema.include.list"
	keySchemaExclude = "schema.exclude.list"
	keyTableInclude  = "table.include.list"
	keyTableExclude  = "table.exclude.list"
)

// ResolveTables resolves f against the catalog the way Debezium 3.2 selects
// the tables it captures (verified on 3.2.4.Final, see the PR). The model is
// Debezium's own source at v3.2.4.Final:
//
//   - io.debezium.relational.Selectors.TableSelectionPredicateBuilder: a list
//     is unset when it is null or trims (Java String.trim) to empty; a set
//     include list wins over the exclude list of the same kind; a table is
//     selected when it passes the schema filter and the table filter, and an
//     unset filter passes everything. A list that is set but holds no pattern
//     (",", "\t,") includes nothing, so it selects no table;
//   - io.debezium.function.Predicates.includes and
//     io.debezium.util.Strings.setOfRegex: every pattern is matched
//     case-insensitively (Java CASE_INSENSITIVE, ASCII only) and must match
//     the whole name, so PUBLIC.REV_CI selects public.rev_ci; a table pattern
//     is matched against the unquoted "schema.table" text, a schema pattern
//     against the schema name, so a pattern that spells the identifier quoted
//     (public."T") matches nothing, as it does in Debezium;
//   - io.debezium.connector.postgresql.PostgresConnectorConfig.
//     SystemTablesPredicate, applied while table.ignore.builtin is true (the
//     default): the schemas pg_catalog and information_schema (any case), every
//     schema starting with pg_temp, and every table named spatial_ref_sys (any
//     case) are never captured;
//   - an include list and the exclude list of the same kind may not both be
//     set: Debezium refuses that configuration (HTTP 400), so this does too.
//
// A pattern is read against an allowlist of regex syntax with the same meaning
// in Java and in Go (pattern.go); anything else, including the Java-only
// character-class syntax, is refused with a coded error rather than
// approximated, since a different reading drops a table Debezium captures.
//
// A selection that holds a partitioned table or a partition is refused
// (CodePartitionedTableUnsupportedPG): Debezium filters a partitioned table's
// rows by the partition's own name (and publish.via.partition.root changes
// that), while the publication Conduit creates for a parent streams every
// partition. Nothing has proven the two select the same rows.
func ResolveTables(ctx context.Context, q Querier, f TableFilter) ([]Table, error) {
	ts, err := newTableSelection(f)
	if err != nil {
		return nil, err
	}
	// pg_tables lists relkind r and p; this is the same set, with the
	// partition flags pg_tables does not show.
	rows, err := q.Query(ctx, `SELECT n.nspname, c.relname, c.relkind = 'p' OR c.relispartition
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p') ORDER BY 1, 2`)
	if err != nil {
		return nil, pgErr("cannot list the tables", err)
	}
	defer rows.Close()
	var cat []catalogTable
	for rows.Next() {
		var c catalogTable
		if err := rows.Scan(&c.Schema, &c.Name, &c.partitioned); err != nil {
			return nil, pgErr("cannot list the tables", err)
		}
		cat = append(cat, c)
	}
	if err := rows.Err(); err != nil {
		return nil, pgErr("cannot list the tables", err)
	}
	return selectTables(ts, cat)
}

// catalogTable is one table of the catalog; partitioned is true for a
// partitioned table (relkind p) and for a partition (relispartition).
type catalogTable struct {
	Table
	partitioned bool
}

// selectTables is ResolveTables' decision on the catalog, apart from the
// catalog read so a unit test can drive it.
func selectTables(ts *tableSelection, cat []catalogTable) ([]Table, error) {
	var out []Table
	var partitioned []string
	for _, c := range cat {
		if !ts.selects(c.Table) {
			continue
		}
		out = append(out, c.Table)
		if c.partitioned {
			partitioned = append(partitioned, c.String())
		}
	}
	// Invariant 3: a partitioned table read differently from Debezium selects
	// rows Debezium did not capture, or drops rows it did.
	// guard: cutover-refuse-partitioned tests=^TestSelectTables_RefusesPartitions$
	if len(partitioned) != 0 {
		ce := conduiterr.New(kcmigrate.CodePartitionedTableUnsupportedPG, fmt.Sprintf(
			"the connector's schema and table lists select partitioned tables or partitions (%s); the cutover cannot prove it captures the same rows from them as Debezium does",
			display(strings.Join(partitioned, ", "))))
		ce.Suggestion = "Nothing was changed. Exclude the partitioned tables and their partitions from the connector's table selection and move them by another route (for example a new snapshot), or keep this connector on Debezium."
		return nil, ce
	}
	if len(out) == 0 {
		ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, "the connector's schema and table lists match no table in this database")
		ce.Suggestion = "Check them against the catalog (schema.table, regular expressions that match the whole name, case-insensitively). A list that is set but holds no pattern, such as \",\", selects no table in Debezium either."
		return nil, ce
	}
	return out, nil
}

// tableSelection is a compiled TableFilter: Debezium's
// RelationalTableFilters.dataCollectionFilter() for one connector config.
type tableSelection struct {
	schemaInclude, schemaExclude, tableInclude, tableExclude selector
}

func newTableSelection(f TableFilter) (*tableSelection, error) {
	for _, pair := range [][4]string{
		{keySchemaInclude, f.SchemaInclude, keySchemaExclude, f.SchemaExclude},
		{keyTableInclude, f.TableInclude, keyTableExclude, f.TableExclude},
	} {
		if javaTrim(pair[1]) != "" && javaTrim(pair[3]) != "" {
			ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf("%s and %s are both set; Debezium refuses that configuration, so the tables it captures cannot be derived", pair[0], pair[2]))
			ce.Suggestion = "Check the connector's configuration (GET /connectors/<name>/config); one of the two must be empty."
			return nil, ce
		}
	}
	// table.ignore.builtin=false makes Debezium consider the system tables;
	// that reading is not modelled, so anything but the default is refused.
	if b := javaTrim(f.IgnoreBuiltin); b != "" && !strings.EqualFold(b, "true") {
		ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf("table.ignore.builtin is %s; only the default, true, is supported, so the tables Debezium captures cannot be derived", display(f.IgnoreBuiltin)))
		ce.Suggestion = "Remove table.ignore.builtin from the connector's configuration, or set it to true, and restart the connector before migrating."
		return nil, ce
	}
	ts := &tableSelection{}
	for _, l := range []struct {
		list string
		sel  *selector
	}{
		{f.SchemaInclude, &ts.schemaInclude},
		{f.SchemaExclude, &ts.schemaExclude},
		{f.TableInclude, &ts.tableInclude},
		{f.TableExclude, &ts.tableExclude},
	} {
		res, err := compilePatterns(l.list)
		if err != nil {
			return nil, err
		}
		*l.sel = selector{res: res}
		// Invariant 3: a list that is set but holds no pattern (",") includes
		// nothing in Debezium; treating it as unset would capture every table.
		// guard: cutover-list-set-without-pattern tests=^TestSelectTables_ListSetWithoutPattern$
		if javaTrim(l.list) != "" {
			l.sel.set = true
		}
	}
	return ts, nil
}

// selects is Debezium's filter for one table.
func (ts *tableSelection) selects(t Table) bool {
	return !isSystemTable(t) &&
		ts.schemaInclude.include(t.Schema) && ts.schemaExclude.exclude(t.Schema) &&
		ts.tableInclude.include(t.String()) && ts.tableExclude.exclude(t.String())
}

// isSystemTable is Debezium's PostgresConnectorConfig.SystemTablesPredicate
// (v3.2.4.Final), negated. Java's toLowerCase folds no non-ASCII letter into
// the letters of these names except the Kelvin sign into k, which none of them
// has, and Go's ToLower folds U+0130 into i, which Java does not, so the
// folding is ASCII only.
func isSystemTable(t Table) bool {
	s := asciiLower(t.Schema)
	return s == "pg_catalog" || s == "information_schema" ||
		asciiLower(t.Name) == debeziumSystemTable || strings.HasPrefix(t.Schema, "pg_temp")
}

// debeziumSystemTable is SystemTablesPredicate's one SYSTEM_TABLES entry,
// the table PostGIS creates.
const debeziumSystemTable = "spatial_ref_sys"

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// selector is one compiled list. An unset list passes everything; a list that
// is set includes only what one of its patterns matches, so a set list with
// no pattern includes nothing and excludes nothing.
type selector struct {
	res []*regexp.Regexp
	set bool
}

func (s *selector) include(name string) bool { return !s.set || matchAny(s.res, name) }
func (s *selector) exclude(name string) bool { return !matchAny(s.res, name) }

// CheckCapturedTables compares the tables ResolveTables computed with the
// tables Debezium captures, where the catalog shows the latter. With
// publication.autocreate.mode=filtered Debezium creates its publication from
// its own selection and rewrites it at every start, so the publication's tables
// are exactly the captured set. Any difference means this engine's reading of
// the filter is wrong, and publishing the computed set would drop a captured
// table (invariant 3), so it fails closed. A missing publication, or one that
// is FOR ALL TABLES, cannot be what filtered mode left behind and is refused
// for the same reason. The other modes keep no observable record, so the caller
// does not ask.
func CheckCapturedTables(ctx context.Context, q Querier, publication string, computed []Table) error {
	var all bool
	if err := q.QueryRow(ctx, `SELECT puballtables FROM pg_publication WHERE pubname = $1`, publication).Scan(&all); err != nil {
		if cerrors.Is(err, pgx.ErrNoRows) {
			ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf("Debezium's publication %q does not exist, so the tables it captures cannot be verified", publication))
			ce.Suggestion = "Start the connector once (publication.autocreate.mode=filtered creates it), or check publication.name."
			return ce
		}
		return pgErr("cannot read Debezium's publication", err)
	}
	if all {
		ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf("Debezium's publication %q is FOR ALL TABLES, which is not what publication.autocreate.mode=filtered leaves, so the tables it captures cannot be verified", publication))
		ce.Suggestion = "Check publication.autocreate.mode in the connector's configuration."
		return ce
	}
	rows, err := q.Query(ctx, `SELECT schemaname, tablename FROM pg_publication_tables WHERE pubname = $1`, publication)
	if err != nil {
		return pgErr("cannot read Debezium's publication", err)
	}
	defer rows.Close()
	captured := map[string]bool{}
	for rows.Next() {
		var t Table
		if err := rows.Scan(&t.Schema, &t.Name); err != nil {
			return pgErr("cannot read Debezium's publication", err)
		}
		captured[t.String()] = true
	}
	if err := rows.Err(); err != nil {
		return pgErr("cannot read Debezium's publication", err)
	}
	return compareCaptured(publication, captured, computed)
}

// compareCaptured is CheckCapturedTables' decision on the two sets, apart from
// the catalog reads so a unit test can drive it. captured is consumed.
func compareCaptured(publication string, captured map[string]bool, computed []Table) error {
	var missing []string // captured by Debezium, not computed: the loss direction
	var extra []string   // computed, not captured
	for _, t := range computed {
		if !captured[t.String()] {
			extra = append(extra, t.String())
		}
		delete(captured, t.String())
	}
	for n := range captured {
		missing = append(missing, n)
	}
	slices.Sort(missing)
	slices.Sort(extra)
	// Invariant 3: publishing a set other than the captured one drops a table.
	// guard: cutover-captured-tables-equal tests=^TestCompareCaptured$
	if len(missing) != 0 || len(extra) != 0 {
		ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf(
			"the tables computed from the connector's filters differ from the tables Debezium captures (its publication %q): captured but not computed %s, computed but not captured %s",
			publication, display(strings.Join(missing, ", ")), display(strings.Join(extra, ", "))))
		ce.Suggestion = "Nothing was changed. Report this: the filter evaluation disagrees with Debezium; list the tables explicitly with --tables."
		return ce
	}
	return nil
}

// javaTrim is Java's String.trim(): it removes the code points up to U+0020
// from both ends and nothing else. Kafka Connect trims a STRING config value
// with it, and Debezium (io.debezium.util.Strings.setOfRegex) trims each list
// entry with it. strings.TrimSpace removes a different set: it keeps the C0
// controls other than \t\n\v\f\r and removes the Unicode spaces. On Debezium
// 3.2.4.Final, `public\.u,public\.v\x1f` captured u and v, and TrimSpace kept
// the \x1f so v matched nothing; `public\.t\u00a0` captured the table "t\u00a0",
// and TrimSpace selected t instead.
func javaTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= ' ' })
}

func compilePatterns(list string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, p := range strings.Split(list, ",") {
		// Invariant 3: an entry trimmed differently from Debezium selects a
		// different table, and the one Debezium captures is dropped
		// (TestCompilePatterns_TrimsLikeJava).
		if p = javaTrim(p); p == "" {
			continue
		}
		re, err := anchoredPattern(p)
		if err != nil {
			var pr *patternRefusedError
			if cerrors.As(err, &pr) {
				ce := conduiterr.New(kcmigrate.CodeTablePatternUnsupportedPG, fmt.Sprintf(
					"the table pattern %s uses %s, which Java (Debezium) and Go's regexp do not evaluate identically; it is refused rather than approximated, because a different reading would drop a table Debezium captures",
					display(p), pr.construct))
				ce.Suggestion = pr.fix + " " + acceptedPatternSyntax
				return nil, ce
			}
			ce := conduiterr.New(kcmigrate.CodeTablePatternUnsupportedPG, fmt.Sprintf("the table pattern %s is not a regular expression this command can evaluate (%s)", display(p), display(err.Error())))
			ce.Suggestion = "Rewrite the pattern with the accepted syntax, or list the tables explicitly. " + acceptedPatternSyntax
			return nil, ce
		}
		out = append(out, re)
	}
	return out, nil
}

// anchoredPattern compiles p so that it must match a whole name with the
// meaning Java gives it (see translatePattern). The pattern is the operator's,
// but it is wrapped in an anchor, and a pattern that is not one
// self-contained expression can break out of the wrapper: `a)|(b` wrapped as
// `^(?:a)|(b)$` is unanchored and would match any name containing "a" or
// ending in "b", pulling extra tables into the cutover. translatePattern
// refuses an unbalanced parenthesis, and the anchored whole must still be one
// concatenation that starts with the beginning of the text and ends with the
// end of it.
//
// Case folding is Java's, ASCII only, spelled out by translatePattern rather
// than left to RE2's (?i), which folds Unicode.
func anchoredPattern(p string) (*regexp.Regexp, error) {
	translated, refusal := translatePattern(p)
	if refusal != nil {
		return nil, refusal
	}
	// Defense in depth: even a translated pattern must come out as one
	// anchored concatenation once wrapped.
	wrapped := "^(?:" + translated + ")$"
	tree, err := syntax.Parse(wrapped, syntax.Perl)
	if err != nil {
		return nil, err
	}
	tree = tree.Simplify()
	if tree.Op != syntax.OpConcat || len(tree.Sub) < 2 ||
		tree.Sub[0].Op != syntax.OpBeginText || tree.Sub[len(tree.Sub)-1].Op != syntax.OpEndText {
		return nil, cerrors.New("the pattern is not a single expression")
	}
	return regexp.Compile(wrapped)
}

func matchAny(res []*regexp.Regexp, s string) bool {
	return slices.ContainsFunc(res, func(re *regexp.Regexp) bool { return re.MatchString(s) })
}
