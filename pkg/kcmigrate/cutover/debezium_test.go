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
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/goccy/go-json"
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

// Never two writers: after the handoff, a connector that is not STOPPED with
// no task is refused. PAUSED counts: its task can resume at any moment.
func TestCheckNoTwoWriters(t *testing.T) {
	is := is.New(t)
	is.NoErr(checkNoTwoWriters("inv", connectrest.Status{State: "STOPPED"}, true))
	is.NoErr(checkNoTwoWriters("inv", connectrest.Status{}, false)) // deleted
	is.Equal(reason(checkNoTwoWriters("inv", connectrest.Status{State: "PAUSED"}, true)), "migrate.kafka_connect.connector_running")
	is.Equal(reason(checkNoTwoWriters("inv", connectrest.Status{State: "RUNNING"}, true)), "migrate.kafka_connect.connector_running")
	is.Equal(reason(checkNoTwoWriters("inv", connectrest.Status{State: "PAUSED", Tasks: []connectrest.Task{{ID: 0, State: "RUNNING"}}}, true)), "migrate.kafka_connect.connector_running")
	is.Equal(reason(checkNoTwoWriters("inv", connectrest.Status{State: "STOPPED", Tasks: []connectrest.Task{{ID: 0, State: "RUNNING"}}}, true)), "migrate.kafka_connect.connector_running")
}

