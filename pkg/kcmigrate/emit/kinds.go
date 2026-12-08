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
	"sort"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Kind applies one decision to a plan. It sets the entry's target, and may
// turn the entry into a finding (for example a conflict). A returned error
// is a bug in the kind or in the rule data and fails the run as an internal
// error.
type Kind func(p *Plan, d *rules.Decision) error

// Kind names.
const (
	KindNone       = "none"
	KindSetting    = "setting"
	KindTLS        = "tls-from-protocol"
	KindSASLJAAS   = "sasl-jaas"
	KindHaltOnFail = "dlq-halt"
	KindList       = "list-setting"
	KindStopped    = "pipeline-stopped"
	KindPGURL      = "pg-url"
	// KindPGTables writes Debezium Postgres's table.include.list as the
	// builtin:postgres source's tables, only when that is exact (pgTables).
	KindPGTables = "pg-tables"
	// KindBlockSinks blocks, for the pipelines of sink connectors only, a
	// worker key whose entry is not blocking as classified. A worker key
	// that configures the consumer Kafka Connect runs for a sink reaches no
	// source connector, so it must not stop their pipelines.
	KindBlockSinks = rules.BlockSinksKind
	// KindSMT claims a transforms or predicates key for the chain
	// translator (package kcmigrate/smt), which decides it after every
	// other key and finisher of the connector. Applying it writes nothing.
	KindSMT = rules.SMTKind
)

var kinds = map[string]Kind{
	KindNone:       func(*Plan, *rules.Decision) error { return nil },
	KindSetting:    setting,
	KindTLS:        tlsFromProtocol,
	KindSASLJAAS:   saslJAAS,
	KindHaltOnFail: haltOnFailure,
	KindList:       listSetting,
	KindStopped:    pipelineStopped,
	KindPGURL:      pgURLPart,

	KindMySQLDSN:       mysqlDSNPart,
	KindMySQLDatabase:  mysqlDatabase,
	KindMySQLTables:    mysqlTables,
	KindMySQLTopic:     mysqlTopic,
	KindPGTables:       pgTables,
	KindJDBCURL:        jdbcURL,
	KindJDBCCredential: jdbcCredential,
	KindJDBCTables:     jdbcTables,
	KindJDBCTopic:      jdbcTopic,
	KindJDBCSetting:    jdbcSetting,
	KindJDBCDialect:    jdbcDialectCheck,
	KindJDBCScope:      jdbcScope,
	KindBlockSinks:     blockSinks,

	KindSinkURL:        sinkURL,
	KindSinkLogin:      sinkLogin,
	KindSinkDialect:    sinkDialectCheck,
	KindSinkTable:      sinkTable,
	KindSinkPKMode:     sinkPKMode,
	KindSinkInsertMode: sinkInsertMode,
	KindSMT:            func(*Plan, *rules.Decision) error { return nil },

	KindESHost:     esHost,
	KindESLogin:    esLogin,
	KindDurationMS: durationMS,

	KindDebeziumEncoder: debeziumEncoder,
	KindDebeziumDecimal: debeziumDecimal,
}

