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

package lint

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/preflight"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Version is the version of the lint result contract (`lintVersion`). It
// bumps when a field is removed or renamed or a severity's meaning changes;
// adding a field or a rule keeps it. Consumers must ignore unknown fields.
const Version = 1

// Severity of a finding.
type Severity string

// Severities, from worst to mildest.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// Finding is one located finding.
type Finding struct {
	// Code is the rule's code, for example kc.lint.plaintext_secret.
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
	// Connector is the connector's name, or the worker file's label for a
	// worker finding.
	Connector string `json:"connector"`
	// ConfigPath is a JSON pointer to the key in the user's config:
	// /config/<key> for a connector, /<key> for a worker. A finding about an
	// absent key points at the key that makes it matter.
	ConfigPath string           `json:"configPath"`
	Origin     kcmigrate.Origin `json:"origin"`
	// Suggestion says what to do, always populated.
	Suggestion string `json:"suggestion"`

	// ConnectorKey and KeyID are the real connector name and key name the
	// finding is about. They are never serialized (output shows only the
	// sanitized forms above); `kc diff` matches findings across two versions
	// by them, so two connectors that share a display name stay distinct.
	ConnectorKey string `json:"-"`
	KeyID        string `json:"-"`
}

// Summary counts the findings.
type Summary struct {
	Connectors int `json:"connectors"`
	Findings   int `json:"findings"`
	Errors     int `json:"errors"`
	Warnings   int `json:"warnings"`
	Infos      int `json:"infos"`
}

// Result is the lint result: the `result` of the --json envelope, whose
// `summary` is Result.Summary.
type Result struct {
	LintVersion int       `json:"lintVersion"`
	Summary     Summary   `json:"summary"`
	Findings    []Finding `json:"findings"`
	// Rules lists the rules that ran, sorted.
	Rules []string `json:"rules"`
	// OK is false when an error finding exists, or a warning under Strict.
	// It is not serialized: the envelope's ok carries it.
	OK bool `json:"-"`
}

// RuleInfo describes one rule, for `--help`, the docs and the tests.
type RuleInfo struct {
	Code     string
	Severity Severity
	// ErrorForCutover marks a rule that is an error under ForCutover.
	ErrorForCutover bool
	Summary         string
}

// Preview returns the migration report for the same inputs, behind
// kc.lint.migration_blocker. The CLI and the MCP tool pass the one
// migrate.Run wrapper (the pipeline validator lives under cmd/conduit, so
// this package cannot call it itself). Nil disables the rule.
type Preview func(ctx context.Context, inputs []kcmigrate.Input, worker *kcmigrate.Input, format kcmigrate.Format) (*kcmigrate.Report, error)

// Request is one lint run.
type Request struct {
	// Inputs are connector configs: properties, JSON or REST exports.
	Inputs []kcmigrate.Input
	// Worker is an optional worker properties file. Without it the worker's
	// override policy is unknown.
	Worker *kcmigrate.Input
	// Format overrides detection for every input; empty means detect.
	Format kcmigrate.Format
	// Rules, when non-empty, limits the run to these rule codes.
	Rules []string
	// Ignore lists rule codes to skip.
	Ignore []string
	// Strict makes a warning fail the run too (info never does).
	Strict bool
	// ForCutover raises the rules marked ErrorForCutover to errors.
	ForCutover bool
	// Preview enables kc.lint.migration_blocker.
	Preview Preview
}

