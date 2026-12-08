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

	"github.com/go-sql-driver/mysql"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Emit kinds and the finisher of the Confluent JDBC sink family. The class
// writes to builtin:postgres (setting url) or the standalone mysql connector
// (setting dsn), chosen by the scheme of connection.url. Both destinations
// take their table from the record's opencdc.collection, which the Kafka
// source sets to the topic name; only the postgres destination has a table
// template.
const (
	// KindSinkURL records the parts of connection.url (host, port, database,
	// user, password, the TLS decision) and selects the destination plugin.
	KindSinkURL = "jdbc-sink-url"
	// KindSinkLogin records connection.user or connection.password.
	// Argument: part (user or password).
	KindSinkLogin = "jdbc-sink-login"
	// KindSinkDialect checks dialect.name against the scheme of
	// connection.url. Argument: dialect (postgres or mysql).
	KindSinkDialect = "jdbc-sink-dialect"
	// KindSinkTable translates table.name.format into the postgres
	// destination's table template, only when that writes the table Kafka
	// Connect wrote (sinkTable).
	KindSinkTable = "jdbc-sink-table"
	// KindSinkPKMode refines pk.mode=record_key per destination.
	KindSinkPKMode = "jdbc-sink-pk-mode"
	// KindSinkInsertMode decides insert.mode=upsert, which needs
	// pk.mode=record_key.
	KindSinkInsertMode = "jdbc-sink-insert-mode"

	// FinishJDBCSink assembles the destination's connection setting and
	// writes the connector-level notes of the family.
	FinishJDBCSink = "jdbc-sink"
)

// Destination plugins of the JDBC sink and the dialects that select them.
const (
	sinkPartDatabase    = "database"
	sinkPostgresPlugin  = "builtin:postgres"
	sinkMySQLPlugin     = "mysql"
	sinkDialectPostgres = "postgres"
	sinkDialectMySQL    = "mysql"
	sinkSettingURL      = "url"
	sinkSSLModeParam    = "sslmode"
	// MySQL Connector/J URL parameters, shared with the JDBC source kinds.
	mysqlSSLModeParam = "sslMode"
	mysqlUseSSLParam  = "useSSL"
)

// sinkPart is one recorded connection part and the key that set it.
type sinkPart struct {
	value string // a validated literal, or a placeholder (phSink*) when env is set
	raw   string // compared only, never written
	key   string
	env   string // the variable that stands for the value, "" for a literal
}

type sinkState struct {
	parts map[string]sinkPart
	// withheld is set when a credential-derived part was refused or two keys
	// gave one credential two values. No connection setting is written then:
	// which value Kafka Connect uses is not verified, and --accept-gaps must
	// not run a pipeline that guessed or that carries a refused value.
	withheld bool
}

func (p *Plan) sinkConnState() *sinkState {
	if p.sinkConn == nil {
		p.sinkConn = &sinkState{parts: map[string]sinkPart{}}
	}
	return p.sinkConn
}

// sinkDialectOf returns the destination dialect connection.url selects, ""
// when the key is absent or names another database. It reads the config, so
// a key that is applied before connection.url sees the same answer.
func (p *Plan) sinkDialectOf() string {
	return sinkDialectOfURL(p.config["connection.url"])
}

func sinkDialectOfURL(u string) string {
	lower := strings.ToLower(strings.TrimSpace(u))
	switch {
	case strings.HasPrefix(lower, "jdbc:postgresql://"):
		return sinkDialectPostgres
	case strings.HasPrefix(lower, "jdbc:mysql://"):
		return sinkDialectMySQL
	}
	return ""
}

func sinkPluginOf(dialect string) string {
	if dialect == sinkDialectMySQL {
		return sinkMySQLPlugin
	}
	return sinkPostgresPlugin
}

func sinkSettingOf(dialect string) string {
	if dialect == sinkDialectMySQL {
		return settingDSN
	}
	return sinkSettingURL
}

var (
	sinkHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	sinkName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	sinkUser = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	// sinkParamName is a JDBC URL parameter name that is safe to repeat in a
	// report. A value is never repeated.
	sinkParamName = regexp.MustCompile(`^[A-Za-z0-9_.]{1,64}$`)
	sinkTableLit  = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)
	sinkPGSSLMode = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}
)

const (
	sinkDotFix = `Add a field.set processor to the destination that sets .Metadata."opencdc.collection" to the bare table name, or create a table whose name contains the dots, then re-run.`
)

// Placeholders for variables inside an assembled url or dsn. net/url and
// go-sql-driver escape what they are given, and a ${VAR} would be escaped into
// something Conduit no longer substitutes, so a variable is written as a
// letters-only placeholder and replaced with ${VAR} after the string is built.
// Literal parts that contain "KCMIGRATE" are refused.
const (
	phSinkUser     = "KCMIGRATESINKPHUSER"
	phSinkPassword = "KCMIGRATESINKPHPASSWORD" //nolint:gosec // a placeholder name, not a credential
	phSinkTLS      = "KCMIGRATESINKPHTLS"
	phSinkPrefix   = "KCMIGRATE"

	sinkTrue  = "true"
	sinkFalse = "false"
)