// Kinds returns the registered kind names, sorted. A test checks that every
// kind the embedded rule data names is registered.
func Kinds() []string {
	out := make([]string, 0, len(kinds))
	for k := range kinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ApplyAll applies a connector's decisions and the worker's to p, layer by
// layer as Kafka Connect merges them, and returns the worker entries as
// applied to p, index-aligned with worker.
//
// The connector's entries are refined in place. worker is not modified,
// since one worker setting lands in many pipelines; the returned copies let
// the caller record a downgrade (a worker value that cannot be emitted) on
// the worker's own entry. Dropping the refined copy would let a pipeline run
// without the setting it needed.
//
// Order: the connector's keys, then the worker's (each setting inherited
// only where no higher layer set it), then the fallback cluster. Entries a
// higher layer replaced are marked only after every layer is applied, so a
// value replaced by a later layer says so too.
func ApplyAll(p *Plan, connector, worker []rules.Decision) ([]kcmigrate.Entry, error) {
	var fallback []int
	for i := range connector {
		if isFallback(connector[i].Emit) {
			fallback = append(fallback, i)
			continue
		}
		if err := apply(p, &connector[i], OriginConnector, LayerConnector); err != nil {
			return nil, err
		}
	}
	ws := make([]rules.Decision, len(worker))
	for i := range worker {
		ws[i] = worker[i]
		if err := apply(p, &ws[i], OriginWorker, LayerWorker); err != nil {
			return nil, err
		}
	}
	applied, err := applyFallback(p, connector, fallback)
	if err != nil {
		return nil, err
	}
	for i := range connector {
		if by, ok := p.supersededBy(OriginConnector, connector[i].KV.Key); ok && connector[i].Entry.Target != nil {
			markOverridden(&connector[i], by)
		}
	}
	reportPartialFallback(p, connector, applied)
	out := make([]kcmigrate.Entry, len(ws))
	for i := range ws {
		if by, ok := p.supersededBy(OriginWorker, ws[i].KV.Key); ok && ws[i].Entry.Target != nil {
			markOverridden(&ws[i], by)
		}
		out[i] = ws[i].Entry
	}
	return out, nil
}

func isFallback(a *rules.Action) bool {
	return a != nil && a.Args["layer"] == layerFallback
}

// applyFallback applies the fallback decisions (MirrorMaker's
// target.cluster.*), per side, as a whole or not at all. They describe one
// cluster: if a higher layer already names the side's brokers (the worker's
// bootstrap.servers, a producer.override.bootstrap.servers), the records go
// to that cluster, and taking the fallback's credentials for it would mix
// two clusters' settings.
func applyFallback(p *Plan, ds []rules.Decision, idx []int) ([]int, error) {
	var applied []int
	used := map[string]string{} // side -> "" if the fallback is used, else the key naming the brokers
	for _, i := range idx {
		side := ds[i].Emit.Args["side"]
		if _, ok := used[side]; !ok {
			used[side] = p.brokersOwner(side)
		}
	}
	for _, i := range idx {
		d := &ds[i]
		if by := used[d.Emit.Args["side"]]; by != "" {
			d.Entry.Target = nil
			d.Entry.Reason = strings.TrimSpace(d.Entry.Reason + " Not used: " + by + " names the brokers Kafka Connect writes to, and this key's cluster applies only when nothing else does.")
			continue
		}
		if err := apply(p, d, OriginConnector, LayerFallback); err != nil {
			return nil, err
		}
		applied = append(applied, i)
	}
	return applied, nil
}

// reportPartialFallback tells, on every applied fallback entry that kept
// its target, which of the cluster's keys a higher layer replaced: the
// destination then combines this cluster's settings with others' (a
// worker file with no bootstrap.servers, which Kafka Connect refuses to
// start with), and the report must not read as if the cluster were used
// as a whole.
func reportPartialFallback(p *Plan, ds []rules.Decision, applied []int) {
	replaced := map[string][]string{} // side -> replaced keys
	for _, i := range applied {
		// Replaced before it was applied (a higher layer already owned the
		// setting: no target) or after (superseded).
		if _, ok := p.supersededBy(OriginConnector, ds[i].KV.Key); ok || (ds[i].Entry.Target == nil && !ds[i].Entry.Blocking) {
			side := ds[i].Emit.Args["side"]
			replaced[side] = append(replaced[side], ds[i].KV.Key)
		}
	}
	for _, i := range applied {
		d := &ds[i]
		keys := replaced[d.Emit.Args["side"]]
		if len(keys) == 0 || d.Entry.Target == nil {
			continue
		}
		d.Entry.Reason = strings.TrimSpace(d.Entry.Reason + " This cluster is not used as a whole: a higher layer replaces " + strings.Join(keys, ", ") + ", so the destination combines this cluster's settings with others.")
	}
}

// brokersOwner returns the key that set servers on side, or "".
func (p *Plan) brokersOwner(side string) string {
	idx, err := p.sides(side)
	if err != nil {
		return ""
	}
	for _, i := range idx {
		if o, ok := p.owner[fmt.Sprintf("/pipelines/0/connectors/%d/settings/servers", i)]; ok {
			return o.key
		}
	}
	return ""
}

func apply(p *Plan, d *rules.Decision, origin string, base int) error {
	if d.Emit != nil {
		if err := applyKind(p, d, origin, base); err != nil {
			return err
		}
	}
	if d.Entry.Blocking {
		claimAll(p, d, origin, base)
	}
	return nil
}

// claimAll makes a blocked key the owner of every setting its rule could
// write, at the layer of each action, so that the pipeline does not run
// with a lower layer's value Kafka Connect would not have used. The setting
// stays unset; the blocking entry says why. Invariant: a value never reaches
// a pipeline from a layer below a key Kafka Connect would apply.
func claimAll(p *Plan, d *rules.Decision, origin string, base int) {
	for _, a := range d.Claims {
		offset, err := layerOffset(a)
		if err != nil || isFallback(&a) {
			continue // a fallback has no lower layer; a bad layer fails in applyKind and in tests
		}
		p.origin, p.layer = origin, base+offset
		for _, name := range claimedSettings(a) {
			p.claim(a.Args["side"], name, d.KV.Key)
		}
	}
}

// claimedSettings names the settings an action writes.
func claimedSettings(a rules.Action) []string {
	switch a.Kind {
	case KindSetting, KindList:
		return []string{a.Args["name"]}
	case KindTLS:
		return []string{"tls.enabled"}
	case KindSASLJAAS:
		return []string{settingSASLUsername, settingSASLPassword}
	case KindPGURL:
		return []string{"url"}
	case KindPGTables, KindMySQLTables, KindJDBCTables:
		return []string{settingTables}
	case KindJDBCURL, KindJDBCCredential:
		return []string{settingURL, settingDSN}
	case KindJDBCTopic:
		return []string{"topic"}
	case KindJDBCSetting:
		var names []string
		for _, spec := range []string{a.Args["pg"], a.Args["mysql"]} {
			for _, kv := range strings.Split(spec, ",") {
				if name, _, _ := strings.Cut(kv, "="); name != "" {
					names = append(names, name)
				}
			}
		}
		return names
	case KindMySQLDSN, KindMySQLDatabase:
		if a.Args["part"] == partTLS {
			// A refused ssl.mode must not own the dsn: the finisher writes the
			// dsn as one variable the operator fills in with a tls parameter.
			return nil
		}
		return []string{settingDSN}
	case KindMySQLTopic:
		return []string{"topic"}
	case KindESHost:
		return []string{"host"}
	case KindESLogin:
		return []string{a.Args["part"]}
	case KindDurationMS:
		return []string{a.Args["name"]}
	}
	return nil
}

func applyKind(p *Plan, d *rules.Decision, origin string, base int) error {
	k, ok := kinds[d.Emit.Kind]
	if !ok {
		return cerrors.Errorf("key %s: rule names unknown emit kind %q", d.KV.Key, d.Emit.Kind)
	}
	offset, err := layerOffset(*d.Emit)
	if err != nil {
		return cerrors.Errorf("key %s: %w", d.KV.Key, err)
	}
	p.origin = origin
	p.layer = base + offset
	if isFallback(d.Emit) {
		p.layer = LayerFallback
	}
	return k(p, d)
}

// layerFallback marks an action whose cluster is used only when no worker
// or connector layer names the side's brokers (MirrorMaker's
// target.cluster.*: Kafka Connect's producer writes to the worker's
// cluster).
const layerFallback = "fallback"

// layerOffsets are the named layers within a rule file's base, lowest
// first. Kafka Connect merges a connector's client config as: the
// connector's own keys, then its client-prefixed keys, then the
// cluster-specific client keys, then producer.override./consumer.override.
// (MirrorMaker's source.cluster. < consumer. < source.consumer.; the
// worker's top-level keys < its producer./consumer. keys). override is
// above every other connector layer, so no class rule can outrank it.
var layerOffsets = map[string]int{
	"":               0,
	"client":         1,
	"cluster-client": 2,
	"override":       5,
}

// layerOffset reads the optional layer argument: a name of layerOffsets, or
// fallback.
func layerOffset(a rules.Action) (int, error) {
	l := a.Args["layer"]
	if l == layerFallback {
		return 0, nil
	}
	off, ok := layerOffsets[l]
	if !ok {
		return 0, cerrors.Errorf("layer must be client, cluster-client, override or fallback, not %q", l)
	}
	return off, nil
}

func markOverridden(d *rules.Decision, by string) {
	d.Entry.Target = nil
	d.Entry.Reason = strings.TrimSpace(d.Entry.Reason + " Overridden by " + by + ", which Kafka Connect applies after it.")
}

// setting writes the value as one setting. Arguments: side (source or
// destination) and name. A secret value becomes a ${VAR} reference.
func setting(p *Plan, d *rules.Decision) error {
	side, name := d.Emit.Args["side"], d.Emit.Args["name"]
	if name == "" {
		return cerrors.Errorf("key %s: emit kind setting needs a name", d.KV.Key)
	}
	var value Value
	var env string
	if v, ok := d.Emit.Args["value"]; ok {
		value = Literal(v) // a mapped value from rule data, for example acks=-1 -> all
	} else {
		raw := d.KV.Value.Reveal() // the one place a raw value enters a pipeline
		if d.Secret || kcmigrate.IsSecretKey(d.KV.Key) || rules.IsReference(raw) {
			value, env = p.secretRef(d)
		} else {
			value = Literal(strings.TrimSpace(raw)) // ConfigDef.parseType trims string values
		}
	}
	return set(p, d, side, name, value, env)
}

// set writes one setting for d and records the target, turning a conflict
// into a blocking finding and a missing side into a non-blocking one.
func set(p *Plan, d *rules.Decision, side, name string, value Value, env string) error {
	path, overriddenBy, err := p.Set(side, name, value, d.KV.Key)
	if err == nil && overriddenBy != "" {
		markOverridden(d, overriddenBy)
		return nil
	}
	var conflict *ConflictError
	switch {
	case cerrors.As(err, &conflict):
		d.Entry = kcmigrate.Entry{
			Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
			Code:   kcmigrate.CodeKeyConflict.Reason(),
			Reason: d.KV.Key + " and " + conflict.Owner + " both map to the setting " + name + "; which one Kafka Connect used depends on the connector.",
			Fix:    "Remove one of " + d.KV.Key + " and " + conflict.Owner + " from the Kafka Connect config, then re-run.",
		}
		return nil
	case cerrors.Is(err, ErrNoSide):
		d.Entry = kcmigrate.Entry{
			Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin,
			Code:   kcmigrate.CodeKeyUnsupported.Reason(),
			Reason: d.KV.Key + " configures the Kafka " + side + ", which this pipeline does not have.",
			Fix:    "Remove " + d.KV.Key + " from the Kafka Connect config; it does not apply to this connector.",
		}
		return nil
	case err != nil:
		return cerrors.Errorf("key %s: %w", d.KV.Key, err)
	}
	if d.Entry.Target != nil { // a kind that sets several settings points at the first
		return nil
	}
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: path, Env: env}
	d.Entry.Secret = env != ""
	return nil
}

