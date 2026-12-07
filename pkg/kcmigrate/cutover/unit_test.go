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
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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

func conduitSuggestion(err error) string {
	var ce *conduiterr.ConduitError
	if cerrors.As(err, &ce) {
		return ce.Suggestion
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
	is.Equal(reason(err), "postgres.import.table_pattern_unsupported")
}

// Debezium trims each list entry with Java's String.trim(), which removes the
// code points up to U+0020 and nothing else. On Debezium 3.2.4.Final,
// `public\.u,public\.v\x1f` captured u and v, and `public\.t\u00a0` captured
// the table named "t\u00a0". strings.TrimSpace kept the \x1f (v matched
// nothing, so it was dropped with no error) and removed the no-break space
// (selecting t, a different table).
func TestCompilePatterns_TrimsLikeJava(t *testing.T) {
	for _, tc := range []struct {
		list     string
		match    []string
		notMatch []string
	}{
		{"public\\.u,public\\.v\x1f", []string{"public.u", "public.v"}, []string{"public.v\x1f"}},
		{"\x05public\\.w\x00", []string{"public.w"}, nil},
		{"\x1f,public\\.u", []string{"public.u"}, []string{""}},
		{"public\\.t\u00a0", []string{"public.t\u00a0"}, []string{"public.t"}},
		{"\u3000public\\.t", []string{"\u3000public.t"}, []string{"public.t"}},
		{"public\\.t\u0085", []string{"public.t\u0085"}, []string{"public.t"}},
	} {
		t.Run(fmt.Sprintf("%q", tc.list), func(t *testing.T) {
			is := is.New(t)
			res, err := compilePatterns(tc.list)
			is.NoErr(err)
			for _, n := range tc.match {
				is.True(matchAny(res, n))
			}
			for _, n := range tc.notMatch {
				is.True(!matchAny(res, n))
			}
		})
	}
	// Kafka Connect trims a STRING config value the same way, so a list of
	// only C0 controls is empty, and one of only a no-break space is set.
	is := is.New(t)
	is.Equal(javaTrim("\x1f \t"), "")
	is.Equal(javaTrim("\u00a0"), "\u00a0")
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
		Publication: JournalPublication{Name: "conduitpub", Tables: []Table{{"public", "orders"}}, Identity: "v1:abc"},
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
	is.True(StepSlotCreated.Before(StepHandedOff))
	is.True(!StepSlotCreated.Before(StepSlotCreated))
	is.True(!StepHandedOff.Before(StepPublication))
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
	j2.Publication.Tables = []Table{{"public", "b"}, {"public", "a"}}
	p2 := p
	p2.Tables = []Table{{"public", "a"}, {"public", "b"}}
	is.NoErr(matchJournal(j2, p2, si, "7123"))

	// "rr7.x".y and rr7."x.y" are both rr7.x.y as text, and two tables.
	j3 := sampleJournal()
	j3.Publication.Tables = []Table{{"rr7.x", "y"}}
	p3 := p
	p3.Tables = []Table{{"rr7", "x.y"}}
	is.Equal(reason(matchJournal(j3, p3, si, "7123")), "migrate.kafka_connect.journal_invalid")
	p3.Tables = []Table{{"rr7.x", "y"}}
	is.NoErr(matchJournal(j3, p3, si, "7123"))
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
			is.New(t).Equal(reason(err), "postgres.import.table_pattern_unsupported")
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
// the whole name. A pattern cannot turn that off for the entries after it:
// the one construct that could, a flag group, is refused.
func TestCompilePatterns_CaseInsensitive(t *testing.T) {
	is := is.New(t)
	res, err := compilePatterns(`PUBLIC\.Rev_Ci, public\.rev_(?i:X)`)
	is.NoErr(err)
	is.Equal(len(res), 2)
	for _, yes := range []string{"public.rev_ci", "PUBLIC.REV_CI", "Public.Rev_Ci", "public.rev_X", "public.rev_x"} {
		is.True(matchAny(res, yes))
	}
	for _, no := range []string{"public.rev_cix", "xpublic.rev_ci"} {
		is.True(!matchAny(res, no))
	}
	for _, bad := range []string{`public\.rev_(?-i:X)`, `(?-i)abc`, `(?s)a`, `(?u)a`} {
		_, err = compilePatterns(bad)
		is.Equal(reason(err), "postgres.import.table_pattern_unsupported")
	}
	res, err = compilePatterns(`(?i)abc, DEF`)
	is.NoErr(err)
	is.True(matchAny(res, "def") && matchAny(res, "ABC"))
}

// Java folds ASCII case only (CASE_INSENSITIVE without UNICODE_CASE); RE2's
// (?i) also folds U+212A (Kelvin sign) to k, and a folded negated class then
// excludes it. Both directions are spelled out so the match set is Java's.
func TestCompilePatterns_FoldsAsciiOnly(t *testing.T) {
	is := is.New(t)
	res, err := compilePatterns(`public\.k, public\.[^k]`)
	is.NoErr(err)
	is.True(matchAny(res, "public.K") && matchAny(res, "public.k"))
	is.True(matchAny(res, "public.\u212a")) // [^k] matches the Kelvin sign in Java (Debezium 3.2.4.Final, see the PR)
	res, err = compilePatterns(`public\.k`)
	is.NoErr(err)
	is.True(!matchAny(res, "public.\u212a")) // and the literal k does not
}

// Debezium captured public.rr_cb and public.rr_ci for
// `public.rr_cb,public\.rr_c[a-z&&[^b]]` (3.2.4.Final, filtered mode); the
// RE2 reading of the second pattern matched neither, so ResolveTables dropped
// rr_ci without an error. The pattern is refused instead.
func TestCompilePatterns_RefusesJavaCharacterClasses(t *testing.T) {
	_, err := compilePatterns(`public.rr_cb,public\.rr_c[a-z&&[^b]]`)
	is.New(t).Equal(reason(err), "postgres.import.table_pattern_unsupported")
	for _, tc := range []struct{ name, pattern, construct string }{
		{"nested class, union", `public\.rr_c[a[i]]`, "nested ["},
		{"nested class, intersection with nested negation", `public\.rr_c[a-z&&[^b]]`, "&&"},
		{"intersection without nesting", `public\.rr_c[a-z&&b-d]`, "&&"},
		{"POSIX class", `public\.[[:alpha:]]x`, "nested ["},
		{"nested class after a range", `public\.[a-c[x]]`, "nested ["},
		{"nested class as a range end", `public\.[a-[x]]`, "nested ["},
		{"possessive star", `public\.a*+`, "possessive"},
		{"possessive plus", `public\.a++`, "possessive"},
		{"possessive question", `public\.a?+`, "possessive"},
		{"possessive counted", `public\.a{2}+`, "possessive"},
		{"comma inside braces (Debezium splits the list there and answers HTTP 400)", `public\.a{1,2}`, "counted repetition"},
		{"javaLowerCase", `public\.\p{javaLowerCase}+`, `\p{`},
		{"Unicode property", `public\.\p{L}+`, `\p{`},
		{"negated property", `public\.\P{Alpha}`, `\p{`},
		{"POSIX property", `public\.\p{Lower}`, `\p{`},
		{"quote", `public\.\Qa.b\E`, `\Q`},
		{"lookahead", `public\.(?=a)a`, "lookahead"},
		{"negative lookahead", `public\.(?!a).*`, "lookahead"},
		{"lookbehind", `public\.(?<=c)a`, "lookbehind"},
		{"negative lookbehind", `public\.(?<!c)a`, "lookbehind"},
		{"backreference", `public\.(a)\1`, "backreference"},
		{"named group", `public\.(?<n>a)`, "named group"},
		{"named backreference", `public\.(?<n>a)\k<n>`, "named"},
		{"atomic group", `public\.(?>a+)a`, "atomic"},
		{"flag off", `public\.(?-i:a)`, "flag"},
		{"dotall flag", `(?s)public\..*`, "flag"},
		{"multiline flag", `(?m)public\..*`, "flag"},
		{"comments flag", `(?x)public\.a`, "flag"},
		{"unicode case flag", `(?u)public\.a`, "flag"},
		{"unicode character class flag", `(?U)public\.\w+`, "flag"},
		{"whitespace", `public\.a\sb`, `\s`},
		{"word boundary", `public\.\ba`, "boundary"},
		{"caret", `^public\.a`, "anchor"},
		{"dollar", `public\.a$`, "anchor"},
		{"hex escape", `public\.\x41`, "character escape"},
		{"unicode escape", `public\.\u0041`, "character escape"},
		{"tab escape", `public\.a\tb`, "character escape"},
		{"octal escape", `public\.\0101`, "backreference or octal"},
		{"horizontal whitespace", `public\.a\hb`, `\h`},
		{"linebreak", `public\.\R`, `\R`},
		{"unknown letter escape", `public\.\y`, "escape"},
		{"brace that is not a repetition", `public\.a{,3}`, "counted repetition"},
		{"brace at the start", `{2}a`, "nothing to repeat"},
		{"stacked quantifiers", `public\.a**`, "stacked"},
		{"quantifier with nothing before it", `*public`, "nothing to repeat"},
		{"hyphen after a range", `public\.[a-c-e]`, "range operator"},
		{"empty class", `public\.[]`, "empty class"},
		{"leading bracket in a class", `public\.[]a]`, "empty class"},
		{"unterminated class", `public\.[ab`, "unterminated"},
		{"reversed range", `public\.[z-a]`, "precedes"},
		{"range from a predefined class", `public\.[\d-z]`, "range"},
		{"trailing backslash", `public\.a\`, "trailing backslash"},
		{"invalid UTF-8", "public\\.\xff", "UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			res, err := compilePatterns(tc.pattern)
			is.Equal(reason(err), "postgres.import.table_pattern_unsupported")
			is.Equal(len(res), 0)
			msg := err.Error() + " " + conduitSuggestion(err)
			is.True(strings.Contains(msg, tc.construct)) // says what it refused
			is.True(strings.Contains(conduitSuggestion(err), "Accepted:") || strings.Contains(conduitSuggestion(err), "explicitly"))
		})
	}
}

// The accepted syntax means the same here as in Java, including at the edges
// where RE2 differs.
func TestCompilePatterns_AcceptedSyntaxMatchesJava(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		yes, no []string
	}{
		{`public\.orders_\d+`, []string{"public.orders_1", "public.ORDERS_42"}, []string{"public.orders_", "public.orders_a", "public.orders_\u0663"}}, // ASCII digits only
		{`public\.\w+`, []string{"public.a_1"}, []string{"public.", "public.a-b", "public.\u00e9", "public.\u017f", "public.\u212a"}},
		{`public\.\W`, []string{"public.-", "public.\u212a"}, []string{"public.a", "public.K"}}, // \W has no case folding
		{`public\.\D`, []string{"public.a"}, []string{"public.1"}},
		{`public\.a.b`, []string{"public.axb", "public.a\u00e9b"}, []string{"public.a\nb", "public.a\rb", "public.a\u0085b", "public.a\u2028b", "public.a\u2029b"}}, // Java's dot excludes every line terminator
		{`public\.[a-c]`, []string{"public.a", "public.B", "public.c"}, []string{"public.d", "public.ab"}},
		{`public\.[^a-c]`, []string{"public.d", "public.9"}, []string{"public.a", "public.B"}},
		{`public\.[^b]`, []string{"public.a", "public.c", "public.\u212a"}, []string{"public.b", "public.B"}},
		{`public\.[a-c-]`, []string{"public.-", "public.a"}, []string{"public.d"}},
		{`public\.[-a]`, []string{"public.-", "public.A"}, []string{"public.b"}},
		{`public\.[a\-z]`, []string{"public.-", "public.z"}, []string{"public.b"}},
		{`public\.[\d_]`, []string{"public.7", "public._"}, []string{"public.a"}},
		{`public\.[^\W]`, []string{"public.a"}, []string{"public.-"}},
		{`public\.[\W]`, []string{"public.-"}, []string{"public.a"}},
		{`public\.[a^&]`, []string{"public.^", "public.&", "public.A"}, []string{"public.b"}},
		{`public\.[.]`, []string{"public.."}, []string{"public.a"}}, // a dot in a class is a dot
		{`public\.(a|b)c`, []string{"public.ac", "public.BC"}, []string{"public.c", "public.abc"}},
		{`public\.(?:a|b)+`, []string{"public.abba"}, []string{"public."}},
		{`public\.a{2}`, []string{"public.aa"}, []string{"public.a", "public.aaa"}},
		{`public\.a{2,}`, []string{"public.aa", "public.aaaa"}, []string{"public.a"}},
		{`public\.a{1,2}`, []string{"public.a", "public.aa"}, []string{"public.aaa"}},
		{`public\.a*?b`, []string{"public.b", "public.aab"}, []string{"public.aa"}}, // lazy selects the same names
		{`public\.a+?`, []string{"public.aaa"}, []string{"public."}},
		{`public\.(?i)ab`, []string{"public.AB"}, nil},
		{`public\.(?i:a)b`, []string{"public.Ab"}, nil},
		{`public\.a\|b`, []string{"public.a|b"}, []string{"public.a", "public.b"}},
		{`public\.a\.b`, []string{"public.a.b"}, []string{"public.axb"}},
		{`public\.a\\b`, []string{`public.a\b`}, []string{"public.ab"}},
		{`public\.a b`, []string{"public.a b"}, nil},
		{`public\.a\ b`, []string{"public.a b"}, nil},
		{`public\.a}b]c`, []string{"public.a}b]c"}, nil},
		{`public\.café`, []string{"public.café", "public.CAFé"}, []string{"public.CAFÉ"}}, // only ASCII folds
		{`public\.straSSe`, []string{"public.strasse"}, []string{"public.straße"}},
		{`public\.a||b`, []string{"public.a", "b", ""}, []string{"public.c", "public.b"}},
		{`public\.()`, []string{"public."}, []string{"public.a"}},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			is := is.New(t)
			// anchoredPattern, not compilePatterns: the list is split at
			// every comma, as Debezium does (it refuses {1,2} with HTTP 400).
			re, err := anchoredPattern(tc.pattern)
			is.NoErr(err)
			res := []*regexp.Regexp{re}
			for _, y := range tc.yes {
				is.True(matchAny(res, y)) // matches
			}
			for _, n := range tc.no {
				is.True(!matchAny(res, n)) // does not match
			}
		})
	}
}

// A connector name that is not one path segment is refused before Prepare
// opens a connection: Stop and Delete put it in a request path.
func TestPrepare_RefusesUnsafeConnectorNames(t *testing.T) {
	for _, name := range []string{"", "..", ".", "a/b", "../x", `a\b`, "a..b", "a\nb", "a\x00b", "a\x1bb"} {
		_, err := Prepare(context.Background(), Params{Pipeline: "p", Connector: name, PGURL: "postgres://127.0.0.1:1/x", JournalDir: t.TempDir()})
		is.New(t).Equal(reason(err), "migrate.kafka_connect.connector_name_invalid")
	}
}

// Conduit's publication must list exactly the pipeline's tables, as
// relations: "rr7.x".y and rr7."x.y" are both rr7.x.y as text.
func TestComparePublicationTables(t *testing.T) {
	is := is.New(t)
	const pm = "postgres.import.publication_mismatch"
	a, b := Table{"public", "a"}, Table{"public", "b"}
	dotSchema, dotName := Table{"rr7.x", "y"}, Table{"rr7", "x.y"}
	is.NoErr(comparePublicationTables("p", []Table{b, a}, []Table{a, b}))
	is.NoErr(comparePublicationTables("p", []Table{dotSchema, dotName}, []Table{dotName, dotSchema}))
	is.Equal(reason(comparePublicationTables("p", []Table{a}, []Table{a, b})), pm)
	is.Equal(reason(comparePublicationTables("p", []Table{a, b}, []Table{a})), pm)
	is.Equal(reason(comparePublicationTables("p", nil, []Table{a})), pm)
	is.Equal(reason(comparePublicationTables("p", []Table{dotName}, []Table{dotSchema})), pm)
}

// quotedInMessage is t as display() shows it inside a message.
func quotedInMessage(t Table) string {
	q := strconv.Quote(t.Quoted())
	return q[1 : len(q)-1]
}

func TestCompareCaptured(t *testing.T) {
	tb := func(n ...string) []Table {
		var out []Table
		for _, x := range n {
			out = append(out, Table{"public", x})
		}
		return out
	}
	set := func(n ...string) map[Table]bool {
		m := map[Table]bool{}
		for _, x := range n {
			m[Table{"public", x}] = true
		}
		return m
	}
	is := is.New(t)
	is.NoErr(compareCaptured("p", set("a", "b"), tb("a", "b")))
	err := compareCaptured("p", set("a", "b"), tb("a")) // Debezium captures b, the computed set drops it
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(err.Error(), `\"public\".\"b\"`))
	err = compareCaptured("p", set("a"), tb("a", "b")) // computed b is not captured
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(err.Error(), `\"public\".\"b\"`))
	is.Equal(reason(compareCaptured("p", set(), tb("a"))), "postgres.import.tables_not_captured")
	is.Equal(reason(compareCaptured("p", set("a"), nil)), "postgres.import.tables_not_captured")

	// "rr7.x".y and rr7."x.y" are both rr7.x.y as text, and two tables.
	dotSchema, dotName := Table{"rr7.x", "y"}, Table{"rr7", "x.y"}
	is.NoErr(compareCaptured("p", map[Table]bool{dotSchema: true, dotName: true}, []Table{dotName, dotSchema}))
	err = compareCaptured("p", map[Table]bool{dotSchema: true}, []Table{dotName})
	is.Equal(reason(err), "postgres.import.tables_not_captured")
	is.True(strings.Contains(err.Error(), quotedInMessage(dotName)) && strings.Contains(err.Error(), quotedInMessage(dotSchema)))
	is.Equal(reason(compareCaptured("p", map[Table]bool{dotSchema: true}, []Table{dotSchema, dotName})), "postgres.import.tables_not_captured")
}

// Debezium uses an existing publication as it is outside filtered mode, so it
// captures (publication ∩ filter): a computed table outside the publication is
// refused in all_tables, disabled and no_tables modes (round 6: a FOR TABLE a
// publication with an a,b include list wrote only a's topic on Debezium
// 3.2.4.Final). Publication tables outside the filter do not matter there; in
// filtered mode the publication must equal the computed set.
func TestDecideCaptured(t *testing.T) {
	tb := func(n ...string) []Table {
		var out []Table
		for _, x := range n {
			out = append(out, Table{"public", x})
		}
		return out
	}
	set := func(n ...string) map[Table]bool {
		m := map[Table]bool{}
		for _, x := range n {
			m[Table{"public", x}] = true
		}
		return m
	}
	const nc = "postgres.import.tables_not_captured"
	for _, mode := range []string{PublicationModeAllTables, PublicationModeDisabled, PublicationModeNoTables} {
		t.Run(mode, func(t *testing.T) {
			is := is.New(t)
			err := decideCaptured("p", mode, false, set("a"), tb("a", "b"))
			is.Equal(reason(err), nc)
			is.True(strings.Contains(err.Error(), `\"public\".\"b\"`))
			is.True(!strings.Contains(err.Error(), `\"public\".\"a\"`))
			is.Equal(reason(decideCaptured("p", mode, false, set(), tb("a"))), nc)
			is.NoErr(decideCaptured("p", mode, false, set("a", "b"), tb("a", "b")))
			is.NoErr(decideCaptured("p", mode, false, set("a", "b", "c"), tb("a", "b"))) // c is filtered out by Debezium
			is.NoErr(decideCaptured("p", mode, true, nil, tb("a", "b")))                 // FOR ALL TABLES

			// Round 7: a FOR TABLE "rr7.x".y publication with the include
			// list rr7\.x\.y captured only "rr7.x".y on Debezium 3.2.4.Final,
			// though rr7."x.y" has the same text and matches the filter.
			dotSchema, dotName := Table{"rr7.x", "y"}, Table{"rr7", "x.y"}
			err = decideCaptured("p", mode, false, map[Table]bool{dotSchema: true}, []Table{dotSchema, dotName})
			is.Equal(reason(err), nc)
			is.True(strings.Contains(err.Error(), quotedInMessage(dotName)))
			is.NoErr(decideCaptured("p", mode, false, map[Table]bool{dotSchema: true}, []Table{dotSchema}))
			is.NoErr(decideCaptured("p", mode, false, map[Table]bool{dotSchema: true, dotName: true}, []Table{dotSchema, dotName}))
		})
	}
	t.Run(PublicationModeFiltered, func(t *testing.T) {
		is := is.New(t)
		is.NoErr(decideCaptured("p", PublicationModeFiltered, false, set("a", "b"), tb("a", "b")))
		is.Equal(reason(decideCaptured("p", PublicationModeFiltered, false, set("a"), tb("a", "b"))), nc)
		is.Equal(reason(decideCaptured("p", PublicationModeFiltered, false, set("a", "b", "c"), tb("a", "b"))), nc)
		is.Equal(reason(decideCaptured("p", PublicationModeFiltered, true, nil, tb("a", "b"))), nc)
		dotSchema, dotName := Table{"rr7.x", "y"}, Table{"rr7", "x.y"}
		is.Equal(reason(decideCaptured("p", PublicationModeFiltered, false, map[Table]bool{dotSchema: true}, []Table{dotSchema, dotName})), nc)
		is.Equal(reason(decideCaptured("p", PublicationModeFiltered, false, map[Table]bool{dotName: true}, []Table{dotSchema})), nc)
	})
}

// RelationalTableFilters reads database.include.list and
// database.exclude.list, which the model does not, so a set one is refused.
func TestNewTableSelection_RefusesDatabaseLists(t *testing.T) {
	is := is.New(t)
	for _, f := range []TableFilter{{DatabaseInclude: "inventory"}, {DatabaseExclude: "other"}, {DatabaseInclude: ",", TableInclude: "public\\.a"}} {
		_, err := newTableSelection(f)
		is.Equal(reason(err), "postgres.import.tables_not_captured")
	}
	_, err := newTableSelection(TableFilter{DatabaseInclude: " \t", TableInclude: "public\\.a"}) // trims to unset
	is.NoErr(err)
}

// Invariant 6: a Debezium publication that restricts a captured table's columns
// or rows is refused, naming the table and what it restricts; a restriction on
// a table the pipeline does not capture, and an unrestricted publication, pass.
func TestDecidePublicationRestrictions(t *testing.T) {
	orders, pii := Table{"public", "orders"}, Table{"public", "pii"}
	tests := []struct {
		name     string
		have     []pubRestriction
		computed []Table
		want     string // a substring of the error, empty for none
	}{
		{"none", nil, []Table{orders}, ""},
		{"unrestricted", []pubRestriction{{Table: orders}}, []Table{orders}, ""},
		{"column list", []pubRestriction{{Table: pii, Missing: []string{"ssn", "dob"}}}, []Table{pii}, "pii has a column list that leaves out ssn, dob"},
		{"row filter", []pubRestriction{{Table: pii, RowFilter: "(region = 'eu'::text)"}}, []Table{pii}, "a row filter (region = 'eu'::text)"},
		{"both", []pubRestriction{{Table: pii, Missing: []string{"ssn"}, RowFilter: "(x)"}}, []Table{pii}, "a column list that leaves out ssn and a row filter (x)"},
		{"not captured", []pubRestriction{{Table: pii, Missing: []string{"ssn"}}}, []Table{orders}, ""},
		{"two tables", []pubRestriction{{Table: orders}, {Table: pii, Missing: []string{"ssn"}}}, []Table{orders, pii}, "ssn"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := decidePublicationRestrictions("dbz_publication", tt.have, tt.computed)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want a refusal containing %q, got %v", tt.want, err)
			}
			if reason(err) != "migrate.kafka_connect.debezium_publication_restricted" {
				t.Fatalf("code %s", reason(err))
			}
		})
	}
}