// RefuseSinkConnectionPart is the one check every credential-derived part of
// a JDBC sink connection string passes before it is written, for both
// destinations and wherever the value came from: connection.user,
// connection.password, or a user, password, host, port or database taken from
// connection.url (after its query parameters were percent-decoded, so a user
// a%40evil.example:5432%2Fx is seen as what it decodes to). part is host,
// port, database, user or password. It returns the reason the value cannot be
// written, or "".
//
// A value is refused when it is empty (a password may be), has whitespace,
// control or non-printable characters, has any of @ : / ? # % ; (the
// delimiters of a connection string; a % left after decoding is a double
// encoding), or, for anything but a password, has any of $ { } \ ' " or a
// backtick, or the reserved placeholder prefix. The strings are then built
// with net/url and the mysql Config, never by concatenation: this check is
// the second line, not the only one. A sibling, RefuseConnectionPart, exists
// on the JDBC source branch; consolidate the two after both land.
func RefuseSinkConnectionPart(part, value string) string {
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
	if strings.ContainsAny(value, "@:/?#%;") {
		return part + " has a character (one of @ : / ? # % ;) that ends a part of a connection string"
	}
	if part == partPassword {
		return ""
	}
	if strings.ContainsAny(value, "${}\\'\"`") {
		return part + " has a character (one of $ { } \\ ' \" `) that is not written into a connection string"
	}
	if strings.Contains(value, phSinkPrefix) {
		return part + " contains a reserved placeholder"
	}
	return ""
}

// sinkRefuseCredential blocks d for a credential-derived part the central
// check refused, and withholds the connection setting.
func sinkRefuseCredential(p *Plan, d *rules.Decision, source, part, reason string) {
	p.sinkConnState().withheld = true
	sinkRefuse(d, source+": "+reason+". The value is not written into the destination's connection setting.",
		"Remove the character from the "+part+" (or set the destination's connection setting by hand), then re-run.")
}

// sinkRefuse turns d into a blocking, unsupported entry and records nothing.
func sinkRefuse(d *rules.Decision, reason, fix string) {
	blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(), reason, fix)
}

// sinkURLParams splits and percent-decodes a JDBC URL query. It refuses a
// repeated parameter, a parameter without a value and invalid encoding. The
// decoded values are checked by RefuseSinkConnectionPart (user and password)
// or by an enum (the rest). The returned error text names a parameter, never
// a value.
func sinkURLParams(q string) (map[string]string, string) {
	out := map[string]string{}
	if q == "" {
		return out, ""
	}
	for _, kv := range strings.Split(q, "&") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || !sinkParamName.MatchString(k) {
			return nil, "a query parameter has no name or no value"
		}
		dec, err := url.QueryUnescape(v)
		if err != nil {
			return nil, "the value of " + k + " is not valid percent-encoding"
		}
		v = dec
		if _, dup := out[k]; dup {
			return nil, k + " appears twice"
		}
		out[k] = v
	}
	return out, ""
}

// sinkRefusal is why a URL is not translated.
type sinkRefusal struct{ reason, fix string }

// sinkConn is a connection.url that is exactly host, port, database and
// the parameters the translation understands.
type sinkConn struct {
	host, port, db string
	params         map[string]string // every query parameter, user and password included
	decided        map[string]string // the parts the parameters decide (the TLS choice)
}

