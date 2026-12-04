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
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/go-sql-driver/mysql"
)

// Emit kinds and the finisher of the Confluent JDBC source family. One class
// (io.confluent.connect.jdbc.JdbcSourceConnector) maps to two sources, chosen
// by the database named in connection.url: builtin:postgres (url, tables) or
// the standalone mysql connector (dsn, tables). The dialect is read from the
// connector's config before any key is applied (Plan.SetConfig), so the kinds
// do not depend on the order in which keys are applied.
const (
	// KindJDBCURL parses connection.url (jdbc:postgresql:// or jdbc:mysql://),
	// validates every part and records them for the finisher.
	KindJDBCURL = "jdbc-url"
	// KindJDBCCredential records connection.user or connection.password
	// (argument part), validated by RefuseConnectionPart.
	KindJDBCCredential = "jdbc-credential" //nolint:gosec // a kind name, not a credential
	// KindJDBCTables translates table.whitelist and table.include.list.
	KindJDBCTables = "jdbc-tables"
	// KindJDBCTopic writes the destination topic: <topic.prefix><table>, or
	// the prefix itself when a custom query is set.
	KindJDBCTopic = "jdbc-topic"
	// KindJDBCSetting writes a setting whose name depends on the dialect.
	// Arguments pg and mysql: comma-separated name=value pairs.
	KindJDBCSetting = "jdbc-setting"
	// KindJDBCDialect checks dialect.name against the url's database.
	KindJDBCDialect = "jdbc-dialect"
	// KindJDBCScope checks schema.pattern (Postgres) or catalog.pattern
	// (MySQL) against the url's database, which the tables translation reads.
	KindJDBCScope = "jdbc-scope"

	// FinishJDBCSource assembles the url or dsn and writes the defaults.
	FinishJDBCSource = "jdbc-source-pipeline"
)

// JDBC dialects, by the database named in connection.url.
const (
	DialectPostgreSQL = "postgresql"
	DialectMySQL      = "mysql"
)

const (
	settingURL = "url"
	tlsOff     = "false"
)

// jdbcScheme is the url scheme after "jdbc:" of each dialect.
var jdbcScheme = map[string]string{DialectPostgreSQL: "postgresql", DialectMySQL: DialectMySQL}

// Placeholders for variables inside an assembled url or dsn. net/url and
// go-sql-driver escape what they are given, and a ${VAR} would be escaped
// into something Conduit no longer substitutes, so a variable is written as a
// letters-only placeholder and replaced with ${VAR} after the string is
// built. Literal parts are refused when they contain a placeholder.
const (
	phUser     = "KCMIGRATEPHUSER"
	phPassword = "KCMIGRATEPHPASSWORD"
	phTLS      = "KCMIGRATEPHTLS"
)

// connectionHostRE is a plain host name or IPv4 address, the only hosts
// written into a connection string.
var connectionHostRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// RefuseConnectionPart is the one check every credential-derived part of a
// connection string passes before it is written, whichever dialect writes it
// and whether the value came from connection.user, connection.password or a
// parameter of connection.url. It returns the reason the value cannot be
// written, or "".
//
// The value is refused when it is empty (except a password), has whitespace,
// control or non-printable characters, or has any of @ : / ? # % (the
// delimiters of a connection string, after the URL parameter was decoded: a
// user a%40evil.example:5432%2Fx has to be seen as what it decodes to).
// Anything but a password is also refused when it has $ { } \ ' " or `, so a
// literal can never carry a variable reference or a quote into a pipeline.
// The part names are host, port, database, user and password. Callers still
// build the string with net/url or the mysql Config, never by concatenation:
// this check is the second line.
func RefuseConnectionPart(part, value string) string {
	if value == "" {
		if part == partPassword {
			return ""
		}
		return part + " is empty"
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsPrint(r) {
			return part + " has whitespace or a control character"
		}
	}
	if strings.ContainsAny(value, "@:/?#%") {
		return part + " has a character (one of @ : / ? # %) that ends a part of a connection string"
	}
	if part == partPassword {
		return ""
	}
	if strings.ContainsAny(value, "${}\\'\"`") {
		return part + " has a character (one of $ { } \\ ' \" `) that is not written into a connection string"
	}
	if strings.Contains(value, "KCMIGRATEPH") {
		return part + " contains a reserved placeholder"
	}
	return ""
}

// jdbcConn is a connection.url that parsed and passed validation.
type jdbcConn struct {
	dialect string
	host    string
	port    string
	db      string
	// sslmode (Postgres) is the libpq sslmode; tls (MySQL) is "false" when the
	// url disables TLS, else "" (a variable the operator sets).
	sslmode string
	tls     string
	// user and password come from URL parameters.
	user, password       string
	hasUser, hasPassword bool
}

