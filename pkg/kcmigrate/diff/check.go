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

package diff

import (
	"context"
	"fmt"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/registry"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Schema types of a [Candidate].
const (
	SchemaAvro     = "AVRO"
	SchemaProtobuf = "PROTOBUF"
	SchemaJSON     = "JSON"
)

// Candidate is a schema the caller expects the new version to write, checked
// against the registry's latest version of Subject.
type Candidate struct {
	Subject string
	Schema  string
	// Type is AVRO, PROTOBUF or JSON; empty means Avro.
	Type string
}

// SubjectStatus is what the registry holds for a subject.
type SubjectStatus struct {
	Subject    string `json:"subject"`
	Registered bool   `json:"registered"`
	// Version is the latest registered version, 0 when not registered.
	Version int `json:"version,omitempty"`
	// Compatibility is the level in force (BACKWARD, FULL_TRANSITIVE, NONE,
	// and so on), empty when the subject is not registered and has no check.
	Compatibility string `json:"compatibility,omitempty"`
	// Candidate is true when a --schema candidate was checked for it.
	Candidate bool `json:"candidate,omitempty"`
}

// Finding is one located registry finding.
type Finding struct {
	Code     string        `json:"code"`
	Severity lint.Severity `json:"severity"`
	Message  string        `json:"message"`
	Subject  string        `json:"subject,omitempty"`
	// Connector and ConfigPath locate the config key the subject was derived
	// from, when there is one.
	Connector  string `json:"connector,omitempty"`
	ConfigPath string `json:"configPath,omitempty"`
	Suggestion string `json:"suggestion"`
}

// Registry is the registry section of a result.
type Registry struct {
	// URL is the registry consulted; empty when drift was assessed offline.
	URL      string          `json:"url,omitempty"`
	Subjects []SubjectStatus `json:"subjects"`
	Findings []Finding       `json:"findings"`
}

// Check adds the registry section to res: subject drift between the two
// versions, and, with a client, the registry's state for each subject the new
// version writes plus the compatibility verdict for every candidate. client
// may be nil when there are no candidates, which assesses drift offline.
//
// A registry failure is a coded error (CodeRegistryUnreachable or
// CodeRegistryRejected) and res is left without a registry section: an
// unreachable registry is never reported as compatible.
func Check(ctx context.Context, engine *rules.Engine, res *Result, client *registry.Client, candidates []Candidate) error {
	if res.state == nil {
		return conduiterr.New(conduiterr.CodeInternal, "Check needs a Result returned by Diff")
	}
	if client == nil && len(candidates) > 0 {
		ce := conduiterr.New(CodeRegistryURLInvalid, "--schema needs a registry to check against")
		ce.ConfigPath = "--registry-url"
		ce.Suggestion = "pass --registry-url, or drop --schema"
		return ce
	}
	reg := &Registry{Subjects: []SubjectStatus{}, Findings: []Finding{}}
	if client != nil {
		reg.URL = client.URL()
	}

	var targets []string // new-side subjects, first appearance order
	seen := map[string]bool{}
	for _, p := range res.state.pairs {
		var oldD, newD derivation
		if p.old != nil {
			oldD = deriveSubjects(*p.old, res.state.worker, scopeOf(engine, *p.old))
		}
		if p.new != nil {
			newD = deriveSubjects(*p.new, res.state.worker, scopeOf(engine, *p.new))
			for _, s := range newD.Subjects {
				if !seen[s.Name] {
					seen[s.Name] = true
					targets = append(targets, s.Name)
				}
			}
		}
		reg.Findings = append(reg.Findings, drift(p, oldD, newD)...)
	}

	if client != nil {
		if err := consult(ctx, client, reg, targets, candidates); err != nil {
			return err
		}
	}
	res.Registry = reg
	for _, f := range reg.Findings {
		if f.Severity == lint.SeverityError {
			res.OK = false
		}
	}
	return nil
}

func scopeOf(engine *rules.Engine, c kcmigrate.Connector) string {
	s, _ := engine.KnownClass(c.Class)
	return s
}

// drift compares the subjects of one pair. A side that cannot be derived
// makes the comparison unknown, which is reported instead of assumed clean.
func drift(p pair, oldD, newD derivation) []Finding {
	var out []Finding
	name := ""
	switch {
	case p.new != nil:
		name = nameOf(*p.new)
	case p.old != nil:
		name = nameOf(*p.old)
	}
	reported := map[string]bool{}
	for _, why := range append(append([]string(nil), oldD.Why...), newD.Why...) {
		if reported[why] {
			continue // the same reason on both sides is one finding
		}
		reported[why] = true
		out = append(out, Finding{
			Code: CodeSubjectsUnderivable.Reason(), Severity: lint.SeverityInfo, Connector: name,
			Message:    "subjects of " + name + " were not fully derived: " + why,
			Suggestion: "name the topics literally (topics, or topic.prefix with table.include.list) and use the default TopicNameStrategy for an offline drift check, or compare the registry's subjects by hand",
		})
	}
	oldSet, newSet := map[string]subject{}, map[string]subject{}
	for _, s := range oldD.Subjects {
		oldSet[s.Name] = s
	}
	for _, s := range newD.Subjects {
		newSet[s.Name] = s
	}
	// Drift is asserted only for a side-complete derivation: a connector
	// with an underivable part on either side would otherwise report the
	// derivable remainder as drift.
	complete := len(oldD.Why) == 0 && len(newD.Why) == 0
	if !complete && p.old != nil && p.new != nil {
		return out
	}
	for _, s := range newD.Subjects {
		if _, ok := oldSet[s.Name]; !ok {
			out = append(out, Finding{
				Code: CodeSubjectAdded.Reason(), Severity: lint.SeverityWarning, Subject: s.Name, Connector: name,
				ConfigPath: "/config/" + s.Key,
				Message:    s.Name + " is written only by the new version, so it has no history and no compatibility guarantee protects existing consumers",
				Suggestion: "register the schema deliberately at the compatibility level consumers need before deploying, or keep the old topic names",
			})
		}
	}
	for _, s := range oldD.Subjects {
		if _, ok := newSet[s.Name]; !ok {
			out = append(out, Finding{
				Code: CodeSubjectOrphaned.Reason(), Severity: lint.SeverityWarning, Subject: s.Name, Connector: name,
				ConfigPath: "/config/" + s.Key,
				Message:    s.Name + " is written only by the old version; its consumers stop receiving new schemas",
				Suggestion: "move the consumers to the new subject, or keep the topic name",
			})
		}
	}
	return out
}

// consult asks the registry about every target and candidate subject.
func consult(ctx context.Context, client *registry.Client, reg *Registry, targets []string, candidates []Candidate) error {
	cand := map[string]Candidate{}
	order := append([]string(nil), targets...)
	have := map[string]bool{}
	for _, t := range targets {
		have[t] = true
	}
	for _, c := range candidates {
		cand[c.Subject] = c
		if !have[c.Subject] {
			have[c.Subject] = true
			order = append(order, c.Subject)
		}
	}
	for _, subj := range order {
		st := SubjectStatus{Subject: subj}
		_, isCand := cand[subj]
		st.Candidate = isCand
		latest, err := client.Latest(ctx, subj)
		if err != nil {
			return registryErr(err)
		}
		if latest == nil {
			reg.Subjects = append(reg.Subjects, st)
			reg.Findings = append(reg.Findings, Finding{
				Code: CodeSubjectNotRegistered.Reason(), Severity: lint.SeverityInfo, Subject: subj,
				Message:    subj + " has no version in the registry, so there is nothing for a schema to be compatible with yet",
				Suggestion: "its first registration is unchecked; set the subject's compatibility level before the first schema is registered",
			})
			continue
		}
		st.Registered, st.Version = true, latest.Version
		level, err := client.Level(ctx, subj)
		if err != nil {
			return registryErr(err)
		}
		st.Compatibility = level
		reg.Subjects = append(reg.Subjects, st)

		c, ok := cand[subj]
		if !ok {
			continue
		}
		if strings.EqualFold(level, "NONE") {
			reg.Findings = append(reg.Findings, Finding{
				Code: CodeCompatibilityNone.Reason(), Severity: lint.SeverityWarning, Subject: subj,
				Message:    subj + " has compatibility level NONE, so no schema is ever rejected and this check proves nothing",
				Suggestion: "set a compatibility level on the subject (BACKWARD at least) or the global config",
			})
			continue
		}
		v, err := client.Check(ctx, subj, c.Schema, c.Type)
		if err != nil {
			return registryErr(err)
		}
		if !v.Compatible {
			msg := fmt.Sprintf("the candidate schema for %s is not compatible with version %d at level %s", subj, latest.Version, level)
			if len(v.Messages) > 0 {
				msg += ": " + strings.Join(v.Messages, "; ")
			}
			reg.Findings = append(reg.Findings, Finding{
				Code: CodeSchemaIncompatible.Reason(), Severity: lint.SeverityError, Subject: subj,
				Message:    msg,
				Suggestion: "change the schema so it satisfies " + level + ", or move to a new subject deliberately and migrate the consumers",
			})
		}
	}
	return nil
}

// registryErr maps a client error to a coded command error, with the fix.
func registryErr(err error) error {
	var re *registry.Error
	if !cerrors.As(err, &re) {
		return conduiterr.Wrap(CodeRegistryUnreachable, err.Error(), err)
	}
	if re.Kind == registry.KindRejected {
		ce := conduiterr.New(CodeRegistryRejected, re.Msg)
		ce.ConfigPath = "--registry-auth"
		ce.Suggestion = "check the credential in --registry-auth and that it may read subjects and config and evaluate compatibility"
		return ce
	}
	ce := conduiterr.New(CodeRegistryUnreachable, re.Msg)
	ce.ConfigPath = "--registry-url"
	ce.Suggestion = "check the URL and that the registry is reachable from here; kc diff never treats an unreachable registry as compatible"
	return ce
}