// parseSinkURL reads a connection.url of the given dialect. Nothing it
// returns or says repeats a parameter value.
func parseSinkURL(raw, dialect string) (sinkConn, *sinkRefusal) {
	rest := raw[strings.Index(raw, "://")+3:]
	rest, query, _ := strings.Cut(rest, "?")
	authority, db, hasDB := strings.Cut(rest, "/")
	host, port, _ := strings.Cut(authority, ":")
	setting := sinkSettingOf(dialect)
	switch {
	case strings.Contains(authority, ","):
		return sinkConn{}, &sinkRefusal{
			"connection.url lists several hosts (failover), which the destination's connection setting cannot carry.",
			"Name one host, or keep this connector on Kafka Connect.",
		}
	case !sinkHost.MatchString(host):
		return sinkConn{}, &sinkRefusal{
			"connection.url has no host, a user in the authority or a host that is not a plain name or IPv4 address, so it cannot be written into the destination's connection setting.",
			"Set the destination's " + setting + " by hand, or fix the URL and re-run.",
		}
	case port != "" && !sinkValidPort(port):
		return sinkConn{}, &sinkRefusal{"connection.url has a port that is not a port number.", "Fix the port and re-run."}
	case !hasDB || !sinkName.MatchString(db):
		return sinkConn{}, &sinkRefusal{
			"connection.url does not name exactly one database in plain letters, digits, '_' and '-'. The driver would pick a default that migrate cannot know.",
			"Name the database in the URL (jdbc:" + map[string]string{sinkDialectPostgres: "postgresql", sinkDialectMySQL: DialectMySQL}[dialect] + "://host:port/database) and re-run.",
		}
	}
	for _, cp := range [][2]string{{partHost, host}, {partPort, port}, {sinkPartDatabase, db}} {
		if cp[1] == "" && cp[0] == partPort {
			continue
		}
		if r := RefuseSinkConnectionPart(cp[0], cp[1]); r != "" {
			return sinkConn{}, &sinkRefusal{"connection.url: " + r + ".", "Fix the URL and re-run."}
		}
	}
	params, bad := sinkURLParams(query)
	if bad != "" {
		return sinkConn{}, &sinkRefusal{"connection.url cannot be read: " + bad + ".", "Fix the URL and re-run."}
	}
	decided, reason := sinkParamParts(dialect, params)
	if reason != "" {
		return sinkConn{}, &sinkRefusal{reason, "Remove the parameter from the URL if it has no effect, or keep this connector on Kafka Connect. Set the destination's " + setting + " by hand if you migrate anyway."}
	}
	if port == "" {
		port = map[string]string{sinkDialectPostgres: "5432", sinkDialectMySQL: "3306"}[dialect]
	}
	return sinkConn{host: host, port: port, db: db, params: params, decided: decided}, nil
}

func sinkConflict(d *rules.Decision, other, part string) {
	d.Entry = kcmigrate.Entry{
		Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
		Code:   kcmigrate.CodeKeyConflict.Reason(),
		Reason: d.KV.Key + " and " + other + " both give the " + part + " with different values; which one Kafka Connect uses is not verified.",
		Fix:    "Give the " + part + " in one place only, then re-run.",
	}
}

// sinkURL records the parts of connection.url. The URL is translated only
// when it is exactly host, port, database and the user, password and TLS
// parameters of its driver: any other parameter changes how Kafka Connect
// connects (schema, timezone, encoding, failover hosts) in a way the Conduit
// destination's connection setting cannot carry, so it blocks. A password in
// the query becomes a ${VAR} reference and never reaches the pipeline.
func sinkURL(p *Plan, d *rules.Decision) error {
	raw := strings.TrimSpace(d.KV.Value.Reveal())
	dialect := sinkDialectOfURL(raw)
	if dialect == "" {
		sinkRefuse(d, "connection.url is not a jdbc:postgresql:// or jdbc:mysql:// URL. Conduit has a destination for PostgreSQL and MySQL only.",
			"Keep this connector on Kafka Connect if it writes to another database.")
		return nil
	}
	// The destination plugin follows the dialect even when the rest of the
	// URL is refused, so the required-settings check asks for the right
	// connection setting.
	if err := p.useDestination(sinkPluginOf(dialect)); err != nil {
		return err
	}
	// A password in the query is a literal secret in the input whether or
	// not the URL is translated, so the report says so even when it blocks.
	_, query, _ := strings.Cut(raw, "?")
	for _, kv := range strings.Split(query, "&") {
		if strings.HasPrefix(kv, "password=") && len(kv) > len("password=") {
			p.literalSecret = true
		}
	}
	c, refusal := parseSinkURL(raw, dialect)
	if refusal != nil {
		sinkRefuse(d, refusal.reason, refusal.fix)
		return nil
	}
	st := p.sinkConnState()
	for _, name := range []string{partUser, partPassword} {
		if v, ok := c.params[name]; ok {
			if r := RefuseSinkConnectionPart(name, v); r != "" {
				sinkRefuseCredential(p, d, "the "+name+" parameter of connection.url", name, r)
				return nil
			}
		}
	}
	// Kafka Connect's behavior when connection.user (or .password) and the
	// URL both give a credential is not verified, so two different values
	// block instead of one being picked.
	for _, name := range []string{partUser, partPassword} {
		if v, ok := c.params[name]; ok {
			if old, set := st.parts[name]; set && old.raw != v {
				st.withheld = true
				sinkConflict(d, old.key, name)
				return nil
			}
		}
	}
	for part, v := range map[string]string{partHost: c.host, partPort: c.port, sinkPartDatabase: c.db} {
		st.parts[part] = sinkPart{value: v, raw: v, key: d.KV.Key}
	}
	for k, v := range c.decided {
		st.parts[k] = sinkPart{value: v, raw: v, key: d.KV.Key}
	}
	env := ""
	if v, ok := c.params[partUser]; ok {
		st.parts[partUser] = sinkPart{value: v, raw: v, key: d.KV.Key}
	}
	if v, ok := c.params[partPassword]; ok {
		_, e := p.secretPart(d, partPassword)
		st.parts[partPassword] = sinkPart{value: phSinkPassword, raw: v, key: d.KV.Key, env: e}
		env = e
	}
	path, err := p.settingPath(SideDestination, sinkSettingOf(dialect))
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path, Env: env}
	d.Entry.Secret = env != ""
	return nil
}

