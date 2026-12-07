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
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	provyaml "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
	"github.com/goccy/go-json"
	"github.com/jackc/pgx/v5/pgconn"
)

func dbzPGConfig(over map[string]string) map[string]string {
	c := map[string]string{
		"connector.class":   "io.debezium.connector.postgresql.PostgresConnector",
		"database.hostname": "db.internal.example",
		"database.port":     "5432",
		"database.user":     "dbz",
		"database.dbname":   "shop",
		"database.sslmode":  "require",
		"key.converter":     "org.apache.kafka.connect.json.JsonConverter",
		"value.converter":   "org.apache.kafka.connect.json.JsonConverter",
	}
	for k, v := range over {
		c[k] = v
	}
	return c
}

// sourceURL migrates a Debezium Postgres connector.json and returns the url
// setting of the pipeline's source as Conduit's own pipeline parser reads it
// ("" when the run wrote none).
func sourceURL(t *testing.T, cfg map[string]string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"name": "pg", "config": cfg})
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
	if err != nil {
		t.Fatal(err)
	}
	return sourceURLFrom(t, res)
}

// sourceURLFrom reads the source url setting from a run's pipeline file.
func sourceURLFrom(t *testing.T, res Result) string {
	t.Helper()
	ps, err := provyaml.NewParser(log.Nop()).Parse(context.Background(), bytes.NewReader([]byte(file(res, "pipelines/pg.yaml"))))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		for _, c := range p.Connectors {
			if c.Type == config.TypeSource {
				return c.Settings["url"]
			}
		}
	}
	return ""
}

// Invariant 6 (never silently mangle): a DSN part is written so that the
// Postgres client reads back the value the connector had, or the run writes no
// url and says why. A value must never end its own part and start another
// (sslmode=disable, host=attacker.example), which is the injection libpq
// quoting exists to prevent. The check is made with the parser the Postgres
// connector uses (pgx), not with a model of it.
func TestPGURL_PartsCannotInjectParameters(t *testing.T) {
	// The reference: the same connector with plain values, sslmode=require.
	ref, err := pgconn.ParseConfig(sourceURL(t, dbzPGConfig(nil)))
	if err != nil {
		t.Fatal(err)
	}
	if ref.TLSConfig == nil || len(ref.Fallbacks) != 0 {
		t.Fatalf("reference url does not require TLS: %+v", ref)
	}
	tests := []struct {
		name string
		key  string
		val  string
	}{
		{"user with space", "database.user", "app sslmode=disable"},
		{"user with newline", "database.user", "app\nsslmode=disable"},
		{"user with carriage return", "database.user", "app\rsslmode=disable"},
		{"user with tab", "database.user", "app\tsslmode=disable"},
		{"user with vertical tab", "database.user", "app\vsslmode=disable"},
		{"user with form feed", "database.user", "app\fsslmode=disable"},
		{"user with quote", "database.user", "app' sslmode='disable"},
		{"user with backslash quote", "database.user", `app\' sslmode=disable `},
		{"user with equals", "database.user", "app=sslmode=disable"},
		{"dbname with space", "database.dbname", "shop host=attacker.example"},
		{"dbname with newline", "database.dbname", "shop\nhost=attacker.example"},
		{"dbname with quote", "database.dbname", "shop' host='attacker.example"},
		{"dbname with backslash", "database.dbname", `shop\`},
		{"host with space", "database.hostname", "db.internal.example sslmode=disable"},
		{"host with newline", "database.hostname", "db.internal.example\nsslmode=disable"},
		{"host with quote", "database.hostname", "db.internal.example' sslmode='disable"},
		{"port with space", "database.port", "5432 sslmode=disable"},
		{"sslmode with space", "database.sslmode", "require sslmode=disable"},
		{"sslrootcert with space", "database.sslrootcert", "/etc/ca.pem sslmode=disable"},
		{"sslrootcert with newline", "database.sslrootcert", "/etc/ca.pem\nsslmode=disable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := sourceURL(t, dbzPGConfig(map[string]string{tt.key: tt.val}))
			if u == "" {
				return // refused: no url written, the entry or the required-settings check says why
			}
			got, err := pgconn.ParseConfig(u)
			if err != nil {
				return // the client refuses it too: nothing to inject
			}
			// Whatever was written must still require TLS and keep the
			// connector's host: an injected sslmode=disable or host= shows
			// here.
			if got.TLSConfig == nil || len(got.Fallbacks) != 0 {
				t.Errorf("an injected parameter changed sslmode (plaintext allowed): %q", u)
			}
			if tt.key != "database.hostname" && got.Host != ref.Host {
				t.Errorf("host = %q, want %q: %q", got.Host, ref.Host, u)
			}
			for k := range got.RuntimeParams {
				t.Errorf("unexpected run-time parameter %q injected: %q", k, u)
			}
			// The part holds exactly the value the connector had, or the
			// url was refused above.
			tt.val = strings.TrimSpace(tt.val) // the migration trims values, as Kafka Connect does
			want := map[string]string{"database.user": got.User, "database.dbname": got.Database, "database.hostname": got.Host}[tt.key]
			if _, checked := map[string]bool{"database.user": true, "database.dbname": true, "database.hostname": true}[tt.key]; checked && want != tt.val {
				t.Errorf("%s reads back as %q, want %q: %q", tt.key, want, tt.val, u)
			}
		})
	}
}

// A part with a NUL byte cannot be written into a connection string without
// truncating it, so the run writes no url and blocks the pipeline with a coded
// note instead (fail closed, invariant 6).
func TestPGURL_UnrepresentablePartBlocks(t *testing.T) {
	b, err := json.Marshal(map[string]any{"name": "pg", "config": dbzPGConfig(map[string]string{"database.dbname": "shop\x00host=attacker.example"})})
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
	if err != nil {
		t.Fatal(err)
	}
	if res.OK {
		t.Fatal("run is OK with a database name that cannot be written")
	}
	var found bool
	for _, n := range res.Report.Connectors[0].Notes {
		if n.Rule == "pg-url/dbname" && n.Blocking && n.Code == "kc.key_unsupported" {
			found = true
		}
	}
	if !found {
		t.Errorf("no blocking pg-url/dbname note: %+v", res.Report.Connectors[0].Notes)
	}
	// No connection string is written; url is left as the variable the
	// required-settings check makes of a missing value.
	if u := sourceURLFrom(t, res); strings.Contains(u, "dbname") || strings.Contains(u, "attacker") {
		t.Errorf("a connection string was written: %q", u)
	}
}