// credential is a user or password ready for the url: a validated literal, or
// a variable.
type credential struct {
	value string // validated literal; empty when env is set
	env   string // variable name
	set   bool
}

type jdbcState struct {
	conn      *jdbcConn
	user      credential
	password  credential
	urlEnv    string // variable of a password read from the url's parameters
	urlKey    string // key of a password read from the url's parameters
	tablesKey string // key that wrote tables
	resolved  bool
	block     *jdbcBlock
}

func (p *Plan) jdbcState() *jdbcState {
	if p.jdbc == nil {
		p.jdbc = &jdbcState{}
	}
	return p.jdbc
}

// JDBCDialect returns the dialect of a connection.url value, or "" and false
// for a database the migration does not support.
func JDBCDialect(rawURL string) (string, bool) {
	switch u := strings.TrimSpace(rawURL); {
	case strings.HasPrefix(u, "jdbc:postgresql:"):
		return DialectPostgreSQL, true
	case strings.HasPrefix(u, "jdbc:mysql:"):
		return DialectMySQL, true
	}
	return "", false
}

// jdbcDialect is the dialect of the connector's connection.url, from the
// config SetConfig recorded.
func (p *Plan) jdbcDialect() (string, bool) { return JDBCDialect(p.config["connection.url"]) }

var (
	mysqlSSLModes = []string{"PREFERRED", "REQUIRED", "VERIFY_CA", "VERIFY_IDENTITY"}
	pgSSLModes    = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}
	// jdbcSchemaName is a schema.pattern written as a literal schema. The JDBC
	// metadata pattern treats _ and % as wildcards, so only a name without
	// them is taken as literal.
	jdbcSchemaName = regexp.MustCompile(`^[a-z][a-z0-9]*$`)
	// jdbcTableName is a table name written as a literal.
	jdbcTableName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
)

// parseJDBCURL parses a connection.url of a known dialect. It returns a
// reason when the url cannot be translated exactly; the connection.url entry
// becomes blocking with it. Nothing of the value is put into the reason.
func parseJDBCURL(raw, dialect string) (*jdbcConn, string) {
	raw = strings.TrimSpace(raw)
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) || !unicode.IsPrint(r) {
			return nil, "connection.url has whitespace or a control character"
		}
	}
	u, reason := splitJDBCURL(raw, jdbcScheme[dialect])
	if reason != "" {
		return nil, reason
	}
	c := &jdbcConn{dialect: dialect, host: u.Hostname(), port: u.Port(), db: strings.TrimPrefix(u.Path, "/")}
	if strings.Contains(u.Host, "[") {
		return nil, "connection.url has an IPv6 literal host, which is not written into a connection string"
	}
	if c.port == "" {
		c.port = map[string]string{DialectPostgreSQL: "5432", DialectMySQL: "3306"}[dialect]
	}
	if r := RefuseConnectionPart("host", c.host); r != "" {
		return nil, "connection.url: " + r
	}
	if !connectionHostRE.MatchString(c.host) {
		return nil, "connection.url host is not a plain host name or IPv4 address"
	}
	if n, err := parsePort(c.port); err != nil || n == 0 {
		return nil, "connection.url port is not a port number"
	}
	if r := RefuseConnectionPart("database", c.db); r != "" {
		return nil, "connection.url: " + r
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, "connection.url has parameters that cannot be parsed"
	}
	return c, applyJDBCParams(c, q)
}

// splitJDBCURL parses the url after "jdbc:" and refuses forms that name more
// than one host, carry credentials in the authority or have a fragment.
func splitJDBCURL(raw, scheme string) (*url.URL, string) {
	rest := strings.TrimPrefix(raw, "jdbc:")
	if !strings.HasPrefix(rest, scheme+"://") {
		return nil, "connection.url is not of the form jdbc:" + scheme + "://host[:port]/database"
	}
	if strings.Contains(rest, "(") || strings.Contains(strings.SplitN(strings.TrimPrefix(rest, scheme+"://"), "/", 2)[0], ",") {
		return nil, "connection.url names several hosts or uses the address-list form, which has no equivalent: the source takes one host"
	}
	u, err := url.Parse(rest)
	if err != nil {
		return nil, "connection.url cannot be parsed as a URL"
	}
	switch {
	case u.User != nil:
		return nil, "connection.url has credentials in its authority (user@host); a user or password goes in connection.user and connection.password"
	case u.Fragment != "" || strings.Contains(rest, "#"):
		return nil, "connection.url has a fragment"
	case u.Opaque != "":
		return nil, "connection.url is not a hierarchical URL"
	}
	return u, ""
}