func sinkValidPort(s string) bool {
	if len(s) == 0 || len(s) > 5 {
		return false
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}

// sinkParamParts reads the query parameters the translation understands and
// returns the parts they decide (the TLS decision), or the reason a parameter
// blocks. user and password are read by the caller.
func sinkParamParts(dialect string, params map[string]string) (map[string]string, string) {
	out := map[string]string{}
	var names []string
	for k := range params {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		v := params[k]
		switch {
		case k == partUser || k == partPassword:
		case dialect == sinkDialectPostgres && k == sinkSSLModeParam:
			if !slices.Contains(sinkPGSSLMode, v) {
				return nil, "connection.url sets sslmode to a value that is not one of " + strings.Join(sinkPGSSLMode, ", ") + "."
			}
			out[sinkSSLModeParam] = v
		case dialect == sinkDialectMySQL && (k == mysqlSSLModeParam || k == mysqlUseSSLParam):
			// Only an explicit "off" decides TLS; everything else is a
			// variable the operator sets (see sinkDSN), as for Debezium MySQL.
			if k == mysqlSSLModeParam && !slices.Contains([]string{"DISABLED", "PREFERRED", "REQUIRED", "VERIFY_CA", "VERIFY_IDENTITY"}, v) {
				return nil, "connection.url sets sslMode to a value migrate does not know."
			}
			if k == mysqlUseSSLParam && v != sinkTrue && v != sinkFalse {
				return nil, "connection.url sets useSSL to a value that is not true or false."
			}
		default:
			return nil, "connection.url sets the driver parameter " + k + ", which the destination's connection setting does not carry. Only host, port, database, user, password and the TLS parameters are translated: a schema, timezone, encoding or failover parameter changes where or how rows are written."
		}
	}
	if dialect == sinkDialectMySQL {
		switch ssl, hasSSL := params[mysqlSSLModeParam]; {
		case hasSSL && ssl == "DISABLED", !hasSSL && params[mysqlUseSSLParam] == sinkFalse:
			out[partTLS] = sinkFalse
		}
	}
	return out, ""
}

// secretPart records the variable that stands for a secret inside a
// connection.url parameter and returns the ${VAR} reference and its name.
func (p *Plan) secretPart(d *rules.Decision, part string) (ref, env string) {
	name := strings.Trim(envUnsafe.ReplaceAllString("KC_"+strings.ToUpper(p.ID+"_"+d.KV.Key+"_"+part), "_"), "_")
	env = p.envs.claim(name, p.ID+"\x00"+d.KV.Key+"\x00"+part)
	p.secrets = append(p.secrets, Secret{
		Connector: p.ID, Key: d.KV.Key, Origin: d.KV.Origin.String() + ", the " + part + " parameter",
		Env: env, Literal: true,
	})
	return "${" + env + "}", env
}

// sinkLogin records connection.user or connection.password. A password
// (or a config-provider reference) becomes a ${VAR} reference.
func sinkLogin(p *Plan, d *rules.Decision) error {
	part := d.Emit.Args["part"]
	if part != partUser && part != partPassword {
		return cerrors.Errorf("key %s: jdbc-login part %q is not user or password", d.KV.Key, part)
	}
	raw := strings.TrimSpace(d.KV.Value.Reveal())
	value, env := raw, ""
	// A config-provider reference is replaced by a variable, so its text is
	// never written; anything else is checked before it is used, a password
	// too, because the operator's value replaces a variable in the same
	// string.
	if !rules.IsReference(raw) {
		if r := RefuseSinkConnectionPart(part, raw); r != "" {
			sinkRefuseCredential(p, d, d.KV.Key, part, r)
			return nil
		}
	}
	if part == partPassword || d.Secret || kcmigrate.IsSecretKey(d.KV.Key) || rules.IsReference(raw) {
		_, env = p.secretRef(d)
		value = phSinkPassword
		if part == partUser {
			value = phSinkUser
		}
	} else if !sinkUser.MatchString(raw) {
		sinkRefuseCredential(p, d, d.KV.Key, part, part+" has characters other than letters, digits, '.', '_' and '-'")
		return nil
	}
	st := p.sinkConnState()
	if old, ok := st.parts[part]; ok && old.raw != raw {
		st.withheld = true
		sinkConflict(d, old.key, part)
		return nil
	}
	st.parts[part] = sinkPart{value: value, raw: raw, key: d.KV.Key, env: env}
	dialect := p.sinkDialectOf()
	path, err := p.settingPath(SideDestination, sinkSettingOf(dialect))
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path, Env: env}
	d.Entry.Secret = env != ""
	return nil
}

