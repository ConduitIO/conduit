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
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Emit kinds and the finisher of the Debezium MySQL family. The target is
// ConduitIO/conduit-connector-mysql (plugin "mysql", v0.6.0 when these rules
// were written), whose source takes one connection string (dsn) that names
// the database, and a tables setting of regular expressions matched against
// the table names of that one database.
const (
	// KindMySQLDSN records one part of the source's dsn (host, port, user,
	// password, tls, timeout) for the mysql-pipeline finisher to assemble.
	KindMySQLDSN = "mysql-dsn"
	// KindMySQLDatabase records database.include.list as the database of
	// the dsn, when it names one literal database.
	KindMySQLDatabase = "mysql-database"
	// KindMySQLTables writes table.include.list as the source's tables,
	// only when that reads exactly the tables Debezium read.
	KindMySQLTables = "mysql-tables"
	// KindMySQLTopic records topic.prefix for the finisher, which writes the
	// destination topic template <prefix>.<database>.<table>.
	KindMySQLTopic = "mysql-topic"

	// FinishMySQL assembles the dsn, defaults tables, and writes the topic.
	FinishMySQL = "mysql-pipeline"
)

// settingDSN is the dsn setting of the mysql source.
const settingDSN = "dsn"

// mysqlDSNParts are the dsn parts the mysql-dsn kind accepts.
var mysqlDSNParts = []string{partHost, partPort, partUser, partPassword, partTLS, "timeout"}

// Connection string part names, shared by the MySQL and Postgres kinds and the
// JAAS parser.
const (
	partHost     = "host"
	partPort     = "port"
	partUser     = "user"
	partPassword = "password"
	partTLS      = "tls"
)

var (
	// mysqlHost and mysqlUser hold only characters that cannot end a DSN
	// part early: go-sql-driver reads user:password@tcp(host:port)/db?params.
	mysqlHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	mysqlUser = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	// mysqlName is a database or table name written as a literal: lowercase
	// letters, digits and underscores, so that no character is a regex
	// metacharacter of Debezium's include lists or of the connector's tables.
	mysqlName = regexp.MustCompile(`^[a-z0-9_]+$`)
	// mysqlBuiltin are the databases Debezium skips while table.ignore.builtin
	// is true (its default); the mysql source would read them.
	mysqlBuiltin = []string{"mysql", "sys", "information_schema", "performance_schema"}
	// topicPrefix is the character set Debezium allows in topic.prefix.
	topicPrefix = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	msTimeout   = regexp.MustCompile(`^[0-9]+$`)
)

// mysqlState is what the MySQL kinds recorded for the finisher.
type mysqlState struct {
	parts     map[string]string   // dsn parts
	vars      map[string]connPart // the dsn parts that are a variable: a secret or a reference
	databases map[string]string   // key -> database it names (database.include.list, table.include.list)
	topic     string              // topic.prefix value, "" if none
	topicKey  string
}

func (p *Plan) mysqlState() *mysqlState {
	if p.mysql == nil {
		p.mysql = &mysqlState{parts: map[string]string{}, databases: map[string]string{}}
	}
	return p.mysql
}

func isMySQLDSNPart(name string) bool { return slices.Contains(mysqlDSNParts, name) }

func blockEntry(d *rules.Decision, code, reason, fix string) {
	d.Entry = kcmigrate.Entry{
		Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
		Code: code, Reason: reason, Fix: fix,
	}
}

func (p *Plan) settingPath(side, name string) (string, error) {
	idx, err := p.sides(side)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("/pipelines/0/connectors/%d/settings/%s", idx[0], escapePointer(name)), nil
}

