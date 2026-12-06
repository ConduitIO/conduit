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
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-json"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
	"github.com/go-sql-driver/mysql"
	"github.com/matryer/is"
)

const (
	sinkPG    = "jdbc:postgresql://db.internal.example:5432/shop"
	sinkMy    = "jdbc:mysql://db.internal.example:3306/shop"
	sinkClass = "io.confluent.connect.jdbc.JdbcSinkConnector"
)

// jdbcSinkBase is a sink with every key that would add a connector-level note set
// to a value that adds none, so a test sees only the note it provokes. The
// table, credentials and converters are plain.
func jdbcSinkBase(extra ...string) string {
	cfg := map[string]string{
		"name": "sink", "connector.class": sinkClass, "connection.url": sinkPG,
		"connection.user": "app", "connection.password": "PLACEHOLDER_SECRET_PW",
		"topics": "orders", "pk.mode": "record_key", "insert.mode": "insert", "delete.enabled": "false",
		"key.converter": "org.apache.kafka.connect.json.JsonConverter", "value.converter": "org.apache.kafka.connect.json.JsonConverter",
	}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] == "-" {
			delete(cfg, extra[i])
			continue
		}
		cfg[extra[i]] = extra[i+1]
	}
	keys := make([]string, 0, len(cfg))
	for k := range cfg {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + cfg[k] + "\n")
	}
	return b.String()
}

func jdbcSinkRun(t *testing.T, extra ...string) (kcmigrate.ReportConnector, string, Result) {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{in("sink.properties", jdbcSinkBase(extra...))},
	}))
	if err != nil {
		t.Fatal(err)
	}
	p := file(res, "pipelines/sink.yaml")
	checkPipeline(t, p)
	// Invariant 6 / secrets: no secret value in any output.
	all, _ := json.Marshal(res.Report)
	if strings.Contains(p+string(all), "PLACEHOLDER_SECRET") {
		t.Fatalf("a secret value reached the output:\n%s", p)
	}
	return res.Report.Connectors[0], p, res
}

var (
	dsnLineSink   = regexp.MustCompile(`(?m)^\s+dsn: (.*)$`)
	tableLineSink = regexp.MustCompile(`(?m)^\s+table: (.*)$`)
)

func sinkDestPlugin(p string) string {
	m := regexp.MustCompile(`(?s)type: destination\n\s+plugin: (\S+)`).FindStringSubmatch(p)
	if m == nil {
		return ""
	}
	return m[1]
}

// connection.url selects the destination and its connection setting, and
// only host, port, database, user, password and the TLS parameters are
// translated. A password never reaches the pipeline, and a connection string
// with a part migrate does not know (the password, an undecided tls) is one
// variable whose shape the report gives.
func TestJDBCSink_Connection(t *testing.T) {
	const pw = "{connection.url}"
	tests := []struct {
		name   string
		extra  []string
		plugin string
		want   string // the connection setting or the shape of its variable (connOut), "" when the URL blocks
		reason string // substring of the blocking reason
	}{
		{"postgres keys", nil, "builtin:postgres", "postgres://app:{connection.password}@db.internal.example:5432/shop", ""},
		{"postgres sslmode", []string{"connection.url", sinkPG + "?sslmode=verify-full"}, "builtin:postgres", "postgres://app:{connection.password}@db.internal.example:5432/shop?sslmode=verify-full", ""},
		{"postgres default port", []string{"connection.url", "jdbc:postgresql://db.internal.example/shop"}, "builtin:postgres", "postgres://app:{connection.password}@db.internal.example:5432/shop", ""},
		{"postgres credentials in the url", []string{"connection.url", sinkPG + "?user=app&password=PLACEHOLDER_SECRET_URLPW", "connection.user", "-", "connection.password", "-"}, "builtin:postgres", "postgres://app:" + pw + "@db.internal.example:5432/shop", ""},
		{"postgres same user twice", []string{"connection.url", sinkPG + "?user=app"}, "builtin:postgres", "postgres://app:{connection.password}@db.internal.example:5432/shop", ""},
		{"postgres user twice, differing", []string{"connection.url", sinkPG + "?user=other"}, "builtin:postgres", "", "both give the user"},
		{"postgres currentSchema", []string{"connection.url", sinkPG + "?currentSchema=inventory"}, "builtin:postgres", "", "currentSchema"},
		{"postgres ssl=true", []string{"connection.url", sinkPG + "?ssl=true"}, "builtin:postgres", "", "driver parameter ssl"},
		{"postgres unknown sslmode", []string{"connection.url", sinkPG + "?sslmode=maybe"}, "builtin:postgres", "", "sslmode"},
		{"postgres two hosts", []string{"connection.url", "jdbc:postgresql://a.internal.example:5432,b.internal.example:5432/shop"}, "builtin:postgres", "", "several hosts"},
		{"postgres user in the authority", []string{"connection.url", "jdbc:postgresql://app@db.internal.example:5432/shop"}, "builtin:postgres", "", "user in the authority"},
		{"postgres no database", []string{"connection.url", "jdbc:postgresql://db.internal.example:5432/"}, "builtin:postgres", "", "exactly one database"},
		{"postgres percent escape", []string{"connection.url", sinkPG + "?password=a%40b"}, "builtin:postgres", "", "ends a part of a connection string"},
		{"mysql tls off", []string{"connection.url", sinkMy + "?sslMode=DISABLED"}, "mysql", "app:{connection.password}@tcp(db.internal.example:3306)/shop?tls=false", ""},
		{"mysql useSSL false", []string{"connection.url", sinkMy + "?useSSL=false"}, "mysql", "app:{connection.password}@tcp(db.internal.example:3306)/shop?tls=false", ""},
		{"mysql tls is a variable", []string{"connection.url", sinkMy}, "mysql", "app:{connection.password}@tcp(db.internal.example:3306)/shop?tls={tls: true, skip-verify, preferred or false}", ""},
		{"mysql sslMode required stays a variable", []string{"connection.url", sinkMy + "?sslMode=REQUIRED"}, "mysql", "app:{connection.password}@tcp(db.internal.example:3306)/shop?tls={tls: true, skip-verify, preferred or false}", ""},
		{"mysql serverTimezone", []string{"connection.url", sinkMy + "?serverTimezone=UTC"}, "mysql", "", "serverTimezone"},
		{"oracle", []string{"connection.url", "jdbc:oracle:thin:@db.internal.example:1521:orcl"}, "builtin:postgres", "", "PostgreSQL and MySQL only"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rc, p, _ := jdbcSinkRun(t, tt.extra...)
			is.Equal(sinkDestPlugin(p), tt.plugin)
			conn := dsnLineSink
			if tt.plugin == "builtin:postgres" {
				conn = urlLine
			}
			e := entryFor(rc, "connection.url")
			if tt.want == "" {
				if tt.reason == "" {
					t.Fatal("a blocked case names its reason")
				}
				if !strings.Contains(e.Reason, tt.reason) && !sinkEntryReason(rc, tt.reason) {
					t.Fatalf("no entry says %q:\n%+v", tt.reason, rc.Entries)
				}
				is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
				// The connection setting is a required variable, never a guess.
				is.True(strings.Contains(setting(t, conn, p), "${KC_SINK_DESTINATION_"))
				return
			}
			is.True(!e.Blocking)
			is.Equal(connOut(t, rc, setting(t, conn, p)), tt.want)
		})
	}
}