func parsePort(s string) (int, error) {
	n := 0
	if s == "" || len(s) > 5 {
		return 0, cerrors.New("not a port")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, cerrors.New("not a port")
		}
		n = n*10 + int(r-'0')
	}
	if n < 1 || n > 65535 {
		return 0, cerrors.New("not a port")
	}
	return n, nil
}

// applyJDBCParams reads the parameters of connection.url that have an exact
// equivalent and returns a reason for any other: a driver parameter can change
// what is read (a time zone, a schema, a character set).
func applyJDBCParams(c *jdbcConn, q url.Values) string {
	var unknown []string
	for _, name := range sortedKeys(q) {
		vals := q[name]
		if len(vals) != 1 {
			return "connection.url repeats the parameter " + name
		}
		known, reason := applyJDBCParam(c, name, vals[0])
		if reason != "" {
			return reason
		}
		if !known {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return "connection.url has driver parameters with no equivalent (" + strings.Join(unknown, ", ") + "), which can change what is read or how the connection is secured"
	}
	return ""
}

// applyJDBCParam reads one parameter: whether it has an equivalent, and a
// reason when its value cannot be translated.
func applyJDBCParam(c *jdbcConn, name, v string) (known bool, reason string) {
	switch {
	case name == partUser || name == partPassword:
		if r := RefuseConnectionPart(name, v); r != "" {
			return true, "connection.url parameter " + r
		}
		if name == partUser {
			c.user, c.hasUser = v, true
		} else {
			c.password, c.hasPassword = v, true
		}
	case c.dialect == DialectPostgreSQL && name == sinkSSLModeParam:
		if !slices.Contains(pgSSLModes, v) {
			return true, "connection.url sslmode is not one of " + strings.Join(pgSSLModes, ", ")
		}
		c.sslmode = v
	case c.dialect == DialectMySQL && name == mysqlSSLModeParam:
		switch {
		case strings.EqualFold(v, "DISABLED"):
			c.tls = tlsOff
		case !slices.ContainsFunc(mysqlSSLModes, func(m string) bool { return strings.EqualFold(m, v) }):
			return true, "connection.url sslMode is not a recognized MySQL Connector/J mode"
		}
	case c.dialect == DialectMySQL && name == mysqlUseSSLParam && v == tlsOff:
		c.tls = tlsOff
	case c.dialect == DialectMySQL && name == mysqlUseSSLParam && v == tlsOn:
	default:
		return false, ""
	}
	return true, ""
}

func sortedKeys(q url.Values) []string {
	out := make([]string, 0, len(q))
	for k := range q {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// jdbcBlock is why connection.url cannot be written into a pipeline.
type jdbcBlock struct{ code, reason, fix string }

// jdbcResolve parses connection.url from the config SetConfig recorded. It
// does not depend on the order keys are applied in, so every kind that needs
// the database (the table list, the credentials, the scope patterns) sees the
// same answer as the connection.url entry. It returns the connection, or why
// there is none.
func (p *Plan) jdbcResolve() (*jdbcConn, *jdbcBlock) {
	st := p.jdbcState()
	if st.resolved {
		return st.conn, st.block
	}
	st.resolved = true
	raw := p.config["connection.url"]
	dialect, ok := JDBCDialect(raw)
	if !ok {
		st.block = &jdbcBlock{
			kcmigrate.CodeKeyUnsupported.Reason(),
			"connection.url does not name a PostgreSQL or MySQL database that migrate can read: it is another database, or a value that is not a jdbc:postgresql:// or jdbc:mysql:// url (a config-provider reference, for one, hides the database), and Conduit has no source connector for another database that the migration can configure.",
			"Keep this connector on Kafka Connect.",
		}
		return nil, st.block
	}
	c, reason := parseJDBCURL(raw, dialect)
	if reason != "" {
		st.block = &jdbcBlock{
			kcmigrate.CodeKeyUnsupported.Reason(), reason + ", so it is not written into the source's connection string.",
			"Use a url of the form jdbc:" + jdbcScheme[dialect] + "://host[:port]/database with no other parameters than sslmode (user and password may go in connection.user and connection.password), or keep this connector on Kafka Connect.",
		}
		return nil, st.block
	}
	for _, part := range []struct {
		key, name string
		in        string
		has       bool
	}{{keyConnectionUser, partUser, c.user, c.hasUser}, {keyConnectionPassword, partPassword, c.password, c.hasPassword}} {
		if have := p.config[part.key]; part.has && have != "" && have != part.in {
			st.block = &jdbcBlock{
				kcmigrate.CodeKeyConflict.Reason(),
				"connection.url and " + part.key + " both set the " + part.name + " and the values differ; which one the driver used is not decided here.",
				"Remove the " + part.name + " parameter from connection.url, then re-run.",
			}
			return nil, st.block
		}
	}
	st.conn = c
	return c, nil
}

// blockNoURL blocks d because connection.url is not written: the key would be
// reported as translated with nothing behind it.
func blockNoURL(d *rules.Decision) {
	blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
		d.KV.Key+" cannot be written: connection.url is not translated (see its entry), so the pipeline has no configured source for it.",
		"Fix connection.url first, then re-run.")
}

// jdbcURL is the kind of connection.url.
func jdbcURL(p *Plan, d *rules.Decision) error {
	c, blk := p.jdbcResolve()
	if blk != nil {
		d.Entry = kcmigrate.Entry{
			Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
			Code: blk.code, Reason: blk.reason, Fix: blk.fix,
		}
		return nil
	}
	dialect := c.dialect
	st := p.jdbcState()
	env := ""
	if c.hasPassword && c.password != "" && p.config["connection.password"] == "" {
		_, env = p.secretRef(d)
		st.password = credential{env: env, set: true}
		st.urlEnv = env
		st.urlKey = d.KV.Key
		d.Entry.Secret = true
	}
	if c.hasUser && p.config["connection.user"] == "" {
		st.user = credential{value: c.user, set: true}
	}
	path, err := p.settingPath(SideSource, jdbcURLSetting(dialect))
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path, Env: env}
	return nil
}

func jdbcURLSetting(dialect string) string {
	if dialect == DialectMySQL {
		return settingDSN
	}
	return settingURL
}

// jdbcCredential is the kind of connection.user and connection.password.
func jdbcCredential(p *Plan, d *rules.Decision) error {
	part := d.Emit.Args["part"]
	if part != partUser && part != partPassword {
		return cerrors.Errorf("key %s: jdbc-credential part %q is not user or password", d.KV.Key, part)
	}
	if c, _ := p.jdbcResolve(); c == nil {
		blockNoURL(d)
		return nil
	}
	value := strings.TrimSpace(d.KV.Value.Reveal())
	cred := credential{set: true}
	env := ""
	switch {
	case rules.IsReference(value):
		// A config-provider reference: the value is unknown here and
		// substituted by the variable at run time.
		_, env = p.secretRef(d)
		cred.env = env
	default:
		if reason := RefuseConnectionPart(part, value); reason != "" {
			blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
				d.KV.Key+": "+reason+", so it is not written into the source's connection string.",
				"Use a "+part+" without those characters, or set the source's connection string by hand, then re-run.")
			return nil
		}
		if part == partPassword {
			_, env = p.secretRef(d)
			cred.env = env
		} else {
			cred.value = value
		}
	}
	st := p.jdbcState()
	if part == partUser {
		st.user = cred
	} else {
		st.password = cred
	}
	c, _ := p.jdbcResolve()
	path, err := p.settingPath(SideSource, jdbcURLSetting(c.dialect))
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path, Env: env}
	d.Entry.Secret = env != ""
	return nil
}

