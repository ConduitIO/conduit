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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/jackc/pglogrepl"
	"github.com/matryer/is"
)

func reason(err error) string {
	var ce *conduiterr.ConduitError
	if cerrors.As(err, &ce) {
		return ce.Code.Reason()
	}
	return ""
}

func lsn(s string) *pglogrepl.LSN {
	l, err := pglogrepl.ParseLSN(s)
	if err != nil {
		panic(err)
	}
	return &l
}

func TestCheckServerVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		v    int
		want string
	}{
		"13 is policy-refused":     {130016, "postgres.import.server_unsupported"},
		"14.12 unpatched":          {140012, "postgres.import.server_unpatched"},
		"14.13 fixed":              {140013, ""},
		"15.7 unpatched":           {150007, "postgres.import.server_unpatched"},
		"15.8 fixed":               {150008, ""},
		"16.3 unpatched":           {160003, "postgres.import.server_unpatched"},
		"16.4 fixed":               {160004, ""},
		"17.0 fixed":               {170000, ""},
		"18 is fixed at any minor": {180000, ""},
	} {
		t.Run(name, func(t *testing.T) {
			is.New(t).Equal(reason(CheckServerVersion(tc.v)), tc.want)
		})
	}
}

func TestCheckServer(t *testing.T) {
	is := is.New(t)
	ok := ServerInfo{VersionNum: 160004, WALEnd: 0x2000}
	is.NoErr(CheckServer(ok, 0x2000))
	is.NoErr(CheckServer(ok, 0x1000))
	is.Equal(reason(CheckServer(ok, 0x2001)), "postgres.import.offset_from_future") // Lc beyond the server's WAL
	standby := ok
	standby.InRecovery = true
	is.Equal(reason(CheckServer(standby, 0x1000)), "postgres.import.offset_from_future")
	old := ok
	old.VersionNum = 140012
	is.Equal(reason(CheckServer(old, 0x1000)), "postgres.import.server_unpatched")
}

func TestLockName(t *testing.T) {
	is := is.New(t)
	long1 := strings.Repeat("a", 63)
	long2 := strings.Repeat("a", 62) + "b"
	n1, n2 := LockName(long1), LockName(long2)
	is.True(n1 != n2)                       // slots whose names share 62 bytes do not collide
	is.True(len(n1) == 53 && len(n2) == 53) // under Postgres's 63-byte limit
	is.Equal(n1, LockName(long1))           // stable
	is.True(strings.HasPrefix(n1, "conduit_migrate_lock_"))
	is.True(LockName("conduitslot") != LockName("debezium"))
}

func TestCompilePatterns(t *testing.T) {
	is := is.New(t)
	res, err := compilePatterns(" public\\.orders , public\\.cust.* ,, ")
	is.NoErr(err)
	is.Equal(len(res), 2)
	is.True(matchAny(res, "public.orders"))
	is.True(matchAny(res, "public.customers"))
	is.True(!matchAny(res, "public.orders_old")) // the whole name must match, as in Debezium
	is.True(!matchAny(res, "xpublic.orders"))
	_, err = compilePatterns("public\\.(?=orders)") // a Java lookahead RE2 lacks is refused, not approximated
	is.Equal(reason(err), "postgres.import.tables_not_captured")
}

func TestJournalPath_RefusesUnsafeNames(t *testing.T) {
	is := is.New(t)
	for _, bad := range []string{"", ".", "..", "../x", "a/b", `a\b`, "a b", "-x", strings.Repeat("a", 200)} {
		_, err := JournalPath("/tmp", bad)
		is.Equal(reason(err), "migrate.kafka_connect.journal_invalid")
	}
	_, err := JournalPath("", "ok")
	is.Equal(reason(err), "migrate.kafka_connect.journal_invalid")
	p, err := JournalPath("/tmp/j", "orders-1.v2")
	is.NoErr(err)
	is.Equal(p, "/tmp/j/orders-1.v2.cutover.json")
}

func sampleJournal() *Journal {
	return &Journal{
		Pipeline: "orders", Step: StepSlotCreated,
		Postgres:    JournalPostgres{URL: "postgres://dbz@db:5432/shop", Database: "shop", SystemIdentifier: "7123", Timeline: 1},
		Debezium:    JournalDebezium{Connector: "inv", SlotName: "debezium"},
		Slot:        JournalSlot{Name: "conduitslot", ConsistentPoint: "0/16E0000", CreatingPID: 77, CreatingBackendStart: "2026-12-04 10:00:00+00"},
		Publication: JournalPublication{Name: "conduitpub", Tables: []string{"public.orders"}, Identity: "v1:abc"},
	}
}

