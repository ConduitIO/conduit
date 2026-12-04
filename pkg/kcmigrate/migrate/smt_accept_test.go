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
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/matryer/is"
)

// namedEntry is a blocking entry with a code NamedAcceptanceCodes lists.
func namedEntry() kcmigrate.Entry {
	return kcmigrate.Entry{
		Key: "transforms", Status: kcmigrate.StatusUnsupported, Blocking: true,
		Code: kcmigrate.CodeSMTUnsupported.Reason(), Reason: "r", Fix: "f",
		Origin: kcmigrate.Origin{File: "c.properties", Line: 3},
	}
}

// TestNamedAcceptance_CoversEntries: a blocking entry whose code is named is
// not accepted by plain AcceptGaps in any of the three places that decide
// (acceptedGaps, verdict, pipelineStatus), and is accepted, listed with its
// code, once AcceptCodes names it. An entry with another code stays under
// plain AcceptGaps, and a name without AcceptGaps accepts nothing.
func TestNamedAcceptance_CoversEntries(t *testing.T) {
	other := kcmigrate.Entry{
		Key: "x", Status: kcmigrate.StatusUnsupported, Blocking: true,
		Code: kcmigrate.CodeKeyConflict.Reason(), Reason: "r", Fix: "f",
	}
	connector := func(entries ...kcmigrate.Entry) *kcmigrate.Report {
		rep := kcmigrate.NewReport("v")
		rep.Connectors = []kcmigrate.ReportConnector{{
			Name: "c", Pipeline: "c.yaml", Entries: entries,
		}}
		rep.Summarize()
		return rep
	}
	code := kcmigrate.CodeSMTUnsupported.Reason()
	codes := func(gaps []kcmigrate.AcceptedGap) []string {
		var out []string
		for _, g := range gaps {
			out = append(out, g.Code)
		}
		return out
	}

	tests := []struct {
		name       string
		entries    []kcmigrate.Entry
		req        Request
		wantOK     bool
		wantStatus kcmigrate.PipelineStatus
		wantGaps   []string
	}{
		{
			name:    "plain accept-gaps leaves a named entry blocking",
			entries: []kcmigrate.Entry{namedEntry()}, req: Request{AcceptGaps: true},
			wantOK: false, wantStatus: kcmigrate.PipelineStopped, wantGaps: nil,
		},
		{
			name:    "an unrelated code does not accept it",
			entries: []kcmigrate.Entry{namedEntry()}, req: Request{AcceptGaps: true, AcceptCodes: []string{"kc.key_conflict"}},
			wantOK: false, wantStatus: kcmigrate.PipelineStopped, wantGaps: nil,
		},
		{
			name:    "naming the code accepts it and lists it with its code",
			entries: []kcmigrate.Entry{namedEntry()}, req: Request{AcceptGaps: true, AcceptCodes: []string{code}},
			wantOK: true, wantStatus: kcmigrate.PipelineRunning, wantGaps: []string{code},
		},
		{
			name:    "a name without accept-gaps accepts nothing",
			entries: []kcmigrate.Entry{namedEntry()}, req: Request{AcceptCodes: []string{code}},
			wantOK: false, wantStatus: kcmigrate.PipelineStopped, wantGaps: nil,
		},
		{
			name:    "a plain blocking entry stays under accept-gaps alone",
			entries: []kcmigrate.Entry{other}, req: Request{AcceptGaps: true},
			wantOK: true, wantStatus: kcmigrate.PipelineRunning, wantGaps: []string{"kc.key_conflict"},
		},
		{
			name:    "a named entry beside a plain one blocks, and only the plain one is listed",
			entries: []kcmigrate.Entry{other, namedEntry()}, req: Request{AcceptGaps: true},
			wantOK: false, wantStatus: kcmigrate.PipelineStopped, wantGaps: []string{"kc.key_conflict"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			rep := connector(tt.entries...)
			if tt.req.AcceptGaps { // Run lists accepted gaps only under --accept-gaps
				is.Equal(codes(acceptedGaps(rep, tt.req)), tt.wantGaps)
			}
			is.Equal(verdict(rep, tt.req), tt.wantOK)
			is.Equal(pipelineStatus(rep.Connectors[0], "", tt.req, false), tt.wantStatus)
		})
	}

	// The note side keeps working through the same code list.
	n := kcmigrate.Note{Code: code, Blocking: true, Rule: "any"}
	is := is.New(t)
	is.True(NeedsNamedAcceptance(n))
	is.True(!NeedsNamedAcceptance(kcmigrate.Note{Code: code, Blocking: false}))
	is.True(NeedsNamedAcceptance(kcmigrate.Note{Rule: NamedAcceptanceRules[0], Blocking: true}))
}

