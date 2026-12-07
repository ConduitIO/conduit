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

package emit

import (
	"fmt"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Literals of the connection strings the tests record; constants, so goconst,
// which counts test files too, does not see them repeated.
const (
	testPGURLSetting = "url"
	testPGDBName     = "dbname"
	testSSLRequire   = "require"
)

// connBuilder is one connection-string builder that calls the fail-closed
// checks, driven directly with recorded parts so the kinds that refuse a '$'
// or a line break earlier are not in the way: the builder's own check is the
// one under test.
type connBuilder struct {
	name, side, setting, rule string
	plugin                    string // the plugin on side
	// encodes is set for a builder whose library percent-encodes a line
	// break in the part (net/url, go-sql-driver's FormatDSN for the
	// database name): its string has no raw line break to refuse.
	encodes bool
	// run records the parts, with bad in one literal part, and runs the
	// builder.
	run func(p *Plan, bad string) ([]kcmigrate.Note, error)
}

// connBuilders are the builders whose literal path a '$' or a line break can
// reach. The JDBC sink is not here: writeSinkConnection rechecks every
// literal part with RefuseSinkConnectionPart, which refuses a '$' and every
// control character, and fails before its own refuseUnwritablePart call
// (TestSinkConnection_RefusedPartNeverWritten).
var connBuilders = []connBuilder{
	{
		name: "debezium postgres url", side: SideSource, setting: testPGURLSetting, rule: FinishPGURL, plugin: "builtin:postgres",
		run: func(p *Plan, bad string) ([]kcmigrate.Note, error) {
			p.pgURL = map[string]string{partHost: "db.internal.example", partPort: "5432", partUser: "dbz", testPGDBName: "sh" + bad + "op", sinkSSLModeParam: testSSLRequire}
			return pgURL(p, rules.Action{})
		},
	},
	{
		name: "jdbc source postgres url", side: SideSource, setting: jdbcURLSetting(DialectPostgreSQL), rule: FinishJDBCSource, plugin: "builtin:postgres", encodes: true,
		run: func(p *Plan, bad string) ([]kcmigrate.Note, error) {
			st := p.jdbcState()
			st.user = credential{value: "conduit", set: true}
			conn := &jdbcConn{dialect: DialectPostgreSQL, host: "db" + bad, port: "5432", db: "shop", sslmode: testSSLRequire}
			return p.writeJDBCSourceConnection(DialectPostgreSQL, st, conn)
		},
	},
	{
		name: "jdbc source mysql dsn", side: SideSource, setting: jdbcURLSetting(DialectMySQL), rule: FinishJDBCSource, plugin: "standalone:mysql", encodes: true,
		run: func(p *Plan, bad string) ([]kcmigrate.Note, error) {
			st := p.jdbcState()
			st.user = credential{value: "conduit", set: true}
			conn := &jdbcConn{dialect: DialectMySQL, host: "db.internal.example", port: "3306", db: "sh" + bad + "op", tls: tlsOff}
			return p.writeJDBCSourceConnection(DialectMySQL, st, conn)
		},
	},
	{
		name: "debezium mysql dsn", side: SideSource, setting: settingDSN, rule: FinishMySQL, plugin: "standalone:mysql",
		run: func(p *Plan, bad string) ([]kcmigrate.Note, error) {
			st := p.mysqlState()
			st.parts = map[string]string{partHost: "db" + bad, partPort: "3306", partUser: "dbz", partTLS: tlsOff}
			return p.writeDSN("shop")
		},
	},
}

func connBuilderPlan(t *testing.T, sourcePlugin string) *Plan {
	t.Helper()
	p, err := NewPlan("c", rules.ScopeSource, []rules.Emit{
		{Plugin: sourcePlugin, Role: SideSource},
		{Plugin: "builtin:kafka", Role: SideDestination},
	}, NewEnvNames())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// checkRefused fails t unless notes hold a blocking kc.key_unsupported note
// with rule and nothing was written to the setting.
func checkRefused(t *testing.T, p *Plan, b connBuilder, notes []kcmigrate.Note, err error, rule, bad string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, n := range notes {
		found = found || (n.Rule == rule && n.Blocking && n.Code == kcmigrate.CodeKeyUnsupported.Reason())
	}
	if !found {
		t.Errorf("no blocking %s note for a part with %q: %+v", rule, bad, notes)
	}
	if v, ok := p.Setting(b.side, b.setting); ok {
		t.Errorf("the %s %s was written with a part holding %q: %q", b.side, b.setting, bad, v)
	}
}

// Invariant 6: Conduit expands ${NAME} and $NAME in a setting at pipeline
// start and reads "$$" as a literal '$'. A '$' in a literal part (a Debezium
// Postgres database.dbname sh${HOME}op) is written escaped, so Conduit reads
// the part back as the Kafka Connect value and never as an environment
// variable's value. Each builder writes the string, and LiteralText reads it
// back as literal text with the '$' in it; with a part written unescaped (a
// builder that sets its string without Literal) this fails.
func TestConnectionBuilders_LiteralDollarInPartIsEscaped(t *testing.T) {
	for _, b := range connBuilders {
		for _, bad := range []string{"${HOME}", "$HOME"} {
			t.Run(b.name+"/"+bad, func(t *testing.T) {
				p := connBuilderPlan(t, b.plugin)
				notes, err := b.run(p, bad)
				if err != nil {
					t.Fatal(err)
				}
				for _, n := range notes {
					if n.Rule == b.rule+"/variable-in-part" {
						t.Errorf("a literal '$' is refused as a variable: %+v", n)
					}
				}
				v, ok := p.Setting(b.side, b.setting)
				if !ok {
					t.Fatalf("the %s %s was not written: %+v", b.side, b.setting, notes)
				}
				text, literal := LiteralText(v)
				if !literal || !strings.Contains(text, "$") {
					t.Errorf("the %s %s %q does not read back as literal text with the '$' (got %q, literal %v)", b.side, b.setting, v, text, literal)
				}
			})
		}
	}
}

// lineBreaks are the runes some env-file or shell reader ends a line at
// (IsLineBreak): \n for every reader, \r for dotenv parsers, and the rest for
// Python's str.splitlines.
var lineBreaks = []rune{'\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029'}

// A literal part with a line break is refused by every builder whose output
// keeps it raw. The JDBC source's url and dsn percent-encode it, so those
// builders write a string with no raw line break instead.
func TestConnectionBuilders_RefuseLineBreakInPart(t *testing.T) {
	for _, b := range connBuilders {
		for _, r := range lineBreaks {
			bad := string(r) + "FOO=`id`"
			t.Run(fmt.Sprintf("%s/%U", b.name, r), func(t *testing.T) {
				p := connBuilderPlan(t, b.plugin)
				notes, err := b.run(p, bad)
				if b.encodes {
					if err != nil {
						t.Fatal(err)
					}
					v, ok := p.Setting(b.side, b.setting)
					if !ok || strings.IndexFunc(v, IsLineBreak) >= 0 {
						t.Errorf("%s %q (written: %v) is not the encoded string", b.setting, v, ok)
					}
					return
				}
				checkRefused(t, p, b, notes, err, b.rule+"/line-break-in-part", bad)
			})
		}
	}
}

// When a part is a variable, the whole setting is one variable and its shape,
// with the literal parts, goes into secrets.env.template and the note's Fix.
// A literal part with a line break is refused there too, nothing is written,
// and the variable part's entry still points at the setting's variable.
func TestConnectionVariable_RefuseLineBreakInShape(t *testing.T) {
	for _, r := range lineBreaks {
		t.Run(fmt.Sprintf("%U", r), func(t *testing.T) {
			p := connBuilderPlan(t, "builtin:postgres")
			p.pgURL = map[string]string{partHost: "db.internal.example", partPort: "5432", partUser: "dbz", testPGDBName: "shop" + string(r) + "host=attacker.example"}
			p.pgURLVar = map[string]connPart{partPassword: {key: "database.password", env: "KC_C_DATABASE_PASSWORD"}}
			notes, err := pgURL(p, rules.Action{})
			b := connBuilders[0]
			checkRefused(t, p, b, notes, err, FinishPGURL+"/line-break-in-part", string(r))
			for _, n := range notes {
				if strings.IndexFunc(n.Reason+n.Fix, IsLineBreak) >= 0 {
					t.Errorf("note %s carries a line break: %+v", n.Rule, n)
				}
			}
			entries := []kcmigrate.Entry{{Key: "database.password", Target: &kcmigrate.EntryTarget{Env: "KC_C_DATABASE_PASSWORD"}}}
			RetargetConnectionVariables(p, entries)
			if got, want := entries[0].Target.Env, "KC_C_SOURCE_URL"; got != want {
				t.Errorf("the password entry points at %s, want the url's variable %s", got, want)
			}
		})
	}
}

// The JDBC sink checks every literal part again where it builds the string,
// before its refuseUnwritablePart call: a '$' or a line break in one is an
// error, and nothing is written.
func TestSinkConnection_RefusedPartNeverWritten(t *testing.T) {
	for _, bad := range []string{"${HOME}", "$HOME", "\nFOO=1", "\u2028FOO=1"} {
		t.Run(bad, func(t *testing.T) {
			p, err := NewPlan("c", rules.ScopeSink, []rules.Emit{
				{Plugin: "builtin:kafka", Role: SideSource},
				{Plugin: "builtin:postgres", Role: SideDestination},
			}, NewEnvNames())
			if err != nil {
				t.Fatal(err)
			}
			st := p.sinkConnState()
			st.parts[partHost] = sinkPart{value: "db" + bad, key: "connection.url"}
			st.parts[partPort] = sinkPart{value: "5432", key: "connection.url"}
			st.parts[sinkPartDatabase] = sinkPart{value: "shop", key: "connection.url"}
			st.parts[partUser] = sinkPart{value: "app", key: "connection.user"}
			if _, err := p.writeSinkConnection(sinkDialectPostgres); err == nil {
				t.Error("a host with a '$' or a line break did not fail the sink's connection")
			}
			if v, ok := p.Setting(SideDestination, sinkSettingURL); ok {
				t.Errorf("url written: %q", v)
			}
		})
	}
}

// refuseVariableInPart and refuseLineBreakInPart themselves, with every
// builder's arguments, including the JDBC sink's. A literal '$' is written as
// "$$" and is not refused; a reference in the composed string, whether built
// with Ref or taken from file text, is.
func TestRefuseUnwritablePart(t *testing.T) {
	sides := []struct{ side, setting, rule string }{
		{SideSource, testPGURLSetting, FinishPGURL},
		{SideSource, jdbcURLSetting(DialectPostgreSQL), FinishJDBCSource},
		{SideSource, settingDSN, FinishMySQL},
		{SideDestination, sinkSettingURL, FinishJDBCSink},
	}
	for _, s := range sides {
		p := connBuilderPlan(t, "builtin:postgres")
		for _, ok := range []Value{Literal("host=db dbname=shop"), Literal("host=db dbname=sh${HOME}op"), Literal("host=db dbname=sh$HOME$op$")} {
			if n := p.refuseUnwritablePart(s.side, s.setting, s.rule, ok); n != nil {
				t.Errorf("%s: the literal %q is refused: %+v", s.rule, ok, n)
			}
		}
		for bad, rule := range map[Value]string{
			Concat(Literal("host=db dbname=sh"), Ref("HOME"), Literal("op")): "/variable-in-part",
			{text: "host=db dbname=sh$HOME"}:                                 "/variable-in-part",
			{text: "host=db dbname=sh$$$HOME"}:                               "/variable-in-part",
			Literal("host=db dbname=sh\n$op"):                                "/line-break-in-part",
			Literal("host=db dbname=sh\u2029op"):                             "/line-break-in-part",
			Concat(Literal("host=db dbname=sh\n"), Ref("HOME")):              "/line-break-in-part",
		} {
			n := p.refuseUnwritablePart(s.side, s.setting, s.rule, bad)
			if len(n) != 1 || !n[0].Blocking || n[0].Rule != s.rule+rule {
				t.Errorf("%s: %q is not refused with %s: %+v", s.rule, bad, rule, n)
			}
		}
	}
}

func TestCodeSpan(t *testing.T) {
	for in, want := range map[string]string{
		"host=db":     "`host=db`",
		"a`b":         "`` a`b ``",
		"a``b`":       "``` a``b` ```",
		"`id`; x=``y": "``` `id`; x=``y ```",
	} {
		if got := CodeSpan(in); got != want {
			t.Errorf("CodeSpan(%q) = %q, want %q", in, got, want)
		}
	}
}
