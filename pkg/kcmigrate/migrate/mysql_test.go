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
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/yaml/v3"
	"github.com/matryer/is"
)

const mysqlBase = "name=my\nconnector.class=io.debezium.connector.mysql.MySqlConnector\n" +
	"database.hostname=db.internal.example\ndatabase.user=dbz\ndatabase.password=PLACEHOLDER_SECRET_PW\n" +
	"topic.prefix=app\n" +
	"key.converter=org.apache.kafka.connect.json.JsonConverter\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\n"

func mysqlRun(t *testing.T, extra string) (kcmigrate.ReportConnector, string) {
	t.Helper()
	return mysqlRunConfig(t, mysqlBase+extra)
}

func mysqlRunConfig(t *testing.T, config string) (kcmigrate.ReportConnector, string) {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{in("my.properties", config)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	p := file(res, "pipelines/my.yaml")
	checkPipeline(t, p)
	return res.Report.Connectors[0], p
}

var dsnLine = regexp.MustCompile(`(?m)^\s+dsn: (.*)$`)

func noteWith(rc kcmigrate.ReportConnector, rule string) (kcmigrate.Note, bool) {
	for _, n := range rc.Notes {
		if n.Rule == rule {
			return n, true
		}
	}
	return kcmigrate.Note{}, false
}

// TestMySQLTables covers how table.include.list becomes the mysql source's
// tables. The source applies each entry as an UNANCHORED regular expression to
// the bare table names of its dsn's database, so a translated entry is
// anchored, and anything that cannot be expressed exactly blocks with tables
// left unset (a variable), never widened to a pattern.
func TestMySQLTables(t *testing.T) {
	tests := []struct {
		name   string
		key    string // default table.include.list
		list   string
		tables string // want, when translated
		db     string // want in the dsn, when translated
		code   string // want, when blocking
		reason string // a substring of the blocking reason
	}{
		{name: "one table", list: "shop.orders", tables: "(?i)^orders$", db: "shop"},
		{name: "two tables, spaces and a duplicate", list: " shop.orders , shop.items,shop.orders ", tables: "(?i)^orders$,(?i)^items$", db: "shop"},
		{name: "legacy alias", key: "table.whitelist", list: "shop.orders", tables: "(?i)^orders$", db: "shop"},
		{name: "digit and underscore", list: "shop_2.order_items_2024", tables: "(?i)^order_items_2024$", db: "shop_2"},
		{name: "two databases", list: "shop.orders,crm.orders", code: "kc.target_capability_missing", reason: "more than one database (shop, crm)"},
		{name: "bare name", list: "orders", code: "kc.key_unsupported", reason: "has no database"},
		{name: "uppercase", list: "shop.Orders", code: "kc.key_unsupported", reason: "lowercase"},
		{name: "regex wildcard", list: "shop.order.*", code: "kc.key_unsupported", reason: "literal lowercase"},
		{name: "regex in the database", list: "sh.p.orders", code: "kc.key_unsupported", reason: "literal lowercase"},
		{name: "all tables regex", list: ".*aggregates", code: "kc.key_unsupported", reason: "literal lowercase"},
		{name: "built-in database", list: "mysql.user", code: "kc.key_unsupported", reason: "built-in database mysql"},
		{name: "information_schema", list: "information_schema.tables", code: "kc.key_unsupported", reason: "built-in database"},
		{name: "empty element", list: "shop.orders,,shop.items", code: "kc.key_unsupported", reason: "empty element"},
		{name: "trailing comma", list: "shop.orders,", code: "kc.key_unsupported", reason: "empty element"},
		{name: "empty value", list: "", code: "kc.key_unsupported", reason: "is empty"},
		{name: "two dots", list: "a.b.c", code: "kc.key_unsupported", reason: "literal lowercase"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			key := tt.key
			if key == "" {
				key = "table.include.list"
			}
			rc, p := mysqlRun(t, key+"="+tt.list+"\n")
			e := entryFor(rc, key)
			tables := setting(t, tablesLine, p)
			if tt.code == "" {
				if key == "table.whitelist" {
					is.Equal(e.Code, "kc.key_deprecated")
				} else {
					is.Equal(e.Status, kcmigrate.StatusTranslated)
				}
				is.True(!e.Blocking)
				is.Equal(e.Target.ConfigPath, "/pipelines/0/connectors/0/settings/tables")
				is.Equal(tables, tt.tables)
				// Invariant 3 (no silent drop): apply the entries the way the mysql
				// source does (regexp.MatchString on bare table names, source.go
				// processTableRule, v0.6.0). Debezium reads a table whatever its
				// case, so every case variant of a listed table must match, and a
				// longer name must not.
				var listed []string
				for _, part := range strings.Split(tt.list, ",") {
					_, tbl, _ := strings.Cut(strings.TrimSpace(part), ".")
					if !slices.Contains(listed, tbl) {
						listed = append(listed, tbl)
					}
				}
				pats := strings.Split(tables, ",")
				is.Equal(len(pats), len(listed))
				for i, pat := range pats {
					re := regexp.MustCompile(pat)
					bare := listed[i] // from the input, not from the pattern under test
					for _, name := range []string{bare, strings.ToUpper(bare), strings.ToUpper(bare[:1]) + bare[1:]} {
						if !re.MatchString(name) {
							t.Fatalf("pattern %q does not read table %q, which Debezium reads", pat, name)
						}
					}
					if re.MatchString(bare + "_archive") {
						t.Fatalf("pattern %q also reads %q", pat, bare+"_archive")
					}
				}
				is.True(strings.Contains(connOut(t, rc, setting(t, dsnLine, p)), ")/"+tt.db+"?")) // the database is the dsn's
				// Debezium matches the database case-insensitively and the dsn
				// cannot: the pipeline is blocked until the operator checks the server.
				n, found := noteWith(rc, "mysql-pipeline/database-case")
				is.True(found)
				is.True(n.Blocking)
				is.Equal(n.Code, "kc.key_approximated")
				is.True(strings.Contains(n.Reason, "case-insensitively"))
				_, absent := noteWith(rc, "debezium-mysql/defaults/table.include.list")
				is.True(!absent) // a list is set: no absent-list note
				return
			}
			is.Equal(e.Status, kcmigrate.StatusUnsupported)
			is.True(e.Blocking)
			is.Equal(e.Code, tt.code)
			is.True(e.Fix != "")
			if !strings.Contains(e.Reason, tt.reason) {
				t.Fatalf("reason %q does not contain %q", e.Reason, tt.reason)
			}
			// Nothing the source would read in place of the list: no "*" and
			// no pattern; tables is a required variable.
			is.Equal(tables, "${KC_MY_SOURCE_TABLES}")
			is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
		})
	}
}