func TestJournal_WriteRead_Mode0600_NoPassword(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	j := sampleJournal()
	is.NoErr(j.Write(dir))
	st, err := os.Stat(filepath.Join(dir, "orders.cutover.json"))
	is.NoErr(err)
	is.Equal(st.Mode().Perm(), os.FileMode(0o600))

	got, err := ReadJournal(dir, "orders")
	is.NoErr(err)
	is.Equal(got.Step, StepSlotCreated)
	is.Equal(got.Slot, j.Slot)
	is.Equal(got.Publication, j.Publication)
	is.Equal(got.Format, JournalFormat)

	ents, _ := os.ReadDir(dir)
	is.Equal(len(ents), 1) // no temp file left behind

	none, err := ReadJournal(dir, "other")
	is.NoErr(err)
	is.True(none == nil) // absence is the answer, not an error
}

func TestJournal_ReadRefusesWhatItDoesNotKnow(t *testing.T) {
	dir := t.TempDir()
	write := func(content string) {
		if err := os.WriteFile(filepath.Join(dir, "orders.cutover.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	good := `{"format":1,"pipeline":"orders","step":"slot_created","updatedAt":"2026-12-04T00:00:00Z","postgres":{"url":"","database":"","systemIdentifier":"","timeline":0},"debezium":{"connector":"","slotName":"","publicationName":""},"slot":{"name":""},"publication":{"name":"","tables":[]}}`
	for name, content := range map[string]string{
		"not json":       "{",
		"truncated":      good[:len(good)/2],
		"unknown field":  strings.Replace(good, `"format":1,`, `"format":1,"extra":true,`, 1),
		"other format":   strings.Replace(good, `"format":1`, `"format":2`, 1),
		"other pipeline": strings.Replace(good, `"pipeline":"orders"`, `"pipeline":"payments"`, 1),
		"unknown step":   strings.Replace(good, `"slot_created"`, `"teleporting"`, 1),
		"empty":          "",
	} {
		t.Run(name, func(t *testing.T) {
			write(content)
			_, err := ReadJournal(dir, "orders")
			is.New(t).Equal(reason(err), "migrate.kafka_connect.journal_invalid")
		})
	}
	write(good)
	_, err := ReadJournal(dir, "orders")
	is.New(t).NoErr(err)
}

func TestStepOrder(t *testing.T) {
	is := is.New(t)
	is.True(StepPreflight.Before(StepSlotCreated))
	is.True(StepSlotCreated.Before(StepStopped))
	is.True(!StepSlotCreated.Before(StepSlotCreated))
	is.True(!StepStopped.Before(StepPublication))
	is.True(!Step("x").Before(StepComplete) && !StepComplete.Before(Step("x")))
}

func row(mod func(*SlotRow)) *SlotRow {
	r := &SlotRow{Name: "conduitslot", Plugin: "pgoutput", SlotType: "logical", Database: "shop", ConfirmedFlush: lsn("0/16E0000"), WALStatus: "reserved"}
	if mod != nil {
		mod(r)
	}
	return r
}

// Invariant 3: only a slot this cutover created, exactly as it would have, is
// adopted; everything else is a refusal, never a guess.
func TestClassifyAdoption_Table(t *testing.T) {
	pid := int32(4242)
	for name, tc := range map[string]struct {
		step Step
		slot *SlotRow
		want verdict
	}{
		"journal at creating_slot, inactive, exact":  {StepCreatingSlot, row(nil), verdictAdopt},
		"no journal step: preflight":                 {StepPreflight, row(nil), verdictUnowned},
		"journal at publication, slot exists":        {StepPublication, row(nil), verdictUnowned},
		"journal past creating_slot is not adoption": {StepSlotCreated, row(nil), verdictUnowned},
		"other plugin":                         {StepCreatingSlot, row(func(r *SlotRow) { r.Plugin = "test_decoding" }), verdictUnowned},
		"physical":                             {StepCreatingSlot, row(func(r *SlotRow) { r.SlotType = "physical" }), verdictUnowned},
		"two_phase":                            {StepCreatingSlot, row(func(r *SlotRow) { r.TwoPhase = true }), verdictUnowned},
		"temporary":                            {StepCreatingSlot, row(func(r *SlotRow) { r.Temporary = true }), verdictUnowned},
		"other database":                       {StepCreatingSlot, row(func(r *SlotRow) { r.Database = "other" }), verdictUnowned},
		"no confirmed_flush_lsn, inactive":     {StepCreatingSlot, row(func(r *SlotRow) { r.ConfirmedFlush = nil }), verdictUnowned},
		"lost":                                 {StepCreatingSlot, row(func(r *SlotRow) { r.WALStatus = "lost" }), verdictLost},
		"invalidated":                          {StepCreatingSlot, row(func(r *SlotRow) { r.InvalidationReason = "wal_removed" }), verdictLost},
		"active, still being created (orphan)": {StepCreatingSlot, row(func(r *SlotRow) { r.Active, r.ActivePID, r.ConfirmedFlush = true, &pid, nil }), verdictOrphan},
		"active with a flush position":         {StepCreatingSlot, row(func(r *SlotRow) { r.Active, r.ActivePID = true, &pid }), verdictInUse},
		"active, no journal, is not adoption either": {StepPreflight, row(func(r *SlotRow) { r.Active = true }), verdictUnowned},
	} {
		t.Run(name, func(t *testing.T) {
			got, _ := classifyAdoption(tc.step, tc.slot, "shop")
			is.New(t).Equal(got, tc.want)
		})
	}
}

func TestClassifyCreated_Table(t *testing.T) {
	c := *lsn("0/16E0000")
	pid := int32(1)
	for name, tc := range map[string]struct {
		slot *SlotRow
		want verdict
	}{
		"at C, inactive":    {row(nil), verdictOK},
		"advanced past C":   {row(func(r *SlotRow) { r.ConfirmedFlush = lsn("0/16E0001") }), verdictAdvanced},
		"behind C":          {row(func(r *SlotRow) { r.ConfirmedFlush = lsn("0/16DFFFF") }), verdictAdvanced},
		"no flush position": {row(func(r *SlotRow) { r.ConfirmedFlush = nil }), verdictAdvanced},
		"lost":              {row(func(r *SlotRow) { r.WALStatus = "lost" }), verdictAdvanced},
		"streamed from":     {row(func(r *SlotRow) { r.Active, r.ActivePID = true, &pid }), verdictInUse},
		"other plugin":      {row(func(r *SlotRow) { r.Plugin = "wal2json" }), verdictUnowned},
		"other database":    {row(func(r *SlotRow) { r.Database = "x" }), verdictUnowned},
	} {
		t.Run(name, func(t *testing.T) {
			got, _ := classifyCreated(tc.slot, c, "shop")
			is.New(t).Equal(got, tc.want)
		})
	}
}

func TestCheckPublicationIdentity(t *testing.T) {
	is := is.New(t)
	is.NoErr(checkPublicationIdentity("p", "v1:a", "v1:a"))
	is.Equal(reason(checkPublicationIdentity("p", "v1:b", "v1:a")), "postgres.import.publication_mismatch")
	is.Equal(reason(checkPublicationIdentity("p", "", "v1:a")), "postgres.import.publication_mismatch")
}

func TestMatchJournal(t *testing.T) {
	is := is.New(t)
	p := Params{
		Pipeline: "orders", Connector: "inv", DebeziumSlot: "debezium", ConduitSlot: "conduitslot", ConduitPublication: "conduitpub",
		Tables: []Table{{"public", "orders"}}, JournalDir: "/j",
	}
	si := ServerInfo{Database: "shop"}
	j := sampleJournal()
	is.NoErr(matchJournal(j, p, si, "7123"))

	// The same tables in another order are the same cutover.
	j2 := sampleJournal()
	j2.Publication.Tables = []string{"public.b", "public.a"}
	p2 := p
	p2.Tables = []Table{{"public", "a"}, {"public", "b"}}
	is.NoErr(matchJournal(j2, p2, si, "7123"))
	for name, mod := range map[string]func(*Params, *ServerInfo, *string){
		"other database":  func(_ *Params, s *ServerInfo, _ *string) { s.Database = "x" },
		"other server":    func(_ *Params, _ *ServerInfo, id *string) { *id = "999" },
		"other slot":      func(p *Params, _ *ServerInfo, _ *string) { p.ConduitSlot = "x" },
		"other pub":       func(p *Params, _ *ServerInfo, _ *string) { p.ConduitPublication = "x" },
		"other dbz slot":  func(p *Params, _ *ServerInfo, _ *string) { p.DebeziumSlot = "x" },
		"other connector": func(p *Params, _ *ServerInfo, _ *string) { p.Connector = "x" },
		"other tables":    func(p *Params, _ *ServerInfo, _ *string) { p.Tables = []Table{{"public", "other"}} },
	} {
		t.Run(name, func(t *testing.T) {
			pp, ss, id := p, si, "7123"
			mod(&pp, &ss, &id)
			is.New(t).Equal(reason(matchJournal(j, pp, ss, id)), "migrate.kafka_connect.journal_invalid")
		})
	}
}

// A table pattern cannot escape its anchors. `a)|(b` wrapped as `^(?:a)|(b)$`
// is unanchored, matches any name containing "a" or ending in "b", and would
// pull extra tables into the cutover. The pattern must parse on its own, and
// the anchored whole must be one expression from the first to the last byte.
func TestCompilePatterns_CannotEscapeTheAnchors(t *testing.T) {
	// `a)(b` wraps to a valid anchored concatenation: only the standalone
	// parse of the pattern rejects it.
	for _, bad := range []string{`a)|(b`, `x)|.*|(y`, `a)(b`, `a)`, `(a`, `)(`, `a)|(b|c`, `\Qa`, `a)$|^(b`} {
		t.Run(bad, func(t *testing.T) {
			res, err := compilePatterns(bad)
			is.New(t).Equal(reason(err), "postgres.import.tables_not_captured")
			is.New(t).Equal(len(res), 0)
		})
	}

	// A valid alternation stays anchored as a whole.
	is := is.New(t)
	res, err := compilePatterns(`public\.a|public\.b`)
	is.NoErr(err)
	is.Equal(len(res), 1)
	for _, ok := range []string{"public.a", "public.b"} {
		is.True(matchAny(res, ok))
	}
	for _, no := range []string{"public.ab", "xpublic.a", "public.bx", "public.a.b", "other.public.a", ""} {
		is.True(!matchAny(res, no)) // not "contains", not "starts with", not "ends with"
	}
}

// What a client or a role name can put in a display string never reaches the
// operator's terminal or a JSON field as a control sequence.
func TestDisplay_NeutralisesUntrustedText(t *testing.T) {
	is := is.New(t)
	spoof := "ok\x1b[2J\nFAKE OK"
	got := display(spoof)
	is.True(!strings.ContainsAny(got, "\x1b\n\r")) // no raw escape, newline or carriage return
	is.True(strings.HasPrefix(got, `"`) && strings.HasSuffix(got, `"`))
	is.True(strings.Contains(got, `\x1b`)) // visible, not executed

	long := display(strings.Repeat("a", 500))
	is.True(len([]rune(long)) <= 64+len(`"…"`)+2) // bounded
	is.Equal(display(""), `""`)
	for _, r := range []rune{0x202e, 0x0, 0x2028, 0x2029, 0x85} { // bidi override, NUL, line and paragraph separators, NEL
		is.True(!strings.ContainsRune(display("a"+string(r)+"b"), r))
	}
}

func suggestion(err error) string {
	var ce *conduiterr.ConduitError
	if cerrors.As(err, &ce) {
		return ce.Suggestion
	}
	return ""
}

// Debezium compiles every list entry with Pattern.CASE_INSENSITIVE and matches
// the whole name. A pattern cannot turn that off for the entries after it.
func TestCompilePatterns_CaseInsensitive(t *testing.T) {
	is := is.New(t)
	res, err := compilePatterns(`PUBLIC\.Rev_Ci, public\.rev_(?-i:X)`)
	is.NoErr(err)
	is.Equal(len(res), 2)
	for _, yes := range []string{"public.rev_ci", "PUBLIC.REV_CI", "Public.Rev_Ci", "public.rev_X"} {
		is.True(matchAny(res, yes))
	}
	for _, no := range []string{"public.rev_cix", "public.rev_x", "xpublic.rev_ci"} {
		is.True(!matchAny(res, no))
	}
	res, err = compilePatterns(`(?-i)abc, DEF`) // the flag stays inside its own entry
	is.NoErr(err)
	is.True(matchAny(res, "def"))
}

// A connector name that is not one path segment is refused before Prepare
// opens a connection: Stop and Delete put it in a request path.
func TestPrepare_RefusesUnsafeConnectorNames(t *testing.T) {
	for _, name := range []string{"", "..", ".", "a/b", "../x", `a\b`, "a..b", "a\nb", "a\x00b", "a\x1bb"} {
		_, err := Prepare(context.Background(), Params{Pipeline: "p", Connector: name, PGURL: "postgres://127.0.0.1:1/x", JournalDir: t.TempDir()})
		is.New(t).Equal(reason(err), "migrate.kafka_connect.connector_name_invalid")
	}
}

func TestCompareCaptured(t *testing.T) {
	tb := func(n ...string) []Table {
		var out []Table
		for _, x := range n {
			out = append(out, Table{"public", x})
		}
		return out
	}
	set := func(n ...string) map[string]bool {
		m := map[string]bool{}
		for _, x := range n {
			m["public."+x] = true
		}
		return m
	}
	is := is.New(t)
	is.NoErr(compareCaptured("p", set("a", "b"), tb("a", "b")))
	err := compareCaptured("p", set("a", "b"), tb("a")) // Debezium captures b, the computed set drops it
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(err.Error(), "public.b"))
	err = compareCaptured("p", set("a"), tb("a", "b")) // computed b is not captured
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(err.Error(), "public.b"))
	is.Equal(reason(compareCaptured("p", set(), tb("a"))), "postgres.import.tables_not_captured")
	is.Equal(reason(compareCaptured("p", set("a"), nil)), "postgres.import.tables_not_captured")
}