// mysqlDSNPart records one dsn part. A secret part (the password, or a value
// that is a config-provider reference) becomes a ${VAR} reference, so the
// assembled dsn never carries a plaintext secret. A literal that could end
// its part early is refused, never escaped by guess.
func mysqlDSNPart(p *Plan, d *rules.Decision) error {
	part := d.Emit.Args["part"]
	if !isMySQLDSNPart(part) {
		return cerrors.Errorf("key %s: mysql-dsn part %q is not one of %v", d.KV.Key, part, mysqlDSNParts)
	}
	value := strings.TrimSpace(d.KV.Value.Reveal())
	if v, ok := d.Emit.Args["value"]; ok {
		value = v // a fixed value the rule decided (tls from database.ssl.mode)
	}
	env := ""
	if d.Secret || kcmigrate.IsSecretKey(d.KV.Key) || rules.IsReference(value) {
		// Invariant 6: the part is not written into the dsn; writeDSN makes
		// the whole dsn one variable (writeConnectionVariable). The recorded
		// part is the reference's text, so no raw secret is kept.
		var ref Value
		ref, env = p.secretRef(d)
		value = ref.String()
	} else {
		bad := ""
		switch part {
		case partHost:
			if !mysqlHost.MatchString(value) {
				bad = "is not a plain host name or IPv4 address"
			}
		case partUser:
			if !mysqlUser.MatchString(value) {
				bad = "has characters that cannot be written into a DSN without escaping"
			}
		case partPort:
			if n, err := strconv.Atoi(value); err != nil || n < 1 || n > 65535 {
				bad = "is not a port number"
			}
		case "timeout":
			if !msTimeout.MatchString(value) {
				bad = "is not a number of milliseconds"
			} else {
				value += "ms"
			}
		}
		if bad != "" {
			blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
				d.KV.Key+" "+bad+", so it is not written into the source's dsn.",
				"Set the source's dsn by hand (user:password@tcp(host:port)/database), or fix the value and re-run.")
			return nil
		}
	}
	st := p.mysqlState()
	st.parts[part] = value
	if env != "" {
		if st.vars == nil {
			st.vars = map[string]connPart{}
		}
		st.vars[part] = connPart{key: d.KV.Key, env: env}
	} else {
		delete(st.vars, part)
	}
	path, err := p.settingPath(SideSource, settingDSN)
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path, Env: env}
	d.Entry.Secret = env != ""
	return nil
}

// mysqlDatabaseCaseNote is the blocking note for a database the dsn will
// name. Debezium matches database.include.list and the database part of
// table.include.list case-insensitively (Selectors.java:72, :140 ->
// Predicates.includes, 3.7.1.Final), while the dsn names one database exactly.
// On a case-sensitive server (lower_case_table_names=0) with both shop and
// Shop, Debezium reads both and the pipeline reads one, and the mysql source
// (v0.6.0) does not refuse that. Migrate cannot see the server, so the pipeline
// is blocked until the operator confirms (invariant 3, fail closed at a
// decision point it cannot evaluate). A note, not a blocked entry, so the
// translated dsn stays in the pipeline for the operator who accepts.
func mysqlDatabaseCaseNote(db string) kcmigrate.Note {
	variant := strings.ToUpper(db[:1]) + db[1:]
	return kcmigrate.Note{
		Code: kcmigrate.CodeKeyApproximated.Reason(), Blocking: true, Rule: FinishMySQL + "/database-case",
		Reason: "The database " + db + " becomes the database of the source's dsn, which names it exactly. Debezium matches database names case-insensitively, so on a case-sensitive server (lower_case_table_names=0) that has both " + db + " and a case variant of it (for example " + variant + "), Debezium reads both and the pipeline reads only " + db + ". The mysql source does not refuse that setup. If only the variant exists, the source fails at start with an unknown database.",
		Fix:    "Check the server: SELECT schema_name FROM information_schema.schemata WHERE LOWER(schema_name) = '" + db + "' must return exactly one row, named " + db + ". Then accept with --accept-gaps, or keep this connector on Kafka Connect.",
	}
}

// mysqlDatabase records the one database database.include.list names. The
// connector reads one database, the one in its dsn.
func mysqlDatabase(p *Plan, d *rules.Decision) error {
	value := strings.TrimSpace(d.KV.Value.Reveal())
	parts := listSplit.Split(value, -1)
	switch {
	case value == "":
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			d.KV.Key+" is empty, which Debezium reads as every database. The mysql source reads one database.",
			"Set "+d.KV.Key+" to the one database to read, then re-run.")
		return nil
	case len(parts) > 1:
		blockEntry(d, kcmigrate.CodeTargetCapabilityMissing.Reason(),
			d.KV.Key+" names several databases. The mysql source reads the tables of the one database in its dsn.",
			"Split the connector into one Kafka Connect connector per database and migrate each, or keep this connector on Kafka Connect.")
		return nil
	case !mysqlName.MatchString(parts[0]):
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			d.KV.Key+" entry "+parts[0]+" is not a lowercase literal database name. Debezium reads each entry as a case-insensitive regular expression, so migrate cannot tell which database it names.",
			"Write the database name in lowercase letters, digits and underscores (a regular expression cannot be translated), or keep this connector on Kafka Connect.")
		return nil
	}
	if slices.Contains(mysqlBuiltin, parts[0]) {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			d.KV.Key+" names the built-in database "+parts[0]+", which Debezium skips unless table.ignore.builtin is false and the mysql source would read.",
			"Remove "+parts[0]+" from "+d.KV.Key+", or keep this connector on Kafka Connect.")
		return nil
	}
	p.mysqlState().databases[d.KV.Key] = parts[0]
	path, err := p.settingPath(SideSource, settingDSN)
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path}
	d.Entry.Reason = "The database becomes the database of the source's dsn. The mysql source reads the tables of that one database."
	return nil
}