// jdbcDialectCheck is the kind of dialect.name: the value of the dialect the
// url already implies is a no-op, any other is blocking.
func jdbcDialectCheck(p *Plan, d *rules.Decision) error {
	want, _ := p.jdbcDialect()
	if c, _ := p.jdbcResolve(); c == nil {
		blockNoURL(d)
		return nil
	}
	name := strings.TrimSpace(d.KV.Value.Reveal())
	switch {
	case name == "":
	case name == "PostgreSqlDatabaseDialect" && want == DialectPostgreSQL:
	case name == "MySqlDatabaseDialect" && want == DialectMySQL:
	default:
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			"dialect.name selects a database dialect that is not the one connection.url names (or one the migration has no source for), so the connector would not read the same database.",
			"Remove dialect.name, or keep this connector on Kafka Connect.")
	}
	return nil
}

// jdbcScope is the kind of schema.pattern and catalog.pattern. The tables
// translation reads the config; this kind only decides the key's own entry.
// schema.pattern is a JDBC metadata pattern (_ and % are wildcards), so only a
// plain name is a literal schema; it is written as search_path by pg-tables.
// catalog.pattern is the MySQL database, which must be the url's; a Postgres
// catalog.pattern blocks, since how the driver applies it there is not
// verified.
func jdbcScope(p *Plan, d *rules.Decision) error {
	conn, _ := p.jdbcResolve()
	if conn == nil {
		blockNoURL(d)
		return nil
	}
	dialect := conn.dialect
	value := strings.TrimSpace(d.KV.Value.Reveal())
	key := d.KV.Key
	switch {
	case dialect == DialectPostgreSQL && key == "schema.pattern" && jdbcSchemaName.MatchString(value):
		d.Entry.Reason = "A literal schema: the tables are read through search_path=" + value + " (see table.whitelist)."
		return nil
	case key == "catalog.pattern" && dialect == DialectMySQL && value == conn.db:
		d.Entry.Reason = "The database of the url, which the source reads. It narrows a bare table name in table.whitelist to that database; a name with _ or % is a wildcard, and the table list blocks a bare name then."
		return nil
	}
	blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
		key+" is a JDBC metadata pattern that migrate can only translate when it is the one literal schema (Postgres, lowercase letters and digits) or the database of the url (MySQL). A pattern narrows which tables the connector sees; _ and % are wildcards in it.",
		"Set "+key+" to the one literal name, or list the tables as qualified names in table.whitelist, or keep this connector on Kafka Connect.")
	return nil
}