// sinkDialectCheck blocks a dialect.name that disagrees with connection.url:
// Kafka Connect would write with one dialect's SQL to the other's server, or
// refuse, and migrate cannot tell which.
func sinkDialectCheck(p *Plan, d *rules.Decision) error {
	want := d.Emit.Args["dialect"]
	if got := p.sinkDialectOf(); got != want {
		sinkRefuse(d, "dialect.name names the "+want+" dialect, but connection.url does not select it.",
			"Make dialect.name and connection.url agree, then re-run.")
		return nil
	}
	return nil
}

// sinkPKMode refines pk.mode=record_key: the postgres destination upserts on
// the record key; the mysql destination uses the table's own keys.
func sinkPKMode(p *Plan, d *rules.Decision) error {
	if p.sinkDialectOf() == sinkDialectMySQL {
		d.Entry.Status, d.Entry.Code = kcmigrate.StatusApproximated, kcmigrate.CodeKeyApproximated.Reason()
		d.Entry.Reason = "The mysql destination takes no key setting: it writes a keyed record with ON DUPLICATE KEY UPDATE, which matches on the table's primary and unique keys, not on the record key fields."
		d.Entry.Fix = "Check that the table's primary key columns are the fields of the record key."
	}
	return nil
}

// sinkInsertMode decides insert.mode=upsert. Upsert needs pk.mode=record_key
// to be what the destination does (pk.mode kafka or record_value are blocked
// on their own entries).
func sinkInsertMode(p *Plan, d *rules.Decision) error {
	if strings.EqualFold(p.config["pk.mode"], "record_key") {
		return nil
	}
	d.Entry.Blocking = true
	d.Entry.Reason = "insert.mode=upsert matches rows on the key chosen by pk.mode, and only pk.mode=record_key is what the destination does (it upserts on the record key). Any other pk.mode, or none, has no counterpart."
	d.Entry.Fix = "Set pk.mode=record_key in the Kafka Connect connector, or keep this connector on Kafka Connect."
	return nil
}

// sinkTableResult is what the table naming of a JDBC sink comes to.
type sinkTableResult struct {
	// refuse, with fix, is set when no table can be written: the entry or note
	// blocks.
	refuse, fix string
	// template is the postgres destination's table, set when write is true.
	template string
	write    bool
	// reason replaces the entry's reason on success.
	reason string
}

// sinkTable translates table.name.format.
//
// Kafka Connect splits a topic name on every unquoted '.' into catalog,
// schema and table, and a quoted placeholder ("${topic}") keeps the whole
// topic as one table name (Confluent JDBC sink docs, "Table parsing", fetched
// 2026-12-03). The postgres destination quotes the table as one identifier
// and does not split schema.table, and the Kafka source sets
// opencdc.collection to the topic verbatim, so a dotted topic with an
// unquoted placeholder would be written to a table of another name. That
// case, a format that produces a dot, and a topic list that is not a literal
// list (topics.regex, a reference) are blocking.
//
// The mysql destination has no table setting: it takes opencdc.collection
// and splits db.table itself, which is not verified to match Kafka Connect's
// split, so a dotted topic blocks there too and any format other than
// ${topic} is refused.
func sinkTable(p *Plan, d *rules.Decision) error {
	dialect := p.sinkDialectOf()
	if dialect == "" {
		sinkRefuse(d, "table.name.format depends on the destination database, which connection.url does not give as PostgreSQL or MySQL.",
			"Fix connection.url, then re-run.")
		return nil
	}
	res := p.sinkTableFor(dialect, strings.TrimSpace(d.KV.Value.Reveal()))
	if res.refuse != "" {
		sinkRefuse(d, res.refuse, res.fix)
		return nil
	}
	if res.write {
		if err := set(p, d, SideDestination, "table", Literal(res.template), ""); err != nil {
			return err
		}
		if d.Entry.Target == nil {
			return nil // a conflict or a higher layer owns the setting
		}
	}
	d.Entry.Reason = res.reason
	return nil
}