// Without table.include.list, a database is read whole: tables is "*", and the
// blocking default note says a table created later is not read until restart.
func TestMySQL_AbsentTableListBlocks(t *testing.T) {
	is := is.New(t)
	rc, p := mysqlRun(t, "database.include.list=shop\n")
	is.Equal(setting(t, tablesLine, p), "'*'")
	n, ok := noteWith(rc, "debezium-mysql/defaults/table.include.list")
	is.True(ok && n.Blocking && n.Code == "kc.default_differs")
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
}

// Neither list names a database: Debezium reads every database and the source
// reads one, so no tables default is written and a blocking note says so.
func TestMySQL_NoDatabaseBlocks(t *testing.T) {
	is := is.New(t)
	rc, p := mysqlRun(t, "")
	is.Equal(setting(t, tablesLine, p), "${KC_MY_SOURCE_TABLES}")
	n, ok := noteWith(rc, "mysql-pipeline/database")
	is.True(ok && n.Blocking && strings.Contains(n.Reason, "reads every database"))
}

// database.include.list and a table list in another database conflict: the
// pipeline is stopped with a blocking note and no database is guessed.
func TestMySQL_DatabaseConflict(t *testing.T) {
	is := is.New(t)
	rc, _ := mysqlRun(t, "database.include.list=shop\ntable.include.list=crm.accounts\n")
	n, ok := noteWith(rc, "mysql-pipeline/database")
	is.True(ok && n.Blocking && n.Code == "kc.key_conflict")
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
}

