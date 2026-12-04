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
	"regexp"
	"slices"
	"strings"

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
	// KindJDBCURL records the parts of connection.url (host, port, database,
	// user, password, the TLS decision) and selects the destination plugin.
	KindJDBCURL = "jdbc-url"
	// KindJDBCLogin records connection.user or connection.password.
	// Argument: part (user or password).
	KindJDBCLogin = "jdbc-login"
	// KindJDBCDialect checks dialect.name against the scheme of
	// connection.url. Argument: dialect (postgres or mysql).
	KindJDBCDialect = "jdbc-dialect"
	// KindJDBCTable translates table.name.format into the postgres
	// destination's table template, only when that writes the table Kafka
	// Connect wrote (jdbcTable).
	KindJDBCTable = "jdbc-table"
	// KindJDBCPKMode refines pk.mode=record_key per destination.
	KindJDBCPKMode = "jdbc-pk-mode"
	// KindJDBCInsertMode decides insert.mode=upsert, which needs
	// pk.mode=record_key.
	KindJDBCInsertMode = "jdbc-insert-mode"

	// FinishJDBCSink assembles the destination's connection setting and
	// writes the connector-level notes of the family.
	FinishJDBCSink = "jdbc-sink"
)

// Destination plugins of the JDBC sink and the dialects that select them.
const (
	jdbcPostgresPlugin = "builtin:postgres"
	jdbcMySQLPlugin    = "mysql"
	dialectPostgres    = "postgres"
	dialectMySQL       = "mysql"
	settingURL         = "url"
	sslModeParam       = "sslmode"
)

// jdbcPart is one recorded connection part and the key that set it.
type jdbcPart struct {
	value string // as written into the setting: a ${VAR} for a secret
	raw   string // compared only, never written
	key   string
}

type jdbcState struct {
	parts map[string]jdbcPart
	// conflict is set when two keys gave one credential two values. No
	// connection setting is written then: which value Kafka Connect uses is
	// not verified, and --accept-gaps must not run a pipeline that guessed.
	conflict bool
}

func (p *Plan) jdbcState() *jdbcState {
	if p.jdbc == nil {
		p.jdbc = &jdbcState{parts: map[string]jdbcPart{}}
	}
	return p.jdbc
}

// jdbcDialectOf returns the destination dialect connection.url selects, ""
// when the key is absent or names another database. It reads the config, so
// a key that is applied before connection.url sees the same answer.
func (p *Plan) jdbcDialectOf() string {
	return jdbcDialectOfURL(p.config["connection.url"])
}

func jdbcDialectOfURL(u string) string {
	lower := strings.ToLower(strings.TrimSpace(u))
	switch {
	case strings.HasPrefix(lower, "jdbc:postgresql://"):
		return dialectPostgres
	case strings.HasPrefix(lower, "jdbc:mysql://"):
		return dialectMySQL
	}
	return ""
}

func jdbcPluginOf(dialect string) string {
	if dialect == dialectMySQL {
		return jdbcMySQLPlugin
	}
	return jdbcPostgresPlugin
}

func jdbcSettingOf(dialect string) string {
	if dialect == dialectMySQL {
		return settingDSN
	}
	return settingURL
}

var (
	jdbcHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	jdbcName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	jdbcUser = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	// jdbcParamName is a JDBC URL parameter name that is safe to repeat in a
	// report. A value is never repeated.
	jdbcParamName = regexp.MustCompile(`^[A-Za-z0-9_.]{1,64}$`)
	jdbcTableLit  = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)
	jdbcPGSSLMode = []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"}
)

const (
	jdbcDotFix = `Add a field.set processor to the destination that sets .Metadata."opencdc.collection" to the bare table name, or create a table whose name contains the dots, then re-run.`
)

// jdbcRefuse turns d into a blocking, unsupported entry and records nothing.
func jdbcRefuse(d *rules.Decision, reason, fix string) {
	blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(), reason, fix)
}