func sinkEntryReason(rc kcmigrate.ReportConnector, sub string) bool {
	for _, e := range rc.Entries {
		if strings.Contains(e.Reason, sub) {
			return true
		}
	}
	return false
}

// A password inside connection.url is a literal secret of the input even when
// the URL is refused: the report says so, and no variable is invented for a
// URL that is not written.
func TestJDBCSink_URLPasswordIsReportedEvenWhenRefused(t *testing.T) {
	is := is.New(t)
	rc, _, _ := jdbcSinkRun(t, "connection.url", sinkPG+"?currentSchema=x&password=PLACEHOLDER_SECRET_URLPW")
	is.True(entryFor(rc, "connection.url").Blocking)
	_, ok := noteWith(rc, "secrets")
	is.True(ok) // kc.secret_plaintext
}

// A password in the URL query is a variable in the entry's target, and the
// entry is marked secret.
func TestJDBCSink_URLPasswordBecomesVariable(t *testing.T) {
	is := is.New(t)
	rc, p, _ := jdbcSinkRun(t, "connection.url", sinkPG+"?user=app&password=PLACEHOLDER_SECRET_URLPW", "connection.user", "-", "connection.password", "-")
	e := entryFor(rc, "connection.url")
	is.True(e.Secret)
	is.Equal(e.Target.Env, "KC_SINK_DESTINATION_URL") // the whole url holds the password
	is.Equal(e.Target.ConfigPath, "/pipelines/0/connectors/1/settings/url")
	is.Equal(setting(t, urlLine, p), "${KC_SINK_DESTINATION_URL}")
	is.Equal(connOut(t, rc, setting(t, urlLine, p)), "postgres://app:{connection.url}@db.internal.example:5432/shop")
}

