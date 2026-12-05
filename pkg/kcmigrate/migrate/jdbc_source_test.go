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
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

const jdbcClass = "io.confluent.connect.jdbc.JdbcSourceConnector"

const (
	jdbcPG = "name=my\nconnector.class=" + jdbcClass + "\n" +
		"connection.url=jdbc:postgresql://pg.internal.example:5432/shop\nconnection.user=conduit\n" +
		"connection.password=PLACEHOLDER_SECRET_PW\nmode=bulk\ntopic.prefix=shop-\n" +
		"key.converter=org.apache.kafka.connect.json.JsonConverter\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\n"
	jdbcMySQL = "name=my\nconnector.class=" + jdbcClass + "\n" +
		"connection.url=jdbc:mysql://mysql.internal.example:3306/shop?sslMode=DISABLED\nconnection.user=conduit\n" +
		"connection.password=PLACEHOLDER_SECRET_PW\nmode=bulk\ntopic.prefix=shop-\ncatalog.pattern=shop\n" +
		"key.converter=org.apache.kafka.connect.json.JsonConverter\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\n"
)

// jdbcRun migrates config (replacing the first line holding a key of
// override, by key) and returns the connector's report and its pipeline file.
func jdbcRun(t *testing.T, config string, accept bool, codes ...string) (Result, kcmigrate.ReportConnector, string) {
	t.Helper()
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
	p := file(res, "pipelines/my.yaml")
	checkPipeline(t, p)
	return res, res.Report.Connectors[0], p
}

