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
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/offsets"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/matryer/is"
)

func runWithOffset(t *testing.T, found offsets.Found, accept bool, codes ...string) (Result, kcmigrate.ReportConnector) {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	out := offsets.Plan(found)
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: accept, AcceptCodes: codes,
		Inputs:        []kcmigrate.Input{in("pg.properties", pgBase+"plugin.name=pgoutput\nsnapshot.mode=never\ntable.include.list=public.orders\n")},
		OffsetImports: map[string]OffsetImport{"pg": {Resume: out.Resume, Notes: out.Notes}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return res, res.Report.Connectors[0]
}

func found(offset string) offsets.Found {
	return offsets.Found{Source: offsets.SourceFile, Connector: "pg", Offset: []byte(offset)}
}

// A readable offset describes the resume in the report (schema-valid: Run
// validates the report) and adds no blocking note of its own.
func TestOffsetImport_ReadableOffsetDescribesTheResume(t *testing.T) {
	is := is.New(t)
	_, rc := runWithOffset(t, found(`{"lsn_proc":24000000,"lsn_commit":23999000,"lsn":24000000,"txId":555,"ts_usec":1760000000000000,"messageType":"INSERT"}`), false)
	is.True(rc.Resume != nil)
	is.Equal(rc.Resume.Snapshot, "skipped")
	is.Equal(rc.Resume.Preflights, "pending") // nothing offline claims a Postgres check passed
	is.Equal(rc.Resume.Import.Setting, "logrepl.import.debeziumOffset")
	is.Equal(rc.Resume.Import.Source, "file")
	for _, n := range rc.Notes {
		is.True(n.Rule != "dbzoffset")
	}
	// The Debezium-mode pipeline has no snapshot and does not import the offset:
	// the class's kc.resume_unavailable note says the offset was read once it is
	// readable, stays blocking, and says the pipeline starts
	// at its own slot (#3683).
	var seen bool
	for _, n := range rc.Notes {
		if n.Code == "kc.resume_unavailable" {
			seen = true
			is.True(n.Blocking) // not closed by an offset nothing imports
			is.True(strings.Contains(n.Reason, "starts at the consistent point of its own new replication slot"))
		}
	}
	is.True(seen)
}

// Invariant 3: an offset the import cannot take stays blocking, with the
// connector's code as the cause. --accept-gaps alone does not accept it
// (accepting re-snapshots); the per-code opt-in does, and the report lists it.
func TestOffsetImport_UnimportableOffsetNeedsNamedAcceptance(t *testing.T) {
	is := is.New(t)
	snapshotting := found(`{"snapshot":true,"lsn":24000000}`)

	res, rc := runWithOffset(t, snapshotting, false)
	is.True(!res.OK)
	is.True(rc.Resume == nil)
	var resume bool
	for _, n := range rc.Notes {
		if n.Code == "kc.resume_unavailable" {
			resume = n.Blocking // nothing is resolved when the offset cannot be imported
		}
	}
	is.True(resume)
	var note *kcmigrate.Note
	for i := range rc.Notes {
		if rc.Notes[i].Rule == "dbzoffset" {
			note = &rc.Notes[i]
		}
	}
	is.True(note != nil)
	is.Equal(note.Code, "kc.offsets_not_migrated")
	is.True(note.Blocking)
	is.True(strings.Contains(note.Reason, "postgres.import.snapshot_in_progress")) // the cause is the connector's code

	res, _ = runWithOffset(t, snapshotting, true) // a blanket --accept-gaps is not enough
	is.True(!res.OK)
	res, _ = runWithOffset(t, snapshotting, false, "kc.offsets_not_migrated") // a code without --accept-gaps accepts nothing
	is.True(!res.OK)

	res, _ = runWithOffset(t, snapshotting, true, "kc.offsets_not_migrated") // the pipeline also starts at its own slot
	is.True(!res.OK)

	res, _ = runWithOffset(t, snapshotting, true, "kc.offsets_not_migrated", "kc.resume_unavailable", "kc.publication_unverified")
	is.True(res.OK)
	var listed bool
	for _, g := range res.Report.AcceptedGaps {
		listed = listed || g.Code == "kc.offsets_not_migrated"
	}
	is.True(listed) // accepted loudly, in the report
}

// Invariant 3: a cutover preflight refusal is not a gap. --accept-gaps, with
// or without the offset code, never accepts it, and it never reaches
// acceptedGaps.
func TestOffsetImport_PreflightRefusalIsNeverAccepted(t *testing.T) {
	is := is.New(t)
	refusal := kcmigrate.Note{
		Code: "migrate.kafka_connect.slot_drop_on_stop", Blocking: true, Rule: kcmigrate.RulePreflight,
		Reason: "r", Fix: "f",
	}
	run := func(accept bool, codes ...string) Result {
		e, err := rules.Builtin()
		if err != nil {
			t.Fatal(err)
		}
		out := offsets.Plan(found(`{"lsn_commit":23999000,"lsn":24000000,"messageType":"COMMIT"}`))
		res, err := Run(context.Background(), e, withValidator(Request{
			ConduitVersion: "v", RequiredSettings: BuiltinRequired, AcceptGaps: accept, AcceptCodes: codes,
			Inputs:        []kcmigrate.Input{in("pg.properties", pgBase+"snapshot.mode=never\ntable.include.list=public.orders\n")},
			OffsetImports: map[string]OffsetImport{"pg": {Resume: out.Resume, Notes: append(out.Notes, refusal)}},
		}))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	is.True(!run(false).OK)
	is.True(!run(true).OK)
	is.True(!run(true, "migrate.kafka_connect.slot_drop_on_stop", "kc.offsets_not_migrated").OK)
	for _, g := range run(true).Report.AcceptedGaps {
		is.True(g.Code != "migrate.kafka_connect.slot_drop_on_stop")
	}
}
