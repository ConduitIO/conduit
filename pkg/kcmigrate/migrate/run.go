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

// Package migrate runs a Kafka Connect migration: parse the inputs, classify
// every key with the rule engine, assemble and check the compatibility
// report, and return the files to write. It is the one code path behind the
// `conduit migrate kafka-connect` command and the kc_migrate MCP tool; both
// call Run and differ only in where the inputs come from and where the files
// go. Run does no I/O.
package migrate

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"google.golang.org/grpc/codes"
)

// Command errors of a migration run, in addition to the input codes of
// package kcmigrate.
var (
	// CodeConnectorNameInvalid is raised when a connector has no name, holds a
	// control or line-break character in its name, or two
	// connectors of one run share a name. Each connector becomes one pipeline
	// named after it, so either case would leave a pipeline unnamed or written
	// over another.
	CodeConnectorNameInvalid = conduiterr.Register("migrate.connector_name_invalid", codes.InvalidArgument)
	// CodeOutputExists is raised when the output directory is not empty and
	// overwriting was not requested.
	CodeOutputExists = conduiterr.Register("migrate.output_exists", codes.AlreadyExists)
)

// Request is one migration run.
type Request struct {
	// Inputs are connector configs: properties, JSON or REST exports.
	Inputs []kcmigrate.Input
	// Worker is an optional worker properties file.
	Worker *kcmigrate.Input
	// Format overrides detection for every input; empty means detect.
	Format kcmigrate.Format
	// Strict fails the run on approximated entries and accepted gaps too.
	Strict bool
	// AcceptGaps records blocking entries and notes in the report's
	// acceptedGaps instead of failing the run.
	AcceptGaps bool
	// AcceptCodes names the codes of the entries and notes in
	// NamedAcceptanceCodes, and of the notes in NamedAcceptanceRules, that
	// the caller accepts. --accept-gaps alone never accepts those: they state
	// silent data coercion or a transform chain the pipeline runs without,
	// and a blanket flag would wave them through together with harmless gaps.
	// It has no effect without AcceptGaps.
	AcceptCodes []string
	// AcceptNamedOnly narrows AcceptGaps to the codes in AcceptCodes: a blocking
	// entry or note is accepted only when it is one that needs a named
	// acceptance (NeedsNamedAcceptance, NeedsNamedAcceptanceEntry) and its code
	// is in AcceptCodes. Every other blocking finding keeps the run blocked,
	// where AcceptGaps alone would record it in acceptedGaps. There is no
	// blanket accept in this mode. The REST shim (pkg/kcrest) runs this way, so
	// a header that names a code can never wave a harmless-looking gap through
	// with it. It has no effect without AcceptGaps.
	AcceptNamedOnly bool
	// ConduitVersion goes into the report's generator.
	ConduitVersion string
	// ValidatePipeline checks every generated pipeline file. It is required:
	// a failure is a translator bug and fails the run as internal.error. The
	// CLI and the MCP tool pass the `pipelines validate` engine, which lives
	// under cmd/conduit and so cannot be imported here.
	ValidatePipeline func(name string, content []byte) error
	// RequiredSettings lists the settings a plugin requires, from its
	// specification. It is required: a setting no Kafka Connect key provides
	// is written as a variable with a blocking kc.setting_required note, so
	// a pipeline never silently lacks it. The CLI passes the built-in
	// connectors' specifications.
	RequiredSettings emit.Required
	// Declares says whether a plugin's source or destination declares a setting,
	// from its specification. Nil means nothing is declared. The Kafka-to-Kafka
	// translation writes the Kafka mirror settings only when the destination
	// declares the reserved recovery-bound setting (see emit.FinishKafkaMirror),
	// so a binary whose Kafka connector lacks the mirror protections produces
	// what it always did. The CLI and the MCP tool pass the built-in
	// connectors' specifications.
	Declares emit.Declares
	// Binary says which Conduit binary runs the migration and which built-in
	// connector versions are compiled into it. The Kafka-to-Kafka translation
	// pins both plugin references to the connector version it proved protected, so
	// an older Conduit refuses the file; without a version it writes no mirror
	// settings. The CLI and the MCP tool pass this binary's own.
	Binary emit.Binary
	// OffsetImports adds the outcome of reading a connector's Debezium offset
	// (`--import-offset`), by connector name: the resume description, and for
	// an offset the import cannot take the blocking kc.offsets_not_migrated
	// note. They are applied before --accept-gaps and the verdict are
	// computed, so an unimportable offset blocks the run like any other
	// blocking note. Nil means no offset import was requested.
	OffsetImports map[string]OffsetImport
	// Translators are the SMT translators; nil means smt.Builtin(). The CLI
	// and the MCP tool leave it nil. Tests set it to run the chain framework
	// with fixture translators, so no SMT is claimed supported before its
	// translator ships with oracle goldens.
	Translators *smt.Registry
	// VerifiedPublications names the Debezium Postgres connectors whose
	// publication the cutover preflight read and found unrestricted
	// (cutover.Prepared.PublicationVerified). Their kc.publication_unverified
	// note is cleared: nothing is left to accept.
	VerifiedPublications map[string]bool
}

// OffsetImport is what reading one connector's offset adds to its report
// entry. It carries only report types, so this package does not depend on the
// code that reads Kafka Connect.
type OffsetImport struct {
	Resume *kcmigrate.Resume
	Notes  []kcmigrate.Note
}

// File is an output file, with a path relative to the output directory.
type File struct {
	Path    string
	Content []byte
}

// Result is a completed run. Findings are in Report; a run with blocking
// findings still returns a Result and a nil error.
type Result struct {
	Report *kcmigrate.Report
	// Files are the outputs in a fixed order: report.json, REPORT.md, the
	// pipeline files in connector order, then secrets.env.template if any
	// pipeline references a secret.
	Files []File
	// OK is the verdict: no blocking finding outside acceptedGaps, and under
	// Strict no approximated entry and no accepted gap either.
	OK bool
}

// Output file names.
const (
	ReportFile          = "report.json"
	ReportMarkdownFile  = "REPORT.md"
	SecretsTemplateFile = "secrets.env.template" //nolint:gosec // a file name, not a credential
)

