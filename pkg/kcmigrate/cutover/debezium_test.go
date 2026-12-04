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

package cutover

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/jackc/pglogrepl"
	"github.com/matryer/is"
)

func ptr[T any](v T) *T { return &v }

// Invariant 3: Debezium is stopped only when both its committed lsn_commit and
// its slot have passed C.
func TestPassed(t *testing.T) {
	c := pglogrepl.LSN(0x1000)
	for name, tc := range map[string]struct {
		lc, flush *pglogrepl.LSN
		want      bool
	}{
		"both at C":           {ptr(c), ptr(c), true},
		"both past C":         {ptr(c + 1), ptr(c + 9), true},
		"lsn_commit behind C": {ptr(c - 1), ptr(c + 9), false},
		"slot behind C":       {ptr(c + 9), ptr(c - 1), false},
		"no lsn_commit yet":   {nil, ptr(c + 9), false},
		"no flush position":   {ptr(c + 9), nil, false},
		"neither":             {nil, nil, false},
		"lsn_commit zero":     {ptr(pglogrepl.LSN(0)), ptr(c), false},
	} {
		t.Run(name, func(t *testing.T) {
			is.New(t).Equal(passed(tc.lc, tc.flush, c), tc.want)
		})
	}
}

// Never two writers: a connector this cutover stopped is refused when it runs.
func TestCheckNoTwoWriters(t *testing.T) {
	is := is.New(t)
	is.NoErr(checkNoTwoWriters("inv", connectrest.Status{State: "STOPPED"}, true))
	is.NoErr(checkNoTwoWriters("inv", connectrest.Status{}, false)) // deleted
	is.Equal(reason(checkNoTwoWriters("inv", connectrest.Status{State: "RUNNING"}, true)), "migrate.kafka_connect.connector_running")
	is.Equal(reason(checkNoTwoWriters("inv", connectrest.Status{State: "PAUSED", Tasks: []connectrest.Task{{ID: 0, State: "RUNNING"}}}, true)), "migrate.kafka_connect.connector_running")
	is.Equal(reason(checkNoTwoWriters("inv", connectrest.Status{State: "STOPPED", Tasks: []connectrest.Task{{ID: 0, State: "RUNNING"}}}, true)), "migrate.kafka_connect.connector_running")
}

// The identity re-check after the stop: the only two checks that can still fail.
func TestCheckStopped_Table(t *testing.T) {
	c := pglogrepl.LSN(0x1000)
	slot := func(flush, restart pglogrepl.LSN) *SlotRow {
		return &SlotRow{Name: "dbz", ConfirmedFlush: &flush, RestartLSN: &restart}
	}
	for name, tc := range map[string]struct {
		lc   pglogrepl.LSN
		slot *SlotRow
		want string // refusal code, "" for none
		warn bool
	}{
		"F == Lc == C":        {c, slot(c, c-0x10), "", false},
		"F == Lc past C":      {c + 0x100, slot(c+0x100, c), "", false},
		"F past Lc warns":     {c + 0x100, slot(c+0x200, c), "", true},
		"lsn_commit behind C": {c - 1, slot(c+0x100, c), "migrate.kafka_connect.identity_mismatch", false},
		"slot behind C":       {c + 0x100, slot(c-1, c-9), "migrate.kafka_connect.identity_mismatch", false},
		"slot gone":           {c + 0x100, nil, "migrate.kafka_connect.identity_mismatch", false},
		"slot lost":           {c + 0x100, func() *SlotRow { s := slot(c, c); s.WALStatus = "lost"; return s }(), "migrate.kafka_connect.identity_mismatch", false},
		"slot has no restart": {c + 0x100, &SlotRow{ConfirmedFlush: ptr(c)}, "migrate.kafka_connect.identity_mismatch", false},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			obs, err := checkStopped(tc.lc, tc.slot, c)
			if tc.want != "" {
				is.Equal(reason(err), tc.want)
				return
			}
			is.NoErr(err)
			is.Equal(len(obs.Warnings) > 0, tc.warn)
			is.Equal(obs.FStop, *tc.slot.ConfirmedFlush)
			is.Equal(obs.RStop, *tc.slot.RestartLSN)
		})
	}
}