// Invariant 3: only a worker that can stop a connector and keep it (Kafka
// 3.5+) is accepted; an older one, or a version that cannot be compared, is
// refused.
func TestCheckStopSupported(t *testing.T) {
	is := is.New(t)
	for _, v := range []string{
		"3.5.0", "3.5.2", "3.9.1", "4.0.0", "4.1.0", "10.0.0",
		// Confluent Platform 7.y ships Kafka 3.y. Observed on
		// confluentinc/cp-kafka-connect 7.5.0: GET / {"version":"7.5.0-ccs"},
		// PUT /connectors/hb/stop 204, then STOPPED with tasks [] and
		// GET /config 200 (round 9 on #3591).
		"7.5.0-ccs", "7.5.3-ccs", "7.9.0-ccs",
	} {
		is.NoErr(checkStopSupported(v))
	}
	for _, v := range []string{
		"3.4.1", "3.4.0", "3.0.0", "2.8.2", // older than 3.5: stop by DELETE only
		"", "x", "3", "3.5", "3.x.1", " 3.5.0", "3.5.0-SNAPSHOT", // missing or unparseable
		// Observed on cp-kafka-connect 7.4.0: GET / {"version":"7.4.0-ccs"},
		// PUT /connectors/{name}/stop 404 (round 9 on #3591).
		"7.4.0-ccs", "7.0.1-ccs", "6.2.0-ccs",
		// Not checked against a real worker, or another vendor's suffix.
		"8.0.0-ccs", "7.5.0-ce", "7.5.0-ccs-1", "7.5-ccs", "3.6.0-ccs", "3.6.0-redhat-00001",
	} {
		err := checkStopSupported(v)
		is.Equal(reason(err), "migrate.kafka_connect.stop_unsupported")
		is.True(strings.Contains(err.Error(), "3.5 or later"))
		is.True(strings.Contains(suggestion(err), "Nothing was created or stopped"))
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
	err := cutoverTimeout(0x1000, nil, ptr(pglogrepl.LSN(0x900)), 0, false)
	is.Equal(reason(err), "migrate.kafka_connect.cutover_timeout")
	is.True(strings.Contains(err.Error(), "none")) // no lsn_commit yet
	is.True(strings.Contains(suggestion(err), "two separate transactions"))
	is.True(strings.Contains(suggestion(err), "nothing was stopped"))
	// The marker rule: the flag, the heartbeat, the prefix.
	is.True(strings.Contains(suggestion(err), "--emit-cutover-marker"))
	is.True(strings.Contains(suggestion(err), "heartbeat.interval.ms"))
	is.True(strings.Contains(suggestion(err), MarkerPrefix))
	is.True(strings.Contains(suggestion(err), "heartbeat.action.query"))
	err = cutoverTimeout(0x1000, nil, nil, 0, true)
	is.True(strings.Contains(suggestion(err), "Markers were written"))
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

// versionWorker is an httptest Kafka Connect worker that answers GET / with
// version and counts every other request.
func versionWorker(t *testing.T, version string) (url string, others *atomic.Int32) {
	t.Helper()
	others = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/" {
			_, _ = fmt.Fprintf(w, `{"version":%q}`, version)
			return
		}
		others.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, others
}

// Invariant 3: Prepare refuses a worker older than Kafka 3.5, one whose
// version cannot be compared, and one it cannot reach, before it connects to
// Postgres (the URL here has nothing listening) or asks the worker anything
// else.
func TestPrepare_RefusesAWorkerThatCannotStop(t *testing.T) {
	is := is.New(t)
	for _, v := range []string{"3.4.1", "", "7.4.0-ccs"} {
		u, others := versionWorker(t, v)
		_, err := Prepare(context.Background(), Params{Pipeline: "p", Connector: "c", ConduitSlot: "cdc", DebeziumSlot: "dbz", ConnectURL: u, PGURL: "postgres://127.0.0.1:1/x", JournalDir: t.TempDir()})
		if v == "" {
			is.Equal(reason(err), "migrate.kafka_connect.offsets_unreachable") // no version in the answer
		} else {
			is.Equal(reason(err), "migrate.kafka_connect.stop_unsupported")
		}
		is.Equal(others.Load(), int32(0))
	}
	_, err := Prepare(context.Background(), Params{Pipeline: "p", Connector: "c", ConduitSlot: "cdc", DebeziumSlot: "dbz", PGURL: "postgres://127.0.0.1:1/x", JournalDir: t.TempDir()})
	is.Equal(reason(err), "migrate.kafka_connect.offsets_unreachable") // no --connect-url
	// A 3.5+ worker passes the gate and Prepare goes on to Postgres.
	u, _ := versionWorker(t, "3.5.0")
	_, err = Prepare(context.Background(), Params{Pipeline: "p", Connector: "c", ConduitSlot: "cdc", DebeziumSlot: "dbz", ConnectURL: u, PGURL: "postgres://127.0.0.1:1/x", JournalDir: t.TempDir()})
	is.Equal(reason(err), "migrate.kafka_connect.postgres_unreachable")
}

// Invariant 3: the restart check (design doc 20261204, "A setting changed and
// reverted before the pass"). Both reads of a step must see a walsender, the
// same one, and at the pass the one Prepare journalled. backend_start tells a
// reused pid apart.
func TestDecideWalsender(t *testing.T) {
	is := is.New(t)
	w := func(pid int32, start string) *WalsenderIdentity {
		return &WalsenderIdentity{PID: pid, BackendStart: start}
	}
	a := w(7, "2026-12-05 10:00:00+00")
	is.NoErr(decideWalsender("c", "at Prepare", nil, a, w(7, "2026-12-05 10:00:00+00")))
	is.NoErr(decideWalsender("c", "at the pass", a, a, a))

	for name, tc := range map[string]struct {
		recorded, first, second *WalsenderIdentity
		reason                  string
	}{
		"none at the first read":        {nil, nil, a, "migrate.kafka_connect.connector_not_streaming"},
		"none at the second read":       {nil, a, nil, "migrate.kafka_connect.connector_not_streaming"},
		"none at the pass":              {a, nil, nil, "migrate.kafka_connect.connector_not_streaming"},
		"restarted during Prepare":      {nil, a, w(8, "2026-12-05 10:00:01+00"), "migrate.kafka_connect.connector_changed"},
		"restarted before the pass":     {a, w(8, "x"), w(8, "x"), "migrate.kafka_connect.connector_changed"},
		"restarted during the pass":     {a, a, w(8, "x"), "migrate.kafka_connect.connector_changed"},
		"pid reused by a later backend": {a, w(7, "2026-12-05 10:05:00+00"), w(7, "2026-12-05 10:05:00+00"), "migrate.kafka_connect.connector_changed"},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			err := decideWalsender("c", "at the pass", tc.recorded, tc.first, tc.second)
			is.Equal(reason(err), tc.reason)
			is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
		})
	}
}