var envReference = regexp.MustCompile(`^\$\{env:([A-Za-z_][A-Za-z0-9_]*)\}$`)

// wholeReference matches a value that is exactly one config-provider
// reference. A reference embedded in other text is treated as a literal
// secret, because the surrounding text may be part of the secret.
var wholeReference = regexp.MustCompile(`^\$\{[^}]*?:[^}]*\}$`)

var envUnsafe = regexp.MustCompile(`[^A-Z0-9]+`)

// IsLiteralSecret reports whether d holds a secret as a literal value in its
// input: a secret key whose value is not exactly one config-provider
// reference. The same test secretRef applies, so the report's plaintext note
// and the variables agree.
func IsLiteralSecret(d rules.Decision) bool {
	raw := d.KV.Value.Reveal() // compared only
	// Fail closed on secret detection: a password inside any value (a URL, a
	// DSN, a host list) is a literal in the input file whether or not the value
	// translates, and whatever the key is called. The same detector as lint.
	if kcmigrate.HoldsLiteralSecret(raw) {
		return true
	}
	if !d.Secret && !kcmigrate.IsSecretKey(d.KV.Key) || strings.TrimSpace(raw) == "" {
		return false
	}
	return envReference.FindStringSubmatch(raw) == nil && !wholeReference.MatchString(raw)
}

