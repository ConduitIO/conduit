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

// ResolveTables resolves Debezium's table.include.list and table.exclude.list
// (comma-separated regular expressions that must match the whole
// schema.table) against the catalog. An empty include list matches every
// user table. A pattern this engine cannot compile (Java regex features RE2
// lacks) is refused rather than approximated.
func ResolveTables(ctx context.Context, q Querier, include, exclude string) ([]Table, error) {
	inc, err := compilePatterns(include)
	if err != nil {
		return nil, err
	}
	exc, err := compilePatterns(exclude)
	if err != nil {
		return nil, err
	}
	rows, err := q.Query(ctx, `SELECT schemaname, tablename FROM pg_tables
		WHERE schemaname NOT IN ('pg_catalog', 'information_schema') AND schemaname !~ '^pg_toast' ORDER BY 1, 2`)
	if err != nil {
		return nil, pgErr("cannot list the tables", err)
	}
	defer rows.Close()
	var out []Table
	for rows.Next() {
		var t Table
		if err := rows.Scan(&t.Schema, &t.Name); err != nil {
			return nil, pgErr("cannot list the tables", err)
		}
		full := t.String()
		if (len(inc) == 0 || matchAny(inc, full)) && !matchAny(exc, full) {
			out = append(out, t)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, pgErr("cannot list the tables", err)
	}
	if len(out) == 0 {
		ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, "table.include.list and table.exclude.list match no table in this database")
		ce.Suggestion = "Check them against the catalog (schema.table, regular expressions that match the whole name)."
		return nil, ce
	}
	return out, nil
}

func compilePatterns(list string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, p := range strings.Split(list, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		re, err := anchoredPattern(p)
		if err != nil {
			ce := conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf("the table pattern %q is not a regular expression this command can evaluate (%v)", p, err))
			ce.Suggestion = "Rewrite the pattern without Java-only regex features or unbalanced parentheses, or list the tables explicitly."
			return nil, ce
		}
		out = append(out, re)
	}
	return out, nil
}

// anchoredPattern compiles p so that it must match a whole name. The pattern
// is the operator's, but it is wrapped in an anchor, and a pattern that is not
// one self-contained expression can break out of the wrapper: `a)|(b` wrapped
// as `^(?:a)|(b)$` is unanchored and would match any name containing "a" or
// ending in "b", pulling extra tables into the cutover. So p must parse on its
// own first (an unbalanced parenthesis does not), and the anchored whole must
// be one concatenation that starts with the beginning of the text and ends
// with the end of it.
func anchoredPattern(p string) (*regexp.Regexp, error) {
	// Invariant 3: a table pattern must not select more tables than it names.
	// guard: cutover-pattern-standalone tests=^TestCompilePatterns_CannotEscapeTheAnchors$
	if _, err := syntax.Parse(p, syntax.Perl); err != nil {
		return nil, err
	}
	// Defense in depth: even a pattern that parses alone must come out as one
	// anchored concatenation once wrapped.
	wrapped := "^(?:" + p + ")$"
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