// table.name.format: the table template is written only when it names the
// table Kafka Connect wrote. Kafka Connect splits an unquoted ${topic} on '.'
// into catalog, schema and table; the postgres destination takes the table as
// one identifier, so a dotted topic, a format that makes a dot and a topic
// list that is not a literal list block.
func TestJDBCSink_TableName(t *testing.T) {
	const tmpl = `'{{ index .Metadata "opencdc.collection" }}'`
	tests := []struct {
		name   string
		extra  []string
		table  string // want in the postgres pipeline, "" when blocked or unset
		block  string // substring of the blocking reason
		absent bool   // the block is the absent-key note
	}{
		{"default topic", []string{"table.name.format", "${topic}"}, tmpl, "", false},
		{"prefix", []string{"table.name.format", "kafka_${topic}"}, `kafka_{{ index .Metadata "opencdc.collection" }}`, "", false},
		{"literal table", []string{"table.name.format", "customers"}, "customers", "", false},
		{"literal table with several topics", []string{"table.name.format", "all_events", "topics", "a.b,c.d"}, "all_events", "", false},
		{"dotted topic, unquoted", []string{"topics", "server.public.orders", "table.name.format", "${topic}"}, "", "splits an unquoted ${topic}", false},
		{"dotted topic, prefix", []string{"topics", "server.public.orders", "table.name.format", "kafka_${topic}"}, "", "splits an unquoted ${topic}", false},
		{"dotted topic, one of two", []string{"topics", "orders,server.public.items", "table.name.format", "${topic}"}, "", "server.public.items", false},
		{"dotted topic, quoted", []string{"topics", "server.public.orders", "table.name.format", `"${topic}"`}, tmpl, "", false},
		{"dotted topic, key absent", []string{"topics", "server.public.orders", "table.name.format", "-"}, "", "table.name.format is absent", true},
		{"plain topic, key absent", []string{"table.name.format", "-"}, "", "", true},
		{"dot in the format", []string{"table.name.format", "archive.${topic}"}, "", "characters other than", false},
		{"dot in a literal format", []string{"table.name.format", "public.orders"}, "", "characters other than", false},
		{"another placeholder", []string{"table.name.format", "${topic}_${partition}"}, "", "characters other than", false},
		{"inner quote", []string{"table.name.format", `a"${topic}`}, "", "quote character", false},
		{"topics.regex", []string{"topics", "-", "topics.regex", "orders.*", "table.name.format", "${topic}"}, "", "topics.regex selects", false},
		{"no topics", []string{"topics", "-", "table.name.format", "${topic}"}, "", "no topics", false},
		{"topics.regex and key absent", []string{"topics", "-", "topics.regex", "orders.*", "table.name.format", "-"}, "", "topics.regex selects", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rc, p, _ := jdbcSinkRun(t, tt.extra...)
			note, hasNote := noteWith(rc, "jdbc-sink/table-name")
			e := entryFor(rc, "table.name.format")
			switch {
			case tt.absent && tt.block != "":
				is.True(hasNote && note.Blocking && note.Code == "kc.default_differs")
				is.True(strings.Contains(note.Reason, tt.block))
				is.True(note.Fix != "")
				is.True(!tableLineSink.MatchString(p))
			case tt.absent:
				is.True(!hasNote)
				is.True(!tableLineSink.MatchString(p))
			case tt.block != "":
				is.True(!hasNote)
				is.True(e.Blocking && e.Status == kcmigrate.StatusUnsupported && e.Code == "kc.key_unsupported")
				is.True(strings.Contains(e.Reason, tt.block))
				is.True(e.Fix != "")
				is.True(!tableLineSink.MatchString(p)) // nothing written for a table that is not the one Kafka Connect wrote
				is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
			default:
				is.True(!hasNote)
				is.True(!e.Blocking)
				is.Equal(setting(t, tableLineSink, p), tt.table)
			}
		})
	}
}

// The dotted-topic fix names both ways out the design amendment lists.
func TestJDBCSink_DottedTopicFix(t *testing.T) {
	is := is.New(t)
	rc, _, _ := jdbcSinkRun(t, "topics", "server.public.orders", "table.name.format", "${topic}")
	e := entryFor(rc, "table.name.format")
	is.True(strings.Contains(e.Fix, "field.set"))
	is.True(strings.Contains(e.Fix, `.Metadata."opencdc.collection"`))
	is.True(strings.Contains(e.Fix, "dots"))
}

// The mysql destination has no table setting: it takes opencdc.collection.
func TestJDBCSink_MySQLTable(t *testing.T) {
	tests := []struct {
		name  string
		extra []string
		block string
	}{
		{"default", []string{"connection.url", sinkMy, "table.name.format", "${topic}"}, ""},
		{"dotted topic", []string{"connection.url", sinkMy, "topics", "shop.orders", "table.name.format", "${topic}"}, "splits db.table itself"},
		{"dotted topic, quoted", []string{"connection.url", sinkMy, "topics", "shop.orders", "table.name.format", `"${topic}"`}, "splits db.table itself"},
		{"prefix", []string{"connection.url", sinkMy, "table.name.format", "kafka_${topic}"}, "has no table setting"},
		{"literal", []string{"connection.url", sinkMy, "table.name.format", "customers"}, "has no table setting"},
		{"absent, dotted topic", []string{"connection.url", sinkMy, "topics", "shop.orders", "table.name.format", "-"}, "splits db.table itself"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rc, p, _ := jdbcSinkRun(t, tt.extra...)
			is.True(!tableLineSink.MatchString(p)) // the mysql destination has no table setting
			e := entryFor(rc, "table.name.format")
			note, hasNote := noteWith(rc, "jdbc-sink/table-name")
			switch {
			case tt.block == "":
				is.True(!e.Blocking && !hasNote)
			case hasNote:
				is.True(note.Blocking && strings.Contains(note.Reason, tt.block))
			default:
				is.True(e.Blocking && strings.Contains(e.Reason, tt.block))
			}
		})
	}
}

