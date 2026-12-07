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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/testutils"
	"github.com/conduitio/conduit/pkg/conduit/exitcode"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	json "github.com/goccy/go-json"
	"github.com/matryer/is"
)

const pgConnectorJSON = `{"name": "inventory", "config": {"connector.class": "io.debezium.connector.postgresql.PostgresConnector",
"database.hostname": "db.internal.example", "database.user": "dbz", "database.dbname": "shop", "topic.prefix": "dbserver1", "plugin.name": "pgoutput",
"snapshot.mode": "never", "table.include.list": "public.orders",
"key.converter": "org.apache.kafka.connect.json.JsonConverter", "value.converter": "org.apache.kafka.connect.json.JsonConverter"}}`

const (
	goodOffset     = `{"lsn_proc":24000000,"lsn_commit":23999000,"lsn":24000000,"txId":555,"ts_usec":1760000000000000,"messageType":"INSERT"}`
	snapshotOffset = `{"snapshot":true,"lsn":24000000}`
)

func offsetsFile(t *testing.T, dir, offset string) string {
	t.Helper()
	return writeFile(t, dir, "offsets.json", `{"offsets":[{"partition":{"server":"dbserver1"},"offset":`+offset+`}]}`)
}

func reasonOf(err error) string {
	var ce *conduiterr.ConduitError
	if err != nil && cerrors.As(err, &ce) {
		return ce.Code.Reason()
	}
	return ""
}

// Without the cutover nothing may write a pipeline that imports an offset
// nobody proved, so --import-offset needs --dry-run, and it refuses before it
// reads anything (the file does not exist: the refusal is not a read error).
func TestImportOffset_NeedsDryRun_AndReadsNothingFirst(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	p := writeFile(t, dir, "pg.json", pgConnectorJSON)
	r := execute(t, "", p, "--out", filepath.Join(dir, "out"), "--import-offset", "--offsets-from", "file", "--offsets-file", filepath.Join(dir, "missing.json"))
	is.Equal(reasonOf(r.err), "migrate.kafka_connect.cutover_required")
	is.Equal(exitcode.ExitCode(r.err), exitcode.Validation)
	_, statErr := filepath.Glob(filepath.Join(dir, "out", "*"))
	is.NoErr(statErr)
	m, _ := filepath.Glob(filepath.Join(dir, "out", "*"))
	is.Equal(len(m), 0) // nothing written
}

func TestImportOffset_DryRun_File_ReportsTheResume(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	p := writeFile(t, dir, "pg.json", pgConnectorJSON)
	of := offsetsFile(t, dir, goodOffset)

	r := execute(t, "", p, "--dry-run", "--import-offset", "--offsets-from", "file", "--offsets-file", of)
	is.NoErr(r.err)
	for _, want := range []string{"resume: snapshot skipped, preflights pending, offset from file", "skip every transaction committing below", "possible duplicates"} {
		is.True(strings.Contains(r.stdout, want))
	}
	// The Debezium-mode note stays blocking when the offset is readable: the
	// pipeline migrate writes does not import it, so it still starts at its
	// own slot (invariant 3).
	is.True(strings.Contains(r.stdout, "[FAIL] kc.resume_unavailable"))
	is.True(strings.Contains(r.stdout, "was read by --import-offset"))

	r = execute(t, "", p, "--dry-run", "--json", "--import-offset", "--offsets-from", "file", "--offsets-file", of)
	is.NoErr(r.err)
	is.NoErr(testutils.ValidateEnvelope([]byte(r.stdout)))
	var env struct {
		Result struct {
			Connectors []struct {
				Resume struct {
					Snapshot, Preflights string
					Import               struct{ Setting, Source string }
				}
			}
		}
	}
	is.NoErr(json.Unmarshal([]byte(r.stdout), &env))
	is.Equal(env.Result.Connectors[0].Resume.Import.Setting, "logrepl.import.debeziumOffset")
	is.Equal(env.Result.Connectors[0].Resume.Import.Source, "file")
	is.Equal(env.Result.Connectors[0].Resume.Preflights, "pending")
}

