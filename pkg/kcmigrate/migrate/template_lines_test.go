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

package migrate

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/goccy/go-json"
)

// A '$' in a literal part of the Debezium Postgres url is written as "$$":
// Conduit expands ${NAME} and $NAME at pipeline start, so the database name
// sh${HOME}op or the host db$HOME would otherwise become the environment's
// value. The url resolves, with HOME set, to the string with the Kafka
// Connect value in it, and no variable-in-part note is raised for a literal.
// With the part written unescaped the url resolves to /home/conduit.
func TestPGURL_LiteralDollarInPartIsEscaped(t *testing.T) {
	t.Setenv("HOME", "/home/conduit")
	allow, err := env.NewAllowlist([]string{"HOME"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ key, value, want string }{
		{"database.dbname", "sh${HOME}op", "dbname=sh${HOME}op"},
		{"database.hostname", "db$HOME", "host=db$HOME"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			rc, settings := connRun(t, dbzPGConfig(map[string]string{tc.key: tc.value}))
			for _, n := range rc.Notes {
				if n.Rule == emit.FinishPGURL+"/variable-in-part" {
					t.Errorf("a literal '$' is refused as a variable: %+v", n)
				}
			}
			written := settings[config.TypeSource]["url"]
			resolved, err := env.ResolveEnv(allow, written)
			if err != nil {
				t.Fatalf("Conduit cannot resolve the url %q: %v", written, err)
			}
			if !strings.Contains(resolved, tc.want) || strings.Contains(resolved, "/home/conduit") {
				t.Errorf("url %q resolves to %q, want it to hold %q", written, resolved, tc.want)
			}
		})
	}
}

// lineBreaks are the runes some env-file or shell reader ends a line at
// (emit.IsLineBreak).
var lineBreaks = []rune{'\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029'}

// templateLineShape is a line secrets.env.template may hold: a comment, a
// blank line, or an empty assignment.
var templateLineShape = regexp.MustCompile(`^(#.*|[A-Za-z_][A-Za-z0-9_]*=)?$`)

// checkTemplateLines fails t unless every line of tmpl, split at every rune
// any reader ends a line at, is a comment, blank, or NAME=.
func checkTemplateLines(t *testing.T, tmpl string) {
	t.Helper()
	if tmpl == "" {
		t.Fatal("no secrets.env.template written")
	}
	// FieldsFunc drops the blank lines, which are allowed.
	for i, line := range strings.FieldsFunc(tmpl, emit.IsLineBreak) {
		if !templateLineShape.MatchString(line) {
			t.Errorf("line %d of secrets.env.template is not a comment, blank or NAME=: %q", i+1, line)
		}
	}
}

func runConnector(t *testing.T, name string, cfg map[string]string) Result {
	t.Helper()
	res, err := runConnectorErr(t, name, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func runConnectorErr(t *testing.T, name string, cfg map[string]string) (Result, error) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"name": name, "config": cfg})
	if err != nil {
		t.Fatal(err)
	}
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{{Name: "connector.json", Content: b}},
	}))
	return res, err
}

// Text from the input reaches secrets.env.template comments: a connection
// string's literal parts (through its shape), a config-provider reference,
// and the connector name. A line break in any of them used to end the
// comment, so the rest became a line an env file sets or a shell runs
// (FOO=`id`). Each terminator, in each place, leaves every line a comment,
// blank or NAME=, and REPORT.md gains no line from the input either. A
// connector name with a terminator is refused before anything is written
// (checkName, migrate.connector_name_invalid); commentText is the second
// layer for it (TestCommentText).
func TestSecretsTemplate_InputCannotEndAComment(t *testing.T) {
	for _, r := range lineBreaks {
		lb := string(r)
		for _, tc := range []struct {
			name, connector string
			cfg             map[string]string
		}{
			{"dbname literal part", "cs", dbzPGConfig(map[string]string{"database.dbname": "shop" + lb + "FOO=`id`", "database.password": "PLACEHOLDER_SECRET_PW"})},
			{"user literal part", "cs", dbzPGConfig(map[string]string{"database.user": "app" + lb + "FOO=`id`", "database.password": "${env:DB_PASSWORD}"})},
			{"config-provider reference", "cs", dbzPGConfig(map[string]string{"database.password": "${file:/etc/kc" + lb + "FOO=`id`:password}"})},
			{"connector name", "cs" + lb + "FOO=`id`", dbzPGConfig(map[string]string{"database.password": "PLACEHOLDER_SECRET_PW"})},
		} {
			t.Run(fmt.Sprintf("%s/%U", tc.name, r), func(t *testing.T) {
				res, err := runConnectorErr(t, tc.connector, tc.cfg)
				if tc.connector != "cs" {
					if ce, ok := conduiterr.Get(err); !ok || ce.Code != CodeConnectorNameInvalid {
						t.Fatalf("want %s for a name with %U, got %v", CodeConnectorNameInvalid, r, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				checkTemplateLines(t, file(res, SecretsTemplateFile))
				md := file(res, ReportMarkdownFile)
				if i := strings.IndexFunc(md, func(r rune) bool { return r != '\n' && emit.IsLineBreak(r) }); i >= 0 {
					t.Errorf("REPORT.md holds a line break other than \\n at byte %d", i)
				}
				for _, line := range strings.Split(md, "\n") {
					if strings.HasPrefix(line, "FOO=") {
						t.Errorf("REPORT.md has a line from the input: %q", line)
					}
				}
			})
		}
	}
}

// commentText escapes each terminator, tab and a byte that is not UTF-8, and
// leaves other text (U+FFFD itself included) as it is.
func TestCommentText(t *testing.T) {
	for _, r := range lineBreaks {
		got := commentText("a" + string(r) + "FOO=1")
		if strings.IndexFunc(got, emit.IsLineBreak) >= 0 || !strings.HasPrefix(got, `a\`) {
			t.Errorf("%U: commentText = %q", r, got)
		}
	}
	for in, want := range map[string]string{
		"host=db.internal.example": "host=db.internal.example",
		"a\tb":                     `a\tb`,
		"a\nb\r\nc":                `a\nb\r\nc`,
		"a\u2028b":                 `a\u2028b`,
		"a\xffb":                   `a\xffb`,
		"a\uFFFDb":                 "a\uFFFDb",
	} {
		if got := commentText(in); got != want {
			t.Errorf("commentText(%q) = %q, want %q", in, got, want)
		}
	}
}