// The notes that report a silent change of stored rows, by their rule, code
// and trigger. Each is blocking and needs a named acceptance.
func TestJDBSink_NamedNotes(t *testing.T) {
	const (
		deleteAbsent = "jdbc-sink/delete-not-enabled"
		deleteOn     = "jdbc-sink/delete-enabled"
		pkNone       = "jdbc-sink/pk-mode-none"
		upsert       = "jdbc-sink/upsert-key-change"
		def          = "kc.default_differs"
		del          = "kc.delivery_semantics_differ"
	)
	named := []string{deleteAbsent, deleteOn, pkNone, upsert}
	tests := []struct {
		name  string
		extra []string
		want  map[string]string // rule -> code of the notes that must be present; no other named note may be
	}{
		{"clean", nil, map[string]string{deleteAbsent: def}}, // delete.enabled=false is the same default
		{"delete absent", []string{"delete.enabled", "-"}, map[string]string{deleteAbsent: def}},
		{"delete false", []string{"delete.enabled", "false"}, map[string]string{deleteAbsent: def}},
		{"delete true", []string{"delete.enabled", "true"}, map[string]string{deleteOn: del}},
		{"delete TRUE", []string{"delete.enabled", "TRUE"}, map[string]string{deleteOn: del}},
		{"pk.mode none", []string{"pk.mode", "none", "delete.enabled", "true"}, map[string]string{pkNone: def, deleteOn: del}},
		{"pk.mode absent", []string{"pk.mode", "-", "delete.enabled", "true"}, map[string]string{pkNone: def, deleteOn: del}},
		{"pk.mode NONE", []string{"pk.mode", "NONE", "delete.enabled", "true"}, map[string]string{pkNone: def, deleteOn: del}},
		{"upsert", []string{"insert.mode", "upsert", "delete.enabled", "true"}, map[string]string{upsert: del, deleteOn: del}},
		{"upsert, mysql", []string{"connection.url", sinkMy, "insert.mode", "upsert", "delete.enabled", "true"}, map[string]string{upsert: del, deleteOn: del}},
		{"everything", []string{"pk.mode", "none", "insert.mode", "upsert"}, map[string]string{pkNone: def, upsert: del, deleteAbsent: def}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rc, _, _ := jdbcSinkRun(t, tt.extra...)
			got := map[string]string{}
			for _, n := range rc.Notes {
				if slices.Contains(named, n.Rule) {
					is.True(n.Blocking)
					is.True(NeedsNamedAcceptance(n)) // --accept-gaps alone does not accept it
					is.True(n.Reason != "" && n.Fix != "")
					got[n.Rule] = n.Code
				}
			}
			is.Equal(got, tt.want)
			is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
		})
	}
}

// The reasons say what was checked and what was not, and name the issue.
func TestJDBCSink_NoteTexts(t *testing.T) {
	is := is.New(t)
	rc, _, _ := jdbcSinkRun(t, "insert.mode", "upsert", "delete.enabled", "true", "pk.mode", "none")
	up, _ := noteWith(rc, "jdbc-sink/upsert-key-change")
	is.True(strings.Contains(up.Reason, "`conduit-connector-postgres#386`"))
	is.True(strings.Contains(up.Reason, "not verified"))
	is.True(strings.Contains(up.Fix, "--accept-gap-code kc.delivery_semantics_differ"))
	del, _ := noteWith(rc, "jdbc-sink/delete-enabled")
	is.True(strings.Contains(del.Reason, "postgres.destination.payload_empty"))
	is.True(strings.Contains(del.Reason, "not run"))
	pk, _ := noteWith(rc, "jdbc-sink/pk-mode-none")
	is.True(strings.Contains(pk.Fix, "--accept-gap-code kc.default_differs"))

	// mysql: a delete without a primary key is refused by the destination.
	rc, _, _ = jdbcSinkRun(t, "connection.url", sinkMy, "delete.enabled", "true")
	del, _ = noteWith(rc, "jdbc-sink/delete-enabled")
	is.True(strings.Contains(del.Reason, "mysql.destination.delete_without_primary_key"))
	rc, _, _ = jdbcSinkRun(t, "connection.url", sinkMy, "delete.enabled", "-")
	absent, _ := noteWith(rc, "jdbc-sink/delete-not-enabled")
	is.True(strings.Contains(absent.Reason, "mysql.destination.delete_without_primary_key"))
	// The postgres reason does not name the mysql code.
	rc, _, _ = jdbcSinkRun(t, "delete.enabled", "-")
	absent, _ = noteWith(rc, "jdbc-sink/delete-not-enabled")
	is.True(!strings.Contains(absent.Reason, "mysql.destination"))
}

