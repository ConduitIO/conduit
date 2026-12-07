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

package migrate

import (
	"slices"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
)

// NamedAcceptanceRuleCodes is the code each rule of NamedAcceptanceRules
// carries. A rule is how the engine tells a named note from another note of
// the same code (the JDBC sink's table-name note has kc.default_differs too
// and is not named); the code is what a caller names. AcceptableCodes is built
// from this table and NamedAcceptanceCodes, and TestNamedAcceptanceRuleCodes
// holds the table to NamedAcceptanceRules, so a rule added there without a
// code here fails a test rather than becoming a code no caller can name.
var NamedAcceptanceRuleCodes = map[string]string{
	"debezium-mysql/notes/kc.output_shape_differs": kcmigrate.CodeOutputShapeDiffers.Reason(),
	DebeziumPostgresResumeRule:                     kcmigrate.CodeResumeUnavailable.Reason(),
	"debezium-postgres/defaults/plugin.name":       kcmigrate.CodeDefaultDiffers.Reason(),
	DebeziumPostgresTablesRule:                     kcmigrate.CodeDefaultDiffers.Reason(),
	kcmigrate.RuleOffsetImport:                     kcmigrate.CodeOffsetsNotMigrated.Reason(),
	emit.FinishJDBCSink + "/delete-not-enabled":    kcmigrate.CodeDefaultDiffers.Reason(),
	emit.FinishJDBCSink + "/delete-enabled":        kcmigrate.CodeDeliverySemanticsDiffer.Reason(),
	emit.FinishJDBCSink + "/pk-mode-none":          kcmigrate.CodeDefaultDiffers.Reason(),
	emit.FinishJDBCSink + "/upsert-key-change":     kcmigrate.CodeDeliverySemanticsDiffer.Reason(),
	esRuleWriteMethod:                              kcmigrate.CodeWriteMethodDiffers.Reason(),
	esRuleKeyID:                                    kcmigrate.CodeDocumentIDDiffers.Reason(),
}

// AcceptableCodes returns, sorted, every code a caller can accept by naming it
// (--accept-gap-code on the CLI, the Conduit-Accept-Gap-Codes header over
// REST): the codes of NamedAcceptanceCodes and the codes of the notes in
// NamedAcceptanceRules. A blocking finding whose code is not here, or that is
// not one of the named entries and notes, is accepted only by the blanket
// --accept-gaps, which REST does not offer.
func AcceptableCodes() []string {
	out := slices.Clone(NamedAcceptanceCodes)
	for _, c := range NamedAcceptanceRuleCodes {
		out = append(out, c)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// IsAcceptableCode reports whether code is one of AcceptableCodes.
func IsAcceptableCode(code string) bool {
	return slices.Contains(AcceptableCodes(), code)
}

// Gap is a blocking entry or note that a request does not accept.
type Gap struct {
	Connector string
	Code      string
	// Key is the config key of an entry, empty for a note.
	Key    string
	Reason string
	Fix    string
	// Acceptable is true when naming Code in AcceptCodes would accept this
	// finding: it needs a named acceptance. False means no code accepts it
	// without the blanket --accept-gaps.
	Acceptable bool
}

// UnacceptedGaps lists the blocking entries and notes of rep that req does not
// accept, in report order. It is the same test acceptedGaps, verdict and
// pipelineStatus apply, so a caller that explains a refusal with it cannot say
// something the run did not decide. With req.AcceptGaps unset, every blocking
// finding is unaccepted.
func UnacceptedGaps(rep *kcmigrate.Report, req Request) []Gap {
	var out []Gap
	for _, c := range rep.Connectors {
		for _, e := range c.Entries {
			if e.Blocking && (!req.AcceptGaps || entryNeedsMoreAcceptance(e, req)) {
				out = append(out, Gap{Connector: c.Name, Code: e.Code, Key: e.Key, Reason: e.Reason, Fix: e.Fix, Acceptable: NeedsNamedAcceptanceEntry(e)})
			}
		}
		for _, n := range c.Notes {
			if n.Blocking && (!req.AcceptGaps || noteNeedsMoreAcceptance(n, req)) {
				out = append(out, Gap{Connector: c.Name, Code: n.Code, Reason: n.Reason, Fix: n.Fix, Acceptable: NeedsNamedAcceptance(n) && !IsCutoverRefusal(n)})
			}
		}
	}
	return out
}