var ruleTable = []RuleInfo{
	{Code: CodePlaintextSecret.Reason(), Severity: SeverityError, Summary: "secret-typed key with a literal value instead of a config-provider reference"},
	{Code: CodeUnknownKey.Reason(), Severity: SeverityWarning, Summary: "key no rule data knows for the connector class (typos like tasks.maxx)"},
	{Code: CodeDeprecatedKey.Reason(), Severity: SeverityWarning, Summary: "legacy key name that has a current name"},
	{Code: CodeDuplicateKey.Reason(), Severity: SeverityWarning, Summary: "key set more than once; the last value wins"},
	{Code: CodeErrorsAllWithoutDLQ.Reason(), Severity: SeverityError, Summary: "errors.tolerance=all on a sink without a dead letter queue topic"},
	{Code: CodeDLQReplication.Reason(), Severity: SeverityWarning, Summary: "dead letter queue without a replication factor or without error context headers"},
	{Code: CodeTasksMaxExceedsSourceLimit.Reason(), Severity: SeverityWarning, Summary: "tasks.max above 1 on a Debezium connector, which runs one task"},
	{Code: CodeClientOverridePolicy.Reason(), Severity: SeverityWarning, Summary: "client override the worker's None or Principal policy rejects (KIP-458)"},
	{Code: CodeKIP1188OverrideRisk.Reason(), Severity: SeverityWarning, Summary: "client override risk under KIP-1188: Allowlist rejection, deprecated Principal, Kafka 5.0 default change, security-sensitive override"},
	{Code: CodePostgresSlotDropOnStop.Reason(), Severity: SeverityWarning, ErrorForCutover: true, Summary: "Debezium Postgres drops its replication slot when the connector stops"},
	{Code: CodePostgresLSNFlushMode.Reason(), Severity: SeverityWarning, ErrorForCutover: true, Summary: "Debezium Postgres LSN flushing the connector does not own"},
	{Code: CodePostgresSlotAdvanceOnStart.Reason(), Severity: SeverityWarning, ErrorForCutover: true, Summary: "Debezium Postgres advances its slot or moves its offset forward on start"},
	{Code: CodeDBZEventProcessingDrops.Reason(), Severity: SeverityWarning, Summary: "Debezium event processing mode that drops events"},
	{Code: CodeJSONSchemasEnabled.Reason(), Severity: SeverityInfo, Summary: "JsonConverter with schemas.enable=true"},
	{Code: CodeMigrationBlocker.Reason(), Severity: SeverityInfo, Summary: "key or note that conduit migrate kafka-connect reports as blocking (needs a preview; the CLI flag is --migration-blockers)"},
	{Code: CodeMigrationPreviewFailed.Reason(), Severity: SeverityWarning, Summary: "the migration preview behind kc.lint.migration_blocker failed"},
	{Code: CodeClassUnchecked.Reason(), Severity: SeverityInfo, Summary: "connector class has no rule data; key-level rules did not run"},
}