// TestNamedAcceptance_EverySMTRefusalCodeIsListed: every code the smt package
// can write on an entry is in NamedAcceptanceCodes, so a code added there
// cannot ship accepted by plain --accept-gaps, except the two that only
// appear in a chain whose transforms entry already carries a listed code.
// TestSMT_RefusedChain_PlainAcceptGapsStaysBlocking proves the claim for
// kc.target_capability_missing with a real class; kc.key_unknown makes its
// translator refuse the chain, which writes the transforms entry.
func TestNamedAcceptance_EverySMTRefusalCodeIsListed(t *testing.T) {
	is := is.New(t)
	accompanied := map[string]bool{
		kcmigrate.CodeKeyUnknown.Reason():              true,
		kcmigrate.CodeTargetCapabilityMissing.Reason(): true,
	}
	for _, code := range smt.RefusalCodes() {
		if accompanied[code] {
			is.True(!slices.Contains(NamedAcceptanceCodes, code)) // it would change every other key that uses it
			continue
		}
		is.True(slices.Contains(NamedAcceptanceCodes, code)) // a refusal code that plain --accept-gaps accepts
	}
	for _, code := range NamedAcceptanceCodes {
		is.True(slices.Contains(smt.RefusalCodes(), code)) // a named code the smt package never writes
	}
}

// pgChain is a Debezium Postgres connector with the transforms in chain; its
// own findings (topic.prefix needs the Debezium output mode) are plain
// blocking entries, which --accept-gaps alone accepts.
func pgChain(chain string) string {
	return "name=orders-cdc\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n" +
		"database.hostname=pg.example\ndatabase.port=5432\ndatabase.user=u\ndatabase.password=${env:DB_PASSWORD}\ndatabase.dbname=orders\n" +
		"topic.prefix=shop\ntable.include.list=public.orders\n" +
		"key.converter=org.apache.kafka.connect.json.JsonConverter\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\n" +
		"value.converter.schemas.enable=false\nkey.converter.schemas.enable=false\n" + chain
}

func runPG(t *testing.T, config string, accept bool, codes ...string) Result {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: accept, AcceptCodes: codes,
		Inputs: []kcmigrate.Input{in("pg.properties", config)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// TestSMT_RefusedChain_PlainAcceptGapsStaysBlocking: a ReplaceField exclude
// is a column Kafka Connect removed. --accept-gaps alone would run the
// pipeline without it and deliver the column, so the run fails, the pipeline
// is written stopped (never running), and the report lists no accepted gap
// for the chain. Naming kc.smt_unsupported accepts the chain, and the report
// says so with the code. A part of a chain that carries only
// kc.target_capability_missing (PartitionRouting) is refused the same way.
func TestSMT_RefusedChain_PlainAcceptGapsStaysBlocking(t *testing.T) {
	const code = "kc.smt_unsupported"
	chains := map[string]string{
		"ReplaceField exclude": "transforms=drop\ntransforms.drop.type=org.apache.kafka.connect.transforms.ReplaceField$Value\ntransforms.drop.exclude=ssn\n",
		"PartitionRouting only": "transforms=route\ntransforms.route.type=io.debezium.transforms.partitions.PartitionRouting\n" +
			"transforms.route.partition.payload.fields=change.customer_id\ntransforms.route.partition.topic.num=6\n",
	}
	for name, chain := range chains {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			cfg := pgChain(chain)

			res := runPG(t, cfg, true) // plain --accept-gaps
			is.True(!res.OK)
			rc := res.Report.Connectors[0]
			is.Equal(rc.PipelineStatus, kcmigrate.PipelineStopped)
			is.True(strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "status: stopped"))
			is.True(!strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "status: running"))
			for _, g := range res.Report.AcceptedGaps {
				is.True(g.Code != code) // nothing of the chain is listed as accepted
			}
			is.True(entryFor(rc, "transforms").Blocking)

			res = runPG(t, cfg, false, code) // a name alone accepts nothing
			is.True(!res.OK)

			res = runPG(t, cfg, true, code)
			is.True(res.OK)
			is.Equal(res.Report.Connectors[0].PipelineStatus, kcmigrate.PipelineRunning)
			var listed []string
			for _, g := range res.Report.AcceptedGaps {
				if g.Key == "transforms" {
					listed = append(listed, g.Code)
				}
			}
			is.Equal(listed, []string{code}) // the chain is listed with its code
			is.True(!strings.Contains(file(res, "pipelines/orders-cdc.yaml"), "processors:"))
		})
	}
}