func TestStopMethodFor(t *testing.T) {
	is := is.New(t)
	for v, want := range map[string]string{
		"4.0.0": "stop", "3.9.1": "stop", "3.5.0": "stop", "3.5.2": "stop", "3.4.1": "delete", "3.0.0": "delete", "2.8.0": "delete",
		"": "delete", "x": "delete", "3": "delete", "3.x.1": "delete",
	} {
		is.Equal(StopMethodFor(v), want)
	}
}

// The saved config never carries a secret in clear, and keeps a config-provider
// reference, which holds none.
func TestRedactConfig(t *testing.T) {
	is := is.New(t)
	in := map[string]string{
		"database.password": "hunter2", "database.user": "dbz", "database.hostname": "db",
		"x.secret": "s3", "ref.password": "${file:/etc/pw:pw}", "empty.password": "",
	}
	out := redactConfig(in)
	is.Equal(out["database.password"], "<redacted>")
	is.Equal(out["x.secret"], "<redacted>")
	is.Equal(out["ref.password"], "${file:/etc/pw:pw}")
	is.Equal(out["empty.password"], "")
	is.Equal(out["database.user"], "dbz")
	is.Equal(out["database.hostname"], "db")
	for _, v := range out {
		is.True(!strings.Contains(v, "hunter2") && v != "s3")
	}
	is.Equal(in["database.password"], "hunter2") // the input is not modified
}

func TestCutoverTimeoutMessage_NamesWhatToDo(t *testing.T) {
	is := is.New(t)
	err := cutoverTimeout(0x1000, nil, ptr(pglogrepl.LSN(0x900)), 0)
	is.Equal(reason(err), "migrate.kafka_connect.cutover_timeout")
	is.True(strings.Contains(err.Error(), "none")) // no lsn_commit yet
	is.True(strings.Contains(suggestion(err), "two separate transactions"))
	is.True(strings.Contains(suggestion(err), "nothing was stopped"))
}

// Only a Kafka Connect ${provider:[path:]key} reference is kept. Anything else,
// including a literal that merely looks like one, is a secret.
func TestRedactConfig_OnlyStrictReferencesSurvive(t *testing.T) {
	keep := []string{
		"${file:/etc/secrets/db.properties:password}", "${env:DB_PASSWORD}", "${directory:/run/secrets:db-pass}",
		"${file:pw.properties:pw}",
	}
	redact := []string{
		"${actual-password}", "${password}", "${}", "${:}", "${env:}", "${env}", "${evil:x}", "${vault:secret/x}",
		"${ENV:X}", "p${env:X}", "${env:X}p", " ${env:X}", "${env:X} ", "${env:A}${env:B}", "${env:a:b:c}",
		"${env:a b}", "${env:a}}", "${env:a${env:b}}", "$${env:X}", "${file:/p:k}x", "${env:a\nb}", "hunter2$",
		"${file:../../etc/passwd:" + strings.Repeat("a", 3) + "}x",
	}
	for _, v := range keep {
		got := redactConfig(map[string]string{"database.password": v})
		is.New(t).Equal(got["database.password"], v)
	}
	for _, v := range redact {
		got := redactConfig(map[string]string{"database.password": v, "x.secret": v, "ssl.key.password": v})
		for k, g := range got {
			if g != secretRedacted {
				t.Errorf("%s=%q was kept as %q", k, v, g)
			}
		}
	}
}

// Invariant 3: a delete-style stop reached on a resume (the journal says
// "delete"; this run has no way to read the offset after it) is refused before
// the worker is asked anything, let alone told to delete the connector.
func TestStopDebezium_DeleteNeedsTheTopicReader_OnResume(t *testing.T) {
	var reqs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	cl, err := connectrest.New(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	is := is.New(t)
	j := &Journal{Pipeline: "p", Step: StepStopping, Debezium: JournalDebezium{Connector: "c", StopMethod: stopMethodDelete}}
	p := &Prepared{Journal: j, params: Params{Pipeline: "p", Connector: "c", JournalDir: t.TempDir()}}
	_, err = p.stopDebezium(context.Background(), DebeziumParams{Connect: cl, StopConnector: true})
	is.Equal(reason(err), "migrate.kafka_connect.offsets_unreachable")
	is.True(strings.Contains(err.Error(), "deleting"))
	is.Equal(reqs.Load(), int32(0))
	is.Equal(j.Step, StepStopping)
}
