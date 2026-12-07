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

package offsets

import (
	"fmt"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"

	"github.com/conduitio/conduit-connector-postgres/source/dbzoffset"
	"github.com/conduitio/conduit/pkg/kcmigrate"
)

// ImportSetting is the Postgres connector setting that carries the import.
const ImportSetting = "logrepl.import.debeziumOffset"

// Outcome is what an offset read adds to one connector of the report.
type Outcome struct {
	// Resume is set when the offset can be imported. Its preflights are
	// "pending": the checks that need Postgres run at the cutover and at the
	// connector's Open, never offline.
	Resume *kcmigrate.Resume
	// Notes carries the blocking kc.offsets_not_migrated note when the read
	// offset cannot be taken, with the connector's code as the cause.
	Notes []kcmigrate.Note
}

// Plan runs the connector's own offset checks and resume-point computation
// (dbzoffset.ParseOffset and NewPlan, the code the connector runs at Open) on
// a read offset. The offset-only checks of the design's S5 run here; a refusal
// keeps the migration blocking as kc.offsets_not_migrated and names the
// postgres.import.* code, so an offset the import cannot take is never
// replaced by a re-snapshot unless the operator accepts that explicitly with
// --accept-gaps (invariant 3).
func Plan(f Found) Outcome {
	off, err := dbzoffset.ParseOffset(f.Offset)
	if err != nil {
		return Outcome{Notes: []kcmigrate.Note{refused(f, err)}}
	}
	p := dbzoffset.NewPlan(off)
	notes := []string{
		fmt.Sprintf("resume point: skip every transaction committing below %s (Debezium's lsn_commit)", p.SkipCommitsBelow),
		fmt.Sprintf("offset: lsn %s, messageType %q, case %s", off.LSN, string(off.MessageType), p.Case),
		"possible duplicates: " + p.ExpectedDuplicates(),
	}
	if p.Partial != nil {
		notes = append(notes, fmt.Sprintf("partial rule: in transaction %d, skip changes below LSN %s", p.Partial.Xid, p.Partial.SkipChangesBelow))
	}
	if f.State != "" && f.State != "STOPPED" {
		notes = append(notes, fmt.Sprintf("%s: the connector is %s, so this offset can still move; the cutover requires it stopped",
			kcmigrate.CodeConnectorRunning.Reason(), f.State))
	}
	notes = append(notes, "the checks that need Postgres (slot, publication, identity, server version) have not run; they run at the cutover and at the connector's Open")
	r := &kcmigrate.Resume{
		Strategy: "fresh", Snapshot: "skipped", Preflights: "pending", Notes: notes,
		Import: &kcmigrate.ResumeImport{Setting: ImportSetting, Source: string(f.Source), Topic: f.Topic, Key: f.Key},
	}
	return Outcome{Resume: r}
}

func refused(f Found, err error) kcmigrate.Note {
	code, msg, fix := "", err.Error(), "Re-export the offset after the connector has committed one, then re-run."
	var de *dbzoffset.Error
	if cerrors.As(err, &de) {
		code, msg = string(de.Code), de.Message
		if de.Fix != "" {
			fix = de.Fix
		}
	}
	cause := msg
	if code != "" {
		cause = code + ": " + msg
	}
	return kcmigrate.Note{
		Code: kcmigrate.CodeOffsetsNotMigrated.Reason(), Blocking: true, Rule: kcmigrate.RuleOffsetImport,
		Reason: fmt.Sprintf("The Debezium offset read from %s cannot be imported (%s), so the pipeline would not resume where Debezium stopped.", f.Source, cause),
		Fix:    fix + " To start the pipeline over instead (every table is read again, or changes are skipped), accept it with --accept-gaps --accept-gap-code kc.offsets_not_migrated.",
	}
}