// withKeys replaces or adds keys of a properties config.
func withKeys(config string, kv ...string) string {
	lines := strings.Split(strings.TrimRight(config, "\n"), "\n")
	for i := 0; i < len(kv); i += 2 {
		found := false
		for j, l := range lines {
			if strings.HasPrefix(l, kv[i]+"=") {
				lines[j], found = kv[i]+"="+kv[i+1], true
			}
		}
		if !found {
			lines = append(lines, kv[i]+"="+kv[i+1])
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func sourcePlugin(p string) string {
	m := regexp.MustCompile(`(?m)^\s+plugin: (\S+)$`).FindAllStringSubmatch(p, -1)
	return m[0][1]
}

// The class has two sources, chosen by the database in connection.url, and the
// connection string is built from parsed parts: a Postgres URL, a MySQL dsn
// whose tls the url decided. The password makes either one variable, and the
// report gives its shape with a placeholder for the password.
func TestJDBCSource_DialectAndConnectionString(t *testing.T) {
	is := is.New(t)

	rc, p := func() (kcmigrate.ReportConnector, string) {
		_, rc, p := jdbcRun(t, withKeys(jdbcPG, "table.whitelist", "public.orders"), false)
		return rc, p
	}()
	is.Equal(sourcePlugin(p), "builtin:postgres")
	is.Equal(rc.Target.Source, "builtin:postgres")
	got := setting(t, urlLine, p)
	is.Equal(got, "${KC_MY_SOURCE_URL}")
	is.Equal(connOut(t, rc, got), "postgres://conduit:{connection.password}@pg.internal.example:5432/shop?search_path=public")
	is.True(!strings.Contains(p, "PLACEHOLDER_SECRET_PW"))
	is.Equal(entryFor(rc, "connection.password").Target.Env, "KC_MY_SOURCE_URL")

	rc, p = func() (kcmigrate.ReportConnector, string) {
		_, rc, p := jdbcRun(t, withKeys(jdbcMySQL, "table.whitelist", "orders"), false)
		return rc, p
	}()
	is.Equal(sourcePlugin(p), "mysql")
	is.Equal(rc.Target.Source, "mysql")
	is.Equal(setting(t, dsnLine, p), "${KC_MY_SOURCE_DSN}")
	is.Equal(connOut(t, rc, setting(t, dsnLine, p)), "conduit:{connection.password}@tcp(mysql.internal.example:3306)/shop?tls=false")
	is.Equal(setting(t, tablesLine, p), "^orders$")
}

// MySQL TLS is decided only by the url disabling it: otherwise the dsn's tls is
// the operator's to write (the dsn is one variable) and a blocking note says why, so no pipeline starts with a
// transport the migration chose (go-sql-driver's default is plaintext).
func TestJDBCSource_MySQLTLSIsAVariableUnlessDisabled(t *testing.T) {
	is := is.New(t)
	_, rc, p := jdbcRun(t, withKeys(jdbcMySQL, "connection.url", "jdbc:mysql://mysql.internal.example:3306/shop", "table.whitelist", "orders"), false)
	is.Equal(connOut(t, rc, setting(t, dsnLine, p)), "conduit:{connection.password}@tcp(mysql.internal.example:3306)/shop?tls={tls: true, skip-verify, preferred or false}")
	n, ok := noteWith(rc, "jdbc-source-pipeline/tls")
	is.True(ok)
	is.True(n.Blocking)
}

// Postgres sslmode is passed through when it is a libpq mode; any other
// parameter of the url blocks, since a driver parameter can change what is read
// or how the connection is secured.
func TestJDBCSource_URLParameters(t *testing.T) {
	tests := []struct {
		name, url string
		want      string // shape of the url variable (connOut), when translated
		reason    string // substring of the connection.url reason, when blocking
	}{
		{
			name: "sslmode", url: "jdbc:postgresql://pg.internal.example/shop?sslmode=verify-full",
			want: "postgres://conduit:{connection.password}@pg.internal.example:5432/shop?search_path=public&sslmode=verify-full",
		},
		{name: "bad sslmode", url: "jdbc:postgresql://pg.internal.example/shop?sslmode=bogus", reason: "sslmode is not one of"},
		{name: "ssl", url: "jdbc:postgresql://pg.internal.example/shop?ssl=true", reason: "driver parameters with no equivalent (ssl)"},
		{name: "currentSchema", url: "jdbc:postgresql://pg.internal.example/shop?currentSchema=other", reason: "(currentSchema)"},
		{name: "timezone", url: "jdbc:postgresql://pg.internal.example/shop?options=-c%20TimeZone=UTC", reason: "(options)"},
		{name: "no database", url: "jdbc:postgresql://pg.internal.example/", reason: "database is empty"},
		{name: "two hosts", url: "jdbc:postgresql://a.internal.example,b.internal.example/shop", reason: "several hosts"},
		{name: "no slashes", url: "jdbc:postgresql:shop", reason: "is not of the form"},
		{name: "authority credentials", url: "jdbc:postgresql://u:p@pg.internal.example/shop", reason: "credentials in its authority"},
		{name: "host injection", url: "jdbc:postgresql://pg.internal.example%2F@evil.internal.example/shop", reason: "credentials in its authority"},
		{name: "ipv6", url: "jdbc:postgresql://[::1]/shop", reason: "IPv6"},
		{name: "fragment", url: "jdbc:postgresql://pg.internal.example/shop#x", reason: "fragment"},
		{name: "space", url: "jdbc:postgresql://pg.internal.example/shop db", reason: "whitespace"},
		{name: "bad port", url: "jdbc:postgresql://pg.internal.example:99999/shop", reason: "port is not a port number"},
		{name: "repeated parameter", url: "jdbc:postgresql://pg.internal.example/shop?sslmode=require&sslmode=disable", reason: "repeats"},
		{name: "mariadb", url: "jdbc:mariadb://pg.internal.example/shop", reason: "does not name a PostgreSQL or MySQL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			_, rc, p := jdbcRun(t, withKeys(jdbcPG, "connection.url", tt.url, "table.whitelist", "public.orders"), false)
			e := entryFor(rc, "connection.url")
			if tt.reason == "" {
				is.Equal(e.Status, kcmigrate.StatusTranslated)
				is.True(!e.Blocking)
				is.Equal(connOut(t, rc, setting(t, urlLine, p)), tt.want)
				return
			}
			is.True(e.Blocking)
			is.Equal(e.Code, "kc.key_unsupported")
			is.True(strings.Contains(e.Reason, tt.reason))
			// Nothing of the url reaches the pipeline: url is a variable.
			is.True(strings.Contains(setting(t, urlLine, p), "${KC_MY_SOURCE_URL}") || strings.Contains(e.Reason, "does not name"))
			is.True(!strings.Contains(p, "evil.internal.example"))
		})
	}
}

// Credential-derived values are validated once, centrally (emit.RefuseConnectionPart),
// for both dialects and for both ways a value arrives: connection.user and
// connection.password, or a user and password parameter of connection.url,
// decoded. A hostile value is a blocking entry and nothing of it reaches the
// pipeline, the report or the connection string's host.
func TestJDBCSource_HostileCredentialsAreRefused(t *testing.T) {
	hostile := []struct{ name, raw, encoded string }{
		{"at host port path fragment", "a@evil.internal.example:5432/x#", "a%40evil.internal.example%3A5432%2Fx%23"},
		{"percent encoded at", "a%40b", "a%2540b"},
		{"decoded at", "a@b", "a%40b"},
		{"space", "a b", "a%20b"},
		{"newline", "a\nb", "a%0Ab"},
		{"tab", "a\tb", "a%09b"},
		{"colon", "a:b", "a%3Ab"},
		{"slash", "a/b", "a%2Fb"},
		{"question mark", "a?b=c", "a%3Fb%3Dc"},
		{"hash", "a#b", "a%23b"},
		{"variable reference inside", "a${B}c", "a%24%7BB%7Dc"},
		{"quote", "a'b", "a%27b"},
		{"placeholder", "KCMIGRATEPHUSERx", "KCMIGRATEPHUSERx"},
	}
	bases := map[string]struct{ cfg, urlKey, secretWord string }{
		"postgresql": {withKeys(jdbcPG, "table.whitelist", "public.orders"), "jdbc:postgresql://pg.internal.example:5432/shop", "pg.internal.example"},
		"mysql":      {withKeys(jdbcMySQL, "table.whitelist", "orders"), "jdbc:mysql://mysql.internal.example:3306/shop?sslMode=DISABLED", "mysql.internal.example"},
	}
	for dialect, base := range bases {
		for _, h := range hostile {
			// A marker makes the value findable in the output without matching prose.
			h.raw, h.encoded = "ZQX"+h.raw, "ZQX"+h.encoded
			t.Run(dialect+"/user/"+h.name, func(t *testing.T) {
				is := is.New(t)
				res, rc, p := jdbcRun(t, withKeysRaw(base.cfg, "connection.user", h.raw), true)
				e := entryFor(rc, "connection.user")
				is.True(e.Blocking)
				is.Equal(e.Code, "kc.key_unsupported")
				assertNothingHostile(t, res, p, h.raw, h.encoded)
			})
			t.Run(dialect+"/url user param/"+h.name, func(t *testing.T) {
				is := is.New(t)
				sep := "?"
				if strings.Contains(base.urlKey, "?") {
					sep = "&"
				}
				cfg := withKeysRaw(base.cfg, "connection.url", base.urlKey+sep+"user="+h.encoded, "connection.user", "")
				cfg = strings.ReplaceAll(cfg, "connection.user=\n", "")
				res, rc, p := jdbcRun(t, cfg, true)
				e := entryFor(rc, "connection.url")
				is.True(e.Blocking)
				is.Equal(e.Code, "kc.key_unsupported")
				assertNothingHostile(t, res, p, h.raw, h.encoded)
			})
		}
		// A password with a delimiter becomes a variable only when it is safe.
		for _, pw := range []string{"p@ss", "p:ss", "p/ss", "p?ss", "p#ss", "p%ss", "p ss", "p\nss"} {
			pw := "ZQX" + pw
			t.Run(dialect+"/password/"+strings.NewReplacer("\n", "NL", " ", "SP").Replace(pw), func(t *testing.T) {
				is := is.New(t)
				res, rc, p := jdbcRun(t, withKeysRaw(base.cfg, "connection.password", pw), true)
				e := entryFor(rc, "connection.password")
				is.True(e.Blocking)
				assertNothingHostile(t, res, p, pw, url.QueryEscape(pw))
			})
		}
	}
}

// withKeysRaw is withKeys for a value that may hold a newline: it is written
// as a properties escape, so the key stays one line and Kafka Connect's
// property parser yields the raw value.
func withKeysRaw(config string, kv ...string) string {
	esc := make([]string, len(kv))
	for i, s := range kv {
		if i%2 == 1 {
			s = strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\t", "\\t").Replace(s)
		}
		esc[i] = s
	}
	return withKeys(config, esc...)
}

func assertNothingHostile(t *testing.T, res Result, pipeline, raw, encoded string) {
	t.Helper()
	is := is.New(t)
	rep, err := json.Marshal(res.Report)
	if err != nil {
		t.Fatal(err)
	}
	hostile := []string{raw, encoded}
	if strings.Contains(raw, "evil") {
		hostile = append(hostile, "evil.internal.example")
	}
	all := pipeline + string(rep)
	for _, f := range res.Files {
		all += string(f.Content)
	}
	for _, h := range hostile {
		if h == "" || len(h) < 3 {
			continue
		}
		is.True(!strings.Contains(all, h)) // the hostile value is nowhere in the output
	}
	// The host of the connection string, when one is written at all, is unchanged.
	for _, m := range urlLine.FindAllStringSubmatch(pipeline, -1) {
		if strings.HasPrefix(m[1], "postgres://") {
			u, err := url.Parse(m[1])
			if err != nil {
				continue // a variable
			}
			is.Equal(u.Hostname(), "pg.internal.example")
		}
	}
	for _, m := range dsnLine.FindAllStringSubmatch(pipeline, -1) {
		is.True(strings.Contains(m[1], "@tcp(mysql.internal.example:3306)/shop") || strings.HasPrefix(m[1], "${"))
	}
}

// A safe user and password in the url's parameters are used as if they were
// connection.user and connection.password: the user is validated, the password
// makes the url one variable, and its shape is rebuilt without them. A
// parameter that disagrees with the key is a conflict, never a guess.
func TestJDBCSource_URLCredentials(t *testing.T) {
	is := is.New(t)
	cfg := withKeys(jdbcPG, "connection.url", "jdbc:postgresql://pg.internal.example:5432/shop?user=bob&password=PLACEHOLDER_SECRET_URL", "table.whitelist", "public.orders")
	cfg = strings.ReplaceAll(strings.ReplaceAll(cfg, "connection.user=conduit\n", ""), "connection.password=PLACEHOLDER_SECRET_PW\n", "")
	res, rc, p := jdbcRun(t, cfg, false)
	is.Equal(setting(t, urlLine, p), "${KC_MY_SOURCE_URL}")
	is.Equal(connOut(t, rc, setting(t, urlLine, p)), "postgres://bob:{connection.url password parameter}@pg.internal.example:5432/shop?search_path=public")
	is.True(!strings.Contains(p, "PLACEHOLDER_SECRET_URL"))
	e := entryFor(rc, "connection.url")
	is.True(e.Secret)
	is.Equal(e.Target.Env, "KC_MY_SOURCE_URL")
	is.True(!strings.Contains(jsonOf(t, res.Report), "PLACEHOLDER_SECRET_URL"))

	// Disagreeing user.
	cfg = withKeys(jdbcPG, "connection.url", "jdbc:postgresql://pg.internal.example:5432/shop?user=bob", "table.whitelist", "public.orders")
	_, rc, _ = jdbcRun(t, cfg, false)
	e = entryFor(rc, "connection.url")
	is.True(e.Blocking)
	is.Equal(e.Code, "kc.key_conflict")
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A user or password that is a whole config-provider reference is not known
// to migrate, the user too: the connection string is one variable, and nothing
// of the reference's value is guessed.
func TestJDBCSource_ReferencesAreVariables(t *testing.T) {
	is := is.New(t)
	cfg := withKeys(jdbcPG, "connection.user", "${file:/etc/kc/db.properties:user}", "connection.password", "${file:/etc/kc/db.properties:password}", "table.whitelist", "public.orders")
	_, rc, p := jdbcRun(t, cfg, false)
	is.Equal(setting(t, urlLine, p), "${KC_MY_SOURCE_URL}")
	is.Equal(connOut(t, rc, setting(t, urlLine, p)), "postgres://{connection.user}:{connection.password}@pg.internal.example:5432/shop?search_path=public")
	is.True(entryFor(rc, "connection.user").Secret)
	is.True(!strings.Contains(p, "/etc/kc"))

	cfg = withKeys(jdbcMySQL, "connection.user", "${file:/etc/kc/db.properties:user}", "table.whitelist", "orders")
	_, rc, p = jdbcRun(t, cfg, false)
	is.Equal(connOut(t, rc, setting(t, dsnLine, p)), "{connection.user}:{connection.password}@tcp(mysql.internal.example:3306)/shop?tls=false")
}

// Without a user the source would connect as the user the client library picks
// from its environment, which is not the connector's user.
func TestJDBCSource_NoUserBlocks(t *testing.T) {
	is := is.New(t)
	cfg := strings.ReplaceAll(withKeys(jdbcPG, "table.whitelist", "public.orders"), "connection.user=conduit\n", "")
	_, rc, p := jdbcRun(t, cfg, false)
	n, ok := noteWith(rc, "jdbc-source-pipeline/connection.user")
	is.True(ok)
	is.True(n.Blocking)
	is.True(!strings.Contains(p, "postgres://")) // no url without a user
}

// The table selector. Postgres goes through the pg-tables kind after bare names
// are qualified with a literal schema.pattern; MySQL entries are anchored,
// case-sensitive patterns over the url's database. What cannot be expressed
// exactly blocks and leaves tables unset: never a wider or different set.
func TestJDBCSource_Tables(t *testing.T) {
	tests := []struct {
		name    string
		dialect string
		extra   []string // key, value pairs
		tables  string   // want, when translated
		path    string   // want search_path in the url (Postgres)
		reason  string   // a substring of the blocking reason
	}{
		{name: "pg qualified", dialect: "pg", extra: []string{"table.whitelist", "public.orders, public.items"}, tables: "orders,items", path: "public"},
		{name: "pg bare with schema.pattern", dialect: "pg", extra: []string{"table.whitelist", "orders", "schema.pattern", "sales"}, tables: "orders", path: "sales"},
		{name: "pg bare, no schema", dialect: "pg", extra: []string{"table.whitelist", "orders"}, reason: "bare table name"},
		{name: "pg bare, underscore schema pattern", dialect: "pg", extra: []string{"table.whitelist", "orders", "schema.pattern", "my_schema"}, reason: "bare table name"},
		{name: "pg entry outside schema.pattern", dialect: "pg", extra: []string{"table.whitelist", "other.orders", "schema.pattern", "public"}, reason: "outside schema.pattern"},
		{name: "pg two schemas", dialect: "pg", extra: []string{"table.whitelist", "a.orders,b.orders"}, reason: "more than one schema"},
		{name: "pg uppercase", dialect: "pg", extra: []string{"table.whitelist", "public.Orders"}, reason: "uppercase"},
		{name: "pg include.list literal", dialect: "pg", extra: []string{"table.include.list", "public.orders"}, tables: "orders", path: "public"},
		{name: "pg include.list bare", dialect: "pg", extra: []string{"table.include.list", "orders"}, reason: "no schema"},
		{name: "pg include.list regex", dialect: "pg", extra: []string{"table.include.list", "public.order.*"}, reason: "more than one dot"},
		{name: "pg include.list regex alt", dialect: "pg", extra: []string{"table.include.list", "public.(a|b)"}, reason: "not a plain schema.table"},
		{name: "pg system table", dialect: "pg", extra: []string{"table.whitelist", "public.pg_class"}, reason: "pg_"},
		{name: "pg empty", dialect: "pg", extra: []string{"table.whitelist", ""}, reason: "is empty"},
		{name: "pg with a query", dialect: "pg", extra: []string{"table.whitelist", "public.orders", "query", "SELECT 1"}, reason: "custom query"},
		{name: "mysql bare with catalog", dialect: "mysql", extra: []string{"table.whitelist", "orders, Items"}, tables: "^orders$,^Items$"},
		{name: "mysql qualified", dialect: "mysql", extra: []string{"table.whitelist", "shop.orders"}, tables: "^orders$"},
		{name: "mysql qualified, no catalog.pattern", dialect: "mysql", extra: []string{"table.whitelist", "shop.orders", "catalog.pattern", ""}, tables: "^orders$"},
		{name: "mysql bare, wildcard catalog.pattern", dialect: "mysql", extra: []string{"table.whitelist", "orders", "catalog.pattern", "shop_db"}, reason: "bare table name"},
		{name: "mysql bare, other catalog.pattern", dialect: "mysql", extra: []string{"table.whitelist", "orders", "catalog.pattern", "crm"}, reason: "bare table name"},
		{name: "mysql other database", dialect: "mysql", extra: []string{"table.whitelist", "crm.orders"}, reason: "outside the database"},
		{name: "mysql bare, no catalog.pattern", dialect: "mysql", extra: []string{"table.whitelist", "orders", "catalog.pattern", ""}, reason: "bare table name"},
		{name: "mysql include.list regex", dialect: "mysql", extra: []string{"table.include.list", "shop.order.*"}, reason: "not a literal table name"},
		{name: "mysql include.list bare", dialect: "mysql", extra: []string{"table.include.list", "orders"}, reason: "no database"},
		{name: "mysql dash in name", dialect: "mysql", extra: []string{"table.whitelist", "my-table"}, reason: "not a literal table name"},
		{name: "mysql empty element", dialect: "mysql", extra: []string{"table.whitelist", "a,,b"}, reason: "empty element"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			base := jdbcPG
			if tt.dialect == "mysql" {
				base = jdbcMySQL
			}
			cfg := withKeys(base, tt.extra...)
			if i := slices.Index(tt.extra, "catalog.pattern"); i >= 0 && tt.extra[i+1] == "" {
				cfg = strings.ReplaceAll(cfg, "catalog.pattern=\n", "")
			}
			key := tt.extra[0]
			_, rc, p := jdbcRun(t, cfg, false)
			e := entryFor(rc, key)
			if tt.reason != "" {
				is.True(e.Blocking)
				is.True(strings.Contains(e.Reason, tt.reason))
				is.True(e.Status == kcmigrate.StatusUnsupported)
				is.True(e.Target == nil)
				is.True(!tablesLine.MatchString(p) || strings.Contains(setting(t, tablesLine, p), "${KC_")) // never written
				return
			}
			is.Equal(e.Status, kcmigrate.StatusTranslated)
			is.True(!e.Blocking)
			is.Equal(setting(t, tablesLine, p), tt.tables)
			if tt.dialect == "pg" {
				is.True(strings.Contains(connOut(t, rc, setting(t, urlLine, p)), "search_path="+tt.path))
			}
			// MySQL: the source reads each entry as an unanchored Go regexp over bare
			// table names (source.go processTableRule, v0.6.0), so anchoring is what
			// keeps "orders" from selecting "orders_archive" (invariant 3, no widening).
			if tt.dialect == "mysql" {
				for _, pat := range strings.Split(tt.tables, ",") {
					re := regexp.MustCompile(pat)
					bare := strings.TrimSuffix(strings.TrimPrefix(pat, "^"), "$")
					is.True(re.MatchString(bare))
					is.True(!re.MatchString(bare + "_archive"))
					is.True(!re.MatchString("x" + bare))
					is.True(!re.MatchString(strings.ToUpper(bare)) || strings.ToUpper(bare) == bare) // case-sensitive, as the connector
				}
			}
		})
	}
}

// With no selector the connector reads every table and discovers new ones; the
// source resolves tables once. MySQL gets tables "*" with a blocking note,
// Postgres none (its "*" lists only the public schema), and with a custom query
// the query itself blocks.
func TestJDBCSource_NoSelector(t *testing.T) {
	is := is.New(t)
	_, rc, p := jdbcRun(t, jdbcMySQL, false)
	is.Equal(strings.Trim(setting(t, tablesLine, p), `'"`), "*")
	n, ok := noteWith(rc, "jdbc-source-pipeline/tables")
	is.True(ok)
	is.True(n.Blocking)

	_, rc, p = jdbcRun(t, jdbcPG, false)
	n, ok = noteWith(rc, "jdbc-source-pipeline/tables")
	is.True(ok)
	is.True(n.Blocking)
	is.True(strings.Contains(setting(t, tablesLine, p), "${KC_MY_SOURCE_TABLES}")) // a required variable, never "*"

	_, rc, _ = jdbcRun(t, withKeys(jdbcPG, "query", "SELECT 1"), false)
	is.True(entryFor(rc, "query").Blocking)
	_, ok = noteWith(rc, "jdbc-source-pipeline/tables")
	is.True(!ok)
}

// Every mode is snapshot plus change capture and blocks as approximated; the
// notes of every config carry the output-shape difference.
func TestJDBCSource_Modes(t *testing.T) {
	for _, mode := range []string{"bulk", "incrementing", "timestamp", "timestamp+incrementing"} {
		t.Run(mode, func(t *testing.T) {
			is := is.New(t)
			_, rc, _ := jdbcRun(t, withKeys(jdbcPG, "mode", mode, "table.whitelist", "public.orders"), false)
			e := entryFor(rc, "mode")
			is.Equal(e.Status, kcmigrate.StatusApproximated)
			is.True(e.Blocking)
			is.Equal(e.Code, "kc.key_approximated")
			_, ok := noteWith(rc, "jdbc-source/notes/kc.output_shape_differs")
			is.True(ok)
		})
	}
	is := is.New(t)
	_, rc, _ := jdbcRun(t, withKeys(jdbcPG, "mode", "", "table.whitelist", "public.orders"), false)
	is.True(entryFor(rc, "mode").Blocking)
	is.Equal(entryFor(rc, "mode").Status, kcmigrate.StatusUnsupported)

	// An absent mode is a required key.
	cfg := strings.ReplaceAll(withKeys(jdbcPG, "table.whitelist", "public.orders"), "mode=bulk\n", "")
	_, rc, _ = jdbcRun(t, cfg, false)
	n, ok := noteWith(rc, "jdbc-source-pipeline/mode")
	is.True(ok)
	is.True(n.Blocking)
	is.Equal(n.Code, "kc.key_required")
}

// Keys that change which rows are read, or that the migration cannot express,
// are blocking and never dropped; tuning keys are reported without blocking.
func TestJDBCSource_KeysAreClassified(t *testing.T) {
	blocking := map[string]string{
		"query": "SELECT 1", "query.masked": "SELECT 1", "query.suffix": "LIMIT 1",
		"table.blacklist": "a", "table.exclude.list": "a", "timestamp.initial": "-1",
		"table.types": "TABLE,VIEW", "csfle.enabled": "true", "jdbc.credentials.provider.class": "com.example.Custom",
		"jdbc.credentials.provider.custom.x": "1", "connection.loginTimeout": "10", "dialect.name": "OracleDatabaseDialect",
		"schema.pattern": "my_schema", "batch.max.rows": "zero", "mode": "weird",
	}
	for k, v := range blocking {
		t.Run("blocking/"+k, func(t *testing.T) {
			is := is.New(t)
			cfg := withKeys(jdbcPG, k, v, "table.whitelist", "public.orders")
			if k == "schema.pattern" {
				cfg = withKeys(jdbcPG, k, v, "table.whitelist", "public.orders")
			}
			_, rc, _ := jdbcRun(t, cfg, false)
			e := entryFor(rc, k)
			is.True(e.Blocking)
			is.True(e.Status != kcmigrate.StatusTranslated)
			is.True(e.Fix != "")
		})
	}
	for _, k := range []string{"poll.interval.ms", "poll.linger.ms", "connection.attempts", "connection.backoff.ms", "table.poll.interval.ms", "timestamp.delay.interval.ms", "incrementing.column.name", "timestamp.column.name", "numeric.mapping", "db.timezone", "timestamp.granularity", "quote.sql.identifiers", "max.buffer.size", "query.retry.attempts", "transaction.isolation.mode"} {
		t.Run("reported/"+k, func(t *testing.T) {
			is := is.New(t)
			_, rc, _ := jdbcRun(t, withKeys(jdbcPG, k, "1", "table.whitelist", "public.orders"), false)
			e := entryFor(rc, k)
			is.Equal(e.Status, kcmigrate.StatusUnsupported)
			is.True(!e.Blocking)
		})
	}
	is := is.New(t)
	_, rc, p := jdbcRun(t, withKeys(jdbcPG, "batch.max.rows", "250", "table.whitelist", "public.orders", "validate.non.null", "false", "dialect.name", "PostgreSqlDatabaseDialect", "table.types", "table", "csfle.enabled", "False"), false)
	is.Equal(setting(t, fetchLine, p), `"250"`)
	for _, k := range []string{"validate.non.null", "dialect.name", "table.types", "csfle.enabled"} {
		is.Equal(entryFor(rc, k).Status, kcmigrate.StatusTranslated)
	}
	_, rc, _ = jdbcRun(t, withKeys(jdbcMySQL, "dialect.name", "PostgreSqlDatabaseDialect", "table.whitelist", "orders"), false)
	is.True(entryFor(rc, "dialect.name").Blocking)
}

var fetchLine = regexp.MustCompile(`(?m)^\s+snapshot\.fetchSize: (.*)$`)

// The topic is <prefix><bare table name>; with a custom query it is the
// prefix. An empty prefix is allowed, and a prefix a topic name cannot hold
// blocks.
func TestJDBCSource_Topic(t *testing.T) {
	is := is.New(t)
	topic := regexp.MustCompile(`(?m)^\s+topic: (.*)$`)
	_, _, p := jdbcRun(t, withKeys(jdbcPG, "table.whitelist", "public.orders"), false)
	is.Equal(strings.Trim(setting(t, topic, p), `'"`), `shop-{{ index .Metadata "opencdc.collection" }}`)
	_, _, p = jdbcRun(t, withKeys(jdbcPG, "table.whitelist", "public.orders", "topic.prefix", ""), false)
	is.Equal(strings.Trim(setting(t, topic, p), `'"`), `{{ index .Metadata "opencdc.collection" }}`)
	_, rc, _ := jdbcRun(t, withKeys(jdbcPG, "topic.prefix", "a b"), false)
	is.True(entryFor(rc, "topic.prefix").Blocking)
	_, rc, _ = jdbcRun(t, withKeys(jdbcPG, "query", "SELECT 1", "topic.prefix", "orders-q"), false)
	is.True(entryFor(rc, "topic.prefix").Status == kcmigrate.StatusTranslated)
	_, rc, _ = jdbcRun(t, withKeys(jdbcPG, "query", "SELECT 1", "topic.prefix", ""), false)
	is.True(entryFor(rc, "topic.prefix").Blocking)

	// A missing prefix is a required key.
	cfg := strings.ReplaceAll(jdbcPG, "topic.prefix=shop-\n", "")
	_, rc, _ = jdbcRun(t, cfg, false)
	_, ok := noteWith(rc, "require-key/topic.prefix")
	is.True(ok)
}

// A database other than PostgreSQL or MySQL has no source: connection.url and
// every key that would be written for it block, with the class-level code, and
// nothing is configured.
func TestJDBCSource_OtherDatabases(t *testing.T) {
	for _, u := range []string{"jdbc:oracle:thin:@db.internal.example:1521/ORCL", "jdbc:sqlserver://db.internal.example:1433;databaseName=demo", "jdbc:sqlite:test.db", "jdbc:mariadb://db.internal.example/shop", "jdbc:postgresql", "postgresql://db.internal.example/shop", "${file:/etc/kc/db.properties:url}", ""} {
		t.Run(u, func(t *testing.T) {
			is := is.New(t)
			cfg := withKeys(jdbcPG, "connection.url", u, "table.whitelist", "orders")
			if u == "" {
				cfg = strings.ReplaceAll(cfg, "connection.url=\n", "")
			}
			_, rc, p := jdbcRun(t, cfg, true)
			if u == "" {
				return
			}
			e := entryFor(rc, "connection.url")
			is.True(e.Blocking)
			is.Equal(e.Status, kcmigrate.StatusUnsupported)
			for _, k := range []string{"table.whitelist", "connection.user", "connection.password"} {
				is.True(entryFor(rc, k).Blocking)      // not reported as translated with nothing behind it
				is.True(entryFor(rc, k).Target == nil) // and not written
			}
			if strings.HasPrefix(u, "jdbc:postgresql") && u != "jdbc:postgresql" {
				return
			}
			is.True(!strings.Contains(p, "db.internal.example"))
			n, ok := noteWith(rc, "jdbc-source-pipeline/database")
			if strings.HasPrefix(u, "jdbc:") && !strings.HasPrefix(u, "jdbc:postgresql") {
				is.True(ok)
				is.Equal(n.Code, "kc.connector_class_unsupported")
				is.True(n.Blocking)
			}
		})
	}
}

// --accept-gaps accepts the output-shape note of the JDBC source (decision D1:
// the shape is a visible format change, not a silent coercion), unlike the
// Debezium MySQL note, which needs --accept-gap-code. Every other blocking
// entry still has to be accepted by the same flag.
func TestJDBCSource_OutputShapeIsOnPlainAcceptGaps(t *testing.T) {
	is := is.New(t)
	is.True(!slices.Contains(NamedAcceptanceRules, "jdbc-source/notes/kc.output_shape_differs"))
	cfg := withKeys(jdbcPG, "table.whitelist", "public.orders")
	res, rc, _ := jdbcRun(t, cfg, false)
	is.True(!res.OK)
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
	res, rc, _ = jdbcRun(t, cfg, true)
	is.True(res.OK)
	is.Equal(rc.PipelineStatus, kcmigrate.PipelineRunning)
	shape := false
	for _, g := range res.Report.AcceptedGaps {
		shape = shape || g.Code == "kc.output_shape_differs"
	}
	is.True(shape) // the acceptance is listed in the report
}

// The SMTs of a JDBC source run over flat rows in Kafka Connect, and the plugin
// emits OpenCDC change records: no transform that reads or reshapes fields may
// be translated on the Postgres source's structured-record assumption.
func TestJDBCSource_TransformsFailClosed(t *testing.T) {
	is := is.New(t)
	cfg := withKeys(jdbcPG, "table.whitelist", "public.orders",
		"transforms", "drop",
		"transforms.drop.type", "org.apache.kafka.connect.transforms.ReplaceField$Value",
		"transforms.drop.exclude", "secret")
	_, rc, p := jdbcRun(t, cfg, true)
	is.True(entryFor(rc, "transforms").Blocking)
	is.True(!strings.Contains(p, "processors:"))
}

// Pin: every setting the JDBC source writes exists in the plugin it lands on.
// builtin:postgres is the specification compiled into the binary; mysql is the
// pinned v0.6.0 spec. A connector release that renames one fails this test when
// its spec is re-pinned.
func TestJDBCSource_PluginSpecs(t *testing.T) {
	is := is.New(t)
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	var pg map[string]bool
	for _, c := range builtin.DefaultBuiltinConnectors {
		if spec := c.NewSpecification(); spec.Name == "postgres" {
			pg = map[string]bool{}
			for k := range spec.SourceParams {
				pg[k] = true
			}
		}
	}
	is.True(pg != nil)
	my := loadPinnedMySQL(t).Specification.Source.names()

	var emits []rules.Emit
	checked := 0
	for _, ref := range e.Actions() {
		if !strings.HasPrefix(ref.File, "jdbc-source") {
			continue
		}
		emits = ref.Emits
		if ref.Action.Kind != emit.KindJDBCSetting {
			continue
		}
		for _, side := range []struct {
			spec  string
			names map[string]bool
		}{{ref.Action.Args["pg"], pg}, {ref.Action.Args["mysql"], my}} {
			spec, names := side.spec, side.names
			for _, kv := range strings.Split(spec, ",") {
				name, _, _ := strings.Cut(kv, "=")
				checked++
				is.True(names[name]) // a setting the plugin has
			}
		}
	}
	is.True(checked >= 2)
	// What the kinds and the finisher write to the sources directly.
	for _, name := range []string{"url", "tables"} {
		is.True(pg[name])
	}
	for _, name := range []string{settingDSN, settingTables} {
		is.True(my[name])
	}
	// Required settings: the pinned spec and the compiled-in one agree with the table.
	got, _ := StandaloneRequired(pluginMySQL, emit.SideSource)
	is.Equal(got, loadPinnedMySQL(t).Specification.Source.required())
	is.Equal(BuiltinRequired("builtin:postgres", emit.SideSource), []string{"tables", "url"})
	// Both sources are declared with their dialect, and the harness certifies both.
	var dialects []string
	for _, em := range emits {
		if em.Role == emit.SideSource {
			dialects = append(dialects, em.Dialect+"="+em.Plugin)
		}
	}
	slices.Sort(dialects)
	is.Equal(dialects, []string{"mysql=mysql", "postgresql=builtin:postgres"})
}

// The credential check is one function with the same answer wherever a value
// comes from.
func TestRefuseConnectionPart(t *testing.T) {
	is := is.New(t)
	for _, ok := range []string{"conduit", "a.b-c_d", "Zed9"} {
		is.Equal(emit.RefuseConnectionPart("user", ok), "")
	}
	is.Equal(emit.RefuseConnectionPart("password", ""), "")             // no password is allowed
	is.Equal(emit.RefuseConnectionPart("password", "pa$$w{rd}'\""), "") // a password may hold these: it is a variable
	for _, bad := range []string{"", "a b", "a\tb", "a\nb", "a\x00b", "a@b", "a:b", "a/b", "a?b", "a#b", "a%b", "a${b}", "a'b", `a"b`, "a`b", `a\b`, "a b", "KCMIGRATEPHx"} {
		is.True(emit.RefuseConnectionPart("user", bad) != "")
	}
	for _, bad := range []string{"p@ss", "p:ss", "p/ss", "p?ss", "p#ss", "p%ss", "p ss", "p\nss"} {
		is.True(emit.RefuseConnectionPart("password", bad) != "")
	}
}

// A password inside connection.url is a literal secret in the input file
// whether or not the URL translates. The URL kinds record a secret only after
// the whole URL is accepted, so a URL another parameter blocks used to lose the
// kc.secret_plaintext note (fail-open secret detection).
func TestJDBCSource_BlockedURLStillNotesLiteralPassword(t *testing.T) {
	const hostile = "a%40evil.internal.example%3A5432%2Fx"
	for name, u := range map[string]string{
		"blocked by user param":    "jdbc:postgresql://pg.internal.example:5432/shop?user=" + hostile + "&password=PLACEHOLDER_SECRET_URL_PASSWORD",
		"blocked by unknown param": "jdbc:postgresql://pg.internal.example:5432/shop?options=-c%20x&password=PLACEHOLDER_SECRET_URL_PASSWORD",
		"mysql blocked":            "jdbc:mysql://mysql.internal.example:3306/shop?serverTimezone=UTC&password=PLACEHOLDER_SECRET_URL_PASSWORD",
		"authority password":       "jdbc:postgresql://u:PLACEHOLDER_SECRET_URL_PASSWORD@pg.internal.example:5432/shop",
		"translatable":             "jdbc:postgresql://pg.internal.example:5432/shop?password=PLACEHOLDER_SECRET_URL_PASSWORD",
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			_, rc, _ := jdbcRun(t, withKeys(jdbcPG, "connection.url", u, "connection.password", ""), true, "kc.output_shape_differs")
			n := 0
			for _, note := range rc.Notes {
				if note.Code == kcmigrate.CodeSecretPlaintext.Reason() {
					n++
				}
			}
			is.Equal(n, 1) // exactly one kc.secret_plaintext note
		})
	}
	t.Run("reference is not a literal", func(t *testing.T) {
		is := is.New(t)
		is.True(!emit.URLHasLiteralSecret("jdbc:postgresql://h:5432/db?password=${env:PG_PW}"))
		is.True(!emit.URLHasLiteralSecret("jdbc:postgresql://h:5432/db?user=a&sslmode=require"))
		is.True(emit.URLHasLiteralSecret("jdbc:postgresql://h:5432/db?user=a&password=x"))
	})
}