// jdbcSetting writes settings whose names depend on the dialect.
func jdbcSetting(p *Plan, d *rules.Decision) error {
	c, _ := p.jdbcResolve()
	if c == nil {
		blockNoURL(d)
		return nil
	}
	dialect := c.dialect
	spec := d.Emit.Args["pg"]
	if dialect == DialectMySQL {
		spec = d.Emit.Args["mysql"]
	}
	if spec == "" {
		return nil // nothing to write for this dialect
	}
	first := true
	for _, kv := range strings.Split(spec, ",") {
		name, value, _ := strings.Cut(kv, "=")
		if value == "$value" {
			value = strings.TrimSpace(d.KV.Value.Reveal())
		}
		if first {
			first = false
			if err := set(p, d, SideSource, name, Literal(value), ""); err != nil {
				return err
			}
			if d.Entry.Target == nil || d.Entry.Blocking {
				return nil
			}
			continue
		}
		if err := p.setUnlessConflict(SideSource, name, Literal(value), d.KV.Key); err != nil {
			return err
		}
	}
	return nil
}

// jdbcTopic writes the destination topic. The Confluent connector names a
// table's topic <topic.prefix><table> (bare table name, no schema), and a
// custom query's topic topic.prefix itself (JdbcSourceTask and the queriers,
// kafka-connect-jdbc master, fetched 2026-12-03).
func jdbcTopic(p *Plan, d *rules.Decision) error {
	prefix := strings.TrimSpace(d.KV.Value.Reveal())
	if prefix != "" && !topicPrefix.MatchString(prefix) {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			d.KV.Key+" has characters a Kafka topic name cannot have (letters, digits, '.', '_' and '-' only), so no topic name can be derived from it.",
			"Set the destination topic by hand, or fix the value and re-run.")
		return nil
	}
	topic := prefix + collectionTemplate
	if p.config["query"] != "" || p.config["query.masked"] != "" {
		if prefix == "" {
			blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
				d.KV.Key+" is empty and a custom query uses it as the whole topic name.",
				"Set topic.prefix to the topic the query's rows are published to.")
			return nil
		}
		topic = prefix
	}
	return set(p, d, SideDestination, "topic", Literal(topic), "")
}

// jdbcTables translates table.whitelist and table.include.list.
//
// Confluent (kafka-connect-jdbc master, TableMonitorThread, fetched
// 2026-12-03): table.whitelist is an exact, case-sensitive match of each
// discovered table against its bare name or its qualified name;
// table.include.list is a list of regular expressions matched in full against
// the qualified name, case-sensitive. Both see every table of the scope
// schema.pattern/catalog.pattern selects, and a bare name matches in every
// schema, so a name in two schemas stops the connector.
//
// Postgres goes through the same pg-tables kind as Debezium (#3353), after
// each bare name is qualified with the one literal schema.pattern; without a
// schema the bare name is refused, because the Confluent connector reads it
// wherever it is and the source reads it through search_path. MySQL tables are
// anchored, case-sensitive regular expressions over the url's database.
func jdbcTables(p *Plan, d *rules.Decision) error {
	conn, _ := p.jdbcResolve()
	if conn == nil {
		blockNoURL(d)
		return nil
	}
	dialect := conn.dialect
	key := d.KV.Key
	isRegex := key == "table.include.list"
	value := strings.TrimSpace(d.KV.Value.Reveal())
	if p.config["query"] != "" || p.config["query.masked"] != "" {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			key+" is set together with a custom query, which replaces whole-table copying; the query's rows are not the tables' rows.",
			"Remove the query and list the tables, or keep this connector on Kafka Connect.")
		return nil
	}
	if value == "" {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			key+" is empty, which the connector reads as no filter: every table of every schema it can see.",
			"List the tables to read, then re-run.")
		return nil
	}
	entries := listSplit.Split(value, -1)
	switch dialect {
	case DialectPostgreSQL:
		return jdbcPGTables(p, d, entries, isRegex)
	default:
		return jdbcMySQLTables(p, d, entries, isRegex, conn)
	}
}