// mysqlTables translates table.include.list into the mysql source's tables,
// only when the result reads exactly the tables Debezium read.
//
// Debezium (3.7.1.Final) matches each entry, as a case-insensitive regular
// expression, against the whole name database.table:
// RelationalTableFilters.java:56 calls Selectors.includeTables (:215), which
// calls Predicates.includes(String, Function) (Predicates.java:229-230),
// compiling with Strings.setOfRegex(..., Pattern.CASE_INSENSITIVE) and
// matching with Matcher.matches() (:265). The mysql source applies each tables
// entry as an unanchored Go regular expression to the bare table names of the
// dsn's database (source.go, processTableRule: regexp.Compile +
// re.MatchString, v0.6.0), so a plain name orders also selects orders_archive,
// and a case-sensitive ^orders$ would miss a table named Orders that Debezium
// reads (invariant 3: a silent drop). Every translated entry is therefore
// written anchored and case-insensitive, (?i)^orders$, and the database part of
// each entry becomes the dsn's database.
//
// The database part cannot be case-insensitive: a dsn names one database
// exactly. See mysqlDatabaseCase.
//
// Anything else is a blocking entry: a regular expression, a name with
// uppercase letters or other characters, entries in more than one database.
// Nothing is written as a pattern that could read another table.
func mysqlTables(p *Plan, d *rules.Decision) error {
	key := d.KV.Key
	value := strings.TrimSpace(d.KV.Value.Reveal())
	if value == "" {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			key+" is empty, which Debezium reads as no table filter: every table of every database.",
			"Set "+key+" to the tables to read, as database.table entries in one database, then re-run.")
		return nil
	}
	var db string
	var tables []string
	for _, part := range listSplit.Split(value, -1) {
		s, t, qualified := strings.Cut(part, ".")
		switch {
		case part == "":
			blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
				key+" has an empty element (a doubled or trailing comma), which names no table.",
				"Remove the empty element from "+key+", then re-run.")
			return nil
		case !qualified:
			blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" has no database. Debezium matches each entry against the whole name database.table, so "+part+" selects no table.",
				"Write every entry as database.table, then re-run.")
			return nil
		case !mysqlName.MatchString(s) || !mysqlName.MatchString(t):
			blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" is not a literal lowercase database.table name. Debezium reads entries as case-insensitive regular expressions, so migrate cannot tell which tables the entry selects.",
				"List the tables as lowercase database.table entries of letters, digits and underscores, or keep this connector on Kafka Connect.")
			return nil
		case slices.Contains(mysqlBuiltin, s):
			blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" is in the built-in database "+s+", which Debezium skips unless table.ignore.builtin is false and the mysql source would read.",
				"Remove "+part+" from "+key+", or keep this connector on Kafka Connect.")
			return nil
		case db != "" && s != db:
			blockEntry(d, kcmigrate.CodeTargetCapabilityMissing.Reason(),
				key+" lists tables in more than one database ("+db+", "+s+"). The mysql source reads the tables of the one database in its dsn.",
				"Split the connector into one Kafka Connect connector per database and migrate each, or keep this connector on Kafka Connect.")
			return nil
		}
		db = s
		if anchored := "(?i)^" + t + "$"; !slices.Contains(tables, anchored) {
			tables = append(tables, anchored)
		}
	}
	if err := set(p, d, SideSource, settingTables, Literal(strings.Join(tables, ",")), ""); err != nil {
		return err
	}
	if d.Entry.Blocking || d.Entry.Target == nil {
		return nil // a conflict or a higher layer: the tables are not this key's
	}
	p.mysqlState().databases[key] = db
	reason := "Every entry is in database " + db + ", which becomes the database of the source's dsn. Each table is written anchored and case-insensitive ((?i)^name$): the source reads a tables entry as an unanchored, case-sensitive Go regular expression, so a plain name would also select every table whose name contains it, and a case-sensitive anchor would miss a table whose case differs from the entry, which Debezium reads. " +
		"The tables are resolved when the pipeline starts, and a table with no primary key fails the snapshot at start unless tableConfig.<table>.sortingColumn is set (error mysql.snapshot.table_without_key)."
	d.Entry.Reason = reason
	return nil
}