// The key entries around the notes: not translated as a delete, an upsert
// needs record_key, pk.mode kafka and record_value are refused.
func TestJDBCSink_Entries(t *testing.T) {
	tests := []struct {
		name     string
		extra    []string
		key      string
		status   kcmigrate.Status
		blocking bool
	}{
		{"delete true", []string{"delete.enabled", "true"}, "delete.enabled", kcmigrate.StatusApproximated, false},
		{"delete maybe", []string{"delete.enabled", "maybe"}, "delete.enabled", kcmigrate.StatusUnsupported, true},
		{"upsert with record_key", []string{"insert.mode", "upsert"}, "insert.mode", kcmigrate.StatusApproximated, false},
		{"upsert with pk none", []string{"insert.mode", "upsert", "pk.mode", "none"}, "insert.mode", kcmigrate.StatusApproximated, true},
		{"upsert without pk.mode", []string{"insert.mode", "upsert", "pk.mode", "-"}, "insert.mode", kcmigrate.StatusApproximated, true},
		{"update", []string{"insert.mode", "update"}, "insert.mode", kcmigrate.StatusUnsupported, true},
		{"pk kafka", []string{"pk.mode", "kafka"}, "pk.mode", kcmigrate.StatusUnsupported, true},
		{"pk record_value", []string{"pk.mode", "record_value"}, "pk.mode", kcmigrate.StatusUnsupported, true},
		{"pk record_key mysql", []string{"connection.url", sinkMy}, "pk.mode", kcmigrate.StatusApproximated, false},
		{"pk record_key postgres", nil, "pk.mode", kcmigrate.StatusTranslated, false},
		{"auto.create true", []string{"auto.create", "true"}, "auto.create", kcmigrate.StatusUnsupported, true},
		{"auto.evolve true", []string{"auto.evolve", "true"}, "auto.evolve", kcmigrate.StatusUnsupported, true},
		{"auto.create false", []string{"auto.create", "false"}, "auto.create", kcmigrate.StatusTranslated, false},
		{"table.types view", []string{"table.types", "TABLE,VIEW"}, "table.types", kcmigrate.StatusUnsupported, true},
		{"fields.whitelist", []string{"fields.whitelist", "id,name"}, "fields.whitelist", kcmigrate.StatusUnsupported, true},
		{"dialect mismatch", []string{"dialect.name", "MySqlDatabaseDialect"}, "dialect.name", kcmigrate.StatusUnsupported, true},
		{"dialect match", []string{"dialect.name", "PostgreSqlDatabaseDialect"}, "dialect.name", kcmigrate.StatusTranslated, false},
		{"custom credentials provider", []string{"jdbc.credentials.provider.class", "com.example.Provider"}, "jdbc.credentials.provider.class", kcmigrate.StatusUnsupported, true},
		{"driver property", []string{"connection.loginTimeout", "10"}, "connection.loginTimeout", kcmigrate.StatusUnsupported, true},
		{"csfle on", []string{"csfle.enabled", "true"}, "csfle.enabled", kcmigrate.StatusUnsupported, true},
		{"timezone at its default", []string{"db.timezone", "UTC"}, "db.timezone", kcmigrate.StatusUnsupported, true},
		{"batch.size", []string{"batch.size", "500"}, "batch.size", kcmigrate.StatusApproximated, false},
		{"batch.size zero", []string{"batch.size", "0"}, "batch.size", kcmigrate.StatusUnsupported, true},
		{"quote never", []string{"quote.sql.identifiers", "never"}, "quote.sql.identifiers", kcmigrate.StatusApproximated, false},
		{"max.retries", []string{"max.retries", "5"}, "max.retries", kcmigrate.StatusApproximated, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rc, _, _ := jdbcSinkRun(t, tt.extra...)
			e := entryFor(rc, tt.key)
			is.Equal(e.Status, tt.status)
			is.Equal(e.Blocking, tt.blocking)
			if e.Blocking {
				is.True(e.Fix != "" && e.Code != "")
			}
		})
	}
}

// The retry keys say what the destinations do, without claiming a retry the
// postgres destination does not make.
func TestJDBCSink_RetryText(t *testing.T) {
	is := is.New(t)
	rc, _, _ := jdbcSinkRun(t, "max.retries", "5", "retry.backoff.ms", "100", "connection.attempts", "2", "connection.backoff.ms", "1")
	for _, k := range []string{"max.retries", "retry.backoff.ms", "connection.attempts", "connection.backoff.ms"} {
		e := entryFor(rc, k)
		is.True(!e.Blocking)
		is.True(strings.Contains(e.Reason, "up to three times for schema changes and unsent batches only"))
		is.True(strings.Contains(e.Reason, "mysql destination rolls back"))
	}
}

// The absent insert.mode default says a replay succeeds where Kafka Connect
// failed, and does not block.
func TestJDBCSink_InsertModeDefaultNote(t *testing.T) {
	is := is.New(t)
	rc, _, _ := jdbcSinkRun(t, "insert.mode", "-")
	n, ok := noteWith(rc, "jdbc-sink/defaults/insert.mode")
	is.True(ok && !n.Blocking && n.Code == "kc.default_differs")
}