func TestMySQL_DatabaseIncludeList(t *testing.T) {
	for _, tt := range []struct{ list, code, reason string }{
		{"shop", "", ""},
		{"shop,crm", "kc.target_capability_missing", "several databases"},
		{"sho.*", "kc.key_unsupported", "lowercase literal"},
		{"Shop", "kc.key_unsupported", "lowercase literal"},
		{"sys", "kc.key_unsupported", "built-in database"},
		{"", "kc.key_unsupported", "is empty"},
	} {
		t.Run(tt.list, func(t *testing.T) {
			is := is.New(t)
			rc, p := mysqlRun(t, "database.include.list="+tt.list+"\n")
			e := entryFor(rc, "database.include.list")
			if tt.code == "" {
				is.Equal(e.Status, kcmigrate.StatusTranslated)
				is.True(strings.Contains(connOut(t, rc, setting(t, dsnLine, p)), ")/shop?"))
				n, found := noteWith(rc, "mysql-pipeline/database-case") // Debezium matches the database case-insensitively, the dsn cannot
				is.True(found)
				is.True(n.Blocking)
				return
			}
			is.True(e.Blocking)
			is.Equal(e.Code, tt.code)
			is.True(strings.Contains(e.Reason, tt.reason))
			is.True(!strings.Contains(connOut(t, rc, setting(t, dsnLine, p)), ")/"+tt.list)) // no refused name reaches the dsn
		})
	}
}

// TLS: only database.ssl.mode=disabled decides it. Every other mode, and an
// absent key, leaves the dsn's tls parameter to the operator (never the
// plaintext default of the driver), with a blocking note or entry.
func TestMySQL_TLS(t *testing.T) {
	for _, tt := range []struct {
		name, extra string
		tls         string // want in the dsn
		blocking    bool
	}{
		{"disabled", "database.ssl.mode=disabled\n", "tls=false", false},
		{"disabled, any case", "database.ssl.mode=DISABLED\n", "tls=false", false},
		{"absent", "", "tls={tls: true, skip-verify, preferred or false}", true},
		{"preferred", "database.ssl.mode=preferred\n", "tls={tls: true, skip-verify, preferred or false}", true},
		{"required", "database.ssl.mode=required\n", "tls={tls: true, skip-verify, preferred or false}", true},
		{"verify_ca", "database.ssl.mode=verify_ca\n", "tls={tls: true, skip-verify, preferred or false}", true},
		{"verify_identity", "database.ssl.mode=verify_identity\n", "tls={tls: true, skip-verify, preferred or false}", true},
		{"unknown mode", "database.ssl.mode=sometimes\n", "tls={tls: true, skip-verify, preferred or false}", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rc, p := mysqlRun(t, tt.extra+"database.include.list=shop\ntable.include.list=shop.orders\n")
			is.Equal(setting(t, dsnLine, p), "${KC_MY_SOURCE_DSN}") // the password makes the dsn one variable
			dsn := connOut(t, rc, setting(t, dsnLine, p))
			is.True(strings.Contains(dsn, tt.tls))
			is.True(!strings.Contains(p, "PLACEHOLDER_SECRET"))
			is.True(strings.Contains(dsn, ":{database.password}@"))
			if tt.blocking {
				if tt.extra != "" {
					is.True(entryFor(rc, "database.ssl.mode").Blocking)
				} else {
					n, ok := noteWith(rc, "debezium-mysql/defaults/database.ssl.mode")
					is.True(ok && n.Blocking)
				}
				is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
			}
		})
	}
}

// A value that could end its part of the dsn early is refused, never escaped
// by guess, and the refused key owns the dsn so nothing is assembled from it.
func TestMySQL_DSNPartsAreValidated(t *testing.T) {
	for _, tt := range []struct{ key, value string }{
		{"database.hostname", "db.internal.example/x"},
		{"database.hostname", "db host"},
		{"database.user", "dbz:secret"},
		{"database.user", "dbz@host"},
		{"database.port", "notaport"},
		{"database.port", "70000"},
		{"connect.timeout.ms", "ten"},
	} {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			is := is.New(t)
			cfg := strings.Replace(mysqlBase, "\n"+tt.key+"=", "\n#"+tt.key+"=", 1) + tt.key + "=" + tt.value + "\ndatabase.ssl.mode=disabled\ndatabase.include.list=shop\n"
			rc, p := mysqlRunConfig(t, cfg)
			e := entryFor(rc, tt.key)
			is.True(e.Blocking)
			is.Equal(e.Code, "kc.key_unsupported")
			is.Equal(setting(t, dsnLine, p), "${KC_MY_SOURCE_DSN}")
		})
	}
}