// mysqlTopic records topic.prefix. The topic name is written by the
// finisher, which also knows the database.
func mysqlTopic(p *Plan, d *rules.Decision) error {
	value := strings.TrimSpace(d.KV.Value.Reveal())
	if !topicPrefix.MatchString(value) {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
			d.KV.Key+" is not a valid topic prefix (letters, digits, '.', '_' and '-'), so no topic name can be derived from it.",
			"Set the destination topic by hand, or fix the value and re-run.")
		return nil
	}
	st := p.mysqlState()
	st.topic, st.topicKey = value, d.KV.Key
	path, err := p.settingPath(SideDestination, "topic")
	if err != nil {
		return err
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path}
	return nil
}

// mysqlPipeline is the finisher of the Debezium MySQL family.
//
//   - dsn: written when the config names a host and user. TLS is decided only
//     by database.ssl.mode=disabled (tls=false). With any other mode, or none
//     (Debezium then negotiates, "preferred"), the dsn's tls parameter is a
//     variable the operator sets, so a migrated pipeline is never given a
//     connection string whose TLS the migration chose by default: the
//     go-sql-driver default is plaintext.
//   - tables: "*" when table.include.list is absent and the database is known,
//     with the blocking default note of the rule file (the table list is
//     resolved at start). When the key is present but refused, tables stays
//     unset and becomes a required variable.
//   - topic: <prefix>.<database>.<table> when the prefix and the database
//     are known, the topic names Debezium wrote.
func mysqlPipeline(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	st := p.mysqlState()
	db, conflict := st.database()
	if conflict != nil {
		return []kcmigrate.Note{*conflict}, nil // no tables, topic or dsn is guessed
	}
	var notes []kcmigrate.Note
	if db == "" {
		notes = append(notes, p.noDatabaseNote()...)
	}
	if db != "" {
		notes = append(notes, mysqlDatabaseCaseNote(db))
	}
	if err := p.defaultTables(db); err != nil {
		return nil, err
	}
	topicNotes, err := p.writeTopic(db)
	if err != nil {
		return nil, err
	}
	notes = append(notes, topicNotes...)
	dsnNotes, err := p.writeDSN(db)
	if err != nil {
		return nil, err
	}
	return append(notes, dsnNotes...), nil
}