// Other credential-shaped URL parameters note the literal too, on a url that
// translates and on one another parameter blocks.
func TestJDBCSource_URLSecretParamNames(t *testing.T) {
	for _, name := range []string{"token", "apiKey", "access_key"} {
		for label, extra := range map[string]string{"translatable": "", "blocked": "&options=-c%20x"} {
			t.Run(name+"/"+label, func(t *testing.T) {
				is := is.New(t)
				u := "jdbc:postgresql://pg.internal.example:5432/shop?" + name + "=PLACEHOLDER_SECRET_VALUE" + extra
				_, rc, _ := jdbcRun(t, withKeys(jdbcPG, "connection.url", u, "connection.password", ""), true, "kc.output_shape_differs")
				n := 0
				for _, note := range rc.Notes {
					if note.Code == kcmigrate.CodeSecretPlaintext.Reason() {
						n++
					}
				}
				is.Equal(n, 1) // exactly one kc.secret_plaintext note
			})
		}
	}
}

// Lint and emit judge the same names: a name on the shared list (in any
// spelling) is a secret to both, and a name off it to neither.
func TestSecretParamNames_LintEmitParity(t *testing.T) {
	spell := func(n string) []string {
		return []string{n, strings.ToUpper(n), "x_" + n, "api_" + n, "x-" + n}
	}
	for _, base := range kcmigrate.SecretParamNames {
		for _, name := range spell(base) {
			is := is.New(t)
			u := "jdbc:postgresql://h:5432/db?" + name + "=v"
			is.True(lint.LooksSecret(u))               // lint
			is.True(emit.URLHasLiteralSecret(u))       // emit
			is.True(kcmigrate.IsSecretParamName(name)) // shared
		}
	}
	// The keyword anywhere in the name counts, not only as its end.
	for _, name := range []string{"secretId", "oauth_secret_path", "x_token_value", "myApiKeyRef"} {
		is := is.New(t)
		u := "jdbc:postgresql://h:5432/db?" + name + "=v"
		is.True(lint.LooksSecret(u))
		is.True(emit.URLHasLiteralSecret(u))
		is.True(kcmigrate.IsSecretParamName(name))
	}
	for _, name := range []string{"user", "sslmode", "applicationName", "keyspace", "currentSchema"} {
		is := is.New(t)
		u := "jdbc:postgresql://h:5432/db?" + name + "=v"
		is.True(!lint.LooksSecret(u))
		is.True(!emit.URLHasLiteralSecret(u))
	}
}