// Run migrates req.Inputs with the rules in engine. A non-nil error is a
// hard failure (bad input, an internal check failing); it never stands for
// findings, which are in the Result.
func Run(ctx context.Context, engine *rules.Engine, req Request) (Result, error) {
	all := req.Inputs
	if req.Worker != nil {
		all = append(append([]kcmigrate.Input(nil), all...), *req.Worker)
	}
	if err := kcmigrate.CheckLimits(all); err != nil {
		return Result{}, err
	}
	if req.ValidatePipeline == nil || req.RequiredSettings == nil {
		return Result{}, conduiterr.New(conduiterr.CodeInternal, "migrate.Run needs a pipeline validator and the plugins' required settings")
	}
	if len(req.Inputs) == 0 {
		ce := conduiterr.New(kcmigrate.CodeInputUnrecognized, "no connector config to migrate")
		ce.Suggestion = "pass one or more connector configs: files, directories, or - for standard input"
		return Result{}, ce
	}

	rep := kcmigrate.NewReport(req.ConduitVersion)
	var workerDs []rules.Decision
	if req.Worker != nil {
		w, err := kcmigrate.ParseWorker(*req.Worker)
		if err != nil {
			return Result{}, err
		}
		ds, rc := engine.Worker(w)
		workerDs = ds
		if hasLiteralSecret(ds) {
			rc.Notes = append(rc.Notes, plaintextNote())
		}
		rep.Connectors = append(rep.Connectors, rc)
	}

	runs, err := migrateInputs(ctx, engine, req, workerDs)
	if err != nil {
		return Result{}, err
	}
	applyOffsetImports(runs, req.OffsetImports)
	applyVerifiedPublications(runs, req.VerifiedPublications)
	workerBlocks := recordWorkerDowngrades(rep, runs, req.Worker != nil)
	var classes []string
	for _, r := range runs {
		classes = append(classes, r.rc.Class)
	}
	rep.Generator.Rules = engine.RulesUsed(classes, req.Worker != nil)

	first := len(rep.Connectors)
	for _, r := range runs {
		rep.Connectors = append(rep.Connectors, r.rc)
	}

	markSecrets(rep)
	if req.AcceptGaps {
		rep.AcceptedGaps = acceptedGaps(rep, req)
	}
	for i := range runs {
		rc := &rep.Connectors[first+i]
		if runs[i].plan != nil {
			state := runs[i].state
			if runs[i].plan.Stopped() {
				state = stateStopped // a key ran no tasks (enabled=false), accepted or not
			}
			rc.PipelineStatus = pipelineStatus(*rc, state, req, heldByWorker(workerBlocks, runs[i].plan))
		}
	}
	rep.Summarize()
	if err := rep.Validate(); err != nil {
		// A rule or the engine produced a report that breaks the contract:
		// a bug, never handed to the user as a result.
		return Result{}, conduiterr.Wrap(conduiterr.CodeInternal, "migrate produced an invalid report: "+err.Error(), err)
	}

	reportJSON, err := kcmigrate.MarshalReport(rep)
	if err != nil {
		return Result{}, conduiterr.Wrap(conduiterr.CodeInternal, "could not encode the report", err)
	}
	out := []File{
		{Path: ReportFile, Content: reportJSON},
		{Path: ReportMarkdownFile, Content: []byte(RenderMarkdown(rep))},
	}
	pipelines, err := renderPipelines(runs, rep.Connectors[first:], req, reportJSON)
	if err != nil {
		return Result{}, err
	}
	out = append(out, pipelines...)
	if out, err = appendSecretsTemplate(out, runs); err != nil {
		return Result{}, err
	}
	return Result{Report: rep, Files: out, OK: verdict(rep, req)}, nil
}

// applyOffsetImports adds the offset import outcomes to the connectors they
// are for, before --accept-gaps and the verdict are computed.
func applyVerifiedPublications(runs []connectorRun, verified map[string]bool) {
	for i := range runs {
		if !verified[runs[i].rc.Name] {
			continue
		}
		runs[i].rc.Notes = slices.DeleteFunc(runs[i].rc.Notes, func(n kcmigrate.Note) bool {
			return n.Rule == emit.DebeziumPostgresPublicationRule
		})
	}
}

func applyOffsetImports(runs []connectorRun, imports map[string]OffsetImport) {
	for i := range runs {
		oi, ok := imports[runs[i].rc.Name]
		if !ok {
			continue
		}
		runs[i].rc.Resume = oi.Resume
		runs[i].rc.Notes = append(runs[i].rc.Notes, oi.Notes...)
		if oi.Resume != nil {
			resolveResumeUnavailable(runs[i].rc.Entries)
			resolveResumeNote(runs[i].rc.Notes)
		}
	}
}

// resolveResumeUnavailable turns the blocking kc.resume_unavailable entries of
// a connector whose Debezium offset was read and passed the connector's own
// offset checks into approximated ones that say where the resume is. The
// entry blocked because "the offset import was not requested"; it was, and the
// offset is importable. When the offset is not importable (no Resume) the
// entry stays blocking, next to the blocking kc.offsets_not_migrated note.
func resolveResumeUnavailable(entries []kcmigrate.Entry) {
	for i := range entries {
		e := &entries[i]
		if e.Code != kcmigrate.CodeResumeUnavailable.Reason() || !e.Blocking {
			continue
		}
		e.Blocking = false
		e.Reason = "Starting without a snapshot resumes from Debezium's committed offset, which --import-offset read and the Postgres connector's offset checks accepted (see resume). The checks that need Postgres have not run, and this version does not write a pipeline that imports the offset."
		e.Fix = "Run the cutover once it is available; until then keep this connector on Kafka Connect."
	}
}

// resolveResumeNote is resolveResumeUnavailable for the Debezium Postgres
// class's note, and it keeps the note blocking: the offset was read and
// accepted, but the pipeline migrate writes does not import it, so it still
// starts at its own slot. Only the text changes, to say the offset was read. A
// caller that gets an offset import (the CLI, MCP, the cutover) must not find
// the gap closed by anything but a pipeline that imports the offset
// (invariant 3).
func resolveResumeNote(notes []kcmigrate.Note) {
	for i := range notes {
		n := &notes[i]
		if n.Code != kcmigrate.CodeResumeUnavailable.Reason() || n.Rule != DebeziumPostgresResumeRule {
			continue
		}
		n.Reason = "Debezium's committed offset was read by --import-offset and the Postgres connector's offset checks accepted it (see resume), but this version does not write a pipeline that imports it: a pipeline migrate writes starts at the consistent point of its own new replication slot, and the checks that need Postgres have not run. Changes committed between the last event Debezium delivered and that point are in neither topic if Debezium is stopped before the pipeline has started."
	}
}