// --accept-gaps alone does not accept the JDBC notes, and an accepted run
// records them under acceptedGaps. A code without --accept-gaps accepts
// nothing, which is also what the MCP tools do: they never set AcceptGaps.
func TestJDBCSink_NamedAcceptance(t *testing.T) {
	run := func(accept bool, codes ...string) Result {
		e, err := rules.Builtin()
		if err != nil {
			t.Fatal(err)
		}
		res, err := Run(context.Background(), e, withValidator(Request{
			ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: accept, AcceptCodes: codes,
			Inputs: []kcmigrate.Input{in("sink.properties", jdbcSinkBase("insert.mode", "upsert", "delete.enabled", "true"))},
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	gaps := func(res Result, code string) int {
		n := 0
		for _, g := range res.Report.AcceptedGaps {
			if g.Code == code {
				n++
			}
		}
		return n
	}
	is := is.New(t)
	res := run(true)
	is.True(!res.OK)
	is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineStopped)
	is.Equal(gaps(res, "kc.delivery_semantics_differ"), 0)

	res = run(true, "kc.default_differs") // another code does not help
	is.True(!res.OK)

	res = run(false, "kc.delivery_semantics_differ") // a code accepts nothing without --accept-gaps
	is.True(!res.OK)

	res = run(true, "kc.delivery_semantics_differ")
	is.True(res.OK)
	is.Equal(gaps(res, "kc.delivery_semantics_differ"), 2) // the upsert note and the delete note
	is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineRunning)
}

// Every JDBC sink class file entry that is a named outcome is in the
// acceptance table, and the table lists nothing the file does not produce.
func TestJDBCSink_NamedAcceptanceTable(t *testing.T) {
	is := is.New(t)
	var jdbc []string
	for _, r := range NamedAcceptanceRules {
		if strings.HasPrefix(r, emit.FinishJDBCSink+"/") {
			jdbc = append(jdbc, r)
		}
	}
	slices.Sort(jdbc)
	is.Equal(jdbc, []string{
		"jdbc-sink/delete-enabled", "jdbc-sink/delete-not-enabled", "jdbc-sink/pk-mode-none", "jdbc-sink/upsert-key-change",
	})
	// The absent-table and insert.mode notes do not need a named acceptance.
	for _, r := range []string{"jdbc-sink/table-name", "jdbc-sink/defaults/insert.mode"} {
		is.True(!NeedsNamedAcceptance(kcmigrate.Note{Blocking: true, Rule: r}))
	}
}

// A literal secret never reaches a pipeline: connection.password is a
// variable, and so is a password in a URL parameter.
func TestJDBCSink_Secrets(t *testing.T) {
	is := is.New(t)
	rc, p, _ := jdbcSinkRun(t)
	e := entryFor(rc, "connection.password")
	is.True(e.Secret)
	is.Equal(e.Target.Env, "KC_SINK_DESTINATION_URL") // the whole url holds the password
	is.True(strings.Contains(p, "${KC_SINK_DESTINATION_URL}"))
	is.True(!strings.Contains(p, "KC_SINK_CONNECTION_PASSWORD"))
	_, ok := noteWith(rc, "secrets")
	is.True(ok)
	// A password without a user cannot be written without guessing the user.
	rc, p, _ = jdbcSinkRun(t, "connection.user", "-")
	n, ok := noteWith(rc, "jdbc-sink/user")
	is.True(ok && n.Blocking && n.Code == "kc.key_required")
	is.True(strings.Contains(setting(t, urlLine, p), "${KC_SINK_DESTINATION_URL}"))
}

// Keys listed in a different order give the same result: a kind that reads
// other keys sees the whole config.
func TestJDBCSink_KeyOrderDoesNotMatter(t *testing.T) {
	is := is.New(t)
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	cfg := jdbcSinkBase("topics", "server.public.orders", "table.name.format", `"${topic}"`, "connection.url", sinkPG+"?sslmode=require")
	lines := strings.Split(strings.TrimSpace(cfg), "\n")
	reversed := make([]string, len(lines))
	for i, l := range lines {
		reversed[len(lines)-1-i] = l
	}
	var outs []string
	for _, c := range []string{cfg, strings.Join(reversed, "\n") + "\n"} {
		res, err := Run(context.Background(), e, withValidator(Request{
			ConduitVersion: "v", RequiredSettings: BuiltinRequired, Inputs: []kcmigrate.Input{in("sink.properties", c)},
		}))
		is.NoErr(err)
		outs = append(outs, file(res, "pipelines/sink.yaml"))
	}
	sha := regexp.MustCompile(`sha256:[0-9a-f]+`) // the report hash depends on the order of the entries
	is.Equal(sha.ReplaceAllString(outs[0], ""), sha.ReplaceAllString(outs[1], ""))
	is.True(strings.Contains(outs[0], "opencdc.collection"))
}

// TestStandaloneSpecs_JDBCSink pins what the JDBC sink rules rely on to the
// destinations' specifications: the postgres destination compiled into this
// binary, and the mysql destination of the pinned v0.6.0 spec. A connector
// release that renames a setting or changes a default the rules assume fails
// this test.
func TestStandaloneSpecs_JDBCSink(t *testing.T) {
	is := is.New(t)

	// builtin:postgres destination.
	var pg map[string]bool
	var pgTable string
	for _, c := range builtin.DefaultBuiltinConnectors {
		spec := c.NewSpecification()
		if spec.Name != "postgres" {
			continue
		}
		pg = map[string]bool{}
		for k := range spec.DestinationParams {
			pg[k] = true
		}
		pgTable = spec.DestinationParams["table"].Default
	}
	is.True(pg != nil)
	is.Equal(BuiltinRequired("builtin:postgres", "destination"), []string{"url"})
	// The premise of the table rule: the default table is the record's
	// opencdc.collection, which is what the Kafka source sets to the topic.
	is.Equal(pgTable, `{{ index .Metadata "opencdc.collection" }}`)

	// mysql destination, from the pinned spec.
	spec := loadPinnedMySQL(t)
	my := spec.Specification.Destination.names()
	got, ok := StandaloneRequired(pluginMySQL, "destination")
	is.True(ok)
	is.Equal(got, spec.Specification.Destination.required())
	is.Equal(got, []string{"dsn"})
	is.True(!my["table"]) // the premise that mysql takes opencdc.collection only

	// Every setting the jdbc-sink rules and finisher write exists.
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, ref := range e.Actions() {
		if !strings.HasPrefix(ref.File, "jdbc-sink") || ref.Action.Args["side"] != emit.SideDestination {
			continue
		}
		name := ref.Action.Args["name"]
		switch ref.Action.Kind {
		case emit.KindSetting, emit.KindList:
		default:
			continue
		}
		checked++
		is.True(pg[name]) // sdk.batch.size on postgres
		is.True(my[name]) // and on mysql
	}
	is.True(checked >= 1)
	// What the kinds and the finisher write directly.
	for _, name := range []string{"url", "table", "sdk.batch.size"} {
		is.True(pg[name])
	}
	for _, name := range []string{"dsn", "sdk.batch.size"} {
		is.True(my[name])
	}
	// The rule file emits both destinations and the Kafka source.
	var plugins []string
	for _, em := range e.Emits() {
		if strings.HasPrefix(em.Plugin, "mysql") && em.Role == "destination" {
			plugins = append(plugins, em.Plugin)
		}
	}
	is.Equal(plugins, []string{"mysql"})
}

// sinkRunJSON runs the sink with a JSON input, which can carry a newline or a
// NUL in a value; overrides is key, value pairs applied over jdbcSinkBase's
// config, "-" removing a key.
func sinkRunJSON(t *testing.T, overrides ...string) (kcmigrate.ReportConnector, string, string) {
	t.Helper()
	cfg := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(jdbcSinkBase()), "\n") {
		k, v, _ := strings.Cut(l, "=")
		cfg[k] = v
	}
	for i := 0; i+1 < len(overrides); i += 2 {
		if overrides[i+1] == "-" {
			delete(cfg, overrides[i])
		} else {
			cfg[overrides[i]] = overrides[i+1]
		}
	}
	b, err := json.Marshal(map[string]any{"name": "sink", "config": cfg})
	if err != nil {
		t.Fatal(err)
	}
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{in("sink.json", string(b))},
	}))
	if err != nil {
		t.Fatal(err)
	}
	p := file(res, "pipelines/sink.yaml")
	checkPipeline(t, p)
	rep, _ := json.Marshal(res.Report)
	return res.Report.Connectors[0], p, string(rep)
}