func jdbcPGTables(p *Plan, d *rules.Decision, entries []string, isRegex bool) error {
	key := d.KV.Key
	schema := strings.TrimSpace(p.config["schema.pattern"])
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if !strings.Contains(e, ".") && e != "" && !isRegex {
			if !jdbcSchemaName.MatchString(schema) {
				blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
					key+" entry "+e+" is a bare table name. The connector reads a bare name in every schema it can see (schema.pattern is not a literal schema), and the source finds a table through search_path, so migrate cannot tell that the same table is read.",
					"Set schema.pattern to the one schema (lowercase letters and digits), or write the entries as schema.table, then re-run.")
				return nil
			}
			e = schema + "." + e
		}
		out = append(out, e)
	}
	if schema != "" && jdbcSchemaName.MatchString(schema) {
		for _, e := range out {
			if s, _, ok := strings.Cut(e, "."); ok && s != schema {
				blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
					key+" entry "+e+" is outside schema.pattern, so the connector never sees that table.",
					"Remove the entry or fix schema.pattern, then re-run.")
				return nil
			}
		}
	}
	// pgTables reads the value of its decision: hand it the normalized list.
	nd := *d
	nd.KV.Value = kcmigrate.NewValue(strings.Join(out, ","))
	if err := pgTables(p, &nd); err != nil {
		return err
	}
	d.Entry = nd.Entry
	if d.Entry.Blocking {
		d.Entry.Reason = "Checked by the rules this key shares with Debezium Postgres (pg-tables); where they say Debezium, they describe Debezium's matching, and the Confluent connector matches names exactly and case-sensitively. " + d.Entry.Reason
	}
	if d.Entry.Target != nil && !d.Entry.Blocking {
		p.jdbcState().tablesKey = key
		d.Entry.Reason += " The connector matches table names case-sensitively and by exact name; so does the source."
	}
	return nil
}

func jdbcMySQLTables(p *Plan, d *rules.Decision, entries []string, isRegex bool, c *jdbcConn) error {
	key := d.KV.Key
	block := func(reason, fix string) error {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(), reason, fix)
		return nil
	}
	var tables []string
	for _, e := range entries {
		db, t, qualified := strings.Cut(e, ".")
		if !qualified {
			db, t = c.db, e
			if isRegex {
				return block(key+" entry "+e+" has no database: the connector matches the regular expression against the qualified name database.table.",
					"Write every entry as database.table, then re-run.")
			}
			// A bare name matches in every database the connector sees. Only a
			// catalog.pattern that is the url's database, with no wildcard (_ and %
			// are wildcards in a JDBC metadata pattern), narrows that to one.
			if cat := strings.TrimSpace(p.config["catalog.pattern"]); cat != c.db || strings.ContainsAny(cat, "_%") {
				return block(key+" entry "+e+" is a bare table name. The connector matches a bare name in every database it sees (catalog.pattern is not the url's database, or has a wildcard), and the mysql source reads one database, so migrate cannot tell that the same table is read.",
					"Write the entries as database.table, or set catalog.pattern to the database of connection.url (a name without _ or %), then re-run.")
			}
		}
		switch {
		case e == "":
			return block(key+" has an empty element (a doubled or trailing comma), which names no table.", "Remove the empty element, then re-run.")
		case db != c.db:
			return block(key+" entry "+e+" is outside the database of connection.url, which is the one database the mysql source reads.",
				"Remove the entry or split the connector per database, then re-run.")
		case !jdbcTableName.MatchString(t):
			return block(key+" entry "+e+" is not a literal table name (letters, digits and underscores): it is a pattern or has characters migrate does not translate.",
				"List the tables by their exact names, or keep this connector on Kafka Connect.")
		}
		if anchored := "^" + t + "$"; !slices.Contains(tables, anchored) {
			tables = append(tables, anchored)
		}
	}
	if err := set(p, d, SideSource, settingTables, Literal(strings.Join(tables, ",")), ""); err != nil {
		return err
	}
	if d.Entry.Blocking || d.Entry.Target == nil {
		return nil
	}
	p.jdbcState().tablesKey = key
	d.Entry.Reason = "Each table is written as an anchored, case-sensitive pattern (^name$), because the source reads a tables entry as an unanchored regular expression and the connector matches names exactly and case-sensitively. They are tables of the database of the dsn. The tables are resolved when the pipeline starts, and a table with no primary key fails the snapshot unless tableConfig.<table>.sortingColumn is set (error mysql.snapshot.table_without_key)."
	return nil
}