// Every literal credential shape the 9f0cf6a14 review found missing: each must
// be seen by the shared detector (so lint and emit agree) and end in exactly one
// kc.secret_plaintext note, whether the url translates or not, and under any key.
var secretShapes = map[string]string{
	"sqlserver semicolon property": "jdbc:sqlserver://h:1433;databaseName=db;user=u;password=PLACEHOLDER_SECRET_PW",
	"oracle service":               "jdbc:oracle:thin:scott/PLACEHOLDER_SECRET_PW@//h:1521/svc",
	"oracle sid":                   "jdbc:oracle:thin:scott/PLACEHOLDER_SECRET_PW@h:1521:sid",
	"es host list, second host":    "https://h1:9200,https://u:PLACEHOLDER_SECRET_PW@h2:9200",
	"empty user":                   "jdbc:postgresql://:PLACEHOLDER_SECRET_PW@h/db",
	"mysql address form":           "jdbc:mysql://address=(host=h)(port=3306)(password=PLACEHOLDER_SECRET_PW)/db",
	"sslpassphrase":                "jdbc:postgresql://h/db?sslpassphrase=PLACEHOLDER_SECRET_PW",
	"privateKey":                   "jdbc:postgresql://h/db?privateKey=PLACEHOLDER_SECRET_PW",
	"OAuthPvtKey":                  "jdbc:sqlserver://h;OAuthPvtKey=PLACEHOLDER_SECRET_PW",
	"pass":                         "jdbc:postgresql://h/db?pass=PLACEHOLDER_SECRET_PW",
	"credential":                   "jdbc:postgresql://h/db?credential=PLACEHOLDER_SECRET_PW",
	"azure sas sig":                "https://h/c?sv=1&sig=PLACEHOLDER_SECRET_PW",
	"signature":                    "https://h/c?signature=PLACEHOLDER_SECRET_PW",
	"auth":                         "https://h/c?auth=PLACEHOLDER_SECRET_PW",
	"mongodb uri":                  "mongodb://u:PLACEHOLDER_SECRET_PW@h",
	"gcp service account json":     `{"type":"service_account","private_key_id":"k1","private_key":"-----BEGIN PRIVATE KEY-----PLACEHOLDER_SECRET_KEY-----END PRIVATE KEY-----"}`,
	"json client_secret":           `{"client_id":"c","client_secret":"PLACEHOLDER_SECRET_PW"}`,
	"json password":                `{"password": "PLACEHOLDER_SECRET_PW"}`,
	"json single quotes":           `{'password':'PLACEHOLDER_SECRET_PW'}`,
	"yaml colon":                   "password: PLACEHOLDER_SECRET_PW",
	"spaced equals":                "host=h password = PLACEHOLDER_SECRET_PW",
	"slash in url password":        "https://u:PLACEHOLDER/SECRET@h/x",
	"question mark in password":    "https://u:PLACEHOLDER?SECRET@h/x",
	"hash in password":             "https://u:PLACEHOLDER#SECRET@h/x",
	"oracle slash in password":     "jdbc:oracle:thin:scott/PLACEHOLDER/SECRET@//h:1521/svc",
	"oracle colon in password":     "jdbc:oracle:thin:scott/PLACEHOLDER:SECRET@h:1521:sid",
	"go mysql tcp dsn":             "u:PLACEHOLDER_SECRET_PW@tcp(h:3306)/db",
	"go mysql unix dsn":            "u:PLACEHOLDER_SECRET_PW@unix(/var/run/mysqld.sock)/db",
	"short name pw":                "jdbc:postgresql://h/db?pw=PLACEHOLDER_SECRET_PW",
	"short name suffix":            "jdbc:postgresql://h/db?db_pw=PLACEHOLDER_SECRET_PW",
}