// sinkTableFor decides the table of a destination for a table.name.format
// value; the default is "${topic}".
func (p *Plan) sinkTableFor(dialect, format string) sinkTableResult {
	const placeholder = "${topic}"
	quoted := format == `"`+placeholder+`"`
	if quoted {
		format = placeholder
	}
	usesTopic := strings.Contains(format, placeholder)
	var topics []string
	if usesTopic {
		var reason string
		topics, reason = p.sinkLiteralTopics()
		if reason != "" {
			return sinkTableResult{refuse: "table.name.format uses ${topic}, but " + reason, fix: "List the topics in topics as literal names, then re-run."}
		}
	}
	dotted := ""
	for _, t := range topics {
		if strings.Contains(t, ".") {
			dotted = t
			break
		}
	}
	if dialect == sinkDialectMySQL {
		switch {
		case format != placeholder:
			return sinkTableResult{
				refuse: "The mysql destination takes the table from opencdc.collection and has no table setting, so a table.name.format other than ${topic} cannot be written.",
				fix:    `Add a field.set processor to the destination that sets .Metadata."opencdc.collection" to the table name, then re-run.`,
			}
		case dotted != "":
			return sinkTableResult{
				refuse: "The topic " + dotted + " has a '.'. Kafka Connect splits an unquoted ${topic} on it (and from version 10.7.7 fills the missing catalog and schema from the connection); a quoted one keeps it as one table name. The mysql destination splits db.table itself, and whether that matches Kafka Connect's split is not verified.",
				fix:    sinkDotFix,
			}
		}
		return sinkTableResult{reason: "The mysql destination writes each record to the table named by its opencdc.collection, which the Kafka source sets to the topic name; it has no table setting."}
	}
	// postgres
	if strings.ContainsAny(format, "\"`") {
		return sinkTableResult{
			refuse: "table.name.format contains a quote character other than the whole-placeholder form \"${topic}\", so which table it names is not translated.",
			fix:    "Use a plain table name or ${topic} in the format, then re-run.",
		}
	}
	var tmpl strings.Builder
	for i, lit := range strings.Split(format, placeholder) {
		if i > 0 {
			tmpl.WriteString(collectionTemplate)
		}
		if !sinkTableLit.MatchString(lit) {
			return sinkTableResult{
				refuse: "table.name.format has text around ${topic} with characters other than letters, digits, '_' and '-'. Kafka Connect splits such a name on '.' or treats another placeholder or quote its own way, which the postgres destination (one quoted identifier) does not.",
				fix:    sinkDotFix,
			}
		}
		tmpl.WriteString(lit)
	}
	if usesTopic && !quoted && dotted != "" {
		return sinkTableResult{
			refuse: "The topic " + dotted + " has a '.', and Kafka Connect splits an unquoted ${topic} on it into catalog, schema and table. The postgres destination quotes the table as one identifier and does not split schema.table, so it would write to a table literally named " + dotted + ", not to the table and schema Kafka Connect resolved.",
			fix:    sinkDotFix,
		}
	}
	res := sinkTableResult{template: tmpl.String(), write: true}
	switch {
	case !usesTopic:
		res.reason = "Written as the postgres destination's table: every record goes to this one table."
	case quoted && dotted != "":
		res.reason = "The quoted placeholder keeps the topic name, dots included, as one table name; the postgres destination quotes the table as one identifier, so both write the same table."
	default:
		res.reason = "Written as the postgres destination's table template; the Kafka source sets opencdc.collection to the topic name. No topic has a '.', so Kafka Connect's split into catalog, schema and table has one part."
	}
	return res
}

// sinkLiteralTopics returns the literal topics of the connector, or the
// reason they are not known: topics.regex selects topics by pattern, and an
// empty list names none.
func (p *Plan) sinkLiteralTopics() ([]string, string) {
	if p.config["topics.regex"] != "" {
		return nil, "topics.regex selects the topics by pattern, so migrate cannot tell whether one of them has a '.'."
	}
	var out []string
	for _, t := range listSplit.Split(p.config["topics"], -1) {
		if t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, "the config has no topics, so migrate cannot tell which topic names the table."
	}
	for _, t := range out {
		if rules.IsReference(t) {
			return nil, "topics holds a config-provider reference, which migrate cannot read offline."
		}
	}
	return out, ""
}

// sinkPipeline is the finisher of the JDBC sink family.
//
// It writes the destination's connection setting from the recorded parts and
// returns the family's connector-level notes. The notes carry the outcomes
// that --accept-gaps alone does not accept (migrate.NamedAcceptanceRules):
// each says a stored row would differ silently from what Kafka Connect left,
// or a delete or key change would not do what it did (invariant 6).
func sinkPipeline(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	dialect := p.sinkDialectOf()
	var notes []kcmigrate.Note
	if dialect != "" {
		n, err := p.writeSinkConnection(dialect)
		if err != nil {
			return nil, err
		}
		notes = append(notes, n...)
	}
	if _, set := p.config["table.name.format"]; !set && dialect != "" {
		// An absent key has no entry to block. Kafka Connect's default is
		// ${topic}, unquoted, so the same dotted-topic rule applies.
		if res := p.sinkTableFor(dialect, "${topic}"); res.refuse != "" {
			notes = append(notes, kcmigrate.Note{
				Code: kcmigrate.CodeDefaultDiffers.Reason(), Blocking: true, Rule: FinishJDBCSink + "/table-name",
				Reason: "table.name.format is absent, so Kafka Connect uses ${topic}. " + res.refuse,
				Fix:    res.fix,
			})
		}
	}
	notes = append(notes, sinkDeleteNotes(p, dialect)...)
	notes = append(notes, sinkKeyNotes(p, dialect)...)
	return notes, nil
}