// Invariant 3: the failure-mode refusals (design doc 20261204, "Preflight
// refusals", Decision 5 (a)). Each setting under which Debezium can skip a
// record and still move its offset is refused, and so is a config without
// producer.override.acks. Values are read as Kafka Connect and Debezium read
// them: trimmed, any case.
func TestCheckFailureModes(t *testing.T) {
	ok := map[string]string{keyProducerOverrideAcks: "all"}
	with := func(kv ...string) map[string]string {
		m := maps.Clone(ok)
		for i := 0; i < len(kv); i += 2 {
			if kv[i+1] == "<unset>" {
				delete(m, kv[i])
				continue
			}
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	for name, tc := range map[string]struct {
		cfg  map[string]string
		bad  bool
		want string
	}{
		"defaults with the override":        {ok, false, ""},
		"acks -1":                           {with(keyProducerOverrideAcks, "-1"), false, ""},
		"acks ALL, padded":                  {with(keyProducerOverrideAcks, " ALL "), false, ""},
		"tolerance none, mode fail":         {with(keyErrorsTolerance, "None", keyFailureMode, "FAIL", keyFailureModeLegacy, "fail"), false, ""},
		"no override (Decision 5 (a))":      {with(keyProducerOverrideAcks, "<unset>"), true, "is not set"},
		"acks 0":                            {with(keyProducerOverrideAcks, "0"), true, `producer.override.acks="0"`},
		"acks 1":                            {with(keyProducerOverrideAcks, "1"), true, `producer.override.acks="1"`},
		"acks empty":                        {with(keyProducerOverrideAcks, ""), true, `producer.override.acks=""`},
		"errors.tolerance all":              {with(keyErrorsTolerance, "all"), true, `errors.tolerance="all"`},
		"errors.tolerance empty":            {with(keyErrorsTolerance, ""), true, `errors.tolerance=""`},
		"failure mode warn":                 {with(keyFailureMode, "warn"), true, keyFailureMode},
		"failure mode skip":                 {with(keyFailureMode, "skip"), true, keyFailureMode},
		"legacy failure mode skip":          {with(keyFailureModeLegacy, "skip"), true, keyFailureModeLegacy},
		"legacy warn under a new-name fail": {with(keyFailureMode, "fail", keyFailureModeLegacy, "warn"), true, keyFailureModeLegacy},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			err := checkFailureModes(tc.cfg)
			if !tc.bad {
				is.NoErr(err)
				return
			}
			is.Equal(reason(err), "migrate.kafka_connect.failure_skips_records")
			is.True(strings.Contains(err.Error(), tc.want))
			// The fix names the defaults and both policies that reject the
			// override, and offers no opt-in.
			for _, s := range []string{"errors.tolerance=none", "event.processing.failure.handling.mode=fail", "producer.override.acks=all", "None", "Principal", "no opt-in"} {
				is.True(strings.Contains(suggestion(err), s))
			}
		})
	}
	// Every bad setting is named at once.
	err := checkFailureModes(map[string]string{keyErrorsTolerance: "all", keyFailureMode: "skip"})
	is.New(t).True(strings.Contains(err.Error(), keyErrorsTolerance) && strings.Contains(err.Error(), keyFailureMode) && strings.Contains(err.Error(), "is not set"))
}

// "Refused with the policy named" (review of 2f952677): when the override is
// missing, the worker is asked whether it would accept it, and its answer,
// which names the policy, goes into the refusal. A worker that cannot be
// asked leaves the refusal and its fix text as they are.
func TestRefuseFailureModes_NamesThePolicy(t *testing.T) {
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/connector-plugins/io.debezium.connector.postgresql.PostgresConnector/config/validate" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"name":"io.debezium.connector.postgresql.PostgresConnector","error_count":1,"groups":[],"configs":[` +
			`{"definition":{"name":"producer.override.acks"},"value":{"name":"producer.override.acks","value":"all","recommended_values":[],"errors":["The 'None' policy does not allow 'acks' to be overridden in the connector configuration."],"visible":true}},` +
			`{"definition":{"name":"slot.name"},"value":{"name":"slot.name","value":"dbz","errors":[],"visible":true}}]}`))
	}))
	cl, err := connectrest.New(srv.URL, nil)
	is := is.New(t)
	is.NoErr(err)
	cfg := map[string]string{"connector.class": "io.debezium.connector.postgresql.PostgresConnector", "slot.name": "dbz"}
	err = refuseFailureModes(context.Background(), cl, "inv", cfg)
	is.Equal(reason(err), "migrate.kafka_connect.failure_skips_records")
	is.True(strings.Contains(err.Error(), "The 'None' policy does not allow 'acks'"))
	is.True(strings.Contains(suggestion(err), "connector.client.config.override.policy=All"))
	is.Equal(gotBody["producer.override.acks"], "all")
	is.Equal(gotBody["name"], "inv")
	_, mutated := cfg["producer.override.acks"]
	is.True(!mutated) // the connector's config is not changed

	// The worker cannot be asked: still refused, fix text intact.
	srv.Close()
	err = refuseFailureModes(context.Background(), cl, "inv", cfg)
	is.Equal(reason(err), "migrate.kafka_connect.failure_skips_records")
	is.True(strings.Contains(err.Error(), "could not be checked"))
	is.True(strings.Contains(suggestion(err), "Principal"))

	// A wrong value other than the acks override is refused without asking.
	is.Equal(reason(refuseFailureModes(context.Background(), cl, "inv", map[string]string{keyProducerOverrideAcks: "all", keyErrorsTolerance: "all"})), "migrate.kafka_connect.failure_skips_records")
}