// secretRef returns the ${VAR} that replaces d's value and records the
// variable. ${env:NAME} keeps its variable; any other value, literal or
// reference, gets KC_<CONNECTOR>_<KEY>.
func (p *Plan) secretRef(d *rules.Decision) (ref Value, env string) {
	raw := d.KV.Value.Reveal()
	s := Secret{Connector: p.ID, Key: d.KV.Key, Origin: d.KV.Origin.String()}
	if m := envReference.FindStringSubmatch(raw); m != nil {
		s.Env = m[1]
	} else {
		s.Env = strings.Trim(envUnsafe.ReplaceAllString("KC_"+strings.ToUpper(p.ID+"_"+d.KV.Key), "_"), "_")
		switch {
		case wholeReference.MatchString(raw):
			s.Reference = raw // a locator such as ${file:/etc/kc/db.properties:password}, not the secret
		default:
			s.Literal = true
		}
		// Unique across the run: two keys or connectors that sanitize to
		// one name keep separate variables.
		s.Env = p.envs.claim(s.Env, p.ID+"\x00"+s.Key)
	}
	if s.Reference != "" {
		d.Entry.Reason = strings.TrimSpace(d.Entry.Reason + " The value was the config-provider reference " + s.Reference + "; populate " + s.Env + " from it.")
	}
	p.secrets = append(p.secrets, s)
	return Ref(s.Env), s.Env
}