// jdbcURLParams splits a JDBC URL query. It refuses a value with a percent
// escape (not decoded here, so never guessed), a repeated parameter and a
// parameter without a value. The returned error text names a parameter, never
// a value.
func jdbcURLParams(q string) (map[string]string, string) {
	out := map[string]string{}
	if q == "" {
		return out, ""
	}
	for _, kv := range strings.Split(q, "&") {
		k, v, ok := strings.Cut(kv, "=")
		switch {
		case !ok || k == "" || !jdbcParamName.MatchString(k):
			return nil, "a query parameter has no name or no value"
		case strings.Contains(v, "%"):
			return nil, "the value of " + k + " has a percent escape, which migrate does not decode"
		}
		if _, dup := out[k]; dup {
			return nil, k + " appears twice"
		}
		out[k] = v
	}
	return out, ""
}

// jdbcRefusal is why a URL is not translated.
type jdbcRefusal struct{ reason, fix string }

// jdbcConn is a connection.url that is exactly host, port, database and
// the parameters the translation understands.
type jdbcConn struct {
	host, port, db string
	params         map[string]string // every query parameter, user and password included
	decided        map[string]string // the parts the parameters decide (the TLS choice)
}

// parseJDBCURL reads a connection.url of the given dialect. Nothing it
// returns or says repeats a parameter value.
func parseJDBCURL(raw, dialect string) (jdbcConn, *jdbcRefusal) {
	rest := raw[strings.Index(raw, "://")+3:]
	rest, query, _ := strings.Cut(rest, "?")
	authority, db, hasDB := strings.Cut(rest, "/")
	host, port, _ := strings.Cut(authority, ":")
	setting := jdbcSettingOf(dialect)
	switch {
	case strings.Contains(authority, ","):
		return jdbcConn{}, &jdbcRefusal{
			"connection.url lists several hosts (failover), which the destination's connection setting cannot carry.",
			"Name one host, or keep this connector on Kafka Connect.",
		}
	case !jdbcHost.MatchString(host):
		return jdbcConn{}, &jdbcRefusal{
			"connection.url has no host, a user in the authority or a host that is not a plain name or IPv4 address, so it cannot be written into the destination's connection setting.",
			"Set the destination's " + setting + " by hand, or fix the URL and re-run.",
		}
	case port != "" && !validPort(port):
		return jdbcConn{}, &jdbcRefusal{"connection.url has a port that is not a port number.", "Fix the port and re-run."}
	case !hasDB || !jdbcName.MatchString(db):
		return jdbcConn{}, &jdbcRefusal{
			"connection.url does not name exactly one database in plain letters, digits, '_' and '-'. The driver would pick a default that migrate cannot know.",
			"Name the database in the URL (jdbc:" + map[string]string{dialectPostgres: "postgresql", dialectMySQL: "mysql"}[dialect] + "://host:port/database) and re-run.",
		}
	}
	params, bad := jdbcURLParams(query)
	if bad != "" {
		return jdbcConn{}, &jdbcRefusal{"connection.url cannot be read: " + bad + ".", "Fix the URL and re-run."}
	}
	decided, reason := jdbcParamParts(dialect, params)
	if reason != "" {
		return jdbcConn{}, &jdbcRefusal{reason, "Remove the parameter from the URL if it has no effect, or keep this connector on Kafka Connect. Set the destination's " + setting + " by hand if you migrate anyway."}
	}
	if port == "" {
		port = map[string]string{dialectPostgres: "5432", dialectMySQL: "3306"}[dialect]
	}
	return jdbcConn{host: host, port: port, db: db, params: params, decided: decided}, nil
}

func jdbcConflict(d *rules.Decision, other, part string) {
	d.Entry = kcmigrate.Entry{
		Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
		Code:   kcmigrate.CodeKeyConflict.Reason(),
		Reason: d.KV.Key + " and " + other + " both give the " + part + " with different values; which one Kafka Connect uses is not verified.",
		Fix:    "Give the " + part + " in one place only, then re-run.",
	}
}

