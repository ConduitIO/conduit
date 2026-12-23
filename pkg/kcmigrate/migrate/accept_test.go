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
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/matryer/is"
)

// TestNamedAcceptanceRuleCodes holds NamedAcceptanceRuleCodes to
// NamedAcceptanceRules: a rule made named without a code a caller can name
// would be a gap no request can accept by name.
func TestNamedAcceptanceRuleCodes(t *testing.T) {
	is := is.New(t)
	rules := slices.Clone(NamedAcceptanceRules)
	slices.Sort(rules)
	var keys []string
	for r, code := range NamedAcceptanceRuleCodes {
		keys = append(keys, r)
		is.True(code != "") // every named rule carries a code
	}
	slices.Sort(keys)
	is.Equal(keys, rules)
	for _, code := range NamedAcceptanceCodes {
		is.True(IsAcceptableCode(code))
	}
	is.True(!IsAcceptableCode("kc.key_conflict"))
	is.True(!IsAcceptableCode(""))
	is.True(slices.IsSorted(AcceptableCodes()))
}

// TestAcceptNamedOnly: with AcceptNamedOnly, naming a code accepts only the
// findings that need a named acceptance and carry that code. A plain blocking
// finding is never accepted, where AcceptGaps alone accepts it, and the
// verdict, acceptedGaps, pipelineStatus and UnacceptedGaps agree.
func TestAcceptNamedOnly(t *testing.T) {
	named := namedEntry() // kc.smt_unsupported
	plain := kcmigrate.Entry{
		Key: "x", Status: kcmigrate.StatusUnsupported, Blocking: true,
		Code: kcmigrate.CodeKeyConflict.Reason(), Reason: "r", Fix: "f",
	}
	resume := kcmigrate.Note{Code: kcmigrate.CodeResumeUnavailable.Reason(), Blocking: true, Rule: DebeziumPostgresResumeRule, Reason: "r", Fix: "f"}
	// A note of a named code (kc.default_differs) whose rule is not named: the
	// JDBC table-name note. Naming the code must not accept it over REST.
	unnamedSameCode := kcmigrate.Note{Code: kcmigrate.CodeDefaultDiffers.Reason(), Blocking: true, Rule: "jdbc/table-name", Reason: "r", Fix: "f"}
	smtCode, resumeCode, defaultCode := named.Code, resume.Code, unnamedSameCode.Code

	report := func(entries []kcmigrate.Entry, notes []kcmigrate.Note) *kcmigrate.Report {
		rep := kcmigrate.NewReport("v")
		rep.Connectors = []kcmigrate.ReportConnector{{Name: "c", Pipeline: "c.yaml", Entries: entries, Notes: notes}}
		rep.Summarize()
		return rep
	}
	tests := []struct {
		name    string
		entries []kcmigrate.Entry
		notes   []kcmigrate.Note
		codes   []string
		// wantOK is the verdict; wantGaps the codes of acceptedGaps;
		// wantLeft the codes UnacceptedGaps reports, with whether naming each
		// would accept it.
		wantOK   bool
		wantGaps []string
		wantLeft map[string]bool
	}{
		{
			name: "no code accepts nothing", entries: []kcmigrate.Entry{named},
			wantOK: false, wantLeft: map[string]bool{smtCode: true},
		},
		{
			name: "the named code accepts the named entry", entries: []kcmigrate.Entry{named}, codes: []string{smtCode},
			wantOK: true, wantGaps: []string{smtCode},
		},
		{
			name: "a plain blocking entry is never accepted", entries: []kcmigrate.Entry{plain}, codes: []string{plain.Code},
			wantOK: false, wantLeft: map[string]bool{plain.Code: false},
		},
		{
			name: "a plain entry beside an accepted named one still blocks", entries: []kcmigrate.Entry{plain, named}, codes: []string{smtCode},
			wantOK: false, wantGaps: []string{smtCode}, wantLeft: map[string]bool{plain.Code: false},
		},
		{
			name: "partial: one of two named notes accepted", notes: []kcmigrate.Note{resume, {Code: kcmigrate.CodeOffsetsNotMigrated.Reason(), Blocking: true, Rule: kcmigrate.RuleOffsetImport, Reason: "r", Fix: "f"}},
			codes: []string{resumeCode}, wantOK: false, wantGaps: []string{resumeCode}, wantLeft: map[string]bool{"kc.offsets_not_migrated": true},
		},
		{
			name: "naming a code does not accept a note of that code whose rule is not named", notes: []kcmigrate.Note{unnamedSameCode},
			codes: []string{defaultCode}, wantOK: false, wantLeft: map[string]bool{defaultCode: false},
		},
		{
			name:  "an accepted note and an unaccepted one with the same empty rule are told apart",
			notes: []kcmigrate.Note{{Code: smtCode, Blocking: true, Reason: "r", Fix: "f"}, {Code: "kc.converter_unknown", Blocking: true, Reason: "r", Fix: "f"}},
			codes: []string{smtCode}, wantOK: false, wantGaps: []string{smtCode}, wantLeft: map[string]bool{"kc.converter_unknown": false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rep := report(tt.entries, tt.notes)
			req := Request{AcceptGaps: true, AcceptNamedOnly: true, AcceptCodes: tt.codes}
			var got []string
			for _, g := range acceptedGaps(rep, req) {
				got = append(got, g.Code)
			}
			is.Equal(got, tt.wantGaps)
			is.Equal(verdict(rep, req), tt.wantOK)
			status := pipelineStatus(rep.Connectors[0], "", req, false)
			if tt.wantOK {
				is.Equal(status, kcmigrate.PipelineRunning)
			} else {
				is.Equal(status, kcmigrate.PipelineStopped)
			}
			left := map[string]bool{}
			for _, g := range UnacceptedGaps(rep, req) {
				left[g.Code] = g.Acceptable
			}
			if len(tt.wantLeft) == 0 {
				is.Equal(len(left), 0)
			} else {
				is.Equal(left, tt.wantLeft)
			}
			// Without AcceptGaps nothing is accepted whatever is named.
			off := Request{AcceptNamedOnly: true, AcceptCodes: tt.codes}
			is.True(!verdict(rep, off))
		})
	}
}

// TestAcceptedGaps_NotesWithSameRule checks that the report shows every
// accepted note without accepting the unacknowledged one or allowing startup.
func TestAcceptedGaps_NotesWithSameRule(t *testing.T) {
	is := is.New(t)
	unaccepted := kcmigrate.CodeSMTUnsupported.Reason()
	plain := kcmigrate.CodeConverterUnknown.Reason()
	named := kcmigrate.CodeSMTConverterDefault.Reason()
	rep := kcmigrate.NewReport("v")
	rep.Connectors = []kcmigrate.ReportConnector{{
		Name: "c", Pipeline: "c.yaml",
		Notes: []kcmigrate.Note{
			{Code: unaccepted, Blocking: true, Reason: "r", Fix: "f"},
			{Code: plain, Blocking: true, Reason: "r", Fix: "f"},
			{Code: named, Blocking: true, Reason: "r", Fix: "f"},
			{Code: "informational", Reason: "r"},
		},
	}}
	rep.Summarize()

	req := Request{AcceptGaps: true, AcceptCodes: []string{named}}
	is.Equal(acceptedGaps(rep, req), []kcmigrate.AcceptedGap{{Connector: "c", Code: plain}, {Connector: "c", Code: named}})
	is.True(!verdict(rep, req))
	is.Equal(pipelineStatus(rep.Connectors[0], "", req, false), kcmigrate.PipelineStopped)
}