// checkESActions checks the arguments of the Elasticsearch sink's kinds. It is
// its own function so CheckActions stays under the cyclomatic limit.
func checkESActions(r rules.ActionRef) []error {
	a := r.Action
	var errs []error
	if a.Kind == KindESLogin && a.Args["part"] != ESPartUsername && a.Args["part"] != ESPartPassword {
		errs = append(errs, cerrors.Errorf("%s: key %s: es-login part %q is not username or password", r.File, r.Key, a.Args["part"]))
	}
	if a.Kind == KindDurationMS && (a.Args["name"] == "" || a.Args["side"] == "") {
		errs = append(errs, cerrors.Errorf("%s: key %s: duration-ms needs a side and a name", r.File, r.Key))
	}
	return errs
}

// CheckActions returns an error naming every action that has no registered
// kind or lacks the arguments its kind needs. Rule data is checked with it
// in tests, so a bad action fails the build instead of a run.
func CheckActions(refs []rules.ActionRef) error {
	var errs []error
	for _, r := range refs {
		a := r.Action
		if _, ok := kinds[a.Kind]; !ok {
			errs = append(errs, cerrors.Errorf("%s: key %s: unknown emit kind %q", r.File, r.Key, a.Kind))
			continue
		}
		switch a.Kind {
		case KindSetting, KindTLS, KindSASLJAAS, KindList:
			switch a.Args["side"] {
			case SideSource, SideDestination, SideKafka, SideProducer, SideConsumer:
			default:
				errs = append(errs, cerrors.Errorf("%s: key %s: %s needs side source, destination, kafka, producer or consumer", r.File, r.Key, a.Kind))
			}
		}
		if _, err := layerOffset(a); err != nil {
			errs = append(errs, cerrors.Errorf("%s: key %s: %w", r.File, r.Key, err))
		}
		if (a.Kind == KindSetting || a.Kind == KindList) && a.Args["name"] == "" {
			errs = append(errs, cerrors.Errorf("%s: key %s: setting needs a name", r.File, r.Key))
		}
		if a.Kind == KindMySQLDSN && !isMySQLDSNPart(a.Args["part"]) {
			errs = append(errs, cerrors.Errorf("%s: key %s: mysql-dsn part %q is not one of %v", r.File, r.Key, a.Args["part"], mysqlDSNParts))
		}
		errs = append(errs, checkESActions(r)...)
		if a.Kind == KindJDBCCredential && a.Args["part"] != partUser && a.Args["part"] != partPassword {
			errs = append(errs, cerrors.Errorf("%s: key %s: jdbc-credential part %q is not user or password", r.File, r.Key, a.Args["part"]))
		}
		errs = append(errs, checkDebeziumActions(r)...)
		if a.Kind == KindPGURL && !isPGURLPart(a.Args["part"]) {
			errs = append(errs, cerrors.Errorf("%s: key %s: pg-url part %q is not one of %v", r.File, r.Key, a.Args["part"], pgURLParts))
		}
	}
	return cerrors.Join(errs...)
}

// tlsFromProtocol maps security.protocol onto tls.enabled. Argument: side.
// SSL and SASL_SSL enable TLS; PLAINTEXT writes tls.enabled=false. Rule data
// restricts the values and blocks SASL_PLAINTEXT before it gets here: the Kafka
// connector refuses SASL without TLS, and the migration never writes a
// plaintext SASL setup by itself.
func tlsFromProtocol(p *Plan, d *rules.Decision) error {
	proto := strings.ToUpper(strings.TrimSpace(d.KV.Value.Reveal()))
	switch proto {
	case protocolSSL, protocolSASLSSL:
		if err := set(p, d, d.Emit.Args["side"], "tls.enabled", Literal("true"), ""); err != nil {
			return err
		}
	case "SASL_PLAINTEXT":
		// Unreachable with the shipped rule data. Fail closed if a rule file
		// ever routes it here: never silently emit plaintext SASL.
		return cerrors.Errorf("%s: security.protocol SASL_PLAINTEXT must be a blocking report entry, not a translation", d.Entry.Key)
	default:
		// Written explicitly, so a lower layer (a worker's
		// producer.security.protocol=SSL) cannot turn TLS on under a
		// connector's PLAINTEXT override.
		if err := set(p, d, d.Emit.Args["side"], "tls.enabled", Literal("false"), ""); err != nil {
			return err
		}
	}
	// DropUnprotectedSASL needs the protocol that produced the winning
	// tls.enabled value.
	p.protocol[keyRef{origin: p.origin, key: d.KV.Key}] = proto
	return nil
}

