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

package kcrest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/goccy/go-json"
)

const (
	keyTasksMax = "tasks.max"
	// maxNameLength bounds a connector name: the pipeline ID derived from it
	// is a key and a metric-adjacent identifier.
	maxNameLength  = 100
	pipelinePrefix = "kc-"
)

// translation is a connector config translated into a pipeline, ready to be
// applied. Nothing in it has touched the engine.
type translation struct {
	pipeline config.Pipeline
	// role is TypeSource or TypeSink.
	role     string
	topics   []string
	report   json.RawMessage
	warnings []string
	// accepted are the codes of the gaps the request accepted by name, sorted,
	// from the run's own acceptedGaps. Empty when nothing was accepted.
	accepted []string
	// acceptedSet identifies the findings that were accepted; nil when nothing
	// was.
	acceptedSet *AcceptedGapSet
}

// priorAcceptance is the acceptance stored with a connector, carried over to a
// request that names no codes (the same config sent again, a reconcile).
type priorAcceptance struct {
	codes []string
	set   *AcceptedGapSet
}

// gapFingerprint identifies a finding: its code, the config path it is about
// (empty for a note) and its reason, which names what differs. A reworded
// reason is a new finding and needs acceptance again, which fails closed.
func gapFingerprint(g migrate.Gap) string {
	sum := sha256.Sum256([]byte(g.Code + "\x00" + g.Key + "\x00" + g.Reason))
	return hex.EncodeToString(sum[:12])
}