// Rules returns every rule, sorted by code.
func Rules() []RuleInfo {
	out := append([]RuleInfo(nil), ruleTable...)
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

func ruleByCode(code string) (RuleInfo, bool) {
	for _, r := range ruleTable {
		if r.Code == code {
			return r, true
		}
	}
	return RuleInfo{}, false
}

// selection resolves --rule and --ignore. A name that is not a rule is an
// error, not a silent no-op: a typo in --ignore would otherwise keep a rule
// the user meant to silence, and a typo in --rule would run nothing and pass.
func selection(only, ignore []string) (func(string) bool, error) {
	check := func(flag string, codes []string) error {
		for _, c := range codes {
			if _, ok := ruleByCode(c); ok {
				continue
			}
			ce := conduiterr.New(CodeRuleUnknown, fmt.Sprintf("%q is not a kc lint rule", c))
			ce.ConfigPath = flag
			ce.Suggestion = "use one of: " + strings.Join(ruleCodes(), ", ")
			return ce
		}
		return nil
	}
	if err := check("--rule", only); err != nil {
		return nil, err
	}
	if err := check("--ignore", ignore); err != nil {
		return nil, err
	}
	on, off := set(only), set(ignore)
	return func(code string) bool {
		if off[code] {
			return false
		}
		return len(on) == 0 || on[code]
	}, nil
}

func ruleCodes() []string {
	var out []string
	for _, r := range Rules() {
		out = append(out, r.Code)
	}
	return out
}

func set(ss []string) map[string]bool {
	m := make(map[string]bool, len(ss))
	for _, s := range ss {
		m[s] = true
	}
	return m
}

// Lint checks the request's inputs. A non-nil error is a hard failure (bad
// input, an unknown rule name); findings are in the Result.
func Lint(ctx context.Context, engine *rules.Engine, req Request) (Result, error) {
	enabled, connectors, worker, err := prepare(req)
	if err != nil {
		return Result{}, err
	}
	run := &run{engine: engine, worker: newWorkerCtx(worker, connectors)}
	for i, c := range connectors {
		run.connector(i, c)
	}
	if worker != nil {
		run.workerFile(len(connectors), *worker)
	}
	if req.Preview != nil && enabled(CodeMigrationBlocker.Reason()) {
		run.preview(ctx, req, connectors, worker)
	}
	return assemble(req, enabled, len(connectors)+len(workerInputs(req.Worker)), run.selected(req, enabled)), nil
}

// prepare checks the request and parses its inputs.
func prepare(req Request) (enabled func(string) bool, connectors []kcmigrate.Connector, worker *kcmigrate.Worker, err error) {
	if err := kcmigrate.CheckLimits(append(append([]kcmigrate.Input(nil), req.Inputs...), workerInputs(req.Worker)...)); err != nil {
		return nil, nil, nil, err
	}
	if len(req.Inputs) == 0 {
		ce := conduiterr.New(kcmigrate.CodeInputUnrecognized, "no connector config to lint")
		ce.Suggestion = "pass one or more connector configs: files, directories, or - for standard input"
		return nil, nil, nil, ce
	}
	enabled, err = selection(req.Rules, req.Ignore)
	if err != nil {
		return nil, nil, nil, err
	}
	for _, in := range req.Inputs {
		cs, err := kcmigrate.ParseConnectors(in, req.Format)
		if err != nil {
			return nil, nil, nil, ScrubError(err)
		}
		connectors = append(connectors, cs...)
	}
	if req.Worker != nil {
		w, err := kcmigrate.ParseWorker(*req.Worker)
		if err != nil {
			return nil, nil, nil, ScrubError(err)
		}
		worker = &w
	}
	return enabled, connectors, worker, nil
}

// selected applies rule selection and --for-cutover to the findings and
// orders them: by connector (input order), then origin, then rule code.
func (r *run) selected(req Request, enabled func(string) bool) []found {
	var kept []found
	for _, f := range r.findings {
		if !enabled(f.Code) {
			continue
		}
		if info, _ := ruleByCode(f.Code); req.ForCutover && info.ErrorForCutover && f.Severity == SeverityWarning {
			f.Severity = SeverityError
			f.Suggestion += " (an error under --for-cutover)"
		}
		kept = append(kept, f)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		a, b := kept[i], kept[j]
		switch {
		case a.idx != b.idx:
			return a.idx < b.idx
		case a.Origin.Line != b.Origin.Line:
			return a.Origin.Line < b.Origin.Line
		case a.Origin.Column != b.Origin.Column:
			return a.Origin.Column < b.Origin.Column
		default:
			return a.Code < b.Code
		}
	})
	return kept
}

func assemble(req Request, enabled func(string) bool, connectors int, kept []found) Result {
	res := Result{LintVersion: Version, Findings: make([]Finding, 0, len(kept)), Rules: []string{}}
	for _, r := range Rules() {
		if enabled(r.Code) && (r.Code != CodeMigrationBlocker.Reason() || req.Preview != nil) {
			res.Rules = append(res.Rules, r.Code)
		}
	}
	res.Summary.Connectors = connectors
	for _, f := range kept {
		res.Findings = append(res.Findings, f.Finding)
		switch f.Severity {
		case SeverityError:
			res.Summary.Errors++
		case SeverityWarning:
			res.Summary.Warnings++
		case SeverityInfo:
			res.Summary.Infos++
		}
	}
	res.Summary.Findings = len(res.Findings)
	res.OK = res.Summary.Errors == 0 && (!req.Strict || res.Summary.Warnings == 0)
	return res
}

func workerInputs(w *kcmigrate.Input) []kcmigrate.Input {
	if w == nil {
		return nil
	}
	return []kcmigrate.Input{*w}
}

// found is a finding with its sort position.
type found struct {
	Finding
	idx int
}