// writeSinkConnection assembles url (postgres) or dsn (mysql). A missing
// host or database leaves the setting unset, and the required-settings check
// reports it. The TLS parameter of a MySQL dsn is the operator's unless the
// URL switched TLS off explicitly: the go-sql-driver default is plaintext,
// and the JDBC driver's default depends on the server, so a pipeline is never
// given a transport the migration chose by default. When a part is not known
// (a credential variable, or that tls parameter) the whole setting is one
// variable (writeConnectionVariable).
func (p *Plan) writeSinkConnection(dialect string) ([]kcmigrate.Note, error) {
	st := p.sinkConnState()
	if st.withheld {
		return nil, nil // the entries say why; the required-settings check asks for the setting
	}
	parts := st.parts
	host, port, db := parts[partHost].value, parts[partPort].value, parts[sinkPartDatabase].value
	if host == "" || db == "" {
		return nil, nil
	}
	user, password := parts[partUser], parts[partPassword]
	if password.value != "" && user.value == "" {
		return []kcmigrate.Note{{
			Code: kcmigrate.CodeKeyRequired.Reason(), Blocking: true, Rule: FinishJDBCSink + "/user",
			Reason: "The config gives a password but no user (connection.user or a user parameter in connection.url), so the connection setting cannot be written without guessing the user.",
			Fix:    "Set connection.user in the Kafka Connect config, then re-run.",
		}}, nil
	}
	// Defence in depth: every value is checked again where the string is
	// built, so no path that records a part can skip RefuseSinkConnectionPart.
	for _, cp := range []struct{ part, value string }{{partHost, host}, {partPort, port}, {sinkPartDatabase, db}} {
		if r := RefuseSinkConnectionPart(cp.part, cp.value); r != "" {
			return nil, cerrors.Errorf(FinishJDBCSink+": a recorded %s was not checked: %s", cp.part, r)
		}
	}
	if user.env == "" && user.value != "" {
		if r := RefuseSinkConnectionPart(partUser, user.value); r != "" {
			return nil, cerrors.Errorf(FinishJDBCSink+": a recorded user was not checked: %s", r)
		}
	}
	var setting, value, encoding string
	tlsOpen := false
	switch dialect {
	case sinkDialectMySQL:
		cfg := mysql.NewConfig()
		cfg.User, cfg.Passwd, cfg.Net = user.value, password.value, "tcp"
		cfg.Addr = net.JoinHostPort(host, port)
		cfg.DBName = db
		if parts[partTLS].value == sinkFalse {
			cfg.TLSConfig = sinkFalse
		} else {
			cfg.TLSConfig = phSinkTLS
			tlsOpen = true
		}
		setting, value, encoding = settingDSN, cfg.FormatDSN(), encodingMySQLDSN
	default:
		u := url.URL{Scheme: "postgres", Host: net.JoinHostPort(host, port), Path: "/" + db}
		switch {
		case password.value != "":
			u.User = url.UserPassword(user.value, password.value)
		case user.value != "":
			u.User = url.User(user.value)
		}
		if m := parts[sinkSSLModeParam].value; m != "" {
			u.RawQuery = url.Values{sinkSSLModeParam: {m}}.Encode()
		}
		setting, value, encoding = sinkSettingURL, u.String(), encodingPGURL
	}
	// Invariant 6: a variable is never substituted into one part of the
	// connection string; with any unknown part the whole setting is one.
	if shape, unknown := sinkShape(value, st, tlsOpen); len(unknown) > 0 {
		return p.writeConnectionVariable(connString{
			side: SideDestination, setting: setting, key: "(jdbc connection)", rule: FinishJDBCSink,
			shape: shape, encoding: encoding, unknown: unknown,
		})
	}
	// Every part is known and literal: the file text escapes a '$' as "$$".
	written := Literal(value)
	if n := p.refuseUnwritablePart(SideDestination, setting, FinishJDBCSink, written); n != nil {
		return n, nil
	}
	if _, _, err := p.Set(SideDestination, setting, written, "(jdbc connection)"); err != nil && !isConflict(err) {
		return nil, cerrors.Errorf(FinishJDBCSink+": %w", err)
	}
	return nil, nil
}

// sinkShape replaces the placeholders in a string net/url or the mysql Config
// built with the {key} the operator fills in, and returns the unknown parts.
// A string without placeholders has no unknown part.
func sinkShape(s string, st *sinkState, tlsOpen bool) (string, []connPart) {
	var unknown []connPart
	var pairs []string
	if u := st.parts[partUser]; u.env != "" {
		unknown = append(unknown, connPart{key: u.key, env: u.env})
		pairs = append(pairs, phSinkUser, "{"+u.key+"}")
	}
	if pw := st.parts[partPassword]; pw.env != "" {
		unknown = append(unknown, connPart{key: pw.key, env: pw.env})
		pairs = append(pairs, phSinkPassword, "{"+pw.key+"}")
	}
	if tlsOpen {
		unknown = append(unknown, connPart{key: partTLS})
		pairs = append(pairs, phSinkTLS, "{tls: true, skip-verify, preferred or false}")
	}
	if len(pairs) == 0 {
		return s, nil
	}
	return strings.NewReplacer(pairs...).Replace(s), unknown
}