// RefuseSinkConnectionPart refuses what ends a part of a connection string.
func TestRefuseSinkConnectionPart(t *testing.T) {
	bad := []string{
		"a@evil.com:5432/x#", "a@b", "a:b", "a/b", "a?b", "a#b", "a%b", "a;b", "a b", "a\tb", "a\nb", "a\x00b", "a\u200bb",
		"a\u00a0b", "a\x7fb",
	}
	const hostPart = "host"
	for _, part := range []string{hostPart, "port", "database", "user", "password"} {
		for _, v := range bad {
			if emit.RefuseSinkConnectionPart(part, v) == "" {
				t.Errorf("%s %q was not refused", part, v)
			}
		}
	}
	for _, v := range []string{"", "a$b", "a{b", "a'b", "a\"b", "a`b", "a\\b", "xKCMIGRATEx"} {
		if emit.RefuseSinkConnectionPart("user", v) == "" {
			t.Errorf("user %q was not refused", v)
		}
	}
	// A password may be empty and may hold quotes; the operator's value never
	// reaches the file.
	for _, v := range []string{"", "a$b", "a'b"} {
		if r := emit.RefuseSinkConnectionPart("password", v); r != "" {
			t.Errorf("password %q refused: %s", v, r)
		}
	}
	for _, ok := range []string{"app", "app.user-1", "db_1"} {
		if r := emit.RefuseSinkConnectionPart("user", ok); r != "" {
			t.Errorf("user %q refused: %s", ok, r)
		}
	}
}