type run struct {
	engine   *rules.Engine
	worker   *workerCtx
	findings []found
	// ords numbers the unknown keys of the run, by where they are.
	ords map[kcmigrate.Origin]int
	// exact says whether a key is, by exact name, in the rule data for the
	// connector (or worker file) being checked. It decides what is printed.
	exact func(key string) bool
}

// who identifies what a finding is about: its position in the input (for
// ordering), the name output shows, and the real name.
type who struct {
	idx  int
	name string
	real string
}

// k is the label of kv's key: the key if it has a setting's shape, else
// "<unknown key #n>" with n stable within the run.
func (r *run) k(kv kcmigrate.KV) string { return r.label(kv.Key, kv.Origin) }

func (r *run) label(key string, o kcmigrate.Origin) string {
	if r.exact != nil && printableKey(r.exact, key) {
		return key
	}
	if r.ords == nil {
		r.ords = map[kcmigrate.Origin]int{}
	}
	n, ok := r.ords[o]
	if !ok {
		n = len(r.ords) + 1
		r.ords[o] = n
	}
	return KeyLabel(false, key, n)
}

// shownKey is the key's name when it is printable, for the pointer segment of
// an origin; empty otherwise.
func (r *run) shownKey(key string) string {
	if r.exact != nil && printableKey(r.exact, key) {
		return key
	}
	return ""
}

func (r *run) addAt(w who, code string, sev Severity, kv kcmigrate.KV, pathPrefix, msg, suggestion string) {
	r.findings = append(r.findings, found{idx: w.idx, Finding: Finding{
		Code: code, Severity: sev, Message: msg, Connector: w.name,
		ConfigPath: pathPrefix + pointerEscape(r.k(kv)), Origin: SafeOrigin(kv.Origin, r.shownKey(kv.Key)), Suggestion: suggestion,
		ConnectorKey: w.real, KeyID: kv.Key,
	}})
}