func TestSecretShapes_LintEmitAgree(t *testing.T) {
	for name, v := range secretShapes {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			is.True(lint.LooksSecret(v))
			is.True(emit.URLHasLiteralSecret(v))
		})
	}
	for _, v := range []string{
		"jdbc:postgresql://h:5432/db?user=a&sslmode=require", "https://h1:9200,https://h2:9200",
		"jdbc:oracle:thin:@//h:1521/svc", "a@b.example", "/etc/conf@x/y",
		"mongodb://h/db?authSource=admin&authMechanism=SCRAM-SHA-256", "jdbc:postgresql://h/db?signal=1&passive=true",
		"https://h:9200/x?email=a@b.example", `{"type":"service_account","private_key":"${file:/etc/k.json:private_key}"}`,
		`{"password": ""}`, "pwd_policy=strict", "authSource=admin",
		"jdbc:postgresql://h/db?password=${env:PG_PW}", "https://h/c?sig=${file:/etc/x:sig}",
	} {
		is := is.New(t)
		is.True(!lint.LooksSecret(v))
		is.True(!emit.URLHasLiteralSecret(v))
	}
}

func TestSecretShapes_EmitNotesUnderAnyKey(t *testing.T) {
	count := func(rc kcmigrate.ReportConnector) (n int) {
		for _, note := range rc.Notes {
			if note.Code == kcmigrate.CodeSecretPlaintext.Reason() {
				n++
			}
		}
		return n
	}
	for name, v := range secretShapes {
		t.Run(name+"/connection.url", func(t *testing.T) {
			_, rc, _ := jdbcRun(t, withKeys(jdbcPG, "connection.url", v, "connection.password", ""), true, "kc.output_shape_differs")
			is.New(t).Equal(count(rc), 1)
		})
		t.Run(name+"/other key", func(t *testing.T) {
			_, rc, _ := jdbcRun(t, withKeys(strings.Replace(jdbcPG, "connection.password=PLACEHOLDER_SECRET_PW\n", "", 1), "custom.endpoint.setting", v), true, "kc.output_shape_differs")
			is.New(t).Equal(count(rc), 1)
		})
	}
}

