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
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/matryer/is"
	"pgregory.net/rapid"
)

// This file holds a Go model of the table filter of Debezium's Postgres
// connector, written from its source at tag v3.2.4.Final
// (https://github.com/debezium/debezium/tree/v3.2.4.Final), and checks
// selectTables against it. The model is deliberately a transcription, not a
// reuse of the code under test:
//
//   - debezium-core/.../relational/RelationalTableFilters.java: the capture
//     filter is Selectors.tableSelector() with the schema and table lists,
//     AND SystemTablesPredicate while table.ignore.builtin is true.
//   - debezium-core/.../relational/Selectors.java: isEmpty(v) is
//     `v == null || v.trim().isEmpty()`; an empty list is null; build() uses
//     the include predicate when it is not null, otherwise the exclude
//     predicate, otherwise passes everything, for the schema and the table
//     ("schema.table", PostgresConnectorConfig's TableIdToStringMapper)
//     filter alike.
//   - debezium-core/.../function/Predicates.java: includes(list) is "some
//     pattern of Strings.setOfRegex(list, CASE_INSENSITIVE) matches() the
//     whole string"; excludes is its negation.
//   - debezium-core/.../util/Strings.java: RegExSplitter.tokenize skips the
//     character after a backslash, splits at every other comma and throws on a
//     trailing backslash; split() drops zero-length tokens and keeps
//     `token.trim().replace("\\,", ",")`.
//   - debezium-connector-postgres/.../PostgresConnectorConfig.java,
//     SystemTablesPredicate: schema.toLowerCase() not in (pg_catalog,
//     information_schema), table.toLowerCase() != spatial_ref_sys, and the
//     schema does not start with pg_temp.
//   - Java's Pattern.CASE_INSENSITIVE without UNICODE_CASE folds US-ASCII
//     only, and '.' excludes the line terminators \n \r U+0085 U+2028 U+2029.
//
// The patterns the property draws use only syntax whose Java meaning the model
// can state exactly (literals, '.', '*', '|', and the escapes \\ \. \,), so the
// model's regex is Java's.

// dbzFilter is the model's verdict for one config: valid is false when
// Debezium refuses the configuration (or this model does not cover it).
type dbzFilter struct {
	valid                   bool
	schemaFilter, tblFilter func(string) bool
	ignoreBuiltin           bool
}

func dbzJavaTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return r <= 0x20 })
}

// dbzSplit is Strings.RegExSplitter.split.
func dbzSplit(s string) ([]string, bool) {
	rs := []rune(s)
	var tokens []string
	start := 0
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\\':
			if i+1 >= len(rs) {
				return nil, false // ParsingException: unterminated escape sequence
			}
			i++
		case ',':
			tokens = append(tokens, string(rs[start:i]))
			start = i + 1
		}
	}
	tokens = append(tokens, string(rs[start:]))
	var out []string
	for _, tok := range tokens {
		if len(tok) == 0 {
			continue
		}
		out = append(out, strings.ReplaceAll(dbzJavaTrim(tok), `\,`, ","))
	}
	return out, true
}

// dbzPattern compiles one entry the way Java reads it, for the syntax the
// property draws: an unescaped ASCII letter is lowered (matching is then done
// on an ASCII-lowered name), '.' is Java's dot, everything else is kept.
func dbzPattern(p string) (*regexp.Regexp, bool) {
	var b strings.Builder
	rs := []rune(p)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '\\':
			if i+1 >= len(rs) {
				return nil, false
			}
			b.WriteRune(r)
			b.WriteRune(rs[i+1])
			i++
		case r == '.':
			b.WriteString(`[^\n\r\x{85}\x{2028}\x{2029}]`)
		case 'A' <= r && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		default:
			b.WriteRune(r)
		}
	}
	re, err := regexp.Compile(`^(?:` + b.String() + `)$`)
	return re, err == nil
}

// dbzIncludes is Predicates.includes(list); nil when the list is unset.
func dbzIncludes(list string) (func(string) bool, bool) {
	if dbzJavaTrim(list) == "" { // Selectors.isEmpty
		return nil, true
	}
	parts, ok := dbzSplit(list)
	if !ok {
		return nil, false
	}
	var res []*regexp.Regexp
	for _, p := range parts {
		re, ok := dbzPattern(p)
		if !ok {
			return nil, false
		}
		res = append(res, re)
	}
	return func(name string) bool {
		name = asciiLowerModel(name)
		for _, re := range res {
			if re.MatchString(name) {
				return true
			}
		}
		return false
	}, true
}