// The password, and a user or password that is a config-provider reference,
// reach the pipeline only inside the dsn variable the operator writes.
func TestMySQL_SecretsAreVariables(t *testing.T) {
	is := is.New(t)
	cfg := strings.NewReplacer(
		"database.user=dbz", "database.user=${file:/etc/kc/db.properties:user}",
		"database.password=PLACEHOLDER_SECRET_PW", "database.password=${file:/etc/kc/db.properties:password}",
	).Replace(mysqlBase) + "database.ssl.mode=disabled\ndatabase.include.list=shop\n"
	rc, p := mysqlRunConfig(t, cfg)
	is.Equal(setting(t, dsnLine, p), "${KC_MY_SOURCE_DSN}")
	is.Equal(connOut(t, rc, setting(t, dsnLine, p)), "{database.user}:{database.password}@tcp(db.internal.example:3306)/shop?tls=false")
	is.True(entryFor(rc, "database.user").Secret)
	is.True(entryFor(rc, "database.password").Secret)
}

func TestMySQL_Topic(t *testing.T) {
	is := is.New(t)
	rc, p := mysqlRun(t, "database.include.list=shop\n")
	topicLine := regexp.MustCompile(`(?m)^\s+topic: (.*)$`)
	is.Equal(setting(t, topicLine, p), `app.shop.{{ index .Metadata "opencdc.collection" }}`)
	e := entryFor(rc, "topic.prefix")
	is.Equal(e.Status, kcmigrate.StatusApproximated)
	is.True(e.Blocking)

	// The legacy name is the prefix too.
	rc, p = mysqlRunConfig(t, strings.Replace(mysqlBase, "topic.prefix=app", "database.server.name=old", 1)+"database.include.list=shop\n")
	is.Equal(setting(t, topicLine, p), `old.shop.{{ index .Metadata "opencdc.collection" }}`)
	is.True(strings.Contains(entryFor(rc, "database.server.name").Reason, "legacy name of topic.prefix"))

	// No prefix at all: Kafka Connect rejects the config, so the note blocks.
	rc, _ = mysqlRunConfig(t, strings.Replace(mysqlBase, "topic.prefix=app\n", "", 1)+"database.include.list=shop\n")
	n, ok := noteWith(rc, "mysql-pipeline/topic.prefix")
	is.True(ok && n.Blocking && n.Code == "kc.key_required")

	// A prefix that cannot be a topic name is refused, and no topic is written.
	rc, p = mysqlRunConfig(t, strings.Replace(mysqlBase, "topic.prefix=app", "topic.prefix=a{b}", 1)+"database.include.list=shop\n")
	is.True(entryFor(rc, "topic.prefix").Blocking)
	is.True(!strings.Contains(p, "opencdc.collection"))
}

// Every key that changes how a value is represented, or that shapes the
// Debezium envelope, blocks, whatever its value (invariant 6). The ones with a
// boolean default are translated only at the value Conduit shares.
func TestMySQL_ValueAndEnvelopeKeysBlock(t *testing.T) {
	for _, tt := range []struct {
		key, value string
		blocking   bool
	}{
		{"decimal.handling.mode", "precise", true},
		{"decimal.handling.mode", "string", true},
		{"time.precision.mode", "adaptive_time_microseconds", true},
		{"bigint.unsigned.handling.mode", "long", true},
		{"binary.handling.mode", "bytes", true},
		{"event.converting.failure.handling.mode", "warn", true},
		{"event.processing.failure.handling.mode", "skip", true},
		{"event.deserialization.failure.handling.mode", "fail", true},
		{"column.mask.with.5.chars", "shop.users.email", true},
		{"column.truncate.to.10.chars", "shop.users.bio", true},
		{"converters", "boolean", true},
		{"converters.boolean.type", "io.debezium.connect.converters.BooleanConverter", true},
		{"include.schema.changes", "true", true},
		{"include.schema.changes", "false", false},
		{"include.query", "true", true},
		{"include.query", "false", false},
		{"tombstones.on.delete", "true", true},
		{"tombstones.on.delete", "false", false},
		{"provide.transaction.metadata", "true", true},
		{"skip.messages.without.change", "true", true},
		{"skipped.operations", "u", true},
		{"skipped.operations", "t", false},
		{"column.exclude.list", "shop.users.email", true},
		{"column.include.list", "shop.users.id", true},
		{"message.key.columns", "shop.users:id", true},
		{"table.exclude.list", "shop.audit", true},
		{"database.exclude.list", "tmp", true},
		{"snapshot.select.statement.overrides", "shop.users", true},
		{"snapshot.select.statement.overrides.shop.users", "SELECT 1", true},
		{"signal.data.collection", "shop.debezium_signal", true},
		{"incremental.snapshot.chunk.size", "2048", true},
		{"gtid.source.includes", "abc", true},
		{"topic.delimiter", "_", true},
		{"topic.naming.strategy", "com.example.Custom", true},
		{"snapshot.query.mode", "custom", true},
		{"snapshot.locking.mode", "none", true},
		{"table.ignore.builtin", "false", true},
	} {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			is := is.New(t)
			rc, _ := mysqlRun(t, tt.key+"="+tt.value+"\n")
			e := entryFor(rc, tt.key)
			is.True(e.Code != "kc.key_unknown")
			is.Equal(e.Blocking, tt.blocking)
			if tt.blocking {
				is.True(e.Fix != "")
				is.Equal(e.Status, kcmigrate.StatusUnsupported)
			}
		})
	}
}