// Markers can end the wait only with logical messages (not decoderbufs) and
// either a heartbeat or a prefix Debezium does not exclude (premise (c)).
func TestCheckMarkerSupported(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg    map[string]string
		plugin string
		ok     bool
	}{
		"heartbeat, prefix excluded (case C)":      {map[string]string{keyHeartbeatInterval: "1000", keyMessagePrefixExclude: `conduit\.migrate\.cutover`}, "pgoutput", true},
		"heartbeat, prefix allowed (case B)":       {map[string]string{keyHeartbeatInterval: "1000"}, "pgoutput", true},
		"no heartbeat, prefix allowed (case D2)":   {map[string]string{}, "pgoutput", true},
		"heartbeat 0, other prefix excluded":       {map[string]string{keyHeartbeatInterval: "0", keyMessagePrefixExclude: `other\..*`}, "pgoutput", true},
		"no heartbeat, prefix in the include list": {map[string]string{keyMessagePrefixInclude: `conduit\..*`}, "pgoutput", true},
		"no heartbeat, prefix excluded":            {map[string]string{keyMessagePrefixExclude: `conduit\.migrate\.cutover`}, "pgoutput", false},
		"no heartbeat, prefix excluded by .*":      {map[string]string{keyHeartbeatInterval: "0", keyMessagePrefixExclude: ".*"}, "pgoutput", false},
		"no heartbeat, prefix not included":        {map[string]string{keyMessagePrefixInclude: "other"}, "pgoutput", false},
		"no heartbeat, untranslatable pattern":     {map[string]string{keyMessagePrefixExclude: `\p{Alpha}+`}, "pgoutput", false},
		"no heartbeat, unparsable heartbeat":       {map[string]string{keyHeartbeatInterval: "soon", keyMessagePrefixExclude: ".*"}, "pgoutput", false},
		"decoderbufs":                              {map[string]string{keyHeartbeatInterval: "1000"}, pluginDecoderbufs, false},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			err := checkMarkerSupported(tc.cfg, tc.plugin)
			if tc.ok {
				is.NoErr(err)
				return
			}
			is.Equal(reason(err), "migrate.kafka_connect.cutover_marker_unsupported")
			is.True(strings.Contains(suggestion(err), "heartbeat.action.query"))
		})
	}
}

// Invariant 4: the handoff is complete only when Debezium is STOPPED with no
// task and its slot has no walsender; who stopped it does not matter.
func TestDecideHandoff(t *testing.T) {
	is := is.New(t)
	task := []connectrest.Task{{ID: 0, State: "RUNNING"}}
	released, held, gone := &SlotRow{}, &SlotRow{Active: true}, (*SlotRow)(nil)
	is.Equal(decideHandoff(connectrest.Status{State: "STOPPED"}, true, released), handoffDone)
	is.Equal(decideHandoff(connectrest.Status{State: "STOPPED"}, true, gone), handoffDone) // Debezium's slot dropped: forward is fine
	is.Equal(decideHandoff(connectrest.Status{State: "STOPPED", Tasks: task}, true, released), handoffWait)
	is.Equal(decideHandoff(connectrest.Status{State: "STOPPED"}, true, held), handoffWait)
	is.Equal(decideHandoff(connectrest.Status{State: "RUNNING", Tasks: task}, true, released), handoffWait)
	is.Equal(decideHandoff(connectrest.Status{State: "PAUSED"}, true, released), handoffWait) // a paused task can resume
	is.Equal(decideHandoff(connectrest.Status{State: "FAILED"}, true, released), handoffWait)
	is.Equal(decideHandoff(connectrest.Status{}, false, released), handoffGone)
}

func TestDecideConfigUnchanged(t *testing.T) {
	is := is.New(t)
	is.NoErr(decideConfigUnchanged(false, "c", nil))
	err := decideConfigUnchanged(false, "c", []string{"table.include.list", "slot.name"})
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.True(strings.Contains(err.Error(), "table.include.list, slot.name"))
	is.True(strings.Contains(suggestion(err), "Nothing was stopped"))
	err = decideConfigUnchanged(true, "c", []string{"snapshot.mode"})
	is.Equal(reason(err), "migrate.kafka_connect.connector_changed")
	is.True(strings.Contains(suggestion(err), "Debezium is stopped"))
	is.True(strings.Contains(suggestion(err), "nothing is lost"))
}