// fingerprints returns the sorted distinct fingerprints of gaps.
func fingerprints(gaps []migrate.Gap) []string {
	var out []string
	for _, g := range gaps {
		if f := gapFingerprint(g); !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return out
}

// refusal is a request that is answered with an error and changed nothing.
type refusal struct {
	status int
	err    error
	// report is the list of blocking findings of a blocked translation.
	report json.RawMessage
	// acceptHeader is the header that accepts every acceptable finding of a
	// kc.rest.gap_acceptance_required answer; never lists the codes of the
	// findings no header accepts.
	acceptHeader string
	never        []string
}

func refuse(status int, code conduiterr.Code, msg, path, suggestion string) *refusal {
	return &refusal{status: status, err: codedError(code, msg, path, suggestion)}
}

// writeRefusal answers a refusal, logging the cause of a server error.
func (s *Server) writeRefusal(ctx context.Context, w http.ResponseWriter, rf *refusal) {
	if rf.status >= http.StatusInternalServerError {
		s.logger.Error(ctx).Err(rf.err).AnErr("cause", rootCause(rf.err)).Msg("kafka connect REST: request failed")
	}
	rf.write(w)
}

func (rf *refusal) write(w http.ResponseWriter) {
	ce, ok := conduiterr.Get(rf.err)
	if !ok {
		writeConnectError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, rf.status, errorBody{
		ErrorCode: rf.status, Message: ce.Message, ConduitCode: ce.Code.Reason(),
		ConfigPath: ce.ConfigPath, Suggestion: ce.Suggestion, Report: rf.report,
		AcceptHeader: rf.acceptHeader, UnacceptableCodes: rf.never,
	})
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// pipelineID derives the deterministic pipeline ID of a connector name:
// kc-<name lowercased, runs of other characters as one dash>. The same name
// always gives the same ID, which makes a create idempotent across a crash.
// Two names can give one ID ("A_b" and "a-b"); a create that finds the ID
// taken by another connector is refused (see Server.guardPipelineOwner).
func pipelineID(name string) (string, *refusal) {
	switch {
	case strings.TrimSpace(name) == "":
		return "", refuse(http.StatusBadRequest, CodeNameInvalid, "the connector name is empty", "name",
			"send a non-empty connector name")
	case len(name) > maxNameLength:
		return "", refuse(http.StatusBadRequest, CodeNameInvalid,
			fmt.Sprintf("the connector name is %d characters long, more than the %d Conduit accepts", len(name), maxNameLength), "name",
			"use a shorter connector name")
	}
	slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if slug == "" {
		return "", refuse(http.StatusBadRequest, CodeNameInvalid,
			"the connector name has no letter or digit, so no pipeline name can be derived from it", "name",
			"use a name with at least one letter or digit")
	}
	return pipelinePrefix + slug, nil
}

// restExport is the REST create body in the form migrate reads as a JSON
// connector (--format json): name and config. (--format rest-export is the
// different shape of GET /connectors?expand=info.)
func restExport(name string, cfg map[string]string) ([]byte, error) {
	return json.Marshal(struct {
		Name   string            `json:"name"`
		Config map[string]string `json:"config"`
	}{name, cfg})
}

// translate checks a create or update request and translates its config into
// a pipeline with the rules `conduit migrate kafka-connect` uses. It touches
// nothing: a refusal leaves the engine and the store as they were.
//
// Order, as on the captured worker: the class is checked before anything
// else a client could trip over (a bad class with an existing name is an
// error about the class, not a conflict), and the caller checks for an
// existing connector after this function has accepted the class.
func (s *Server) translate(ctx context.Context, name string, cfg map[string]string, kept map[string]bool, accept []string, prior *priorAcceptance) (*translation, *refusal) {
	id, rf := pipelineID(name)
	if rf != nil {
		return nil, rf
	}
	class := cfg[keyConnectorClass]
	if strings.TrimSpace(class) == "" {
		return nil, refuse(http.StatusBadRequest, CodeConnectorClassMissing,
			fmt.Sprintf("Connector config {name=%s} contains no connector type", name), keyConnectorClass,
			"set connector.class to one of: "+s.classList())
	}
	if f := s.engine.Classify(kcmigrate.Connector{Class: class}).Rules; f == nil || f.NoPipeline() {
		// Connect's wording, so a script that matches on it still works. The
		// status is 400 where Connect answers 500: a 500 tells a client to
		// retry, and this will never succeed. A deliberate divergence.
		return nil, refuse(http.StatusBadRequest, kcmigrate.CodeConnectorClassUnsupported,
			"Failed to find any class that implements Connector and which name matches "+class+
				", available connectors are: "+s.classList(),
			keyConnectorClass, "use one of the listed classes, or run the connector on Kafka Connect")
	}
	body, err := restExport(name, cfg)
	if err != nil {
		return nil, internalRefusal(err)
	}
	in := kcmigrate.Input{Name: name, Content: body}
	if rf := s.refuseLiteralSecrets(in, kept); rf != nil {
		return nil, rf
	}

	req := migrate.Request{
		Inputs:           []kcmigrate.Input{in},
		Format:           kcmigrate.FormatJSON,
		ConduitVersion:   s.cfg.Version,
		ValidatePipeline: s.validatePipeline,
		RequiredSettings: migrate.BuiltinRequired,
		// The CLI's decision: the same Run applies --accept-gaps and
		// --accept-gap-code. With no code in accept every blocking finding
		// blocks, which is what a create did before the header existed.
		AcceptGaps: true, AcceptCodes: accept,
	}
	// Invariants 3 and 6: a create is never accepted past a gap by a blanket
	// flag. Only the codes the request named accept the findings that need a
	// named acceptance; a blocking finding no code accepts (a dropped
	// data-protection setting, a missing required setting) keeps the create
	// refused whatever the header says.
	// guard: kc-rest-no-blanket-accept tests=TestCreate_GapAcceptanceByClass|TestCreate_NamingOneCodeDoesNotAcceptAnother
	req.AcceptNamedOnly = true
	res, err := migrate.Run(ctx, s.engine, req)
	if err != nil {
		return nil, runRefusal(err)
	}
	reportJSON := fileContent(res, migrate.ReportFile)
	if !res.OK {
		left := unacceptedFor(res.Report, name, accept)
		if len(left) == 0 {
			// Run said no and found nothing to blame: a bug, never an accept.
			return nil, internalRefusal(cerrors.New("the translation is blocked and no blocking finding is left"))
		}
		return nil, gapRefusal(name, left, accept)
	}
	p, err := s.pipelineFromResult(ctx, res)
	if err != nil {
		return nil, internalRefusal(err)
	}
	p.ID = id
	p.Name = id
	// The same enrich then validate every other source of a pipeline config
	// runs (provisioning.Service.provisionPipeline, the pipeline API,
	// `conduit pipelines deploy`). Without it the DLQ window is unset, the
	// connector and processor IDs are not prefixed with the pipeline ID, and
	// the import panics. After the ID is set, because Enrich prefixes with it.
	p = config.Enrich(p)
	if err := config.Validate(p); err != nil {
		return nil, internalRefusal(cerrors.Errorf("the generated pipeline is not valid: %w", err))
	}

	tr := &translation{pipeline: p, report: reportJSON, topics: topicsOf(p), accepted: acceptedCodes(res.Report)}
	if len(tr.accepted) > 0 {
		// Every blocking finding was accepted by name. Identify them, so the
		// carry-over of a later request accepts only these.
		all := unacceptedFor(res.Report, name, nil)
		if rf := checkCarryOver(name, prior, all); rf != nil {
			return nil, rf
		}
		tr.acceptedSet = &AcceptedGapSet{Version: acceptedGapSetVersion, Findings: fingerprints(all)}
		tr.pipeline.Description += auditDescription(tr.accepted)
		tr.warnings = append(tr.warnings, `199 conduit "kc.gaps_accepted"`)
	}
	if len(res.Report.Connectors) > 0 {
		tr.role = TypeSource
		if string(res.Report.Connectors[0].Role) == "sink" {
			tr.role = TypeSink
		}
	}
	if n, err := strconv.Atoi(cfg[keyTasksMax]); err == nil && n > 1 {
		tr.warnings = append(tr.warnings, `199 conduit "kc.tasks_max_reduced"`)
	}
	if res.Report.Summary.Approximated > 0 {
		tr.warnings = append(tr.warnings, `199 conduit "kc.translation_approximated"`)
	}
	return tr, nil
}

// internalRefusal is an engine or translator failure. The message is fixed;
// the cause stays in the error chain and is logged by writeRefusal.
func internalRefusal(err error) *refusal {
	return &refusal{status: http.StatusInternalServerError, err: conduiterr.Wrap(conduiterr.CodeInternal, "internal error", err)}
}

func (s *Server) classList() string {
	var out []string
	for _, class := range s.engine.Classes() {
		if f := s.engine.Classify(kcmigrate.Connector{Class: class}).Rules; f != nil && !f.NoPipeline() {
			out = append(out, class)
		}
	}
	return strings.Join(out, ", ")
}

// refuseLiteralSecrets refuses a secret key whose value is not a
// config-provider reference. Kafka Connect would store it and return it in
// clear from GET .../config; Conduit does not write a secret value into a
// pipeline or its own database in clear. The key is named, the value never.
func (s *Server) refuseLiteralSecrets(in kcmigrate.Input, kept map[string]bool) *refusal {
	cs, err := kcmigrate.ParseConnectors(in, kcmigrate.FormatJSON)
	if err != nil {
		return &refusal{status: http.StatusBadRequest, err: err}
	}
	for _, c := range cs {
		for _, d := range s.engine.Classify(c).Decisions {
			if kept[d.KV.Key] {
				continue // a stored value the client asked to leave as it is
			}
			if emit.IsLiteralSecret(d) || s.isSecretValue(c.Class, d.KV.Key, d.KV.Value.Reveal()) {
				return refuse(http.StatusBadRequest, CodeLiteralSecret,
					"the config key "+d.KV.Key+" holds a secret as a plain value", "config."+d.KV.Key,
					"use a config-provider reference instead, for example ${file:/path/to/secrets.properties:"+d.KV.Key+"}")
			}
		}
	}
	return nil
}

// blockedMessage names the blocking findings in the message itself. Terraform
// and Kafka UI show only the message of an error, so a message that says
// "cannot be translated" and leaves the findings in report tells their user
// nothing. The first findings are listed, each as the config path and its
// reason, the way Kafka Connect's own 400 lists its validation errors; the
// whole list is in report.
func blockedMessage(name string, fs []blockingFinding) string {
	const (
		listed    = 3
		maxReason = 200
	)
	var sb strings.Builder
	sb.WriteString("the connector config of " + name + " cannot be translated exactly, so no pipeline was created. Blocking findings:")
	for i, f := range fs {
		if i == listed {
			fmt.Fprintf(&sb, " (and %d more, see report)", len(fs)-listed)
			break
		}
		reason := f.Reason
		if len(reason) > maxReason {
			reason = reason[:maxReason] + "..."
		}
		where := f.ConfigPath
		if where == "" {
			where = f.Code
		}
		fmt.Fprintf(&sb, "\n%s [%s]: %s", where, f.Code, reason)
	}
	return sb.String()
}

// blockingFinding is one entry of the report field of a refused translation.
// Acceptable says whether naming Code in the Conduit-Accept-Gap-Codes header
// accepts it, and AcceptHeader is then the exact header that would, for this
// finding alone.
type blockingFinding struct {
	Code         string `json:"code"`
	ConfigPath   string `json:"config_path,omitempty"`
	Reason       string `json:"reason"`
	Fix          string `json:"fix,omitempty"`
	Acceptable   bool   `json:"acceptable"`
	AcceptHeader string `json:"accept_header,omitempty"`
}

// runRefusal is the answer to an error of migrate.Run: a name or input the
// client got wrong is a 400, anything else an internal error.
func runRefusal(err error) *refusal {
	if ce, ok := conduiterr.Get(err); ok {
		switch ce.Code {
		case migrate.CodeConnectorNameInvalid:
			return refuse(http.StatusBadRequest, CodeNameInvalid, ce.Message, "name", ce.Suggestion)
		case kcmigrate.CodeInputUnreadable, kcmigrate.CodeInputUnrecognized, kcmigrate.CodeInputTooLarge:
			return &refusal{status: http.StatusBadRequest, err: err}
		}
	}
	return internalRefusal(err)
}

// checkCarryOver refuses a carried-over acceptance (prior is not nil: the
// request named no codes and the stored ones were applied) that does not cover
// every finding the translation holds now. Invariants 3 and 6: a rule upgrade
// can add a finding that shares an accepted code, and the caller never
// acknowledged it, so applying the stored codes would create a pipeline with a
// gap nobody accepted. A record with only codes (no set, or another version)
// proves nothing about which findings were seen, so it is re-accepted too.
func checkCarryOver(name string, prior *priorAcceptance, current []migrate.Gap) *refusal {
	if prior == nil {
		return nil
	}
	// guard: kc-rest-carry-over-old-format tests=TestCarryOver_OldStoredFormatNeedsReacceptance
	if prior.set == nil || prior.set.Version != acceptedGapSetVersion {
		return reacceptRefusal(name, current, prior.codes,
			"the acceptance stored with connector "+name+" holds only codes, written before the findings were recorded, so it cannot say which findings were accepted")
	}
	var fresh []migrate.Gap
	for _, g := range current {
		if !slices.Contains(prior.set.Findings, gapFingerprint(g)) {
			fresh = append(fresh, g)
		}
	}
	// guard: kc-rest-carry-over-new-finding tests=TestCarryOver_NewSameCodeFindingIsRefused
	if len(fresh) > 0 {
		return reacceptRefusal(name, fresh, prior.codes,
			fmt.Sprintf("the stored acceptance of connector %s does not cover %d finding(s) the translation holds now (a rule changed since the codes were named)", name, len(fresh)))
	}
	return nil
}

// reacceptRefusal is the 400 kc.rest.gap_reacceptance_required answer, with
// the findings that need acceptance and the header that accepts them with the
// codes already stored.
func reacceptRefusal(name string, gaps []migrate.Gap, stored []string, why string) *refusal {
	findings := make([]blockingFinding, 0, len(gaps))
	all := slices.Clone(stored)
	for _, g := range gaps {
		f := blockingFinding{Code: g.Code, Reason: g.Reason, Fix: g.Fix, Acceptable: g.Acceptable}
		if g.Key != "" {
			f.ConfigPath = "config." + g.Key
		}
		if g.Acceptable {
			f.AcceptHeader = acceptHeaderLine([]string{g.Code})
			if !slices.Contains(all, g.Code) {
				all = append(all, g.Code)
			}
		}
		findings = append(findings, f)
	}
	slices.Sort(all)
	report, _ := json.Marshal(findings)
	return &refusal{
		status: http.StatusBadRequest, report: report, acceptHeader: acceptHeaderLine(all),
		err: codedError(CodeGapReacceptanceRequired, why+": "+blockedMessage(name, findings), keyConnectorClass,
			"read each finding in report, then resend the request with the header "+acceptHeaderLine(all)+
				" to accept them; nothing was created or changed"),
	}
}

// unacceptedFor lists the blocking findings of connector name that a run with
// the request's codes did not accept, from migrate.UnacceptedGaps.
func unacceptedFor(rep *kcmigrate.Report, name string, accept []string) []migrate.Gap {
	var out []migrate.Gap
	for _, g := range migrate.UnacceptedGaps(rep, migrate.Request{AcceptGaps: true, AcceptNamedOnly: true, AcceptCodes: accept}) {
		if g.Connector == name {
			out = append(out, g)
		}
	}
	return out
}

func fileContent(res migrate.Result, path string) []byte {
	for _, f := range res.Files {
		if f.Path == path {
			return f.Content
		}
	}
	return nil
}

// pipelineFromResult parses the one pipeline file of a migration.
func (s *Server) pipelineFromResult(ctx context.Context, res migrate.Result) (config.Pipeline, error) {
	for _, f := range res.Files {
		if !strings.HasSuffix(f.Path, ".yaml") && !strings.HasSuffix(f.Path, ".yml") {
			continue
		}
		ps, err := s.parser.Parse(ctx, bytes.NewReader(f.Content))
		if err != nil {
			return config.Pipeline{}, cerrors.Errorf("parse the generated pipeline: %w", err)
		}
		if len(ps) != 1 {
			return config.Pipeline{}, cerrors.Errorf("the migration generated %d pipelines, want 1", len(ps))
		}
		return ps[0], nil
	}
	return config.Pipeline{}, cerrors.New("the migration generated no pipeline")
}

// validatePipeline is the check migrate.Run requires of every generated
// pipeline: it must parse and validate as a pipeline config, the same check
// the import applies. A failure is a translator bug.
func (s *Server) validatePipeline(_ string, content []byte) error {
	ps, err := s.parser.Parse(context.Background(), bytes.NewReader(content))
	if err != nil {
		return err
	}
	for _, p := range ps {
		if err := config.Validate(p); err != nil {
			return err
		}
	}
	return nil
}

// topicsOf lists the Kafka topics the translated pipeline reads or writes,
// from the topic and topics settings of its Kafka connectors.
func topicsOf(p config.Pipeline) []string {
	var out []string
	seen := map[string]bool{}
	for _, c := range p.Connectors {
		if !strings.Contains(c.Plugin, "kafka") {
			continue
		}
		for _, key := range []string{"topic", keyTopics} {
			for _, t := range strings.Split(c.Settings[key], ",") {
				if t = strings.TrimSpace(t); t != "" && !seen[t] {
					seen[t] = true
					out = append(out, t)
				}
			}
		}
	}
	return out
}
