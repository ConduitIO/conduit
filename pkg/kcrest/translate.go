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
	"fmt"
	"net/http"
	"regexp"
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
}

// refusal is a request that is answered with an error and changed nothing.
type refusal struct {
	status int
	err    error
	// report is the list of blocking findings of a blocked translation.
	report json.RawMessage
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
func (s *Server) translate(ctx context.Context, name string, cfg map[string]string, kept map[string]bool) (*translation, *refusal) {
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

	res, err := migrate.Run(ctx, s.engine, migrate.Request{
		Inputs:           []kcmigrate.Input{in},
		Format:           kcmigrate.FormatJSON,
		ConduitVersion:   s.cfg.Version,
		ValidatePipeline: s.validatePipeline,
		RequiredSettings: migrate.BuiltinRequired,
	})
	if err != nil {
		if ce, ok := conduiterr.Get(err); ok {
			switch ce.Code {
			case migrate.CodeConnectorNameInvalid:
				return nil, refuse(http.StatusBadRequest, CodeNameInvalid, ce.Message, "name", ce.Suggestion)
			case kcmigrate.CodeInputUnreadable, kcmigrate.CodeInputUnrecognized, kcmigrate.CodeInputTooLarge:
				return nil, &refusal{status: http.StatusBadRequest, err: err}
			}
		}
		return nil, internalRefusal(err)
	}
	reportJSON := fileContent(res, migrate.ReportFile)
	if !res.OK {
		findings := blockingFindings(res.Report, name)
		blocking, _ := json.Marshal(findings)
		return nil, &refusal{
			status: http.StatusBadRequest,
			err: codedError(CodeTranslationBlocked,
				blockedMessage(name, findings),
				keyConnectorClass, "fix each blocking finding in report, or migrate with `conduit migrate kafka-connect --accept-gaps` and provision the result"),
			report: blocking,
		}
	}
	p, err := s.pipelineFromResult(ctx, res)
	if err != nil {
		return nil, internalRefusal(err)
	}
	p.ID = id
	p.Name = id

	tr := &translation{pipeline: p, report: reportJSON, topics: topicsOf(p)}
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

// blockingFinding is one entry of the report field of a blocked translation.
type blockingFinding struct {
	Code       string `json:"code"`
	ConfigPath string `json:"config_path,omitempty"`
	Reason     string `json:"reason"`
	Fix        string `json:"fix,omitempty"`
}

func blockingFindings(rep *kcmigrate.Report, name string) []blockingFinding {
	out := []blockingFinding{}
	for _, c := range rep.Connectors {
		if c.Name != name {
			continue
		}
		for _, e := range c.Entries {
			if e.Blocking {
				out = append(out, blockingFinding{Code: e.Code, ConfigPath: "config." + e.Key, Reason: e.Reason, Fix: e.Fix})
			}
		}
		for _, n := range c.Notes {
			if n.Blocking {
				out = append(out, blockingFinding{Code: n.Code, Reason: n.Reason, Fix: n.Fix})
			}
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