// jdbcURL records the parts of connection.url. The URL is translated only
// when it is exactly host, port, database and the user, password and TLS
// parameters of its driver: any other parameter changes how Kafka Connect
// connects (schema, timezone, encoding, failover hosts) in a way the Conduit
// destination's connection setting cannot carry, so it blocks. A password in
// the query becomes a ${VAR} reference and never reaches the pipeline.
func jdbcURL(p *Plan, d *rules.Decision) error {
	raw := strings.TrimSpace(d.KV.Value.Reveal())
	dialect := jdbcDialectOfURL(raw)
	if dialect == "" {
		jdbcRefuse(d, "connection.url is not a jdbc:postgresql:// or jdbc:mysql:// URL. Conduit has a destination for PostgreSQL and MySQL only.",
			"Keep this connector on Kafka Connect if it writes to another database.")
		return nil
	}
	// The destination plugin follows the dialect even when the rest of the
	// URL is refused, so the required-settings check asks for the right
	// connection setting.
	if err := p.useDestination(jdbcPluginOf(dialect)); err != nil {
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
	c, refusal := parseJDBCURL(raw, dialect)
	if refusal != nil {
		jdbcRefuse(d, refusal.reason, refusal.fix)
		return nil
	}
	st := p.jdbcState()
	// Kafka Connect's behavior when connection.user (or .password) and the
	// URL both give a credential is not verified, so two different values
	// block instead of one being picked.
	for _, name := range []string{partUser, partPassword} {
		if v, ok := c.params[name]; ok {
			if old, set := st.parts[name]; set && old.raw != v {
				st.conflict = true
				jdbcConflict(d, old.key, name)
				return nil
			}
		}
	}
	for part, v := range map[string]string{partHost: c.host, partPort: c.port, "database": c.db} {
		st.parts[part] = jdbcPart{value: v, raw: v, key: d.KV.Key}
	}
	for k, v := range c.decided {
		st.parts[k] = jdbcPart{value: v, raw: v, key: d.KV.Key}
	}
	env := ""
	if v, ok := c.params[partUser]; ok {
		st.parts[partUser] = jdbcPart{value: v, raw: v, key: d.KV.Key}
	}
	if v, ok := c.params[partPassword]; ok {
		ref, e := p.secretPart(d, partPassword)
		st.parts[partPassword] = jdbcPart{value: ref, raw: v, key: d.KV.Key}
		env = e
	}
	path, err := p.settingPath(SideDestination, jdbcSettingOf(dialect))
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path, Env: env}
	d.Entry.Secret = env != ""
	return nil
}