func sinkDeleteNotes(p *Plan, dialect string) []kcmigrate.Note {
	var mysqlPK string
	if dialect == sinkDialectMySQL {
		mysqlPK = " The mysql destination refuses a delete on a table with no primary key (mysql.destination.delete_without_primary_key), which is a fail-closed outcome Kafka Connect does not have."
	}
	switch v, set := p.config["delete.enabled"]; {
	case set && strings.EqualFold(v, "true"):
		return []kcmigrate.Note{{
			Code: kcmigrate.CodeDeliverySemanticsDiffer.Reason(), Blocking: true, Rule: FinishJDBCSink + "/delete-enabled",
			Reason: "delete.enabled=true makes Kafka Connect delete the row of a tombstone (a record with a key and no value). The Kafka source emits every Kafka record as a create, and a tombstone arrives as a create with an empty payload, which the postgres destination rejects (postgres.destination.payload_empty, read from `conduit-connector-postgres v0.24.1`, not run). The pipeline stops at the first tombstone, and with a dead-letter queue configured the tombstone goes to the queue and the row stays: the table silently differs from the one Kafka Connect kept. The mysql destination's handling of that record is not verified." + mysqlPK,
			Fix:    "Keep this connector on Kafka Connect while its topics carry tombstones, or add a processor that turns an empty-value record into a delete operation and check it against a copy of the table. Accept with --accept-gaps --accept-gap-code kc.delivery_semantics_differ only after checking that no topic carries tombstones and the dead-letter queue is off.",
		}}
	case !set || strings.EqualFold(v, "false"):
		return []kcmigrate.Note{{
			Code: kcmigrate.CodeDefaultDiffers.Reason(), Blocking: true, Rule: FinishJDBCSink + "/delete-not-enabled",
			Reason: "delete.enabled is false or not set, so Kafka Connect deletes no row: a tombstone fails its task (Confluent JDBC sink docs, fetched 2026-12-03). Conduit's destinations apply a delete operation to the table, and migrate does not know which operations the topics' records turn into once an SMT or a later pipeline processor has run. With the Kafka source alone a tombstone is a create with an empty payload, which the postgres destination rejects, so the pipeline stops where Kafka Connect stopped (read from `conduit-connector-postgres v0.24.1`, not run; the mysql destination is not verified)." + mysqlPK,
			Fix:    "Check that no processor in the pipeline sets the operation to delete, then accept with --accept-gaps --accept-gap-code kc.default_differs. To keep deletes out of the destination regardless, add a filter processor that drops delete operations.",
		}}
	}
	return nil
}

func sinkKeyNotes(p *Plan, dialect string) []kcmigrate.Note {
	var notes []kcmigrate.Note
	if v, set := p.config["pk.mode"]; !set || strings.EqualFold(v, "none") {
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeDefaultDiffers.Reason(), Blocking: true, Rule: FinishJDBCSink + "/pk-mode-none",
			Reason: "pk.mode is none (set, or Kafka Connect's default when the key is absent), so Kafka Connect appends every record as a new row with a plain INSERT and never matches an existing row. Conduit's destinations write a record that carries a key as an upsert on that key, so a later record with the same key overwrites the row Kafka Connect would have kept next to it. Rows differ silently (invariant 6).",
			Fix:    "Set pk.mode=record_key and pk.fields (with insert.mode=upsert) in the Kafka Connect connector before migrating, so both systems upsert on the key, or accept the overwrite with --accept-gaps --accept-gap-code kc.default_differs after checking that no record key repeats on purpose.",
		})
	}
	if v := p.config["insert.mode"]; strings.EqualFold(v, "upsert") {
		reason := "insert.mode=upsert: a record whose key differs from the key of the row it updates is written as a new row, and the row under the old key stays (`conduit-connector-postgres#386`, open). Whether Kafka Connect leaves the old row too is not verified. With the Kafka source every record is a create, so the case is a topic that carries a key change as a plain record rather than as a delete and a create."
		if dialect == sinkDialectMySQL {
			reason += " The mysql destination upserts the same way (ON DUPLICATE KEY UPDATE) and is not verified."
		}
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeDeliverySemanticsDiffer.Reason(), Blocking: true, Rule: FinishJDBCSink + "/upsert-key-change",
			Reason: reason,
			Fix:    "Fix `conduit-connector-postgres#386` first, or keep this connector on Kafka Connect, or accept with --accept-gaps --accept-gap-code kc.delivery_semantics_differ after checking that keys of existing rows never change.",
		})
	}
	return notes
}