// Invariant 3: an offset the connector's own checks refuse is a blocking
// kc.offsets_not_migrated with the connector's code as the cause.
// --accept-gaps alone is not enough; the per-code opt-in is.
func TestImportOffset_UnimportableOffset_BlocksUntilNamed(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	p := writeFile(t, dir, "pg.json", pgConnectorJSON)
	of := offsetsFile(t, dir, snapshotOffset)
	base := []string{p, "--dry-run", "--import-offset", "--offsets-from", "file", "--offsets-file", of}

	r := execute(t, "", base...)
	is.NoErr(r.err)
	code, recorded := cecdysis.ResultExitCode(r.cmd)
	is.True(recorded && code == exitcode.Validation)
	is.True(strings.Contains(r.stdout, "kc.offsets_not_migrated"))
	is.True(strings.Contains(r.stdout, "postgres.import.snapshot_in_progress"))

	r = execute(t, "", append(base, "--accept-gaps")...)
	code, recorded = cecdysis.ResultExitCode(r.cmd)
	is.True(recorded && code == exitcode.Validation) // a blanket flag re-snapshots nothing

	// The Debezium-mode pipeline also starts at its own slot (#3683), which
	// needs its own named acceptance: accepting the unimportable offset does not
	// accept that.
	r = execute(t, "", append(base, "--accept-gaps", "--accept-gap-code", "kc.offsets_not_migrated")...)
	code, recorded = cecdysis.ResultExitCode(r.cmd)
	is.True(recorded && code == exitcode.Validation)

	r = execute(t, "", append(base, "--accept-gaps", "--accept-gap-code", "kc.offsets_not_migrated", "--accept-gap-code", "kc.resume_unavailable", "--accept-gap-code", "kc.publication_unverified")...)
	is.NoErr(r.err)
	_, recorded = cecdysis.ResultExitCode(r.cmd)
	is.True(!recorded)
}

func TestImportOffset_DryRun_REST(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	p := writeFile(t, dir, "pg.json", pgConnectorJSON)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/connectors/inventory/offsets":
			_, _ = w.Write([]byte(`{"offsets":[{"partition":{"server":"dbserver1"},"offset":` + goodOffset + `}]}`))
		case "/connectors/inventory/status":
			_, _ = w.Write([]byte(`{"connector":{"state":"RUNNING"}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	r := execute(t, "", p, "--dry-run", "--import-offset", "--connect-url", srv.URL)
	is.NoErr(r.err)
	is.True(strings.Contains(r.stdout, "offset from rest"))
	is.True(strings.Contains(r.stdout, "migrate.kafka_connect.connector_running")) // a RUNNING connector's offset can still move
}

func TestImportOffset_Refusals(t *testing.T) {
	dir := t.TempDir()
	pg := writeFile(t, dir, "pg.json", pgConnectorJSON)
	other := writeFile(t, dir, "other.json", connectorJSON)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"rest without a URL":    {[]string{pg, "--dry-run", "--import-offset"}, "migrate.kafka_connect.offsets_unreachable"},
		"file without a path":   {[]string{pg, "--dry-run", "--import-offset", "--offsets-from", "file"}, "migrate.kafka_connect.offsets_unreachable"},
		"topic without brokers": {[]string{pg, "--dry-run", "--import-offset", "--offsets-from", "topic"}, "migrate.kafka_connect.offsets_unreachable"},
		"unknown source":        {[]string{pg, "--dry-run", "--import-offset", "--offsets-from", "kafka"}, "migrate.kafka_connect.offsets_unreachable"},
		"no postgres connector": {[]string{other, "--dry-run", "--import-offset", "--offsets-from", "file", "--offsets-file", "x"}, "migrate.input_unrecognized"},
		"offset file has none":  {[]string{pg, "--dry-run", "--import-offset", "--offsets-from", "file", "--offsets-file", writeFile(t, dir, "none.json", `{"offsets":[]}`)}, "migrate.kafka_connect.offset_not_found"},
	} {
		t.Run(name, func(t *testing.T) {
			r := execute(t, "", tc.args...)
			is.New(t).Equal(reasonOf(r.err), tc.want)
		})
	}
}

// A Debezium config that would drop its slot on stop is a cutover refusal:
// the dry run reports it blocking, and neither --accept-gaps nor naming its
// code accepts it, because it is not a gap in the translation (invariant 3).
func TestImportOffset_PreflightRefusal_NeverAccepted(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	cfg := strings.Replace(pgConnectorJSON, `"snapshot.mode": "never",`, `"snapshot.mode": "never", "slot.drop.on.stop": "true",`, 1)
	p := writeFile(t, dir, "pg.json", cfg)
	of := offsetsFile(t, dir, goodOffset)
	base := []string{p, "--dry-run", "--import-offset", "--offsets-from", "file", "--offsets-file", of}

	for _, extra := range [][]string{
		nil,
		{"--accept-gaps"},
		{"--accept-gaps", "--accept-gap-code", "migrate.kafka_connect.slot_drop_on_stop", "--accept-gap-code", "kc.offsets_not_migrated"},
	} {
		r := execute(t, "", append(append([]string{}, base...), extra...)...)
		is.NoErr(r.err)
		code, recorded := cecdysis.ResultExitCode(r.cmd)
		is.True(recorded && code == exitcode.Validation)
		is.True(strings.Contains(r.stdout, "migrate.kafka_connect.slot_drop_on_stop"))
	}
	r := execute(t, "", append(base, "--accept-gaps")...)
	is.True(strings.Contains(r.stdout, "not a gap and --accept-gaps does not accept it"))
}