func validPort(s string) bool {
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

// jdbcParamParts reads the query parameters the translation understands and
// returns the parts they decide (the TLS decision), or the reason a parameter
// blocks. user and password are read by the caller.
func jdbcParamParts(dialect string, params map[string]string) (map[string]string, string) {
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
		case dialect == dialectPostgres && k == sslModeParam:
			if !slices.Contains(jdbcPGSSLMode, v) {
				return nil, "connection.url sets sslmode to a value that is not one of " + strings.Join(jdbcPGSSLMode, ", ") + "."
			}
			out[sslModeParam] = v
		case dialect == dialectMySQL && (k == "sslMode" || k == "useSSL"):
			// Only an explicit "off" decides TLS; everything else is a
			// variable the operator sets (see jdbcDSN), as for Debezium MySQL.
			if k == "sslMode" && !slices.Contains([]string{"DISABLED", "PREFERRED", "REQUIRED", "VERIFY_CA", "VERIFY_IDENTITY"}, v) {
				return nil, "connection.url sets sslMode to a value migrate does not know."
			}
			if k == "useSSL" && v != tlsOn && v != tlsOff {
				return nil, "connection.url sets useSSL to a value that is not true or false."
			}
		default:
			return nil, "connection.url sets the driver parameter " + k + ", which the destination's connection setting does not carry. Only host, port, database, user, password and the TLS parameters are translated: a schema, timezone, encoding or failover parameter changes where or how rows are written."
		}
	}
	if dialect == dialectMySQL {
		switch ssl, hasSSL := params["sslMode"]; {
		case hasSSL && ssl == "DISABLED", !hasSSL && params["useSSL"] == "false":
			out[partTLS] = tlsOff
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

// jdbcLogin records connection.user or connection.password. A password
// (or a config-provider reference) becomes a ${VAR} reference.
func jdbcLogin(p *Plan, d *rules.Decision) error {
	part := d.Emit.Args["part"]
	if part != partUser && part != partPassword {
		return cerrors.Errorf("key %s: jdbc-login part %q is not user or password", d.KV.Key, part)
	}
	raw := strings.TrimSpace(d.KV.Value.Reveal())
	value, env := raw, ""
	if part == partPassword || d.Secret || kcmigrate.IsSecretKey(d.KV.Key) || rules.IsReference(raw) {
		value, env = p.secretRef(d)
	} else if !jdbcUser.MatchString(raw) {
		jdbcRefuse(d, d.KV.Key+" has characters that cannot be written into a connection setting without escaping.",
			"Set the destination's connection setting by hand, or fix the value and re-run.")
		return nil
	}
	st := p.jdbcState()
	if old, ok := st.parts[part]; ok && old.raw != raw {
		st.conflict = true
		jdbcConflict(d, old.key, part)
		return nil
	}
	st.parts[part] = jdbcPart{value: value, raw: raw, key: d.KV.Key}
	dialect := p.jdbcDialectOf()
	path, err := p.settingPath(SideDestination, jdbcSettingOf(dialect))
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path, Env: env}
	d.Entry.Secret = env != ""
	return nil
}

// jdbcDialectCheck blocks a dialect.name that disagrees with connection.url:
// Kafka Connect would write with one dialect's SQL to the other's server, or
// refuse, and migrate cannot tell which.
func jdbcDialectCheck(p *Plan, d *rules.Decision) error {
	want := d.Emit.Args["dialect"]
	if got := p.jdbcDialectOf(); got != want {
		jdbcRefuse(d, "dialect.name names the "+want+" dialect, but connection.url does not select it.",
			"Make dialect.name and connection.url agree, then re-run.")
		return nil
	}
	return nil
}

// jdbcPKMode refines pk.mode=record_key: the postgres destination upserts on
// the record key; the mysql destination uses the table's own keys.
func jdbcPKMode(p *Plan, d *rules.Decision) error {
	if p.jdbcDialectOf() == dialectMySQL {
		d.Entry.Status, d.Entry.Code = kcmigrate.StatusApproximated, kcmigrate.CodeKeyApproximated.Reason()
		d.Entry.Reason = "The mysql destination takes no key setting: it writes a keyed record with ON DUPLICATE KEY UPDATE, which matches on the table's primary and unique keys, not on the record key fields."
		d.Entry.Fix = "Check that the table's primary key columns are the fields of the record key."
	}
	return nil
}

// jdbcInsertMode decides insert.mode=upsert. Upsert needs pk.mode=record_key
// to be what the destination does (pk.mode kafka or record_value are blocked
// on their own entries).
func jdbcInsertMode(p *Plan, d *rules.Decision) error {
	if strings.EqualFold(p.config["pk.mode"], "record_key") {
		return nil
	}
	d.Entry.Blocking = true
	d.Entry.Reason = "insert.mode=upsert matches rows on the key chosen by pk.mode, and only pk.mode=record_key is what the destination does (it upserts on the record key). Any other pk.mode, or none, has no counterpart."
	d.Entry.Fix = "Set pk.mode=record_key in the Kafka Connect connector, or keep this connector on Kafka Connect."
	return nil
}

// jdbcTableResult is what the table naming of a JDBC sink comes to.
type jdbcTableResult struct {
	// refuse, with fix, is set when no table can be written: the entry or note
	// blocks.
	refuse, fix string
	// template is the postgres destination's table, set when write is true.
	template string
	write    bool
	// reason replaces the entry's reason on success.
	reason string
}

// jdbcTable translates table.name.format.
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
func jdbcTable(p *Plan, d *rules.Decision) error {
	dialect := p.jdbcDialectOf()
	if dialect == "" {
		jdbcRefuse(d, "table.name.format depends on the destination database, which connection.url does not give as PostgreSQL or MySQL.",
			"Fix connection.url, then re-run.")
		return nil
	}
	res := p.jdbcTableFor(dialect, strings.TrimSpace(d.KV.Value.Reveal()))
	if res.refuse != "" {
		jdbcRefuse(d, res.refuse, res.fix)
		return nil
	}
	if res.write {
		if err := set(p, d, SideDestination, "table", res.template, ""); err != nil {
			return err
		}
		if d.Entry.Target == nil {
			return nil // a conflict or a higher layer owns the setting
		}
	}
	d.Entry.Reason = res.reason
	return nil
}

// jdbcTableFor decides the table of a destination for a table.name.format
// value; the default is "${topic}".
func (p *Plan) jdbcTableFor(dialect, format string) jdbcTableResult {
	const placeholder = "${topic}"
	quoted := format == `"`+placeholder+`"`
	if quoted {
		format = placeholder
	}
	usesTopic := strings.Contains(format, placeholder)
	var topics []string
	if usesTopic {
		var reason string
		topics, reason = p.jdbcLiteralTopics()
		if reason != "" {
			return jdbcTableResult{refuse: "table.name.format uses ${topic}, but " + reason, fix: "List the topics in topics as literal names, then re-run."}
		}
	}
	dotted := ""
	for _, t := range topics {
		if strings.Contains(t, ".") {
			dotted = t
			break
		}
	}
	if dialect == dialectMySQL {
		switch {
		case format != placeholder:
			return jdbcTableResult{
				refuse: "The mysql destination takes the table from opencdc.collection and has no table setting, so a table.name.format other than ${topic} cannot be written.",
				fix:    `Add a field.set processor to the destination that sets .Metadata."opencdc.collection" to the table name, then re-run.`,
			}
		case dotted != "":
			return jdbcTableResult{
				refuse: "The topic " + dotted + " has a '.'. Kafka Connect splits an unquoted ${topic} on it (and from version 10.7.7 fills the missing catalog and schema from the connection); a quoted one keeps it as one table name. The mysql destination splits db.table itself, and whether that matches Kafka Connect's split is not verified.",
				fix:    jdbcDotFix,
			}
		}
		return jdbcTableResult{reason: "The mysql destination writes each record to the table named by its opencdc.collection, which the Kafka source sets to the topic name; it has no table setting."}
	}
	// postgres
	if strings.ContainsAny(format, "\"`") {
		return jdbcTableResult{
			refuse: "table.name.format contains a quote character other than the whole-placeholder form \"${topic}\", so which table it names is not translated.",
			fix:    "Use a plain table name or ${topic} in the format, then re-run.",
		}
	}
	var tmpl strings.Builder
	for i, lit := range strings.Split(format, placeholder) {
		if i > 0 {
			tmpl.WriteString(collectionTemplate)
		}
		if !jdbcTableLit.MatchString(lit) {
			return jdbcTableResult{
				refuse: "table.name.format has text around ${topic} with characters other than letters, digits, '_' and '-'. Kafka Connect splits such a name on '.' or treats another placeholder or quote its own way, which the postgres destination (one quoted identifier) does not.",
				fix:    jdbcDotFix,
			}
		}
		tmpl.WriteString(lit)
	}
	if usesTopic && !quoted && dotted != "" {
		return jdbcTableResult{
			refuse: "The topic " + dotted + " has a '.', and Kafka Connect splits an unquoted ${topic} on it into catalog, schema and table. The postgres destination quotes the table as one identifier and does not split schema.table, so it would write to a table literally named " + dotted + ", not to the table and schema Kafka Connect resolved.",
			fix:    jdbcDotFix,
		}
	}
	res := jdbcTableResult{template: tmpl.String(), write: true}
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

// jdbcLiteralTopics returns the literal topics of the connector, or the
// reason they are not known: topics.regex selects topics by pattern, and an
// empty list names none.
func (p *Plan) jdbcLiteralTopics() ([]string, string) {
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

// jdbcSink is the finisher of the JDBC sink family.
//
// It writes the destination's connection setting from the recorded parts and
// returns the family's connector-level notes. The notes carry the outcomes
// that --accept-gaps alone does not accept (migrate.NamedAcceptanceRules):
// each says a stored row would differ silently from what Kafka Connect left,
// or a delete or key change would not do what it did (invariant 6).
func jdbcSink(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	dialect := p.jdbcDialectOf()
	var notes []kcmigrate.Note
	if dialect != "" {
		n, err := p.writeJDBCConnection(dialect)
		if err != nil {
			return nil, err
		}
		notes = append(notes, n...)
	}
	if _, set := p.config["table.name.format"]; !set && dialect != "" {
		// An absent key has no entry to block. Kafka Connect's default is
		// ${topic}, unquoted, so the same dotted-topic rule applies.
		if res := p.jdbcTableFor(dialect, "${topic}"); res.refuse != "" {
			notes = append(notes, kcmigrate.Note{
				Code: kcmigrate.CodeDefaultDiffers.Reason(), Blocking: true, Rule: FinishJDBCSink + "/table-name",
				Reason: "table.name.format is absent, so Kafka Connect uses ${topic}. " + res.refuse,
				Fix:    res.fix,
			})
		}
	}
	notes = append(notes, jdbcDeleteNotes(p, dialect)...)
	notes = append(notes, jdbcKeyNotes(p, dialect)...)
	return notes, nil
}

// writeJDBCConnection assembles url (postgres) or dsn (mysql). A missing
// host or database leaves the setting unset, and the required-settings check
// reports it. The TLS parameter of a MySQL dsn is a variable unless the URL
// switched TLS off explicitly: the go-sql-driver default is plaintext, and
// the JDBC driver's default depends on the server, so a pipeline is never
// given a transport the migration chose by default.
func (p *Plan) writeJDBCConnection(dialect string) ([]kcmigrate.Note, error) {
	if p.jdbcState().conflict {
		return nil, nil // the entries say why; the required-settings check asks for the setting
	}
	parts := p.jdbcState().parts
	val := func(n string) string { return parts[n].value }
	if val(partHost) == "" || val("database") == "" {
		return nil, nil
	}
	user, password := val(partUser), val(partPassword)
	if password != "" && user == "" {
		return []kcmigrate.Note{{
			Code: kcmigrate.CodeKeyRequired.Reason(), Blocking: true, Rule: FinishJDBCSink + "/user",
			Reason: "The config gives a password but no user (connection.user or a user parameter in connection.url), so the connection setting cannot be written without guessing the user.",
			Fix:    "Set connection.user in the Kafka Connect config, then re-run.",
		}}, nil
	}
	var setting, value string
	switch dialect {
	case dialectMySQL:
		cred := user
		if password != "" {
			cred += ":" + password
		}
		if cred != "" {
			cred += "@"
		}
		tls := val(partTLS)
		if tls == "" {
			name := strings.Trim(envUnsafe.ReplaceAllString("KC_"+strings.ToUpper(p.ID+"_DESTINATION_TLS"), "_"), "_")
			env := p.envs.claim(name, p.ID+"\x00jdbc tls")
			p.secrets = append(p.secrets, Secret{Env: env, Connector: p.ID, Key: partTLS, Origin: "the tls parameter of the mysql destination's dsn, decided by the sslMode or useSSL parameter of connection.url"})
			tls = "${" + env + "}"
		}
		setting = settingDSN
		value = cred + "tcp(" + val(partHost) + ":" + val(partPort) + ")/" + val("database") + "?tls=" + tls
	default:
		cred := user
		if password != "" {
			cred += ":" + password
		}
		if cred != "" {
			cred += "@"
		}
		setting = settingURL
		value = "postgres://" + cred + val(partHost) + ":" + val(partPort) + "/" + val("database")
		if m := val(sslModeParam); m != "" {
			value += "?sslmode=" + m
		}
	}
	if _, _, err := p.Set(SideDestination, setting, value, "(jdbc connection)"); err != nil && !isConflict(err) {
		return nil, cerrors.Errorf(FinishJDBCSink+": %w", err)
	}
	return nil, nil
}

func jdbcDeleteNotes(p *Plan, dialect string) []kcmigrate.Note {
	var mysqlPK string
	if dialect == dialectMySQL {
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

func jdbcKeyNotes(p *Plan, dialect string) []kcmigrate.Note {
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
		if dialect == dialectMySQL {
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