// The snapshot modes that start at the current binlog position, after a stored
// offset migrate does not import, never become snapshot.enabled=false.
func TestMySQL_SnapshotModes(t *testing.T) {
	snapshotEnabled := regexp.MustCompile(`(?m)^\s+snapshot.enabled: (.*)$`)
	for _, tt := range []struct {
		mode, code string
		blocking   bool
		enabled    string // want in the pipeline, "" for unset
	}{
		{"initial", "", false, `"true"`},
		{"always", "kc.key_approximated", true, ""}, // blocked: the key owns snapshot.enabled and leaves it unset (the source default is true)
		{"never", "kc.resume_unavailable", true, ""},
		{"schema_only", "kc.resume_unavailable", true, ""},
		{"no_data", "kc.resume_unavailable", true, ""},
		{"initial_only", "kc.key_unsupported", true, ""},
		{"when_needed", "kc.key_unsupported", true, ""},
		{"recovery", "kc.key_unsupported", true, ""},
		{"schema_only_recovery", "kc.key_unsupported", true, ""},
		{"configuration_based", "kc.key_unsupported", true, ""},
		{"custom", "kc.key_unsupported", true, ""},
		{"surprise", "kc.key_unsupported", true, ""},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			is := is.New(t)
			rc, p := mysqlRun(t, "snapshot.mode="+tt.mode+"\n")
			e := entryFor(rc, "snapshot.mode")
			is.Equal(e.Blocking, tt.blocking)
			is.Equal(e.Code, tt.code)
			m := snapshotEnabled.FindStringSubmatch(p)
			if tt.enabled == "" {
				is.True(m == nil)
			} else {
				is.True(m != nil && m[1] == tt.enabled)
			}
			is.True(!strings.Contains(p, "snapshot.enabled: \"false\""))
		})
	}
}

// The null-default note says Conduit writes NULL. The mysql source writes the
// zero value of the column type instead, so the note is not emitted for it;
// the class's blocking kc.output_shape_differs note states what is written.
func TestMySQL_NoNullDefaultNote(t *testing.T) {
	is := is.New(t)
	rc, _ := mysqlRunConfig(t, "name=my\nconnector.class=io.debezium.connector.mysql.MySqlConnector\n"+
		"database.hostname=db.internal.example\ndatabase.user=dbz\ndatabase.password=PLACEHOLDER_SECRET_PW\ntopic.prefix=app\n")
	for _, n := range rc.Notes {
		is.True(!strings.HasSuffix(n.Rule, "/notes/replace-null-with-default"))
	}
	n, ok := noteWith(rc, "debezium-mysql/notes/kc.output_shape_differs")
	is.True(ok && n.Blocking)
	is.True(strings.Contains(n.Reason, "NULL column becomes the zero value"))
	is.True(strings.Contains(n.Reason, "DECIMAL and NUMERIC become double"))
}

// pinnedMySQLSpec is the specification of conduit-connector-mysql at tag
// v0.6.0 (its connector.yaml says version v0.4.0; the file is the tag's).
type pinnedSpec struct {
	Specification struct {
		Source      pinnedRole `yaml:"source"`
		Destination pinnedRole `yaml:"destination"`
	} `yaml:"specification"`
}

type pinnedRole struct {
	Parameters []struct {
		Name        string `yaml:"name"`
		Validations []struct {
			Type string `yaml:"type"`
		} `yaml:"validations"`
	} `yaml:"parameters"`
}