// database returns the one database the keys name. Keys that name different
// databases give a blocking conflict note instead, and no database.
func (st *mysqlState) database() (string, *kcmigrate.Note) {
	keys := make([]string, 0, len(st.databases))
	for k := range st.databases {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	db := ""
	for _, k := range keys {
		switch d := st.databases[k]; {
		case db == "":
			db = d
		case d != db:
			return "", &kcmigrate.Note{
				Code: kcmigrate.CodeKeyConflict.Reason(), Blocking: true, Rule: FinishMySQL + "/database",
				Reason: strings.Join(keys, " and ") + " name different databases (" + db + ", " + d + "). The mysql source reads one database.",
				Fix:    "Make the keys name one database, or split the connector, then re-run.",
			}
		}
	}
	return db, nil
}

// noDatabaseNote is the blocking note for a config in which no key names a
// database: Debezium then reads every database, the source reads one.
func (p *Plan) noDatabaseNote() []kcmigrate.Note {
	for _, k := range []string{"database.include.list", "database.whitelist", "table.include.list", "table.whitelist"} {
		if _, ok := p.config[k]; ok {
			return nil // a refused key says why no database is known
		}
	}
	return []kcmigrate.Note{{
		Code: kcmigrate.CodeDefaultDiffers.Reason(), Blocking: true, Rule: FinishMySQL + "/database",
		Reason: "Neither database.include.list nor table.include.list names a database, so Debezium reads every database. The mysql source reads the tables of the one database in its dsn.",
		Fix:    "Set database.include.list to the one database to read (one Kafka Connect connector per database), then re-run.",
	}}
}

// defaultTables writes tables "*" for an absent table.include.list when the
// database is known; the rule file's blocking default note says what differs.
func (p *Plan) defaultTables(db string) error {
	if _, ok := p.config["table.include.list"]; ok || db == "" {
		return nil
	}
	return p.setUnlessConflict(SideSource, settingTables, Literal("*"), "(default tables)")
}

// writeTopic writes the destination topic template, or a blocking note when
// the config has no topic.prefix at all.
func (p *Plan) writeTopic(db string) ([]kcmigrate.Note, error) {
	st := p.mysqlState()
	if st.topic != "" && db != "" {
		tmpl := st.topic + "." + db + "." + collectionTemplate
		return nil, p.setUnlessConflict(SideDestination, "topic", Literal(tmpl), st.topicKey)
	}
	_, legacy := p.config["database.server.name"]
	_, modern := p.config["topic.prefix"]
	if legacy || modern {
		return nil, nil
	}
	return []kcmigrate.Note{{
		Code: kcmigrate.CodeKeyRequired.Reason(), Blocking: true, Rule: FinishMySQL + "/topic.prefix",
		Reason: "The connector requires topic.prefix, which has no upstream default, and the config does not set it; Kafka Connect rejects this config, so it is not the one the running connector uses.",
		Fix:    "Set topic.prefix to the value of the running connector (GET /connectors/<name>/config), then re-run.",
	}}, nil
}

// writeDSN assembles the dsn from the recorded parts. When a part is a
// variable (the password, a config-provider reference, or the tls parameter
// that database.ssl.mode did not decide), the whole dsn is one variable (see
// writeConnectionVariable): a variable is never substituted into one part.
func (p *Plan) writeDSN(db string) ([]kcmigrate.Note, error) {
	st := p.mysqlState()
	parts := st.parts
	if parts[partHost] == "" || parts[partUser] == "" {
		return nil, nil // the require-key notes say what is missing; no dsn is guessed
	}
	// part is the recorded part, or its placeholder in the dsn's shape when
	// it is a variable.
	var unknown []connPart
	part := func(name string) string {
		if u, ok := st.vars[name]; ok {
			unknown = append(unknown, u)
			return "{" + u.key + "}"
		}
		return parts[name]
	}
	cred := part(partUser)
	if parts[partPassword] != "" {
		cred += ":" + part(partPassword)
	}
	host := part(partHost)
	port := part(partPort)
	if port == "" {
		port = "3306" // Debezium's default for database.port
	}
	tls := part(partTLS)
	if tls == "" {
		// No TLS decision (database.ssl.mode absent or not disabled; the entry
		// or the default note says why it is blocking). The operator writes
		// the tls parameter, so the pipeline never starts with a transport the
		// migration chose.
		tls = "{tls: true, skip-verify, preferred or false}"
		unknown = append(unknown, connPart{key: partTLS})
	}
	params := []string{"tls=" + tls}
	if t := part("timeout"); t != "" {
		params = append(params, "timeout="+t)
	}
	dsn := cred + "@tcp(" + host + ":" + port + ")/" + db + "?" + strings.Join(params, "&")
	if len(unknown) > 0 {
		return p.writeConnectionVariable(connString{
			side: SideSource, setting: settingDSN, key: "(mysql-dsn)", rule: FinishMySQL,
			shape: dsn, encoding: encodingMySQLDSN, unknown: unknown,
		})
	}
	// Every part is known and literal: the file text escapes a '$' as "$$".
	written := Literal(dsn)
	if n := p.refuseUnwritablePart(SideSource, settingDSN, FinishMySQL, written); n != nil {
		return n, nil
	}
	return nil, p.setUnlessConflict(SideSource, settingDSN, written, "(mysql-dsn)")
}

// setUnlessConflict writes a setting for the finisher. A conflict with a key
// that already owns it is not an error: that key's entry says what happened.
func (p *Plan) setUnlessConflict(side, name string, value Value, key string) error {
	if _, _, err := p.Set(side, name, value, key); err != nil && !isConflict(err) {
		return cerrors.Errorf(FinishMySQL+": %w", err)
	}
	return nil
}

func isConflict(err error) bool {
	var c *ConflictError
	return cerrors.As(err, &c)
}
