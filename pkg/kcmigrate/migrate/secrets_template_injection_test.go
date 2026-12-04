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
	"bufio"
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/goccy/go-json"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// templateLine is the only shape a line of secrets.env.template may have:
// blank, a comment, or NAME=.
var templateLine = regexp.MustCompile(`^(#.*|[A-Z_][A-Z0-9_]*=|)$`)

// connectorJSON builds a Kafka Connect REST-shape connector.json with
// encoding/json, so a hostile value reaches the migration exactly as the JSON
// parser decodes it (a real newline, not a backslash-n).
func connectorJSON(t *testing.T, name string, config map[string]string) kcmigrate.Input {
	t.Helper()
	b, err := json.Marshal(map[string]any{"name": name, "config": config})
	if err != nil {
		t.Fatal(err)
	}
	return kcmigrate.Input{Name: "connector.json", Content: b}
}

func jdbcConfig(over map[string]string) map[string]string {
	c := map[string]string{
		"connector.class":     jdbcClass,
		"connection.url":      "jdbc:postgresql://pg.internal.example:5432/shop",
		"connection.user":     "conduit",
		"connection.password": "PLACEHOLDER_SECRET_PW",
		"mode":                "bulk",
		"topic.prefix":        "shop-",
		"key.converter":       "org.apache.kafka.connect.json.JsonConverter",
		"value.converter":     "org.apache.kafka.connect.json.JsonConverter",
	}
	for k, v := range over {
		c[k] = v
	}
	return c
}

// Invariant 6 / fail closed: a value that reaches secrets.env.template either
// stays inside a comment line or the run fails with a coded error. It never
// adds a line of its own to the file `source`d or loaded as an env file.
func TestRun_SecretsTemplateInjection(t *testing.T) {
	const injected = "INJECTED_BY_INPUT=attacker"
	tests := []struct {
		name    string
		cname   string
		config  map[string]string
		refused bool // the name cannot be represented: a coded error, no files
	}{
		{"connector name with newline", "my\n" + injected, jdbcConfig(nil), true},
		{"connector name with carriage return", "my\r" + injected, jdbcConfig(nil), true},
		{"connector name with unicode line separator", "my\u2028" + injected, jdbcConfig(nil), true},
		{"connector name with template syntax", "my-${env:HOME}-{{.X}}-'\"", jdbcConfig(nil), false},
		{"reference with newline", "my", jdbcConfig(map[string]string{
			"connection.password": "${file:/etc/kc/db.properties\n" + injected + ":password}",
		}), false},
		{"reference with carriage return", "my", jdbcConfig(map[string]string{
			"connection.password": "${file:/etc/kc/db.properties\r" + injected + ":password}",
		}), false},
	}
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Run(context.Background(), e, withValidator(Request{
				ConduitVersion: "v", RequiredSettings: BuiltinRequired,
				Inputs: []kcmigrate.Input{connectorJSON(t, tt.cname, tt.config)},
			}))
			if tt.refused {
				if ce, ok := conduiterr.Get(err); !ok || ce.Code != CodeConnectorNameInvalid {
					t.Fatalf("want %s, got %v", CodeConnectorNameInvalid, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tmpl := file(res, SecretsTemplateFile)
			sc := bufio.NewScanner(strings.NewReader(tmpl))
			for sc.Scan() {
				if !templateLine.MatchString(sc.Text()) {
					t.Errorf("secrets.env.template has a line that is neither a comment nor NAME=: %q\n%s", sc.Text(), tmpl)
				}
			}
			// The password is a part of the url, so the template lists the
			// url's variable, whose shape names the key (connvar.go).
			if !strings.Contains(tmpl, ": url (") || !strings.Contains(tmpl, "{connection.password}") {
				t.Errorf("the comment for the key is missing:\n%s", tmpl)
			}
			// \r and   are not line breaks to bufio, but shells and
			// dotenv parsers differ; none may appear raw.
			if strings.ContainsAny(tmpl, "\r  \v\f") {
				t.Errorf("secrets.env.template holds a raw line-break character:\n%q", tmpl)
			}
		})
	}
}