// migrateInputs parses, classifies and plans every connector of the inputs,
// in input order. Names and pipeline files must be unique across the run.
func migrateInputs(ctx context.Context, engine *rules.Engine, req Request, workerDs []rules.Decision) ([]connectorRun, error) {
	ct, err := newChainTranslator(req.Translators)
	if err != nil {
		return nil, err
	}
	var runs []connectorRun
	names := map[string]string{} // connector name -> file it came from
	files := map[string]string{} // pipeline file -> connector name
	var all []kcmigrate.Connector
	for _, in := range req.Inputs {
		if err := ctx.Err(); err != nil {
			return nil, cerrors.Errorf("migration canceled: %w", err)
		}
		cs, err := kcmigrate.ParseConnectors(in, req.Format)
		if err != nil {
			return nil, err
		}
		all = append(all, cs...)
	}
	// Reserve every ${env:NAME} of the run before any variable is generated,
	// whatever the input order.
	envs := emit.NewEnvNames()
	var values []string
	for _, c := range all {
		for _, kv := range c.Config {
			values = append(values, kv.Value.Reveal()) // scanned for references only
		}
	}
	for _, d := range workerDs {
		values = append(values, d.KV.Value.Reveal())
	}
	envs.ReserveReferences(values)
	for _, c := range all {
		if err := checkName(c, names); err != nil {
			return nil, err
		}
		run, err := migrateConnector(engine.Classify(c), c.State, workerDs, envs, req.RequiredSettings, req.Declares, req.Binary, ct)
		if err == nil && run.plan != nil {
			run.rc.Notes = append(run.rc.Notes, engine.DefaultNotes(c, keysOf(workerDs))...)
		}
		if err != nil {
			return nil, conduiterr.Wrap(conduiterr.CodeInternal, "migrating "+c.Name+": "+err.Error(), err)
		}
		if run.plan != nil {
			if other, ok := files[run.plan.File]; ok {
				ce := conduiterr.New(CodeConnectorNameInvalid, fmt.Sprintf("connectors %q and %q would both be written to %s", other, c.Name, run.plan.File))
				ce.Suggestion = "rename one of the connectors; names that differ only in characters outside A-Z, a-z, 0-9, '.', '_' and '-' collide"
				return nil, ce
			}
			files[run.plan.File] = c.Name
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// connectorRun is one connector after classification and emission.
type connectorRun struct {
	rc    kcmigrate.ReportConnector
	plan  *emit.Plan // nil when no pipeline is written (unknown class)
	state string
	// workerEntries are the worker entries as applied to this pipeline,
	// index-aligned with the worker's decisions.
	workerEntries []kcmigrate.Entry
}

func migrateConnector(cl rules.Classified, state string, workerDs []rules.Decision, envs *emit.EnvNames, required emit.Required, declares emit.Declares, binary emit.Binary, ct chainTranslator) (connectorRun, error) {
	run := connectorRun{rc: cl.Connector, state: state}
	if cl.Rules == nil {
		return run, nil
	}
	if cl.Rules.NoPipeline() {
		run.rc.Notes = append(run.rc.Notes, classNotes(cl)...)
		if hasLiteralSecret(cl.Decisions) {
			n := plaintextNote()
			n.Reason = "The input holds at least one secret as a literal value. No pipeline is written for this connector, but the input file itself contains the secret."
			n.Fix = "Replace the literal in the Kafka Connect config with a config-provider reference."
			run.rc.Notes = append(run.rc.Notes, n)
		}
		return run, nil // a class that produces no pipeline: the entries say why
	}
	plan, err := emit.NewPlan(cl.Connector.Name, cl.Rules.Scope, cl.Rules.Emits, envs)
	if err != nil {
		return run, err
	}
	// The config goes in first: a class with one source per database picks its
	// plugin from connection.url, and its kinds (the JDBC sink's
	// table.name.format reads topics and connection.url) read the other keys,
	// so no key depends on the order the keys are applied in.
	kvs := make([]kcmigrate.KV, 0, len(cl.Decisions))
	for _, d := range cl.Decisions {
		kvs = append(kvs, d.KV)
	}
	plan.SetConfig(kvs)
	plan.SetDeclares(declares)
	plan.SetBinary(binary)
	applied, err := emit.ApplyAll(plan, cl.Decisions, workerDs)
	if err != nil {
		return run, err
	}
	run.workerEntries = applied
	finished, err := emit.Finish(plan, cl.Rules.Finish)
	if err != nil {
		return run, err
	}
	// After every other key and finisher: the chain reads the topic and the
	// plugins they settled.
	transforms, err := ct.apply(plan, cl.Decisions, workerDs)
	if err != nil {
		return run, err
	}
	run.rc.Transforms = transforms
	run.rc.Notes = append(run.rc.Notes, classNotes(cl)...)
	run.rc.Notes = append(run.rc.Notes, finished...)
	run.rc.Notes = append(run.rc.Notes, emit.RequireSettings(plan, required)...)
	run.plan = plan
	nameDebeziumRefusals(cl)
	run.rc.Entries = rules.Entries(cl.Decisions) // Apply refines entries in place
	emit.DropUnprotectedSASL(plan, run.rc.Entries, run.workerEntries)
	emit.RetargetConnectionVariables(plan, run.rc.Entries, run.workerEntries)
	run.rc.Pipeline = plan.File
	run.rc.Target = &kcmigrate.Target{Source: plan.Plugin(emit.SideSource), Destination: plan.Plugin(emit.SideDestination)}
	run.rc.Notes = append(run.rc.Notes, converterNotes(cl.Decisions, workerDs)...)
	run.rc.Notes = append(run.rc.Notes, nullDefaultNotes(cl, workerDs)...)
	run.rc.Notes = append(run.rc.Notes, esNotes(cl, workerDs)...)
	// From the input, not the plan: a literal in a key that ends up unused
	// (overridden, an unused fallback cluster) is still in the input file.
	// A worker literal the pipeline uses is noted here too.
	literal := hasLiteralSecret(cl.Decisions) || plan.SawLiteralSecret()
	for _, s := range plan.Secrets() {
		literal = literal || s.Literal
	}
	if literal {
		run.rc.Notes = append(run.rc.Notes, plaintextNote())
	}
	return run, nil
}

// nameDebeziumRefusals gives every blocking entry of a Debezium Postgres
// connector the code of the class's refusals, kc.debezium_mode_refused, unless
// it already needs a named acceptance (the transform chain codes). In this
// class every blocking entry is a setting the pipeline runs without: a key no
// rule knows (kc.key_unknown: post.processors, a setting a later Debezium adds),
// a table selection the pg-tables kind refuses, a key conflict, a custom
// connection factory. Dropping one under plain --accept-gaps would change the
// bytes, the topics or the rows (invariant 6), and the class promises byte
// identity, so each takes the named acceptance, whatever code the rule or the
// kind gave it. Notes (a setting the pipeline needs, a start position) are not
// entries and keep their own rules.
func nameDebeziumRefusals(cl rules.Classified) {
	if cl.Rules == nil || cl.Rules.Class != postgresDebeziumClass {
		return
	}
	// The OpenCDC pipeline of a connector with transforms is not Debezium mode:
	// its other blocking entries keep their codes (the SMT tests and the
	// output-shape note say what that pipeline is), but a key no rule knows is
	// dropped there too.
	transforms := rules.HasTransforms(kvsOf(cl.Decisions))
	for i := range cl.Decisions {
		e := &cl.Decisions[i].Entry
		if !e.Blocking || slices.Contains(NamedAcceptanceCodes, e.Code) {
			continue
		}
		if transforms && e.Code != kcmigrate.CodeKeyUnknown.Reason() {
			continue
		}
		// Held by TestDebeziumPostgres_UnknownKeysNeedNamedAcceptance and
		// TestDebeziumPostgres_RefusalsNeedNamedAcceptance.
		e.Code = kcmigrate.CodeDebeziumModeRefused.Reason()
	}
}

// classNotes are the notes every connector of the class carries.
func classNotes(cl rules.Classified) []kcmigrate.Note {
	var out []kcmigrate.Note
	for _, n := range cl.Rules.Notes {
		out = append(out, kcmigrate.Note{
			Code: n.Code, Reason: n.Reason, Fix: n.Fix, Blocking: n.Blocking,
			Rule: strings.TrimSuffix(cl.Rules.Name(), ".yaml") + "/notes/" + n.Code,
		})
	}
	return out
}

func hasLiteralSecret(ds []rules.Decision) bool {
	for _, d := range ds {
		if emit.IsLiteralSecret(d) {
			return true
		}
	}
	return false
}

func plaintextNote() kcmigrate.Note {
	return kcmigrate.Note{
		Code: kcmigrate.CodeSecretPlaintext.Reason(), Rule: "secrets",
		Reason: "The input holds at least one secret as a literal value. Where migrate used the setting it wrote a variable reference instead (a dropped setting has no variable), but the input file itself contains the secret.",
		Fix:    "Fill the variables in secrets.env.template from your secret store, and replace the literal in the Kafka Connect config with a config-provider reference.",
	}
}

// stateStopped is Kafka Connect's state of a stopped connector.
const stateStopped = "STOPPED"

// heldByWorker reports whether a worker setting stops this pipeline: one
// that blocks every pipeline, or one blocked on this sink only.
func heldByWorker(all bool, p *emit.Plan) bool { return all || p.HasSinkBlocked() }

// pipelineStatus is stopped when the connector, or the worker every
// pipeline inherits from, has a blocking entry or note that was not
// accepted, or when Kafka Connect had the connector paused or stopped.
func pipelineStatus(rc kcmigrate.ReportConnector, state string, req Request, workerBlocks bool) kcmigrate.PipelineStatus {
	if state == "PAUSED" || state == stateStopped {
		return kcmigrate.PipelineStopped
	}
	if req.AcceptGaps {
		if namedAcceptanceUnmet(rc, req) {
			return kcmigrate.PipelineStopped
		}
		return kcmigrate.PipelineRunning
	}
	if workerBlocks {
		return kcmigrate.PipelineStopped
	}
	for _, e := range rc.Entries {
		if e.Blocking {
			return kcmigrate.PipelineStopped
		}
	}
	for _, n := range rc.Notes {
		if n.Blocking {
			return kcmigrate.PipelineStopped
		}
	}
	return kcmigrate.PipelineRunning
}

// renderPipelines writes one pipeline file per planned connector. The
// description carries the report hash, so a pipeline can be traced back to
// the exact report it was generated with.
func renderPipelines(runs []connectorRun, rcs []kcmigrate.ReportConnector, req Request, reportJSON []byte) ([]File, error) {
	sum := sha256.Sum256(reportJSON)
	var out []File
	for i, r := range runs {
		if r.plan == nil {
			continue
		}
		rc := rcs[i]
		desc := fmt.Sprintf("Migrated from Kafka Connect connector %q (%s) by conduit %s; report sha256:%x", rc.Name, rc.Class, req.ConduitVersion, sum)
		b, err := r.plan.YAML(string(rc.PipelineStatus), desc)
		if err != nil {
			return nil, conduiterr.Wrap(conduiterr.CodeInternal, "could not encode a pipeline", err)
		}
		if err := req.ValidatePipeline(r.plan.File, b); err != nil {
			return nil, conduiterr.Wrap(conduiterr.CodeInternal, "migrate generated a pipeline that does not validate ("+r.plan.File+"): "+err.Error(), err)
		}
		out = append(out, File{Path: r.plan.File, Content: b})
	}
	return out, nil
}

// secretsTemplate lists every variable the pipelines reference, once, with
// the keys it stands for. It never contains a value.
//
// The file is meant to be filled in and loaded as an env file or sourced by a
// shell, so every line is a comment, blank, or NAME=. The comments carry text
// from the input (the connector name, a key, a config-provider reference, a
// connection string's literal parts), and commentText escapes everything in
// it that could end the line. A variable name that is not a shell name is a
// bug: the file is not written.
func secretsTemplate(runs []connectorRun) ([]byte, error) {
	var order []string
	refs := map[string][]emit.Secret{}
	for _, r := range runs {
		if r.plan == nil {
			continue
		}
		for _, s := range r.plan.Secrets() {
			if _, ok := refs[s.Env]; !ok {
				order = append(order, s.Env)
			}
			refs[s.Env] = append(refs[s.Env], s)
		}
	}
	if len(order) == 0 {
		return nil, nil
	}
	var b strings.Builder
	b.WriteString("# Environment variables the migrated pipelines reference. migrate never writes their values.\n")
	// Conduit expands ${NAME} in a pipeline file only for the names on its
	// allow list (env.allow); a pipeline that names another one does not start.
	b.WriteString("# Conduit expands a variable in a pipeline file only if it is on its allow list, so start it with\n")
	b.WriteString("# --env.allow " + strings.Join(order, ",") + "\n")
	for _, env := range order {
		if !shellName.MatchString(env) {
			return nil, conduiterr.New(conduiterr.CodeInternal, fmt.Sprintf("migrate produced the variable name %q, which is not a shell variable name", env))
		}
		b.WriteString("\n")
		for _, s := range refs[env] {
			line := fmt.Sprintf("%s: %s (%s)", s.Connector, s.Key, s.Origin)
			if s.Reference != "" {
				line += ", from " + s.Reference
			}
			b.WriteString("# " + commentText(line) + "\n")
		}
		fmt.Fprintf(&b, "%s=\n", env)
	}
	return []byte(b.String()), nil
}

// appendSecretsTemplate appends secrets.env.template to out when a pipeline
// references a variable.
func appendSecretsTemplate(out []File, runs []connectorRun) ([]File, error) {
	tmpl, err := secretsTemplate(runs)
	if err != nil || tmpl == nil {
		return out, err
	}
	return append(out, File{Path: SecretsTemplateFile, Content: tmpl}), nil
}

// shellName is a POSIX shell variable name, which every env-file reader
// accepts.
var shellName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// commentText makes s safe as the rest of one comment line: every rune that
// ends a line for some reader (emit.IsLineBreak), tab, and every byte that is
// not UTF-8 is written as its Go escape (\n, \u2028, \xff), so the comment
// cannot start a line the env file sets or a shell runs.
func commentText(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], "\uFFFD"):
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\t' || emit.IsLineBreak(r):
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// unsafeInComment reports a rune that can end a comment line in some
// env-file parser, or that commentText would escape: every control character
// (tab, CR, LF, VT, FF, NEL, ...) and the Unicode line and paragraph
// separators.
func unsafeInComment(r rune) bool {
	return r == '\t' || emit.IsLineBreak(r)
}

func checkName(c kcmigrate.Connector, seen map[string]string) error {
	if c.Name == "" {
		ce := conduiterr.New(CodeConnectorNameInvalid, c.File+": a connector has no name")
		ce.ConfigPath = c.File
		ce.Suggestion = `set "name" in the connector config`
		return ce
	}
	// The name is the pipeline id and is written into comments of generated
	// files; a control character in it cannot be represented faithfully.
	if strings.IndexFunc(c.Name, unsafeInComment) >= 0 {
		ce := conduiterr.New(CodeConnectorNameInvalid, fmt.Sprintf("%s: connector name %s holds a control or line-break character", c.File, strconv.QuoteToGraphic(c.Name)))
		ce.ConfigPath = c.File
		ce.Suggestion = `rename the connector in "name" to plain text without control or line-break characters`
		return ce
	}
	if first, ok := seen[c.Name]; ok {
		ce := conduiterr.New(CodeConnectorNameInvalid, fmt.Sprintf("connector %q appears in %s and in %s", c.Name, first, c.File))
		ce.ConfigPath = c.File
		ce.Suggestion = "migrate each connector once; remove the duplicate input"
		return ce
	}
	seen[c.Name] = c.File
	return nil
}

// DebeziumPostgresTablesRule is the Rule of the class's absent-table-list default note.
const DebeziumPostgresTablesRule = "debezium-postgres/defaults/table.include.list"

// DebeziumPostgresResumeRule is the Rule of the Debezium Postgres class's
// kc.resume_unavailable note, which the debezium-postgres finisher writes.
const DebeziumPostgresResumeRule = emit.DebeziumPostgresResumeRule

// NamedAcceptanceRules are the connector-level notes (by the Rule they carry)
// that --accept-gaps does not accept on its own: the Debezium MySQL note says
// records are silently coerced (NULL to a zero value, DECIMAL to a float),
// which a blanket flag would wave through together with harmless gaps. Such a
// note is accepted by naming its code (--accept-gap-code). Other notes of the
// same code, such as the Debezium Postgres output shape one of a connector with
// transforms, stay under --accept-gaps alone; widening this list is a behavior
// change per family. It is a Go
// table, not rule data, so the report's JSON shape is unchanged.
//
// "dbzoffset" is the note for a Debezium offset the import cannot take
// (kc.offsets_not_migrated, with the connector's postgres.import.* code as the
// cause). Accepting it re-snapshots the pipeline, so it takes the loud per-code
// opt-in: --accept-gaps --accept-gap-code kc.offsets_not_migrated.
//
// The JDBC sink entries each say a stored row silently differs from what
// Kafka Connect left, or that a delete or key change does not do what it did
// (invariant 6). The rule is the finisher's, see emit.FinishJDBCSink.
//
// The Elasticsearch sink entries: a merge where Kafka Connect replaced the
// document, and document ids that differ (invariant 6). See esNotes.
var NamedAcceptanceRules = []string{
	"debezium-mysql/notes/kc.output_shape_differs",
	// The Debezium Postgres pipeline starts at its own slot: stop Debezium
	// before it has started and the changes between are in neither topic. A
	// blanket flag must not run it (invariant 3); the overlap handoff is the
	// procedure, and --accept-gap-code kc.resume_unavailable says it is chosen.
	DebeziumPostgresResumeRule,
	// An absent plugin.name is decoderbufs, which the mode is not verified
	// against; dropping the note would run it on pgoutput.
	"debezium-postgres/defaults/plugin.name",
	// An absent table.include.list reads every table of every schema, which
	// the source cannot say; dropping the note leaves tables an unfilled variable.
	DebeziumPostgresTablesRule,
	kcmigrate.RuleOffsetImport,
	emit.FinishJDBCSink + "/delete-not-enabled",
	emit.FinishJDBCSink + "/delete-enabled",
	emit.FinishJDBCSink + "/pk-mode-none",
	emit.FinishJDBCSink + "/upsert-key-change",
	esRuleWriteMethod,
	esRuleKeyID,
}

// NamedAcceptanceCodes are the codes of blocking entries, and of blocking
// notes, that --accept-gaps alone does not accept. They are the SMT chain
// refusals: accepting one lets the pipeline run without the chain Kafka
// Connect applied (a dropped Filter delivers records Kafka Connect dropped, a
// dropped ReplaceField delivers a column it removed, a dropped RegexRouter
// writes another topic), so a blanket flag must not wave it through together
// with harmless gaps. Such an entry is accepted by naming its code
// (--accept-gap-code). Every code in smt.RefusalCodes is here unless it only
// ever appears in a chain whose transforms entry carries one of these
// (TestNamedAcceptance_EverySMTRefusalCodeIsListed). Like NamedAcceptanceRules
// it is a Go table, not rule data, so the report's JSON shape is unchanged.
var NamedAcceptanceCodes = []string{
	kcmigrate.CodeSMTUnsupported.Reason(),
	kcmigrate.CodeSMTClassUnverified.Reason(),
	kcmigrate.CodeSMTConverterDefault.Reason(),
	kcmigrate.CodeSMTDebeziumOutput.Reason(),
	// A Debezium Postgres setting the Debezium mode cannot reproduce: dropping it
	// publishes an excluded or masked column, or writes other bytes, operations
	// or topics than the connector did (invariant 6).
	kcmigrate.CodeDebeziumModeRefused.Reason(),
	// The publication Debezium streams may restrict columns or rows, which the
	// pipeline's own publication would not; only the cutover can read it.
	kcmigrate.CodePublicationUnverified.Reason(),
}

// NeedsNamedAcceptance reports whether --accept-gaps alone does not accept n.
func NeedsNamedAcceptance(n kcmigrate.Note) bool {
	return n.Blocking && (slices.Contains(NamedAcceptanceRules, n.Rule) || slices.Contains(NamedAcceptanceCodes, n.Code))
}

// NeedsNamedAcceptanceEntry reports whether --accept-gaps alone does not
// accept e. It is the entry counterpart of NeedsNamedAcceptance.
func NeedsNamedAcceptanceEntry(e kcmigrate.Entry) bool {
	return e.Blocking && slices.Contains(NamedAcceptanceCodes, e.Code)
}

// IsCutoverRefusal reports whether n is a blocking refusal of the Debezium
// cutover preflight. Nothing accepts it: it names a setting under which the
// cutover, or going back, can skip changes (invariant 3), not a gap in the
// translation, so neither --accept-gaps nor --accept-gap-code applies.
func IsCutoverRefusal(n kcmigrate.Note) bool {
	return n.Blocking && n.Rule == kcmigrate.RulePreflight
}

// unacceptedNotes returns the blocking notes of rc that need a named
// acceptance the request does not give.
func unacceptedNotes(rc kcmigrate.ReportConnector, req Request) []kcmigrate.Note {
	var out []kcmigrate.Note
	for _, n := range rc.Notes {
		if noteNeedsMoreAcceptance(n, req) {
			out = append(out, n)
		}
	}
	return out
}

// unacceptedEntries returns the blocking entries of rc that need a named
// acceptance the request does not give. acceptedGaps, verdict and
// pipelineStatus all ask it, so no path can treat an unaccepted code as
// accepted.
func unacceptedEntries(rc kcmigrate.ReportConnector, req Request) []kcmigrate.Entry {
	var out []kcmigrate.Entry
	for _, e := range rc.Entries {
		if entryNeedsMoreAcceptance(e, req) {
			out = append(out, e)
		}
	}
	return out
}

// entryNeedsMoreAcceptance reports whether e needs a named acceptance the
// request does not give.
func entryNeedsMoreAcceptance(e kcmigrate.Entry, req Request) bool {
	if req.AcceptNamedOnly {
		return e.Blocking && (!NeedsNamedAcceptanceEntry(e) || !slices.Contains(req.AcceptCodes, e.Code))
	}
	return NeedsNamedAcceptanceEntry(e) && !slices.Contains(req.AcceptCodes, e.Code)
}

// noteNeedsMoreAcceptance is entryNeedsMoreAcceptance for a note.
func noteNeedsMoreAcceptance(n kcmigrate.Note, req Request) bool {
	// Nothing accepts a cutover refusal, by name or otherwise.
	if IsCutoverRefusal(n) {
		return true
	}
	if req.AcceptNamedOnly {
		return n.Blocking && (!NeedsNamedAcceptance(n) || !slices.Contains(req.AcceptCodes, n.Code))
	}
	return NeedsNamedAcceptance(n) && !slices.Contains(req.AcceptCodes, n.Code)
}

// namedAcceptanceUnmet reports whether rc holds a blocking entry or note that
// needs a named acceptance the request does not give. Plain AcceptGaps never
// satisfies it.
func namedAcceptanceUnmet(rc kcmigrate.ReportConnector, req Request) bool {
	return len(unacceptedNotes(rc, req)) > 0 || len(unacceptedEntries(rc, req)) > 0
}

func acceptedGaps(rep *kcmigrate.Report, req Request) []kcmigrate.AcceptedGap {
	gaps := []kcmigrate.AcceptedGap{}
	for _, c := range rep.Connectors {
		for _, e := range c.Entries {
			if e.Blocking && !entryNeedsMoreAcceptance(e, req) {
				origin := e.Origin
				gaps = append(gaps, kcmigrate.AcceptedGap{Connector: c.Name, Code: e.Code, Key: e.Key, Origin: &origin})
			}
		}
		unaccepted := unacceptedNotes(c, req)
		for _, n := range c.Notes {
			if !n.Blocking {
				continue
			}
			// In AcceptNamedOnly mode a note is accepted exactly when it needs
			// no more acceptance; the rule match below would drop an accepted
			// note that shares an empty rule with an unaccepted one.
			if req.AcceptNamedOnly {
				if !noteNeedsMoreAcceptance(n, req) {
					gaps = append(gaps, kcmigrate.AcceptedGap{Connector: c.Name, Code: n.Code})
				}
				continue
			}
			// Known gap (#3700): notes that share a Rule, an empty one above all,
			// are dropped together when one of them is unaccepted, so a failing
			// run can list fewer accepted gaps than it accepted.
			if !slices.ContainsFunc(unaccepted, func(u kcmigrate.Note) bool { return u.Rule == n.Rule }) {
				gaps = append(gaps, kcmigrate.AcceptedGap{Connector: c.Name, Code: n.Code})
			}
		}
	}
	return gaps
}

func verdict(rep *kcmigrate.Report, req Request) bool {
	if rep.Summary.Blocking > 0 && !req.AcceptGaps {
		return false
	}
	for _, c := range rep.Connectors {
		if namedAcceptanceUnmet(c, req) {
			return false
		}
	}
	if req.Strict && (rep.Summary.Approximated > 0 || len(rep.AcceptedGaps) > 0) {
		return false
	}
	return true
}

// recordWorkerDowngrades puts a worker setting that turned blocking while it
// was applied to a pipeline (a JAAS config that cannot be split, for one) on
// the worker's own entry, and reports whether any worker entry blocks. The
// worker is the report's first element when there is one.
func recordWorkerDowngrades(rep *kcmigrate.Report, runs []connectorRun, hasWorker bool) bool {
	if !hasWorker {
		return false
	}
	worker := rep.Connectors[0].Entries
	blocks := false
	for _, e := range worker {
		blocks = blocks || e.Blocking
	}
	for _, r := range runs {
		for i, refined := range r.workerEntries {
			if !refined.Blocking || worker[i].Blocking {
				continue
			}
			scoped := r.plan.SinkBlocked(worker[i].Key)
			refined.Target = nil
			worker[i] = refined
			// A key blocked for sinks only stops the pipelines it was
			// blocked on (pipelineStatus), not every pipeline of the run.
			blocks = blocks || !scoped
		}
	}
	return blocks
}

// Converter keys, read by converterNotes.
const keyConverter, valueConverter = "key.converter", "value.converter"

// converterNotes returns a blocking kc.converter_unknown note for each of
// key.converter and value.converter that neither the connector nor the
// worker file sets. Kafka Connect would use the worker's default, which
// migrate cannot see, so the wire format is unknown: not assumed.
func converterNotes(connector, worker []rules.Decision) []kcmigrate.Note {
	set := map[string]bool{}
	for _, d := range connector {
		set[d.KV.Key] = true
	}
	for _, d := range worker {
		set[d.KV.Key] = true
	}
	var notes []kcmigrate.Note
	for _, key := range []string{keyConverter, valueConverter} {
		if set[key] {
			continue
		}
		notes = append(notes, kcmigrate.Note{
			Code: kcmigrate.CodeConverterUnknown.Reason(), Blocking: true, Rule: "shared/converters/" + key,
			Reason: "Neither the connector nor a worker file sets " + key + ", so the format Kafka Connect used is unknown.",
			Fix:    "Pass the worker properties with --worker, or set " + key + " on the connector, then re-run.",
		})
	}
	return notes
}

// markSecrets applies the base design's secret list (Secrets, rule 1) to
// every entry, also under an unknown class or for an unsupported key, so the
// report tells a reader which inputs held secrets. An entry's value is never
// in the report either way; secret says the input itself must be handled as
// one.
func markSecrets(rep *kcmigrate.Report) {
	for i := range rep.Connectors {
		for j := range rep.Connectors[i].Entries {
			e := &rep.Connectors[i].Entries[j]
			if kcmigrate.IsSecretKey(e.Key) {
				e.Secret = true
			}
		}
	}
}

func keysOf(ds []rules.Decision) map[string]bool {
	out := map[string]bool{}
	for _, d := range ds {
		out[d.KV.Key] = true
	}
	return out
}

// chainTranslator runs the SMT chain translator for one connector.
type chainTranslator struct {
	data *smt.Data
	reg  *smt.Registry
}

// newChainTranslator uses reg, or the shipped translators when it is nil.
func newChainTranslator(reg *smt.Registry) (chainTranslator, error) {
	data, err := smt.BuiltinData()
	if err != nil {
		return chainTranslator{}, conduiterr.Wrap(conduiterr.CodeInternal, "the SMT translator data is invalid: "+err.Error(), err)
	}
	if reg == nil {
		reg = smt.Builtin()
	}
	return chainTranslator{data: data, reg: reg}, nil
}

// apply decides the connector's transforms and predicates keys, appends the
// processors of a translated chain to the connector Kafka Connect runs the
// transforms on (a source connector's source, a sink's destination), and
// writes the topic the chain ends with. It returns the report's transform
// index.
func (ct chainTranslator) apply(plan *emit.Plan, ds, worker []rules.Decision) ([]kcmigrate.Transform, error) {
	side := emit.SideSource
	if plan.Scope() == rules.ScopeSink {
		side = emit.SideDestination
	}
	path, offset, err := plan.Processors(side)
	if err != nil {
		return nil, err
	}
	env := ct.env(plan, path, offset, ds, worker)
	topicSide, topicSetting := ct.topicSetting(plan)
	out, err := smt.Apply(ct.data, ct.reg, env, ds)
	if err != nil {
		return nil, err
	}
	for _, p := range out.Processors {
		got, err := plan.AppendProcessor(side, emit.ProcessorDef{ID: p.ID, Plugin: p.Plugin, Condition: p.Condition, Settings: p.Settings})
		if err != nil {
			return nil, err
		}
		if got != p.Path {
			return nil, cerrors.Errorf("processor %s was appended at %s, not at %s as its report entries say", p.ID, got, p.Path)
		}
	}
	if out.TopicChanged {
		if topicSetting == "" {
			return nil, cerrors.New("a translator changed the topic of a chain whose destination has no topic setting; it must refuse instead")
		}
		at, err := plan.SetTransformedTopic(topicSide, topicSetting, out.Topic)
		if err != nil {
			return nil, err
		}
		markReplacedTopic(ds, at)
	}
	return out.Transforms, nil
}

// env describes the chain of plan's connector to the translators.
func (ct chainTranslator) env(plan *emit.Plan, path string, offset int, ds, worker []rules.Decision) smt.Env {
	env := smt.Env{
		Scope: plan.Scope(), Source: plan.Plugin(emit.SideSource), Destination: plan.Plugin(emit.SideDestination),
		ProcessorPath: path, ProcessorOffset: offset,
		// Default deny: a class below sets it once its reference behaviour is
		// verified. Only fixture translators in tests set it for every class.
		Supported: ct.reg.AssumeSupported,
	}
	// No released Postgres source writes Debezium-compatible output yet
	// (#3033), and topic.prefix, which needs it, is refused, so no
	// production run sets this; it follows the setting once the output mode
	// ships.
	if v, ok := plan.Setting(emit.SideSource, debeziumEnabledSetting); ok {
		env.DebeziumOutput = strings.EqualFold(strings.TrimSpace(v), "true")
	}
	source, sink := plan.Scope() == rules.ScopeSource, plan.Scope() == rules.ScopeSink
	keyConv, valueConv := effectiveConverter(ds, worker, "key"), effectiveConverter(ds, worker, "value")
	env.KeySchema, env.ValueSchema = keyConv.carriesSchema(), valueConv.carriesSchema()
	if topicSide, topicSetting := ct.topicSetting(plan); topicSetting != "" {
		// The setting is file text; a topic that is a variable is unknown
		// here, and topic-reading SMTs refuse an unknown topic.
		if written, ok := plan.Setting(topicSide, topicSetting); ok {
			env.Topic, _ = emit.LiteralText(written)
		}
	}
	switch {
	case source && env.Source == postgresPlugin && !plan.OpaqueSourceShape():
		// Kafka Connect runs a Debezium source's SMTs over the Debezium
		// Struct, and the native CDC source emits structured key and value.
		env.SchemaMode, env.KeyShape, env.ValueShape = true, smt.ShapeStructured, smt.ShapeStructured
		env.Supported = true
		env.ConverterDefault = converterDefault(ds, worker)
		// The topic is <topic.prefix>.<schema>.<table>. builtin:postgres gives
		// snapshot and CDC records of a configured table the same
		// opencdc.collection, the bare tables entry (table.include.list
		// translates to bare names with search_path set to their schema, which
		// the plan keeps), and names any other table <schema>.<table>; the
		// topic guard fails such a record when a transform reads the topic
		// (postgresTopic). Undefined when the schema or prefix is unknown.
		env.Topic, env.TopicUndefined, env.TopicGuard = postgresTopic(plan, ds)
		env.TopicGuardMessage = postgresTopicGuardMessage
	case sink && env.Source == kafkaPlugin:
		// A sink's SMTs run after its converter: they see bytes only with
		// ByteArrayConverter (a Struct, map or String with any other), and
		// the Kafka source emits raw bytes, so only then is the shape the
		// same. It names each record's topic in opencdc.collection.
		env.KeyShape, env.ValueShape = keyConv.sinkShape(), valueConv.sinkShape()
		env.Topic = collectionTopic
		env.Supported = true
		env.SourceMirror = sourceMirror(plan)
	case source && env.Source == kafkaPlugin:
		// A source's SMTs run before its converter, over what the connector
		// produced: MirrorMaker's records are the replicated bytes.
		env.KeyShape, env.ValueShape = smt.ShapeRaw, smt.ShapeRaw
		env.Supported = true
		// MirrorMaker: its SMTs see the remote topic name after the
		// replication policy, which a finisher writes; the topic is
		// undefined in this version, so topic-reading and -writing SMTs
		// refuse (design decision 20).
		env.Topic = ""
		env.TopicUndefined = "MirrorMaker's transforms see the remote topic name after the replication policy, not the name the Kafka source records, so the topic is not defined for a mirror (v0.23, design decision 20)."
		env.SourceMirror = sourceMirror(plan)
	}
	return env
}

// sourceMirror reports whether the Kafka source runs with emitMirrorMetadata.
func sourceMirror(plan *emit.Plan) bool {
	v, ok := plan.Setting(emit.SideSource, "emitMirrorMetadata")
	return ok && strings.EqualFold(strings.TrimSpace(v), "true")
}

// debeziumEnabledSetting is the Postgres source setting of the
// Debezium-compatible output mode.
const debeziumEnabledSetting = "debezium.enabled"

// converter is the Kafka Connect converter a side of a connector uses.
type converter struct {
	class string // empty when neither the connector nor the worker sets it
	// schemasEnable is JsonConverter's schemas.enable from the same layer as
	// the class: Kafka Connect configures the converter from the connector's
	// <side>.converter.* keys when the connector names it, else from the
	// worker's.
	schemasEnable string
}

// Converter classes the SMT pass knows the schema behaviour of.
const (
	byteArrayConverter = "org.apache.kafka.connect.converters.ByteArrayConverter"
	stringConverter    = "org.apache.kafka.connect.storage.StringConverter"
	jsonConverter      = "org.apache.kafka.connect.json.JsonConverter"
)

// effectiveConverter returns side's ("key" or "value") converter: the
// connector's, else the worker's.
func effectiveConverter(connector, worker []rules.Decision, side string) converter {
	for _, layer := range [][]rules.Decision{connector, worker} {
		if c, ok := lastValue(layer, side+".converter"); ok {
			enable, _ := lastValue(layer, side+".converter.schemas.enable")
			return converter{class: c, schemasEnable: enable}
		}
	}
	return converter{}
}

func lastValue(ds []rules.Decision, key string) (string, bool) {
	val, ok := "", false
	for _, d := range ds {
		if d.KV.Key == key {
			val, ok = strings.TrimFunc(d.KV.Value.Reveal(), func(r rune) bool { return r <= ' ' }), true // compared only
		}
	}
	return val, ok
}

// carriesSchema is true for a converter that writes a schema (Avro,
// Protobuf, JSON Schema, JsonConverter with schemas.enable, its default)
// and for an unknown one, so decision 8 fails closed.
func (c converter) carriesSchema() bool {
	switch c.class {
	case byteArrayConverter, stringConverter:
		return false
	case jsonConverter:
		return !strings.EqualFold(c.schemasEnable, "false")
	}
	return true
}

// sinkShape is what a sink's SMTs see after the converter, as far as the
// SMT pass can match it in Conduit: raw bytes with ByteArrayConverter, else
// unknown.
func (c converter) sinkShape() smt.Shape {
	if c.class == byteArrayConverter {
		return smt.ShapeRaw
	}
	return smt.ShapeUnknown
}

// Plugins the SMT pass knows the record shape of.
const (
	kafkaPlugin    = "builtin:kafka"
	postgresPlugin = "builtin:postgres"
)

// keyTransforms is Kafka Connect's transform list key.
const keyTransforms = "transforms"

// collectionTopic is the topic of a record read by the Kafka source.
const collectionTopic = `{{ index .Metadata "opencdc.collection" }}`

// topicSetting names the destination setting a chain's topic is written
// to, from the smt data's capabilities: the Kafka destination's topic on a
// source chain, the destination's naming setting on a sink chain.
func (ct chainTranslator) topicSetting(plan *emit.Plan) (string, string) {
	return emit.SideDestination, ct.data.Capability(plan.Plugin(emit.SideDestination), emit.SideDestination).TopicSetting
}

// markReplacedTopic tells, on the entry that wrote the topic setting, that
// the transform chain replaced it, as Kafka Connect applies the transforms
// after the connector's own topic naming.
func markReplacedTopic(ds []rules.Decision, path string) {
	for i := range ds {
		e := &ds[i].Entry
		if e.Target != nil && e.Target.ConfigPath == path && e.Key != keyTransforms && !strings.HasPrefix(e.Key, keyTransforms+".") {
			e.Target = nil
			e.Reason = strings.TrimSpace(e.Reason + " Replaced by the topic the transform chain ends with, which Kafka Connect applies after it.")
		}
	}
}