// jdbcSourcePipeline is the finisher of the JDBC source family.
//
//   - connection.url naming another database: blocking
//     kc.connector_class_unsupported, nothing else is written.
//   - url (Postgres) or dsn (MySQL): built with net/url or the mysql Config,
//     never by concatenation. When a part is not known (a credential, which
//     is always a variable, or the MySQL tls parameter the url did not
//     decide), the whole setting is one variable and the string built with
//     placeholders is its shape (writeConnectionVariable). MySQL TLS is
//     decided only by the url disabling it.
//   - tables: "*" for MySQL when no selector is set, with a blocking note;
//     Postgres stays a required variable.
func jdbcSourcePipeline(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	var modeNotes []kcmigrate.Note
	if _, ok := p.config["mode"]; !ok {
		modeNotes = []kcmigrate.Note{{
			Code: kcmigrate.CodeKeyRequired.Reason(), Blocking: true, Rule: FinishJDBCSource + "/mode",
			Reason: "mode is not set and the connector has no default for it: its own validation reports that the query mode must be specified (JdbcSourceConnectorConfig, kafka-connect-jdbc master, fetched 2026-12-03; not run), so this is not the config the running connector uses.",
			Fix:    "Set mode to the value of the running connector (GET /connectors/<name>/config), then re-run.",
		}}
	}
	notes, err := jdbcSourceConnection(p)
	return append(modeNotes, notes...), err
}

func jdbcSourceConnection(p *Plan) ([]kcmigrate.Note, error) {
	raw, hasURL := p.config["connection.url"]
	if !hasURL {
		return nil, nil // require-key says so
	}
	dialect, known := JDBCDialect(raw)
	if !known {
		return []kcmigrate.Note{{
			Code: kcmigrate.CodeConnectorClassUnsupported.Reason(), Blocking: true, Rule: FinishJDBCSource + "/database",
			Reason: "connection.url does not name a PostgreSQL or MySQL database that migrate can read (another database, or a value that is not a jdbc:postgresql:// or jdbc:mysql:// url). The migration has source connectors for those two only, so no pipeline source is configured for this connector.",
			Fix:    "Keep this connector on Kafka Connect.",
		}}, nil
	}
	st := p.jdbcState()
	conn, blk := p.jdbcResolve()
	if blk != nil {
		return nil, nil // the connection.url entry says why
	}
	var notes []kcmigrate.Note
	refused := (p.config["connection.user"] != "" && !st.user.set) || (p.config["connection.password"] != "" && !st.password.set)
	if !st.user.set && !refused {
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeKeyRequired.Reason(), Blocking: true, Rule: FinishJDBCSource + "/connection.user",
			Reason: "Neither connection.user nor a user parameter of connection.url is set. The source would connect as the user the client library picks from its environment, which is not the user the connector used.",
			Fix:    "Set connection.user, then re-run.",
		})
	}
	if refused {
		return notes, nil // a refused credential says why; no connection string is guessed
	}
	_, hasWhitelist := p.config["table.whitelist"]
	_, hasInclude := p.config["table.include.list"]
	if !hasWhitelist && !hasInclude && p.config["query"] == "" && p.config["query.masked"] == "" {
		notes = append(notes, jdbcNoSelectorNote(dialect))
		if dialect == DialectMySQL {
			if err := p.setUnlessConflict(SideSource, settingTables, Literal("*"), "(default tables)"); err != nil {
				return nil, err
			}
		}
	}
	if !st.user.set {
		return notes, nil
	}
	ns, err := p.writeJDBCSourceConnection(dialect, st, conn)
	return append(notes, ns...), err
}

// writeJDBCSourceConnection writes the source's url or dsn, or, when a part of
// it is not known, the variable that holds the whole string.
func (p *Plan) writeJDBCSourceConnection(dialect string, st *jdbcState, conn *jdbcConn) ([]kcmigrate.Note, error) {
	var notes []kcmigrate.Note
	var composed, encoding string
	tlsOpen := false
	switch dialect {
	case DialectPostgreSQL:
		composed, encoding = p.jdbcPostgresURL(st, conn), encodingPGURL
	default:
		var ns []kcmigrate.Note
		composed, tlsOpen, ns = p.jdbcMySQLDSN(conn, st)
		encoding = encodingMySQLDSN
		notes = append(notes, ns...)
	}
	setting := jdbcURLSetting(dialect)
	// Invariant 6: a variable is never substituted into one part of the
	// connection string; with any unknown part the whole setting is one.
	shape, unknown := jdbcShape(composed, st, tlsOpen)
	if len(unknown) > 0 {
		ns, err := p.writeConnectionVariable(connString{
			side: SideSource, setting: setting, key: "(jdbc-url)", rule: FinishJDBCSource,
			shape: shape, encoding: encoding, unknown: unknown,
		})
		return append(notes, ns...), err
	}
	// Every part is known and literal: the file text escapes a '$' as "$$".
	written := Literal(composed)
	if n := p.refuseUnwritablePart(SideSource, setting, FinishJDBCSource, written); n != nil {
		return append(notes, n...), nil
	}
	if err := p.setUnlessConflict(SideSource, setting, written, "(jdbc-url)"); err != nil {
		return nil, err
	}
	return notes, nil
}