// saslJAAS splits sasl.jaas.config into saslUsername and saslPassword (the
// password always as a ${VAR} reference). Argument: side. Anything parseJAAS
// refuses is unsupported and blocking: authenticating differently would
// fail, or succeed as someone else.
func saslJAAS(p *Plan, d *rules.Decision) error {
	login, ok := parseJAAS(d.KV.Value.Reveal()) // parsed here; only the username is written as is
	if !ok {
		d.Entry = kcmigrate.Entry{
			Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
			Code:   kcmigrate.CodeKeyUnsupported.Reason(),
			Reason: "sasl.jaas.config is not exactly one PlainLoginModule or ScramLoginModule, flag required, with only username and password options and no backslash escapes, so it cannot be turned into saslUsername and saslPassword without changing how the client authenticates.",
			Fix:    "Set saslMechanism, saslUsername and saslPassword on the migrated pipeline by hand, or keep this connector on Kafka Connect.",
		}
		return nil
	}
	side := d.Emit.Args["side"]
	// A username and password are one login: a higher layer that set the
	// username set the password too, and the entry is overridden as a
	// whole, without a variable.
	if err := set(p, d, side, "saslUsername", Literal(login.username), ""); err != nil || d.Entry.Code != "" || d.Entry.Target == nil {
		return err
	}
	ref, env := p.secretRef(d)
	if err := set(p, d, side, settingSASLPassword, ref, env); err != nil || d.Entry.Code != "" || d.Entry.Target == nil {
		return err
	}
	d.Entry.Secret = true
	d.Entry.Target.Env = env
	d.Entry.Reason = strings.TrimSpace(d.Entry.Reason + " The username is written to saslUsername; saslPassword is ${" + env + "}, to be filled with the password from this JAAS config.")
	return nil
}

// pipelineStopped writes the pipeline stopped whatever else the report says,
// also under --accept-gaps: the connector ran no tasks in Kafka Connect
// (MirrorMaker's enabled=false), so a running pipeline would move data the
// original never moved.
func pipelineStopped(p *Plan, d *rules.Decision) error {
	p.stopped = true
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: "/pipelines/0/status"}
	return nil
}

// haltOnFailure writes the halting dead-letter queue (errors.tolerance=none).
func haltOnFailure(p *Plan, d *rules.Decision) error {
	d.Entry.Target = &kcmigrate.EntryTarget{ConfigPath: p.HaltOnFailure()}
	return nil
}

// listSetting writes a Kafka Connect LIST value (topics) as a comma list.
// Kafka trims the value and splits on \s*,\s* (ConfigDef.parseType); an
// empty element is kept by Kafka and refused here. Arguments: side, name.
func listSetting(p *Plan, d *rules.Decision) error {
	parts := listSplit.Split(strings.TrimSpace(d.KV.Value.Reveal()), -1)
	for _, part := range parts {
		if part == "" {
			d.Entry = kcmigrate.Entry{
				Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
				Code:   kcmigrate.CodeKeyUnsupported.Reason(),
				Reason: d.KV.Key + " has an empty element; Kafka Connect keeps it as an empty name.",
				Fix:    "Remove the empty element (a doubled or trailing comma) from " + d.KV.Key + ".",
			}
			return nil
		}
	}
	return set(p, d, d.Emit.Args["side"], d.Emit.Args["name"], Literal(strings.Join(parts, ",")), "")
}

var listSplit = regexp.MustCompile(`\s*,\s*`)

// pgSchemaName is a schema name pgTables writes to search_path unquoted: an
// unquoted lowercase identifier. pgTableName is a table name the source
// quotes, so a leading digit is fine.
var (
	pgSchemaName = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
	pgTableName  = regexp.MustCompile(`^[a-z0-9_]+$`)
)

// settingTables is the builtin:postgres source setting pgTables writes.
const settingTables = "tables"