// Lint and emit run one function, so agreement is checked on real input: every
// value of every corpus input must get the same answer from both, and the
// corpus must hold at least one value each way.
func TestSecretDetector_CorpusParity(t *testing.T) {
	root := filepath.Join("..", "..", "..", "tests", "migrate", "corpus")
	var values []string
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.Contains(filepath.ToSlash(p), "/input/") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var doc map[string]any
		if json.Unmarshal(b, &doc) == nil {
			var walk func(any)
			walk = func(v any) {
				switch x := v.(type) {
				case string:
					values = append(values, x)
				case map[string]any:
					for _, e := range x {
						walk(e)
					}
				case []any:
					for _, e := range x {
						walk(e)
					}
				}
			}
			walk(doc)
			return nil
		}
		for _, l := range strings.Split(string(b), "\n") {
			if _, v, ok := strings.Cut(l, "="); ok {
				values = append(values, v)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	pos, neg := 0, 0
	for _, v := range values {
		a, b := lint.LooksSecret(v), emit.URLHasLiteralSecret(v)
		if a != b {
			t.Fatalf("lint and emit disagree on a corpus value (lint=%v emit=%v)", a, b)
		}
		if a {
			pos++
		} else {
			neg++
		}
	}
	if len(values) < 100 || pos == 0 || neg == 0 {
		t.Fatalf("corpus walk found %d values (%d secret, %d not)", len(values), pos, neg)
	}
}

// Short names ("auth", "sig", "pw", "pass") match only whole or delimited,
// never inside another word: authSource, signal and passive are not secrets.
// conduit kc lint reports a plaintext secret as an error, so a miss here breaks
// users on every MongoDB url.
func TestIsSecretParamName_ShortNamesAreNotSubstrings(t *testing.T) {
	for _, n := range []string{"authSource", "authMechanism", "signal", "passive", "bypass", "design", "passthrough", "pwned"} {
		is.New(t).True(!kcmigrate.IsSecretParamName(n)) // not a secret name
	}
	for _, n := range []string{"auth", "AUTH", "sig", "pw", "pass", "x_sig", "db.auth", "my-pw", "Authorization", "private_key", "client_secret"} {
		is.New(t).True(kcmigrate.IsSecretParamName(n)) // a secret name
	}
}