func asciiLowerModel(s string) string {
	var b strings.Builder
	for _, r := range s {
		if 'A' <= r && r <= 'Z' {
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// pick is Selectors.TableSelectionPredicateBuilder.build's choice: the include
// predicate when set, otherwise the negated exclude predicate.
func pick(include, exclude string) (func(string) bool, bool) {
	in, ok := dbzIncludes(include)
	if !ok {
		return nil, false
	}
	if in != nil {
		return in, true
	}
	ex, ok := dbzIncludes(exclude)
	if !ok || ex == nil {
		return nil, ok
	}
	return func(s string) bool { return !ex(s) }, true
}

func newDbzFilter(f TableFilter) dbzFilter {
	// Debezium refuses an include and an exclude list of the same kind
	// (RelationalDatabaseConnectorConfig.validateTableExcludeList and
	// validateSchemaExcludeList).
	if (dbzJavaTrim(f.SchemaInclude) != "" && dbzJavaTrim(f.SchemaExclude) != "") ||
		(dbzJavaTrim(f.TableInclude) != "" && dbzJavaTrim(f.TableExclude) != "") {
		return dbzFilter{}
	}
	// table.ignore.builtin: default true; false is a reading this model does
	// not cover (it puts the system tables back), so it counts as not valid.
	if b := dbzJavaTrim(f.IgnoreBuiltin); b != "" && !strings.EqualFold(b, "true") {
		return dbzFilter{}
	}
	sf, ok := pick(f.SchemaInclude, f.SchemaExclude)
	if !ok {
		return dbzFilter{}
	}
	tf, ok := pick(f.TableInclude, f.TableExclude)
	if !ok {
		return dbzFilter{}
	}
	return dbzFilter{valid: true, schemaFilter: sf, tblFilter: tf, ignoreBuiltin: true}
}

// SystemTablesPredicate's SYSTEM_SCHEMAS and SYSTEM_TABLES.
var (
	dbzSystemSchemas = strings.Fields("pg_catalog information_schema")
	dbzSystemTables  = strings.Fields("spatial_ref_sys")
)

func (d dbzFilter) captures(t Table) bool {
	if d.ignoreBuiltin {
		s := strings.ToLower(t.Schema) // Java toLowerCase; see the catalog below
		if slices.Contains(dbzSystemSchemas, s) || slices.Contains(dbzSystemTables, strings.ToLower(t.Name)) || strings.HasPrefix(t.Schema, "pg_temp") {
			return false
		}
	}
	return (d.schemaFilter == nil || d.schemaFilter(t.Schema)) && (d.tblFilter == nil || d.tblFilter(t.String()))
}

// propertyCatalog is the catalog the property selects from. Go's ToLower and
// Java's toLowerCase agree on every name here (none holds U+0130), so the
// model's system-table check is Java's.
func propertyCatalog() []catalogTable {
	schemas := []string{"public", "Sc", "sc", "pg_temp_1", "PG_CATALOG", "Information_Schema", "a,b", "x y"}
	tables := []string{"a", "b", "A", "ab", "aB", "spatial_ref_sys", "SPATIAL_REF_SYS", "a,b", "a b", "a\x1f", "a\u00a0", `a\b`, "a.b", "a\nb", "a\u0085b", "k", "\u212a", "s", "\u017f"}
	var cat []catalogTable
	for _, s := range schemas {
		for _, n := range tables {
			cat = append(cat, catalogTable{Table: Table{Schema: s, Name: n}})
		}
	}
	return cat
}

// The tokens a list is built from: pattern pieces, the separators and
// escapes RegExSplitter reads, and the characters Java's trim and Go's
// TrimSpace disagree on.
var filterTokens = []string{
	"a", "b", "A", "B", "k", "K", "s", "S", "public", "PUBLIC", "sc", "pg_temp_1", "pg_catalog", "spatial_ref_SYS",
	".", "*", ".*", "|", "_", `\.`, `\\`, `\,`, ",", ",", ",", " ", "\t", "\x1f", "\u00a0", "\u3000", "\u0085", `\`,
}

func drawList(t *rapid.T, label string) string {
	if rapid.IntRange(0, 2).Draw(t, label+" set") == 0 {
		return ""
	}
	return strings.Join(rapid.SliceOfN(rapid.SampledFrom(filterTokens), 0, 7).Draw(t, label), "")
}

// selectTables selects what the model of Debezium 3.2.4.Final selects, or
// refuses. It never selects a different set with no error. Before the fix, a
// list that was set but held no pattern (",", "\t,") selected every table
// here and none in Debezium; the reviewer's 3,000-set differential run against
// Debezium's own PostgresConnectorConfig class found 27 such divergences.
func TestSelectTables_MatchesDebeziumModel_Property(t *testing.T) {
	cat := propertyCatalog()
	rapid.Check(t, func(t *rapid.T) {
		var f TableFilter
		switch rapid.IntRange(0, 3).Draw(t, "schema kind") {
		case 1:
			f.SchemaInclude = drawList(t, "schema.include.list")
		case 2:
			f.SchemaExclude = drawList(t, "schema.exclude.list")
		case 3:
			f.SchemaInclude, f.SchemaExclude = drawList(t, "schema.include.list"), drawList(t, "schema.exclude.list")
		}
		switch rapid.IntRange(0, 3).Draw(t, "table kind") {
		case 1:
			f.TableInclude = drawList(t, "table.include.list")
		case 2:
			f.TableExclude = drawList(t, "table.exclude.list")
		case 3:
			f.TableInclude, f.TableExclude = drawList(t, "table.include.list"), drawList(t, "table.exclude.list")
		}
		f.IgnoreBuiltin = rapid.SampledFrom([]string{"", "", "", "true", " TRUE\t", "False"}).Draw(t, "table.ignore.builtin")

		model := newDbzFilter(f)
		var want []Table
		if model.valid {
			for _, c := range cat {
				if model.captures(c.Table) {
					want = append(want, c.Table)
				}
			}
		}
		var got []Table
		ts, err := newTableSelection(f)
		if err == nil {
			got, err = selectTables(ts, cat)
		}
		switch {
		case !model.valid:
			// Debezium refuses this configuration (or the model does not
			// cover it): only a refusal is safe.
			if err == nil {
				t.Fatalf("%#v: Debezium refuses this config, selectTables selected %d tables", f, len(got))
			}
		case err == nil:
			if !slices.Equal(got, want) {
				t.Fatalf("%#v: selectTables selected %v, Debezium captures %v", f, got, want)
			}
		case reason(err) == "postgres.import.table_pattern_unsupported":
			// Refused rather than approximated: fail closed.
		case reason(err) == "postgres.import.tables_not_captured" && len(want) == 0:
			// Both select no table; the import refuses an empty set.
		default:
			t.Fatalf("%#v: selectTables refused (%v) where Debezium captures %v", f, err, want)
		}
	})
}

func catalog(names ...string) []catalogTable {
	var cat []catalogTable
	for _, n := range names {
		s, tbl, _ := strings.Cut(n, ".")
		partitioned := strings.HasSuffix(tbl, "*")
		cat = append(cat, catalogTable{Table: Table{Schema: s, Name: strings.TrimSuffix(tbl, "*")}, partitioned: partitioned})
	}
	return cat
}

// Debezium 3.2.4.Final's PostgresConnectorConfig filter excludes every table
// for table.include.list="," or "\t,": the list is set (it does not trim to
// empty) but RegExSplitter yields no pattern, so nothing is included. A list
// that trims to empty (" ", "\x1f") is unset and includes everything. Before
// the fix the set-but-empty list was read as unset, so the import published
// every table while Debezium captured none.
func TestSelectTables_ListSetWithoutPattern(t *testing.T) {
	cat := catalog("public.a", "public.b", "other.c")
	for _, list := range []string{",", "\t,", " , ", ",,\x1f"} {
		for _, f := range []TableFilter{{TableInclude: list}, {SchemaInclude: list}} {
			t.Run(fmt.Sprintf("%+v", f), func(t *testing.T) {
				is := is.New(t)
				ts, err := newTableSelection(f)
				is.NoErr(err)
				got, err := selectTables(ts, cat)
				is.Equal(reason(err), "postgres.import.tables_not_captured") // matches no table, as in Debezium
				is.Equal(len(got), 0)
			})
		}
		// An exclude list with no pattern excludes nothing.
		t.Run(fmt.Sprintf("exclude %q", list), func(t *testing.T) {
			is := is.New(t)
			for _, f := range []TableFilter{{TableExclude: list}, {SchemaExclude: list}} {
				ts, err := newTableSelection(f)
				is.NoErr(err)
				got, err := selectTables(ts, cat)
				is.NoErr(err)
				is.Equal(len(got), 3)
			}
		})
	}
	for _, list := range []string{"", " ", "\x1f", "\t \x05"} {
		t.Run(fmt.Sprintf("unset %q", list), func(t *testing.T) {
			is := is.New(t)
			ts, err := newTableSelection(TableFilter{TableInclude: list, SchemaInclude: list})
			is.NoErr(err)
			got, err := selectTables(ts, cat)
			is.NoErr(err)
			is.Equal(len(got), 3)
		})
	}
}

// On PG 16 with Debezium 3.2.4.Final, a pattern naming only a partitioned
// parent captured nothing from its partition, while the publication the import
// creates for the parent streams every partition, so Conduit would capture rows
// Debezium did not. Whether parent, partition or both are selected, the
// selection is refused with a coded error rather than guessed at.
func TestSelectTables_RefusesPartitions(t *testing.T) {
	// "*" marks a partitioned table or a partition.
	cat := catalog("public.orders*", "public.orders_1*", "public.orders_2*", "public.plain")
	for _, tc := range []struct {
		list    string
		refused bool
	}{
		{`public\.orders`, true},   // the parent only
		{`public\.orders.*`, true}, // parent and partitions
		{`public\.orders_1`, true}, // one partition
		{`public\.plain`, false},
		{`public\.p.*`, false},
	} {
		t.Run(tc.list, func(t *testing.T) {
			is := is.New(t)
			ts, err := newTableSelection(TableFilter{TableInclude: tc.list})
			is.NoErr(err)
			got, err := selectTables(ts, cat)
			if !tc.refused {
				is.NoErr(err)
				is.Equal(got, []Table{{Schema: "public", Name: "plain"}})
				return
			}
			is.Equal(reason(err), "postgres.import.partitioned_table_unsupported")
			is.True(strings.Contains(err.Error(), "public.orders"))
			is.True(conduitSuggestion(err) != "")
			is.Equal(len(got), 0)
		})
	}
	// With no list at all, a database holding a partitioned table is refused.
	is := is.New(t)
	ts, err := newTableSelection(TableFilter{})
	is.NoErr(err)
	_, err = selectTables(ts, cat)
	is.Equal(reason(err), "postgres.import.partitioned_table_unsupported")
}

// Debezium's SystemTablesPredicate (table.ignore.builtin, default true) never
// captures pg_catalog or information_schema in any case, a pg_temp* schema, or
// a table named spatial_ref_sys in any schema (PostGIS creates
// public.spatial_ref_sys). Before, with no include list, the import published
// public.spatial_ref_sys and PG_CATALOG.t while Debezium captured neither.
func TestSelectTables_SkipsDebeziumBuiltinTables(t *testing.T) {
	cat := catalog("public.spatial_ref_sys", "geo.SPATIAL_REF_SYS", "PG_CATALOG.t", "Information_Schema.t", "pg_temp_3.t",
		"pg_tempx.t", "PG_TEMP_3.t", "\u0130nformation_schema.t", "public.t")
	is := is.New(t)
	for _, b := range []string{"", "true", " TRUE\t"} {
		ts, err := newTableSelection(TableFilter{IgnoreBuiltin: b})
		is.NoErr(err)
		got, err := selectTables(ts, cat)
		is.NoErr(err)
		// pg_temp is a case-sensitive prefix; U+0130 does not lower to i in Java.
		is.Equal(got, []Table{{"PG_TEMP_3", "t"}, {"\u0130nformation_schema", "t"}, {"public", "t"}})
	}
	for _, b := range []string{"FALSE", "no", "1"} {
		_, err := newTableSelection(TableFilter{IgnoreBuiltin: b})
		is.Equal(reason(err), "postgres.import.tables_not_captured")
	}
}