func pointerEscape(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// cfg is a connector's effective config: the last occurrence of every key,
// as Kafka Connect reads it.
type cfg map[string]kcmigrate.KV

func effective(kvs []kcmigrate.KV) cfg {
	m := cfg{}
	for _, kv := range kvs {
		m[kv.Key] = kv
	}
	return m
}

func (c cfg) is(key, want string) bool {
	kv, ok := c[key]
	return ok && strings.EqualFold(strings.TrimSpace(kv.Value.Reveal()), want)
}

func (c cfg) set(key string) bool {
	kv, ok := c[key]
	return ok && strings.TrimSpace(kv.Value.Reveal()) != ""
}

// Classes the class-specific rules know.
const (
	postgresClass = "io.debezium.connector.postgresql.PostgresConnector"
	mysqlClass    = "io.debezium.connector.mysql.MySqlConnector"
	jsonConverter = "org.apache.kafka.connect.json.JsonConverter"
)

// connCtx is what the per-connector rules share.
type connCtx struct {
	who

	scope string // "source" or "sink" from rule data, "" for an unknown class
	known bool   // the class has rule data
	eff   cfg
}

func (r *run) add(cc *connCtx, code string, sev Severity, kv kcmigrate.KV, msg, suggestion string) {
	r.addAt(cc.who, code, sev, kv, "/config/", msg, suggestion)
}

func (r *run) connector(idx int, c kcmigrate.Connector) {
	realName := c.Name
	if realName == "" {
		realName = c.File
	}
	w := who{idx: idx, name: DisplayName(c.Name, c.File), real: realName}
	r.exact = func(key string) bool { return r.engine.ExactKey(c.Class, key) }
	scope, known := r.engine.KnownClass(c.Class)
	cc := &connCtx{who: w, scope: scope, known: known, eff: effective(c.Config)}
	r.keyRules(cc, c)
	r.errorRules(cc, c)
	r.debeziumRules(cc, c)
	r.converterRules(cc)
	r.overrides(w, cc.eff)
}

// keyRules runs the rules that read every occurrence of every key.
func (r *run) keyRules(cc *connCtx, c kcmigrate.Connector) {
	seen := map[string][]kcmigrate.KV{}
	for _, kv := range c.Config {
		seen[kv.Key] = append(seen[kv.Key], kv)
	}
	for _, kv := range c.Config {
		info := r.engine.KeyInfo(c.Class, kv.Key)
		r.secret(cc.who, kv, info, "/config/")
		if cc.known && !info.Known {
			r.add(cc, CodeUnknownKey.Reason(), SeverityWarning, kv,
				fmt.Sprintf("%s at %s is not a setting of %s that the rule data knows", r.k(kv), SafeOrigin(kv.Origin, "").String(), ShownClass(c.Class)),
				"check the spelling against the connector's documentation; `conduit migrate kafka-connect` blocks on an unknown key")
		}
		if info.AliasOf != "" {
			r.add(cc, CodeDeprecatedKey.Reason(), SeverityWarning, kv,
				fmt.Sprintf("%s is the legacy name of %s", r.k(kv), info.AliasOf), "rename "+r.k(kv)+" to "+info.AliasOf)
		}
		if occ := seen[kv.Key]; len(occ) > 1 && occ[len(occ)-1].Origin != kv.Origin {
			r.add(cc, CodeDuplicateKey.Reason(), SeverityWarning, kv,
				fmt.Sprintf("%s is set again at %s and the last value wins", r.k(kv), SafeOrigin(occ[len(occ)-1].Origin, r.shownKey(kv.Key)).String()),
				"remove the earlier occurrence")
		}
	}
	if !cc.known && c.Class != "" {
		r.add(cc, CodeClassUnchecked.Reason(), SeverityInfo, cc.eff[keyClass],
			fmt.Sprintf("%s has no rule data, so unknown keys and class-specific rules were not checked", ShownClass(c.Class)),
			"the class-independent rules ran; `conduit migrate kafka-connect` lists the classes it knows")
	}
}

// errorRules runs the errors.* rules.
func (r *run) errorRules(cc *connCtx, c kcmigrate.Connector) {
	eff := cc.eff
	sink := cc.scope == "sink" || (!cc.known && (c.Type == "sink" || eff.set("topics") || eff.set("topics.regex")))
	dlq := eff.set("errors.deadletterqueue.topic.name")
	if eff.is("errors.tolerance", "all") && sink && !dlq {
		r.add(cc, CodeErrorsAllWithoutDLQ.Reason(), SeverityError, eff["errors.tolerance"],
			"errors.tolerance=all on a sink with no dead letter queue topic drops every failed record without a trace",
			"set errors.deadletterqueue.topic.name, or set errors.tolerance=none to stop on the first failed record")
	}
	if !dlq {
		return
	}
	kv := eff["errors.deadletterqueue.topic.name"]
	if !eff.set("errors.deadletterqueue.topic.replication.factor") {
		r.add(cc, CodeDLQReplication.Reason(), SeverityWarning, kv,
			"the dead letter queue topic has no replication factor; Kafka Connect defaults to 3 and fails on a smaller cluster",
			"set errors.deadletterqueue.topic.replication.factor to a value the cluster supports")
	}
	if !eff.is("errors.deadletterqueue.context.headers.enable", "true") {
		r.add(cc, CodeDLQReplication.Reason(), SeverityWarning, kv,
			"failed records reach the dead letter queue without error context headers",
			"set errors.deadletterqueue.context.headers.enable=true")
	}
}

// debeziumRules runs the rules for Debezium Postgres and MySQL.
func (r *run) debeziumRules(cc *connCtx, c kcmigrate.Connector) {
	if c.Class != postgresClass && c.Class != mysqlClass {
		return
	}
	eff := cc.eff
	if kv, ok := eff["tasks.max"]; ok {
		if n, err := strconv.Atoi(strings.TrimSpace(kv.Value.Reveal())); err == nil && n > 1 {
			r.add(cc, CodeTasksMaxExceedsSourceLimit.Reason(), SeverityWarning, kv,
				"Debezium runs this connector as one task, so tasks.max above 1 has no effect",
				"set tasks.max=1")
		}
	}
	if c.Class == postgresClass {
		r.postgres(cc)
	}
	for _, k := range []string{"event.processing.failure.handling.mode", "event.deserialization.failure.handling.mode", "event.converting.failure.handling.mode"} {
		if eff.is(k, "warn") || eff.is(k, "skip") {
			r.add(cc, CodeDBZEventProcessingDrops.Reason(), SeverityWarning, eff[k],
				k+" drops events that fail processing instead of stopping the connector",
				"set "+k+"=fail, or compare record counts with the source after a migration")
		}
	}
}

// converterRules runs the converter rules.
func (r *run) converterRules(cc *connCtx) {
	for _, side := range []string{"key", "value"} {
		conv := side + ".converter"
		if kv, ok := cc.eff[conv]; ok && strings.TrimSpace(kv.Value.Reveal()) == jsonConverter && cc.eff.is(conv+".schemas.enable", "true") {
			r.add(cc, CodeJSONSchemasEnabled.Reason(), SeverityInfo, cc.eff[conv+".schemas.enable"],
				"JsonConverter with schemas.enable=true wraps every message in a schema envelope",
				"set "+conv+".schemas.enable=false unless consumers read the envelope; `conduit migrate kafka-connect` blocks on it")
		}
	}
}

const keyClass = "connector.class"

func (r *run) postgres(cc *connCtx) {
	eff := cc.eff
	// The same predicate the cutover preflight uses (pkg/kcmigrate/preflight),
	// so the lint finding and the cutover refusal cannot disagree.
	pc := preflight.Config{}
	for k, kv := range eff {
		pc[k] = strings.TrimSpace(kv.Value.Reveal())
	}
	if k := preflight.SlotAdvanceOnStart(pc); k != "" {
		r.add(cc, CodePostgresSlotAdvanceOnStart.Reason(), SeverityWarning, eff[k],
			k+" advances Debezium's slot, or moves its offset forward to it, on start, so going back to Debezium after a cutover would skip changes",
			"set offset.mismatch.strategy to no_validation or validation, and slot.seek.to.known.offset.on.start=false")
	}
	if eff.is("slot.drop.on.stop", "true") {
		r.add(cc, CodePostgresSlotDropOnStop.Reason(), SeverityWarning, eff["slot.drop.on.stop"],
			"Debezium drops its replication slot when the connector stops, so a restart re-snapshots or loses its position",
			"set slot.drop.on.stop=false")
	}
	for _, k := range []string{"lsn.flush.mode", "flush.lsn.source"} {
		kv, ok := eff[k]
		if !ok {
			continue
		}
		v := strings.ToLower(strings.TrimSpace(kv.Value.Reveal()))
		if (k == "lsn.flush.mode" && (v == "manual" || v == "connector_and_driver" || v == "false")) || (k == "flush.lsn.source" && v == "false") {
			r.add(cc, CodePostgresLSNFlushMode.Reason(), SeverityWarning, kv,
				"the connector does not own the confirmed LSN, so the slot's position cannot be relied on for a cutover or a rollback",
				"set lsn.flush.mode=connector and remove flush.lsn.source=false")
		}
	}
}

// secret reports kc.lint.plaintext_secret for kv. A key is a secret when its
// rule says so, or its name does (kcmigrate.IsSecretKey); a known key whose
// rule says it is not a secret stays not a secret when only its trailing
// "key" made the name look like one (message.key.columns), because this rule
// is an error.
func (r *run) secret(w who, kv kcmigrate.KV, info rules.KeyInfo, prefix string) {
	v := strings.TrimSpace(kv.Value.Reveal())
	if v == "" || rules.IsReference(v) {
		return
	}
	// A secret can also sit inside the value of a key that is not
	// secret-typed (a connection URL with userinfo or a password= parameter).
	if !IsSecret(info, kv.Key) && !LooksSecret(v) {
		return
	}
	r.addAt(w, CodePlaintextSecret.Reason(), SeverityError, kv, prefix,
		r.k(kv)+" holds a literal secret; the config file itself is now a credential leak",
		"use a config-provider reference such as ${file:/etc/secrets/connector.properties:"+r.k(kv)+"} or ${env:NAME}, and rotate the exposed value")
}

// isCredentialName is true for secret-looking names whose last element is not
// the ambiguous "key".
func isCredentialName(k string) bool {
	return strings.HasSuffix(k, "access.key") || strings.HasSuffix(k, "secret.key") ||
		strings.HasSuffix(k, "private.key") || strings.HasSuffix(k, "api.key") || strings.HasSuffix(k, "customer.key") ||
		strings.HasSuffix(k, "ssl.key") || strings.HasSuffix(k, "client.key")
}

func (r *run) workerFile(idx int, wk kcmigrate.Worker) {
	w := who{idx: idx, name: wk.File, real: wk.File}
	r.exact = r.engine.ExactWorkerKey
	seen := map[string][]kcmigrate.KV{}
	for _, kv := range wk.Props {
		seen[kv.Key] = append(seen[kv.Key], kv)
	}
	for _, kv := range wk.Props {
		info := r.engine.WorkerKeyInfo(kv.Key)
		r.secret(w, kv, info, "/")
		if !info.Known {
			r.addAt(w, CodeUnknownKey.Reason(), SeverityWarning, kv, "/",
				r.k(kv)+" at "+SafeOrigin(kv.Origin, "").String()+" is not a worker setting that the rule data knows",
				"check the spelling against the Kafka Connect worker documentation")
		}
		if occ := seen[kv.Key]; len(occ) > 1 && occ[len(occ)-1].Origin != kv.Origin {
			r.addAt(w, CodeDuplicateKey.Reason(), SeverityWarning, kv, "/",
				fmt.Sprintf("%s is set again at %s and the last value wins", r.k(kv), SafeOrigin(occ[len(occ)-1].Origin, r.shownKey(kv.Key)).String()),
				"remove the earlier occurrence")
		}
	}
	if kv, ok := r.worker.policyKV(); ok && r.worker.policy == policyPrincipal {
		r.addAt(w, CodeKIP1188OverrideRisk.Reason(), SeverityWarning, kv, "/",
			"the Principal override policy is deprecated by KIP-1188 and slated for removal in Kafka 5.0",
			"use connector.client.config.override.policy=Allowlist with connector.client.config.override.allowlist=sasl.jaas.config,sasl.mechanism,security.protocol, which reproduces Principal exactly")
	}
}

// preview adds kc.lint.migration_blocker findings from the migration report.
func (r *run) preview(ctx context.Context, req Request, connectors []kcmigrate.Connector, worker *kcmigrate.Worker) {
	idxByName := map[string]int{}
	for i, c := range connectors {
		n := c.Name
		if n == "" {
			n = c.File
		}
		if _, ok := idxByName[n]; !ok {
			idxByName[n] = i
		}
	}
	if worker != nil {
		idxByName[worker.File] = len(connectors)
	}
	rep, err := req.Preview(ctx, req.Inputs, req.Worker, req.Format)
	if err != nil || rep == nil {
		msg := "the migration preview did not run"
		if err != nil {
			msg += " (see `conduit migrate kafka-connect --dry-run` for the error)"
		}
		r.findings = append(r.findings, found{idx: 0, Finding: Finding{
			Code: CodeMigrationPreviewFailed.Reason(), Severity: SeverityWarning, Message: msg,
			Connector: "", ConfigPath: "", Origin: kcmigrate.Origin{File: firstFile(req)},
			Suggestion: "run `conduit migrate kafka-connect --dry-run` on the same inputs for the full error",
		}})
		return
	}
	for _, rc := range rep.Connectors {
		idx, ok := idxByName[rc.Name]
		if !ok {
			continue
		}
		prefix := "/config/"
		if rc.Role == kcmigrate.RoleWorker {
			prefix = "/"
		}
		classReported := false
		r.exact = func(k string) bool { return r.engine.ExactKey(rc.Class, k) }
		if rc.Role == kcmigrate.RoleWorker {
			r.exact = r.engine.ExactWorkerKey
		}
		for _, e := range rc.Entries {
			if !e.Blocking {
				continue
			}
			if e.Code == kcmigrate.CodeConnectorClassUnsupported.Reason() {
				// Every key of an unsupported class carries this code; one
				// finding says it, 40 identical ones would bury the rest.
				if classReported {
					continue
				}
				classReported = true
				r.findings = append(r.findings, found{idx: idx, Finding: Finding{
					Code: CodeMigrationBlocker.Reason(), Severity: SeverityInfo,
					Message:   fmt.Sprintf("migrate would report %s: every key of %s is blocking", e.Code, ShownClass(rc.Class)),
					Connector: shownName(rc, connectors), ConfigPath: prefix + pointerEscape("connector.class"), Origin: SafeOrigin(e.Origin, ""), ConnectorKey: rc.Name, KeyID: "connector.class",
					Suggestion: r.migrateText(rc, connectors, orDefault(e.Fix, "keep this connector on Kafka Connect; see `conduit migrate kafka-connect` for the classes it migrates")),
				}})
				continue
			}
			r.findings = append(r.findings, found{idx: idx, Finding: Finding{
				Code: CodeMigrationBlocker.Reason(), Severity: SeverityInfo,
				Message:   fmt.Sprintf("migrate would report %s: %s", e.Code, r.migrateText(rc, connectors, e.Reason)),
				Connector: shownName(rc, connectors), ConfigPath: prefix + pointerEscape(r.label(e.Key, e.Origin)), Origin: SafeOrigin(e.Origin, r.shownKey(e.Key)), ConnectorKey: rc.Name, KeyID: e.Key, Suggestion: r.migrateText(rc, connectors, orDefault(e.Fix, "see `conduit migrate kafka-connect` for this key")),
			}})
		}
		for _, n := range rc.Notes {
			if !n.Blocking {
				continue
			}
			origin := kcmigrate.Origin{File: firstFile(req)}
			if idx < len(connectors) {
				origin = kcmigrate.Origin{File: connectors[idx].File}
			}
			r.findings = append(r.findings, found{idx: idx, Finding: Finding{
				Code: CodeMigrationBlocker.Reason(), Severity: SeverityInfo,
				Message:   fmt.Sprintf("migrate would report %s: %s", n.Code, r.migrateText(rc, connectors, n.Reason)),
				Connector: shownName(rc, connectors), ConfigPath: "", Origin: origin, ConnectorKey: rc.Name, Suggestion: r.migrateText(rc, connectors, orDefault(n.Fix, "see `conduit migrate kafka-connect` for this note")),
			}})
		}
	}
}

// migrateText is a reason or fix from the migration report. Those texts name
// the connector (a pipeline id, an environment variable derived from its
// name) and its keys, so the text is withheld for a connector whose name or a
// key is not printable.
func (r *run) migrateText(rc kcmigrate.ReportConnector, connectors []kcmigrate.Connector, text string) string {
	if r.safeConnector(rc.Name, connectors) {
		return text
	}
	return "details withheld: the connector name or a key is not a plain identifier; run `conduit migrate kafka-connect --dry-run`"
}

// safeConnector reports whether the connector's name and every key of its
// config are printable. The migration report's texts name the connector and
// its keys, so they are withheld when any of them is not.
func (r *run) safeConnector(name string, connectors []kcmigrate.Connector) bool {
	if !plainName(name) {
		return false
	}
	for _, c := range connectors {
		if c.Name != name {
			continue
		}
		for _, kv := range c.Config {
			if !printableKey(func(k string) bool { return r.engine.ExactKey(c.Class, k) }, kv.Key) {
				return false
			}
		}
	}
	return true
}

// shownName is the display name of a report connector: its real name is
// found among the parsed connectors (by name), and shown through DisplayName.
func shownName(rc kcmigrate.ReportConnector, connectors []kcmigrate.Connector) string {
	for _, c := range connectors {
		if c.Name == rc.Name {
			return DisplayName(c.Name, c.File)
		}
	}
	return DisplayName(rc.Name, rc.Name) // a worker file: the name is its label
}

func firstFile(req Request) string {
	if len(req.Inputs) > 0 {
		return req.Inputs[0].Name
	}
	return ""
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