// Kafka Connect keys of the JDBC connection credentials.
const (
	keyConnectionUser     = "connection.user"
	keyConnectionPassword = "connection.password"
)

// jdbcShape replaces the placeholders in a string net/url or the mysql
// Config built with the {key} the operator fills in, and returns the unknown
// parts. A string without placeholders has no unknown part.
func jdbcShape(composed string, st *jdbcState, tlsOpen bool) (string, []connPart) {
	var unknown []connPart
	var pairs []string
	if st.user.env != "" {
		unknown = append(unknown, connPart{key: keyConnectionUser, env: st.user.env})
		pairs = append(pairs, phUser, "{"+keyConnectionUser+"}")
	}
	if st.password.set {
		key := keyConnectionPassword
		if st.urlEnv != "" && st.password.env == st.urlEnv {
			key = st.urlKey + " password parameter"
		}
		unknown = append(unknown, connPart{key: key, env: st.password.env})
		pairs = append(pairs, phPassword, "{"+key+"}")
	}
	if tlsOpen {
		unknown = append(unknown, connPart{key: partTLS})
		pairs = append(pairs, phTLS, "{tls: true, skip-verify, preferred or false}")
	}
	if len(pairs) == 0 {
		return composed, nil
	}
	return strings.NewReplacer(pairs...).Replace(composed), unknown
}

func jdbcNoSelectorNote(dialect string) kcmigrate.Note {
	reason := "No table selector is set, so the connector reads every table (of type TABLE) it can see and discovers new ones continuously. The source's tables are resolved once when the pipeline starts."
	fix := "List the tables to read in table.whitelist, or accept the difference with --accept-gaps and restart the pipeline after a table is created."
	if dialect == DialectMySQL {
		reason += " migrate writes tables \"*\" for the database of the dsn."
	} else {
		reason += " The builtin:postgres source's tables \"*\" lists only the public schema's tables, so migrate writes no tables."
		fix = "List the tables to read in table.whitelist (with schema.pattern naming their one schema), then re-run."
	}
	return kcmigrate.Note{Code: kcmigrate.CodeDefaultDiffers.Reason(), Blocking: true, Rule: FinishJDBCSource + "/tables", Reason: reason, Fix: fix}
}

// jdbcCredentialParts returns the user and password as they go into the
// builder: the validated literal, or the placeholder of a variable.
func jdbcCredentialParts(st *jdbcState) (user, password string) {
	user = st.user.value
	if st.user.env != "" {
		user = phUser
	}
	if st.password.set {
		password = phPassword
	}
	return user, password
}

// jdbcPostgresURL builds the Postgres url with net/url.
func (p *Plan) jdbcPostgresURL(st *jdbcState, conn *jdbcConn) string {
	user, password := jdbcCredentialParts(st)
	u := url.URL{Scheme: "postgres", Host: net.JoinHostPort(conn.host, conn.port), Path: "/" + conn.db}
	if password != "" {
		u.User = url.UserPassword(user, password)
	} else {
		u.User = url.User(user)
	}
	q := url.Values{}
	if conn.sslmode != "" {
		q.Set("sslmode", conn.sslmode)
	}
	if sp := p.pgURL[pgURLSearchPath]; sp != "" {
		q.Set(pgURLSearchPath, sp)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// jdbcMySQLDSN builds the MySQL dsn with the driver's Config. tlsOpen means
// the tls parameter is a placeholder: the url did not decide it.
func (p *Plan) jdbcMySQLDSN(conn *jdbcConn, st *jdbcState) (dsn string, tlsOpen bool, notes []kcmigrate.Note) {
	user, password := jdbcCredentialParts(st)
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd, cfg.Net = user, password, "tcp"
	cfg.Addr = net.JoinHostPort(conn.host, conn.port)
	cfg.DBName = conn.db
	if conn.tls == tlsOff {
		cfg.TLSConfig = tlsOff
	} else {
		cfg.TLSConfig = phTLS
		tlsOpen = true
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeDefaultDiffers.Reason(), Blocking: true, Rule: FinishJDBCSource + "/tls",
			Reason: "connection.url does not disable TLS (sslMode=DISABLED or useSSL=false), so the connection is encrypted when the server offers it. migrate does not write a dsn without a TLS decision: the default dsn is plaintext, which would be a TLS downgrade. The tls parameter of the dsn is the operator's to set.",
			Fix:    "Set the tls parameter of the source's dsn (see secrets.env.template) to true, skip-verify, preferred or false and check that the connection is encrypted, or add sslMode=DISABLED to connection.url to accept plaintext.",
		})
	}
	return cfg.FormatDSN(), tlsOpen, notes
}