// pgTables translates Debezium Postgres's table.include.list into the
// builtin:postgres source's tables setting, and only when the result reads
// exactly the tables Debezium read. Rule data routes here only values made of
// identifier characters, dots, commas and spaces; any other regex stays a
// blocking rule entry.
//
// Debezium matches each entry, as a case-insensitive regular expression,
// against the whole schema-qualified name schema.table, and never captures
// the system schemas. The source quotes each tables entry as one
// case-sensitive identifier and finds it through the connection's
// search_path: a dot does not separate a schema, so public.orders is a table
// named "public.orders" and the source refuses to start
// (conduit-connector-postgres#277). The exact translation is therefore: every
// entry is schema.table in one schema S, in lowercase; tables gets the bare
// names and the connection gets search_path=S, so a same-name table in
// another schema (the "$user" schema of the default search_path, or a
// server-side search_path) is never read in their place. Postgres searches
// pg_catalog before search_path, so a table named pg_* is refused too.
//
// Everything else is a blocking entry with its reason and fix. Nothing is
// emitted as a name that fails at Open or reads another table.
func pgTables(p *Plan, d *rules.Decision) error {
	key := d.KV.Key
	block := func(code, reason, fix string) error {
		d.Entry = kcmigrate.Entry{
			Key: d.Entry.Key, Status: kcmigrate.StatusUnsupported, Origin: d.Entry.Origin, Blocking: true,
			Code: code, Reason: reason, Fix: fix,
		}
		return nil
	}
	value := strings.TrimSpace(d.KV.Value.Reveal())
	if value == "" {
		return block(kcmigrate.CodeKeyUnsupported.Reason(),
			key+" is empty, which Debezium reads as no table filter: every table of every non-system schema. The builtin:postgres source has no equivalent; its tables \"*\" reads only the public schema's tables.",
			"Set "+key+" to the tables to read, as schema.table entries in one schema (one Kafka Connect connector per schema), then re-run.")
	}
	var schema string
	var tables []string
	for _, part := range listSplit.Split(value, -1) {
		s, t, qualified := strings.Cut(part, ".")
		switch {
		case part == "":
			return block(kcmigrate.CodeKeyUnsupported.Reason(),
				key+" has an empty element (a doubled or trailing comma), which names no table.",
				"Remove the empty element from "+key+", then re-run.")
		case !qualified:
			return block(kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" has no schema. Debezium matches each entry against the whole name schema.table, so "+part+" selects no table, while the source would read a table "+part+".",
				"Write every entry as schema.table (public."+part+" for a table in the public schema), then re-run.")
		case strings.Contains(t, "."):
			return block(kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" has more than one dot. Debezium reads a dot as a regex wildcard, so the entry is not one literal schema.table name.",
				"List the tables explicitly as schema.table entries in one schema, then re-run.")
		case part != strings.ToLower(part):
			return block(kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" has uppercase letters. Debezium matches entries case-insensitively and the source's tables are case-sensitive, so migrate cannot tell which table the entry names.",
				"If the table was created without quotes, its name is lowercase: write the entry in lowercase, then re-run. A schema or table whose name has uppercase letters cannot be translated exactly yet; keep this connector on Kafka Connect.")
		case !pgSchemaName.MatchString(s) || !pgTableName.MatchString(t):
			return block(kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" is not a plain schema.table name: the schema must be an unquoted identifier (it is written to search_path) and the table may hold only letters, digits and underscores.",
				"Keep this connector on Kafka Connect, or rename the schema or table.")
		case strings.HasPrefix(s, "pg_") || s == "information_schema":
			return block(kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" is in the system schema "+s+", which Debezium never captures.",
				"Remove "+part+" from "+key+", then re-run.")
		case strings.HasPrefix(t, "pg_"):
			return block(kcmigrate.CodeKeyUnsupported.Reason(),
				key+" entry "+part+" names a table starting with pg_. Postgres looks up pg_catalog before the search_path, so the source can read a system catalog of that name instead of "+part+".",
				"Rename the table, or keep this connector on Kafka Connect.")
		case schema != "" && s != schema:
			return block(kcmigrate.CodeTargetCapabilityMissing.Reason(),
				key+" lists tables in more than one schema ("+schema+", "+s+"). The builtin:postgres source finds bare table names through one search_path and does not accept schema-qualified names (Postgres connector issue #277), so with several schemas a same-name table of an earlier schema can be read instead.",
				"Split the connector into one Kafka Connect connector per schema (each with its own slot.name and publication.name) and migrate each, or keep this connector on Kafka Connect until Postgres connector issue #277 ships.")
		}
		schema = s
		if !slices.Contains(tables, t) {
			tables = append(tables, t)
		}
	}
	if err := set(p, d, SideSource, settingTables, Literal(strings.Join(tables, ",")), ""); err != nil {
		return err
	}
	if d.Entry.Blocking || d.Entry.Target == nil {
		return nil // a conflict or a higher layer: the tables are not this key's
	}
	if p.pgURL == nil {
		p.pgURL = map[string]string{}
	}
	p.pgURL[pgURLSearchPath] = schema
	d.Entry.Reason = "Every entry is in schema " + schema + ": the source reads the tables by their bare names, which become opencdc.collection, " +
		"and url sets search_path=" + schema + " so that no same-name table of another schema is read in their place. " +
		"Debezium matches case-insensitively and the source reads the lowercase table only, so a table whose name differs only in case (created with a quoted name) is not read. " +
		"A connection pooler must pass search_path to the server: one that ignores it (PgBouncer ignore_startup_parameters) makes the server's search_path apply."
	return nil
}