func loadPinnedMySQL(t *testing.T) pinnedSpec {
	t.Helper()
	b, err := os.ReadFile("../emit/testdata/mysql-v0.6.0.connector.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var s pinnedSpec
	if err := yaml.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (r pinnedRole) names() map[string]bool {
	out := map[string]bool{}
	for _, p := range r.Parameters {
		out[p.Name] = true
	}
	return out
}

func (r pinnedRole) required() []string {
	var out []string
	for _, p := range r.Parameters {
		for _, v := range p.Validations {
			if v.Type == "required" {
				out = append(out, p.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// TestStandaloneSpecs_MySQL pins what the Debezium MySQL rules rely on to the
// specification of the connector they were written against: the required
// settings table of this package, and every setting a rule or finisher writes
// to the mysql source. A connector release that renames one fails this test
// when its spec is re-pinned.
func TestStandaloneSpecs_MySQL(t *testing.T) {
	is := is.New(t)
	spec := loadPinnedMySQL(t)
	for role, pr := range map[string]pinnedRole{"source": spec.Specification.Source, "destination": spec.Specification.Destination} {
		got, ok := StandaloneRequired(pluginMySQL, role)
		is.True(ok)
		is.Equal(got, pr.required())
	}

	src := spec.Specification.Source.names()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, ref := range e.Actions() {
		if len(ref.Emits) == 0 || ref.Emits[0].Plugin != "mysql" {
			continue
		}
		for _, em := range ref.Emits {
			if em.Plugin != "mysql" || ref.Action.Args["side"] != em.Role {
				continue
			}
			var name string
			switch ref.Action.Kind {
			case emit.KindSetting, emit.KindList:
				name = ref.Action.Args["name"]
			case emit.KindMySQLDSN, emit.KindMySQLDatabase:
				name = settingDSN
			case emit.KindMySQLTables:
				name = "tables"
			default:
				continue
			}
			checked++
			is.True(src[name]) // a setting the pinned mysql source has
		}
	}
	is.True(checked >= 10) // the walk found the family's rules
	// What the finisher writes to the source directly.
	for _, name := range []string{settingDSN, settingTables} {
		is.True(src[name])
	}
}

// --accept-gaps alone does not accept the Debezium MySQL output-shape note,
// which states silent NULL and DECIMAL coercion: the run fails and the
// pipeline stays stopped. Naming the code accepts it, and the report lists it.
// Another family's note of the same code stays under --accept-gaps alone.
func TestMySQL_OutputShapeNeedsNamedAcceptance(t *testing.T) {
	const shape = "kc.output_shape_differs"
	cfg := mysqlBase + "database.include.list=shop\ndatabase.ssl.mode=disabled\ntable.include.list=shop.orders\n"
	run := func(config string, accept bool, codes ...string) (Result, kcmigrate.ReportConnector) {
		e, err := rules.Builtin()
		if err != nil {
			t.Fatal(err)
		}
		res, err := Run(context.Background(), e, withValidator(Request{
			ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: accept, AcceptCodes: codes,
			Inputs: []kcmigrate.Input{in("my.properties", config)},
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res, res.Report.Connectors[0]
	}
	hasShape := func(res Result) bool {
		for _, g := range res.Report.AcceptedGaps {
			if g.Code == shape {
				return true
			}
		}
		return false
	}

	is := is.New(t)
	res, rc := run(cfg, true) // blanket
	is.True(!res.OK)
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
	is.True(!hasShape(res))

	res, rc = run(cfg, true, "kc.key_conflict") // another code does not help
	is.True(!res.OK)
	is.True(!hasShape(res))
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)

	res, _ = run(cfg, false, shape) // a name without --accept-gaps accepts nothing
	is.True(!res.OK)

	res, rc = run(cfg, true, shape)
	is.True(hasShape(res))
	// Other blocking notes (the connector's required settings) are still
	// accepted by --accept-gaps in the same run.
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineRunning)
	is.True(res.OK)

	// The Postgres family's output-shape note (the OpenCDC pipeline of a
	// connector with transforms) is unchanged: --accept-gaps alone accepts it.
	is.True(!NeedsNamedAcceptance(kcmigrate.Note{Code: shape, Rule: "debezium-postgres/notes/" + shape, Blocking: true}))
	// A Debezium Postgres pipeline without transforms is written in Debezium
	// mode and starts at its own slot: that note needs its own name (#3683).
	res, rc = pgRunResult(t, true)
	is.True(!res.OK)
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
}

func pgRunResult(t *testing.T, accept bool) (Result, kcmigrate.ReportConnector) {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: accept,
		Inputs: []kcmigrate.Input{in("pg.properties", pgBase+"table.include.list=public.orders\n")},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return res, res.Report.Connectors[0]
}