// Hostile credential, host and database values, from connection.user,
// connection.password and the parameters of connection.url, for both
// destinations: each is refused as a blocking, coded entry with a fix, no
// connection setting is written (it stays the required variable), and nothing
// hostile reaches the pipeline file or the report.
func TestJDBCSink_HostileConnectionParts(t *testing.T) {
	hostile := []struct{ name, raw, query string }{
		{"redirect", "a@evil.com:5432/x#", "a@evil.com:5432/x#"},
		{"encoded at", "a%40b", "a%40b"},
		{"encoded redirect", "a%40evil.com%3A5432%2Fx%23", "a%40evil.com%3A5432%2Fx%23"},
		{"double encoded", "a%2540b", "a%2540b"},
		{"plus is a space", "a+b", "a+b"},
		{"space", "a%20b", "a%20b"},
		{"newline", "a%0Ab", "a%0Ab"},
		{"nul", "a%00b", "a%00b"},
		{"semicolon", "a;b", "a;b"},
	}
	type dialect struct{ name, url, conn, plugin string }
	dialects := []dialect{
		{"postgres", sinkPG, "url", "builtin:postgres"},
		{"mysql", sinkMy, "dsn", "mysql"},
	}
	refused := func(t *testing.T, rc kcmigrate.ReportConnector, p, rep string, d dialect, key string) {
		t.Helper()
		e := entryFor(rc, key)
		if !e.Blocking || e.Code == "" || e.Fix == "" {
			t.Fatalf("%s not refused as a blocking coded entry with a fix: %+v", key, e)
		}
		if got := sinkDestPlugin(p); got != d.plugin {
			t.Fatalf("destination %s, want %s", got, d.plugin)
		}
		conn := dsnLineSink
		if d.conn == "url" {
			conn = urlLine
		}
		if got := setting(t, conn, p); !strings.HasPrefix(got, "${KC_SINK_DESTINATION_") {
			t.Fatalf("a connection setting was written for a refused part: %s", got)
		}
		for _, bad := range []string{"evil", "\x00", "a b", "a%40b"} {
			if strings.Contains(p, bad) || strings.Contains(rep, bad) {
				t.Fatalf("hostile text %q reached the output", bad)
			}
		}
	}
	for _, d := range dialects {
		for _, h := range hostile {
			t.Run(d.name+"/url user/"+h.name, func(t *testing.T) {
				rc, p, rep := sinkRunJSON(t, "connection.url", d.url+"?user="+h.query, "connection.user", "-", "connection.password", "-")
				refused(t, rc, p, rep, d, "connection.url")
			})
			t.Run(d.name+"/url password/"+h.name, func(t *testing.T) {
				rc, p, rep := sinkRunJSON(t, "connection.url", d.url+"?password="+h.query)
				refused(t, rc, p, rep, d, "connection.url")
			})
			t.Run(d.name+"/connection.user/"+h.name, func(t *testing.T) {
				dec, err := url.QueryUnescape(h.raw)
				if err != nil {
					t.Fatal(err)
				}
				rc, p, rep := sinkRunJSON(t, "connection.url", d.url, "connection.user", dec)
				refused(t, rc, p, rep, d, "connection.user")
			})
			t.Run(d.name+"/connection.password/"+h.name, func(t *testing.T) {
				dec, err := url.QueryUnescape(h.raw)
				if err != nil {
					t.Fatal(err)
				}
				rc, p, rep := sinkRunJSON(t, "connection.url", d.url, "connection.password", dec)
				refused(t, rc, p, rep, d, "connection.password")
			})
		}
		// Host and database taken from connection.url.
		scheme := strings.SplitN(d.url, "//", 2)[0] + "//"
		for name, u := range map[string]string{
			"host redirect":     scheme + "db.internal.example%2F@evil.com/shop",
			"host fragment":     scheme + "evil.com%23@db.internal.example/shop",
			"host userinfo":     scheme + "a@evil.com:5432/shop",
			"host space":        scheme + "db.internal.example%20x/shop",
			"database fragment": scheme + "db.internal.example:5432/shop%23x",
			"database slash":    scheme + "db.internal.example:5432/shop/evil.com",
			"database encoded":  scheme + "db.internal.example:5432/shop%2F%40evil.com",
			"port":              scheme + "db.internal.example:5432@evil.com/shop",
		} {
			t.Run(d.name+"/"+name, func(t *testing.T) {
				rc, p, rep := sinkRunJSON(t, "connection.url", u, "connection.user", "-", "connection.password", "-")
				refused(t, rc, p, rep, d, "connection.url")
			})
		}
	}
}

// A value the central check accepts is written with the destination's own
// encoder, and the host of the shape the report gives is the host of the URL.
func TestJDBCSink_AcceptedPartsKeepTheHost(t *testing.T) {
	is := is.New(t)
	rc, p, _ := sinkRunJSON(t, "connection.url", sinkPG+"?sslmode=require", "connection.user", "app.user-1")
	const ref = "{connection.password}"
	raw := connOut(t, rc, setting(t, urlLine, p))
	is.True(strings.Contains(raw, ":"+ref+"@")) // placed after the string was built
	u, err := url.Parse(strings.Replace(raw, ref, "PW", 1))
	is.NoErr(err)
	is.Equal(u.Host, "db.internal.example:5432")
	is.Equal(u.User.Username(), "app.user-1")
	pw, _ := u.User.Password()
	is.Equal(pw, "PW")
	is.Equal(u.Path, "/shop")

	rc, p, _ = sinkRunJSON(t, "connection.url", sinkMy+"?sslMode=DISABLED", "connection.user", "app.user-1")
	cfg, err := mysql.ParseDSN(connOut(t, rc, setting(t, dsnLineSink, p)))
	is.NoErr(err)
	is.Equal(cfg.Addr, "db.internal.example:3306")
	is.Equal(cfg.User, "app.user-1")
	is.Equal(cfg.DBName, "shop")
	is.Equal(cfg.Passwd, "{connection.password}")
}