// pgURLParts are the Postgres connection string parts the pg-url kind
// accepts, in the order the finisher assembles them. A part outside this
// list is a rule-data error, caught by CheckActions.
var pgURLParts = []string{partHost, partPort, partUser, partPassword, "dbname", sinkSSLModeParam, "sslcert", "sslkey", "sslrootcert", "sslpassword", pgURLSearchPath}

// pgURLSearchPath is the connection string part pgTables sets: a run-time
// parameter, which pgx sends to the server as the session's search_path.
const pgURLSearchPath = "search_path"

// PostgresSchema returns the one schema every table of the source's tables
// setting is in, which pgTables wrote to the connection's search_path, and
// false when no translated table.include.list set it. The SMT pass needs it
// to name a record's Kafka Connect topic, <topic.prefix>.<schema>.<table>
// (design, "Topic expression"): the records carry the bare table name only.
func (p *Plan) PostgresSchema() (string, bool) {
	s, ok := p.pgURL[pgURLSearchPath]
	return s, ok && s != ""
}

// isPGURLPart reports whether name is a connection string part.
func isPGURLPart(name string) bool { return slices.Contains(pgURLParts, name) }

// pgURLPart records one part of the Postgres connection URL, for the pg-url
// finisher to assemble. A secret part (a password, or a value that is a
// config-provider reference) is replaced by a ${VAR} reference and the entry
// is marked secret; the assembled URL is the one place a raw secret never
// reaches a pipeline. Every part's entry points at the source's url setting.
func pgURLPart(p *Plan, d *rules.Decision) error {
	part := d.Emit.Args["part"]
	if part == "" {
		return cerrors.Errorf("key %s: pg-url needs a part", d.KV.Key)
	}
	if p.pgURL == nil {
		p.pgURL = map[string]string{}
	}
	value := strings.TrimSpace(d.KV.Value.Reveal())
	env := ""
	if d.Secret || kcmigrate.IsSecretKey(d.KV.Key) || rules.IsReference(value) {
		// Invariant 6: the part is not written into the url; the pg-url
		// finisher makes the whole url one variable (writeConnectionVariable).
		_, env = p.secretRef(d)
		if p.pgURLVar == nil {
			p.pgURLVar = map[string]connPart{}
		}
		p.pgURLVar[part] = connPart{key: d.KV.Key, env: env}
		delete(p.pgURL, part)
	} else {
		p.pgURL[part] = value
		delete(p.pgURLVar, part)
	}
	idx, err := p.sides(SideSource)
	if err != nil {
		return err // a source class always has a source; otherwise the pipeline has no url
	}
	d.Entry.Target = &kcmigrate.EntryTarget{
		ConfigPath: fmt.Sprintf("/pipelines/0/connectors/%d/settings/%s", idx[0], escapePointer("url")),
		Env:        env,
	}
	if env != "" {
		d.Entry.Secret = true
	}
	return nil
}

// blockSinks makes the entry blocking on a sink's pipeline and leaves it
// as classified (not blocking) on any other. The plan records the key so the
// run stops this pipeline only (Plan.SinkBlocked).
//
// A sink whose connector sets the start position itself (consumer.override.
// auto.offset.reset, which Kafka Connect applies above the worker's
// consumer.*) is not held: the worker's value never reaches its consumer.
func blockSinks(p *Plan, d *rules.Decision) error {
	if p.scope != rules.ScopeSink {
		return nil
	}
	if idx, err := p.sides(SideConsumer); err == nil {
		path := fmt.Sprintf("/pipelines/0/connectors/%d/settings/%s", idx[0], escapePointer("readFromBeginning"))
		if o, ok := p.owner[path]; ok && o.layer > p.layer {
			return nil
		}
	}
	d.Entry.Blocking = true
	if p.sinkBlocked == nil {
		p.sinkBlocked = map[string]bool{}
	}
	p.sinkBlocked[d.KV.Key] = true
	return nil
}

// URLHasLiteralSecret reports whether a connection URL or DSN carries a
// literal secret. It is kcmigrate.HoldsLiteralSecret.
func URLHasLiteralSecret(raw string) bool { return kcmigrate.HoldsLiteralSecret(raw) }
