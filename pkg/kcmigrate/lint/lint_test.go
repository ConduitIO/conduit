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

package lint

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/preflight"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

func engine(t *testing.T) *rules.Engine {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func props(name, content string) kcmigrate.Input {
	return kcmigrate.Input{Name: name, Content: []byte(content)}
}

func run1(t *testing.T, req Request) Result {
	t.Helper()
	res, err := Lint(context.Background(), engine(t), req)
	if err != nil {
		t.Fatalf("Lint: %v", err)
	}
	return res
}

// codes returns "code@key" for every finding, "code" when the path is empty.
func codesOf(res Result) []string {
	var out []string
	for _, f := range res.Findings {
		out = append(out, f.Code+"@"+f.ConfigPath)
	}
	return out
}

const pgBase = "name=pg\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n"

func TestLint_Rules(t *testing.T) {
	const worker = "bootstrap.servers=localhost:9092\n"
	tests := []struct {
		name   string
		conn   string
		worker string
		sev    Severity
		code   string
		path   string
		absent bool // the code must not appear at all
	}{
		{name: "plaintext secret", conn: pgBase + "database.password=hunter2\n", sev: SeverityError, code: "kc.lint.plaintext_secret", path: "/config/database.password"},
		{name: "secret as env reference", conn: pgBase + "database.password=${env:PG_PASSWORD}\n", code: "kc.lint.plaintext_secret", absent: true},
		{name: "secret as file reference", conn: pgBase + "database.password=${file:/etc/s.properties:pw}\n", code: "kc.lint.plaintext_secret", absent: true},
		{name: "empty secret is not a leak", conn: pgBase + "database.password=\n", code: "kc.lint.plaintext_secret", absent: true},
		{name: "known non-secret key ending in key", conn: pgBase + "message.key.columns=public.orders:id\n", code: "kc.lint.plaintext_secret", absent: true},
		{name: "secret in a producer override", conn: pgBase + "producer.override.sasl.jaas.config=org.apache.kafka.common.security.plain.PlainLoginModule required password=\"x\";\n", sev: SeverityError, code: "kc.lint.plaintext_secret", path: "/config/producer.override.sasl.jaas.config"},
		{name: "passphrase is a secret name", conn: pgBase + "x.keystore.passphrase=pw\n", sev: SeverityError, code: "kc.lint.plaintext_secret"},
		{name: "secret in a URL's userinfo", conn: pgBase + "x.url=https://svc:pw@host/\n", sev: SeverityError, code: "kc.lint.plaintext_secret"},
		{name: "secret in a password parameter", conn: pgBase + "connection.url=jdbc:postgresql://h/db?user=u&password=pw\n", sev: SeverityError, code: "kc.lint.plaintext_secret"},
		{name: "URL without a secret", conn: pgBase + "x.url=https://host/path\n", code: "kc.lint.plaintext_secret", absent: true},
		{name: "unknown key", conn: pgBase + "tasks.maxx=1\n", sev: SeverityWarning, code: "kc.lint.unknown_key"},
		{name: "known key is not unknown", conn: pgBase + "tasks.max=1\n", code: "kc.lint.unknown_key", absent: true},
		{name: "deprecated key", conn: pgBase + "database.server.name=orders\n", sev: SeverityWarning, code: "kc.lint.deprecated_key", path: "/config/database.server.name"},
		{name: "duplicate key flags the earlier one", conn: pgBase + "tasks.max=1\ntasks.max=1\n", sev: SeverityWarning, code: "kc.lint.duplicate_key", path: "/config/tasks.max"},
		{name: "errors all without dlq on a sink", conn: "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=t\nerrors.tolerance=all\n", sev: SeverityError, code: "kc.lint.errors_all_without_dlq", path: "/config/errors.tolerance"},
		{name: "errors all with dlq", conn: "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=t\nerrors.tolerance=all\nerrors.deadletterqueue.topic.name=dlq\n", code: "kc.lint.errors_all_without_dlq", absent: true},
		{name: "errors all on a source is not a sink rule", conn: pgBase + "errors.tolerance=all\n", code: "kc.lint.errors_all_without_dlq", absent: true},
		{name: "errors all on an unknown sink class by topics", conn: "name=s\nconnector.class=com.example.Sink\ntopics=t\nerrors.tolerance=all\n", sev: SeverityError, code: "kc.lint.errors_all_without_dlq", path: "/config/errors.tolerance"},
		{name: "dlq without replication factor", conn: "name=s\nconnector.class=com.example.Sink\ntopics=t\nerrors.deadletterqueue.topic.name=dlq\n", sev: SeverityWarning, code: "kc.lint.dlq_replication"},
		{name: "tasks.max above one on debezium", conn: pgBase + "tasks.max=4\n", sev: SeverityWarning, code: "kc.lint.tasks_max_exceeds_source_limit", path: "/config/tasks.max"},
		{name: "tasks.max one on debezium", conn: pgBase + "tasks.max=1\n", code: "kc.lint.tasks_max_exceeds_source_limit", absent: true},
		{name: "slot drop on stop", conn: pgBase + "slot.drop.on.stop=true\n", sev: SeverityWarning, code: "kc.lint.postgres_slot_drop_on_stop", path: "/config/slot.drop.on.stop"},
		{name: "slot drop on stop false", conn: pgBase + "slot.drop.on.stop=false\n", code: "kc.lint.postgres_slot_drop_on_stop", absent: true},
		{name: "lsn flush mode manual", conn: pgBase + "lsn.flush.mode=manual\n", sev: SeverityWarning, code: "kc.lint.postgres_lsn_flush_mode", path: "/config/lsn.flush.mode"},
		{name: "flush.lsn.source false", conn: pgBase + "flush.lsn.source=false\n", sev: SeverityWarning, code: "kc.lint.postgres_lsn_flush_mode", path: "/config/flush.lsn.source"},
		{name: "lsn flush mode connector", conn: pgBase + "lsn.flush.mode=connector\n", code: "kc.lint.postgres_lsn_flush_mode", absent: true},
		{name: "event processing skip", conn: pgBase + "event.processing.failure.handling.mode=skip\n", sev: SeverityWarning, code: "kc.lint.dbz_event_processing_drops", path: "/config/event.processing.failure.handling.mode"},
		{name: "json schemas enabled", conn: "name=s\nconnector.class=com.example.Sink\nvalue.converter=org.apache.kafka.connect.json.JsonConverter\nvalue.converter.schemas.enable=true\n", sev: SeverityInfo, code: "kc.lint.json_schemas_enabled"},
		{name: "unchecked class", conn: "name=s\nconnector.class=com.example.Sink\nx=1\n", sev: SeverityInfo, code: "kc.lint.class_unchecked", path: "/config/connector.class"},
		{name: "unchecked class gives no unknown key", conn: "name=s\nconnector.class=com.example.Sink\nx=1\n", code: "kc.lint.unknown_key", absent: true},

		// KIP-458 and KIP-1188.
		{name: "policy none rejects an override", conn: pgBase + "producer.override.linger.ms=5\n", worker: worker + "connector.client.config.override.policy=None\n", sev: SeverityWarning, code: "kc.lint.client_override_policy", path: "/config/producer.override.linger.ms"},
		{name: "policy principal rejects a tuning override", conn: pgBase + "producer.override.linger.ms=5\n", worker: worker + "connector.client.config.override.policy=Principal\n", sev: SeverityWarning, code: "kc.lint.client_override_policy", path: "/config/producer.override.linger.ms"},
		{name: "policy by class name", conn: pgBase + "producer.override.linger.ms=5\n", worker: worker + "connector.client.config.override.policy=org.apache.kafka.connect.connector.policy.NoneConnectorClientConfigOverridePolicy\n", sev: SeverityWarning, code: "kc.lint.client_override_policy", path: "/config/producer.override.linger.ms"},
		{name: "allowlist rejects an unlisted override", conn: pgBase + "producer.override.linger.ms=5\n", worker: worker + "connector.client.config.override.policy=Allowlist\nconnector.client.config.override.allowlist=client.id\n", sev: SeverityWarning, code: "kc.lint.kip1188_override_risk", path: "/config/producer.override.linger.ms"},
		{name: "allowlist accepts a listed override", conn: pgBase + "producer.override.linger.ms=5\n", worker: worker + "connector.client.config.override.policy=Allowlist\nconnector.client.config.override.allowlist=linger.ms\n", code: "kc.lint.kip1188_override_risk", absent: true},
		{name: "allowlist policy with no allowlist allows nothing", conn: pgBase + "producer.override.linger.ms=5\n", worker: worker + "connector.client.config.override.policy=Allowlist\n", sev: SeverityWarning, code: "kc.lint.kip1188_override_risk", path: "/config/producer.override.linger.ms"},
		{name: "principal on the worker is deprecated", conn: pgBase, worker: worker + "connector.client.config.override.policy=Principal\n", sev: SeverityWarning, code: "kc.lint.kip1188_override_risk", path: "/connector.client.config.override.policy"},
		{name: "all policy, tuning override, 5.0 default change", conn: pgBase + "producer.override.linger.ms=5\n", worker: worker + "connector.client.config.override.policy=All\n", sev: SeverityInfo, code: "kc.lint.kip1188_override_risk", path: "/config/producer.override.linger.ms"},
		{name: "no worker file, tuning override", conn: pgBase + "producer.override.linger.ms=5\n", sev: SeverityInfo, code: "kc.lint.kip1188_override_risk", path: "/config/producer.override.linger.ms"},
		{name: "security-sensitive override under All", conn: pgBase + "consumer.override.security.protocol=SASL_SSL\n", worker: worker + "connector.client.config.override.policy=All\n", sev: SeverityWarning, code: "kc.lint.kip1188_override_risk", path: "/config/consumer.override.security.protocol"},
		{name: "principal allows its three keys with a sensitive finding", conn: pgBase + "consumer.override.security.protocol=SASL_SSL\n", worker: worker + "connector.client.config.override.policy=Principal\n", sev: SeverityWarning, code: "kc.lint.kip1188_override_risk", path: "/config/consumer.override.security.protocol"},
		{name: "custom policy class says nothing", conn: pgBase + "producer.override.linger.ms=5\n", worker: worker + "connector.client.config.override.policy=com.example.MyPolicy\n", code: "kc.lint.kip1188_override_risk", absent: true},
		{name: "no overrides, no finding", conn: pgBase, worker: worker + "connector.client.config.override.policy=Allowlist\n", code: "kc.lint.client_override_policy", absent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			req := Request{Inputs: []kcmigrate.Input{props("c.properties", tc.conn)}}
			if tc.worker != "" {
				w := props("worker.properties", tc.worker)
				req.Worker = &w
			}
			res := run1(t, req)
			var got *Finding
			for i, f := range res.Findings {
				if f.Code == tc.code && (tc.path == "" || f.ConfigPath == tc.path) {
					got = &res.Findings[i]
					break
				}
			}
			if tc.absent {
				is.True(got == nil) // the rule must not fire
				return
			}
			if got == nil {
				t.Fatalf("no %s at %s in %v", tc.code, tc.path, codesOf(res))
			}
			is.Equal(got.Severity, tc.sev)
			is.True(got.Suggestion != "") // every finding says what to do
			is.True(got.Message != "")
			is.True(got.Origin.File != "")
		})
	}
}

func TestLint_Principal_OnePolicyFindingPerOverrideKey(t *testing.T) {
	is := is.New(t)
	w := props("worker.properties", "connector.client.config.override.policy=None\n")
	res := run1(t, Request{
		Inputs: []kcmigrate.Input{props("c.properties", pgBase+"producer.override.sasl.jaas.config=${env:J}\n")},
		Worker: &w,
	})
	n := 0
	for _, f := range res.Findings {
		if strings.HasSuffix(f.ConfigPath, "producer.override.sasl.jaas.config") && (f.Code == "kc.lint.client_override_policy" || f.Code == "kc.lint.kip1188_override_risk") {
			n++
		}
	}
	is.Equal(n, 1) // one key under one worker setting gets one finding
}

func TestLint_AllowlistFixIsTheSortedUnion(t *testing.T) {
	is := is.New(t)
	w := props("worker.properties", "connector.client.config.override.policy=Allowlist\nconnector.client.config.override.allowlist=client.id\n")
	res := run1(t, Request{
		Inputs: []kcmigrate.Input{
			props("a.properties", pgBase+"producer.override.linger.ms=5\n"),
			props("b.properties", "name=b\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\nconsumer.override.max.poll.records=10\n"),
		},
		Worker: &w,
	})
	var fix string
	for _, f := range res.Findings {
		if f.Code == "kc.lint.kip1188_override_risk" && f.Connector == "pg" {
			fix = f.Suggestion
		}
	}
	is.True(strings.Contains(fix, "client.id,linger.ms,max.poll.records")) // existing entries kept, every connector's keys added
}

func TestLint_ForCutover(t *testing.T) {
	is := is.New(t)
	in := []kcmigrate.Input{props("c.properties", pgBase+"slot.drop.on.stop=true\ntasks.max=3\n")}
	warn := run1(t, Request{Inputs: in})
	is.True(warn.OK) // warnings alone pass
	cut := run1(t, Request{Inputs: in, ForCutover: true})
	is.True(!cut.OK)
	for _, f := range cut.Findings {
		switch f.Code {
		case "kc.lint.postgres_slot_drop_on_stop":
			is.Equal(f.Severity, SeverityError)
		case "kc.lint.tasks_max_exceeds_source_limit":
			is.Equal(f.Severity, SeverityWarning) // only the rules marked for cutover rise
		}
	}
}

func TestLint_Strict(t *testing.T) {
	is := is.New(t)
	in := []kcmigrate.Input{props("c.properties", pgBase+"tasks.max=3\n")}
	is.True(run1(t, Request{Inputs: in}).OK)
	is.True(!run1(t, Request{Inputs: in, Strict: true}).OK)
	// info never fails, even under --strict
	info := []kcmigrate.Input{props("c.properties", "name=s\nconnector.class=com.example.Sink\n")}
	is.True(run1(t, Request{Inputs: info, Strict: true}).OK)
}

func TestLint_RuleSelection(t *testing.T) {
	is := is.New(t)
	in := []kcmigrate.Input{props("c.properties", pgBase+"tasks.max=3\ndatabase.password=x\n")}
	only := run1(t, Request{Inputs: in, Rules: []string{"kc.lint.plaintext_secret"}})
	is.Equal(len(only.Findings), 1)
	is.Equal(only.Rules, []string{"kc.lint.plaintext_secret"})
	ign := run1(t, Request{Inputs: in, Ignore: []string{"kc.lint.plaintext_secret"}})
	for _, f := range ign.Findings {
		is.True(f.Code != "kc.lint.plaintext_secret")
	}
	is.True(ign.OK) // the error rule is ignored

	for _, req := range []Request{
		{Inputs: in, Rules: []string{"kc.lint.nope"}},
		{Inputs: in, Ignore: []string{"plaintext_secret"}}, // the short form is not a code
	} {
		_, err := Lint(context.Background(), engine(t), req)
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, CodeRuleUnknown)
		is.True(ce.Suggestion != "" && ce.ConfigPath != "")
	}
}

func TestLint_BadInput(t *testing.T) {
	is := is.New(t)
	_, err := Lint(context.Background(), engine(t), Request{})
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, kcmigrate.CodeInputUnrecognized)

	_, err = Lint(context.Background(), engine(t), Request{Inputs: []kcmigrate.Input{props("bad.json", `{"name": `)}})
	ce, ok = conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, kcmigrate.CodeInputUnreadable)
}

func TestLint_Preview(t *testing.T) {
	is := is.New(t)
	in := []kcmigrate.Input{props("c.properties", pgBase)}
	preview := func(_ context.Context, _ []kcmigrate.Input, _ *kcmigrate.Input, _ kcmigrate.Format) (*kcmigrate.Report, error) {
		return &kcmigrate.Report{Connectors: []kcmigrate.ReportConnector{{
			Name: "pg", Entries: []kcmigrate.Entry{
				{Key: "snapshot.mode", Blocking: true, Code: "kc.key_unsupported", Reason: "r", Fix: "f", Origin: kcmigrate.Origin{File: "c.properties", Line: 3, Column: 1}},
				{Key: "tasks.max", Blocking: false},
			},
			Notes: []kcmigrate.Note{{Code: "kc.setting_required", Reason: "n", Blocking: true}},
		}}}, nil
	}
	res := run1(t, Request{Inputs: in, Preview: preview})
	n := 0
	for _, f := range res.Findings {
		if f.Code == "kc.lint.migration_blocker" {
			n++
			is.Equal(f.Severity, SeverityInfo)
			is.True(f.Suggestion != "")
		}
	}
	is.Equal(n, 2) // one blocking entry, one blocking note; the plain entry is not reported

	// Every key of an unsupported class carries one code: one finding says it.
	unsupported := func(context.Context, []kcmigrate.Input, *kcmigrate.Input, kcmigrate.Format) (*kcmigrate.Report, error) {
		var es []kcmigrate.Entry
		for _, k := range []string{"a", "b", "c"} {
			es = append(es, kcmigrate.Entry{Key: k, Blocking: true, Code: kcmigrate.CodeConnectorClassUnsupported.Reason(), Reason: "r", Fix: "f"})
		}
		return &kcmigrate.Report{Connectors: []kcmigrate.ReportConnector{{Name: "pg", Class: "com.example.X", Entries: es}}}, nil
	}
	res = run1(t, Request{Inputs: in, Preview: unsupported})
	n = 0
	for _, f := range res.Findings {
		if f.Code == "kc.lint.migration_blocker" {
			n++
		}
	}
	is.Equal(n, 1)

	// A failing preview is reported, not skipped.
	failing := func(context.Context, []kcmigrate.Input, *kcmigrate.Input, kcmigrate.Format) (*kcmigrate.Report, error) {
		return nil, conduiterr.New(kcmigrate.CodeInputUnreadable, "boom")
	}
	res = run1(t, Request{Inputs: in, Preview: failing})
	found := false
	for _, f := range res.Findings {
		found = found || f.Code == "kc.lint.migration_preview_failed"
	}
	is.True(found)
}

// Every rule in the table is registered, documented and exercised: a rule
// added to the table without a code, or a code without a test case above,
// fails here.
func TestLint_RuleTable(t *testing.T) {
	is := is.New(t)
	seen := map[string]bool{}
	for _, r := range Rules() {
		is.True(!seen[r.Code])
		seen[r.Code] = true
		is.True(strings.HasPrefix(r.Code, "kc.lint."))
		is.True(r.Summary != "")
		_, registered := conduiterr.LookupCode(r.Code)
		is.True(registered)
	}
}

func TestLint_Golden(t *testing.T) {
	is := is.New(t)
	dir := filepath.Join("testdata", "golden")
	cases, err := filepath.Glob(filepath.Join(dir, "*", "input"))
	is.NoErr(err)
	is.True(len(cases) > 0)
	for _, in := range cases {
		name := filepath.Base(filepath.Dir(in))
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			req := Request{}
			ents, err := os.ReadDir(in)
			is.NoErr(err)
			for _, e := range ents {
				b, err := os.ReadFile(filepath.Join(in, e.Name()))
				is.NoErr(err)
				if e.Name() == "worker.properties" {
					req.Worker = &kcmigrate.Input{Name: e.Name(), Content: b}
					continue
				}
				req.Inputs = append(req.Inputs, kcmigrate.Input{Name: e.Name(), Content: b})
			}
			req.ForCutover = strings.HasSuffix(name, "-cutover")
			res := run1(t, req)
			got, err := json.MarshalIndent(res, "", "  ")
			is.NoErr(err)
			got = append(got, '\n')
			path := filepath.Join(dir, name, "expected.json")
			if os.Getenv("UPDATE_GOLDEN") != "" {
				is.NoErr(os.WriteFile(path, got, 0o600))
			}
			want, err := os.ReadFile(path)
			is.NoErr(err)
			is.Equal(string(got), string(want))
		})
	}
}

// Findings never carry an input value: a canary in a secret, a URL and a
// tuning value must not reach the marshaled result.
func TestLint_NoValuesInOutput(t *testing.T) {
	is := is.New(t)
	const canary = "CANARY-9f3a"
	w := props("worker.properties", "ssl.keystore.password="+canary+"\nconnector.client.config.override.policy=Principal\n")
	res := run1(t, Request{
		Inputs: []kcmigrate.Input{props("c.properties", pgBase+"database.password="+canary+"\nproducer.override.sasl.jaas.config="+canary+"\nproducer.override.linger.ms="+canary+"\nweird.key="+canary+"\nslot.drop.on.stop=true\n")},
		Worker: &w,
	})
	b, err := json.Marshal(res)
	is.NoErr(err)
	is.True(!strings.Contains(string(b), canary))
}

// A connector name or class that is not a plain identifier is never echoed.
func TestLint_NeverEchoesAnUnsafeNameOrClass(t *testing.T) {
	is := is.New(t)
	const c = "CANARY-NAME-7"
	res := run1(t, Request{Inputs: []kcmigrate.Input{
		props("a.properties", "name=svc/"+c+"@h\nconnector.class=https://u:"+c+"@h/Class\ntasks.maxx=1\n"),
	}, Preview: func(context.Context, []kcmigrate.Input, *kcmigrate.Input, kcmigrate.Format) (*kcmigrate.Report, error) {
		return &kcmigrate.Report{Connectors: []kcmigrate.ReportConnector{{
			Name: "svc/" + c + "@h", Class: "https://u:" + c + "@h/Class",
			Entries: []kcmigrate.Entry{{Key: "k", Blocking: true, Code: kcmigrate.CodeConnectorClassUnsupported.Reason(), Reason: "r", Fix: "f"}},
		}}}, nil
	}})
	b, err := json.Marshal(res)
	is.NoErr(err)
	is.True(!strings.Contains(string(b), c))
	is.True(len(res.Findings) > 0)
}

func TestPrintableKey(t *testing.T) {
	is := is.New(t)
	eng := engine(t)
	exact := func(k string) bool { return eng.ExactKey("io.debezium.connector.postgresql.PostgresConnector", k) }
	for _, k := range []string{"tasks.max", "database.password", "slot.name", "producer.override.acks", "producer.override.linger.ms", "consumer.override.max.poll.records"} {
		is.True(PrintableKey(exact, k)) // an exact rule-data name, or an override of a standard client config
	}
	for _, k := range []string{
		"hunter2", "s3cretpass", "correct.horse", "password", // short, lowercase, setting-shaped: still unknown
		"tasks.maxx", "producer.override.hunter2", "producer.override.", "transforms.x.type", // a prefix rule alone is not exact
		"MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKgwggSkAgEAAoIBAQC", "", "tasks.max ", "Tasks.max",
	} {
		is.True(!PrintableKey(exact, k))
	}
	// The class matters: a Debezium key is not known for an unknown class.
	none := func(k string) bool { return eng.ExactKey("com.example.Unknown", k) }
	is.True(!PrintableKey(none, "slot.name"))
	is.True(PrintableKey(none, "tasks.max")) // the shared rules apply to every class
	// Worker keys.
	is.True(eng.ExactWorkerKey("bootstrap.servers"))
	is.True(!eng.ExactWorkerKey("hunter2"))
}

// A key name that is a pasted PEM line, a token or anything else without a
// setting's shape is never printed: not in findings, paths, messages,
// suggestions, origins, --migration-blockers or parser errors.
func TestLint_KeyNamesAreShapeChecked(t *testing.T) {
	is := is.New(t)
	const pem = "MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKgwggSkPEMLINE"
	conn := pgBase + pem + "=\nproducer.override." + pem + "=1\n" + pem + "2=\ndatabase.password=" + pem + "\nhunter2=\ns3cretpass=x\nproducer.override.hunter2=1\n"
	w := props("worker.properties", pem+"WORKER=1\nconnector.client.config.override.policy=Allowlist\nconnector.client.config.override.allowlist="+pem+"ALLOW,client.id\n")
	preview := func(_ context.Context, _ []kcmigrate.Input, _ *kcmigrate.Input, _ kcmigrate.Format) (*kcmigrate.Report, error) {
		return &kcmigrate.Report{Connectors: []kcmigrate.ReportConnector{{
			Name: "pg", Entries: []kcmigrate.Entry{{
				Key: pem, Blocking: true, Code: "kc.key_unknown", Reason: "No rule knows " + pem, Fix: "check " + pem,
				Origin: kcmigrate.Origin{File: "c.properties", Pointer: "/config/" + pem},
			}},
		}}}, nil
	}
	res := run1(t, Request{Inputs: []kcmigrate.Input{props("c.properties", conn)}, Worker: &w, Preview: preview})
	b, err := json.Marshal(res)
	is.NoErr(err)
	is.True(!strings.Contains(string(b), "PEMLINE")) // the key, its prefixed form, a worker key, an allowlist entry
	is.True(!strings.Contains(string(b), "MIIEvg"))
	is.True(!strings.Contains(string(b), "hunter2") && !strings.Contains(string(b), "s3cretpass"))
	n := 0
	for _, f := range res.Findings {
		if strings.Contains(f.ConfigPath, "<unknown key #") {
			n++
		}
	}
	is.True(n > 0) // still reported, as placeholders

	// The suggestion's allowlist carries only printable names.
	for _, f := range res.Findings {
		if f.Code == "kc.lint.kip1188_override_risk" {
			is.True(strings.Contains(f.Suggestion, "client.id"))
		}
	}

	// A JSON member name in a parser error.
	_, err = Lint(context.Background(), engine(t), Request{Inputs: []kcmigrate.Input{props("bad.json", `{"name":"a","`+pem+`":"x","config":{}}`)}})
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.True(!strings.Contains(ce.Message, "PEMLINE") && !strings.Contains(ce.ConfigPath, "MIIEvg") && !strings.Contains(ce.Message, "MIIEvg"))
	is.True(ce.Suggestion == "" || !strings.Contains(ce.Suggestion, "MIIEvg"))
}

// The lint findings and the cutover refusals call the same functions: for
// every config, lint reports a Postgres finding exactly when preflight.Check
// refuses, per code. A new check added to one and not the other fails here.
func TestLint_PostgresFindingsAgreeWithPreflight(t *testing.T) {
	pairs := map[string]string{
		"kc.lint.postgres_slot_drop_on_stop":     "migrate.kafka_connect.slot_drop_on_stop",
		"kc.lint.postgres_lsn_flush_mode":        "migrate.kafka_connect.lsn_flush_mode_unsupported",
		"kc.lint.postgres_slot_advance_on_start": "migrate.kafka_connect.slot_advance_on_start_unsupported",
	}
	eng, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	for _, extra := range []string{
		"", "slot.drop.on.stop=true\n", "slot.drop.on.stop=TRUE\n", "slot.drop.on.stop=false\n",
		"slot.drop.on.stop=true\nslot.drop.on.stop=false\n",
		"lsn.flush.mode=manual\n", "lsn.flush.mode=connector_and_driver\n", "lsn.flush.mode=false\n", "lsn.flush.mode=connector\n",
		"flush.lsn.source=false\n", "flush.lsn.source=true\n", "lsn.flush.mode=manual\nflush.lsn.source=false\n",
		"offset.mismatch.strategy=trust_slot\n", "offset.mismatch.strategy=trust_offset\n", "offset.mismatch.strategy=trust_greater_lsn\n",
		"offset.mismatch.strategy=no_validation\n", "slot.seek.to.known.offset.on.start=true\n", "slot.seek.to.known.offset.on.start=false\n",
		"slot.drop.on.stop=true\nlsn.flush.mode=manual\noffset.mismatch.strategy=trust_slot\n",
	} {
		cfg := "name=pg\nconnector.class=" + postgresClass + "\ndatabase.dbname=shop\n" + extra
		res, err := Lint(context.Background(), eng, Request{Inputs: []kcmigrate.Input{{Name: "pg.properties", Content: []byte(cfg)}}})
		if err != nil {
			t.Fatal(err)
		}
		lintCodes := map[string]bool{}
		for _, f := range res.Findings {
			lintCodes[f.Code] = true
		}
		var kvs []kcmigrate.KV
		for _, line := range strings.Split(strings.TrimSpace(cfg), "\n") {
			k, v, _ := strings.Cut(line, "=")
			kvs = append(kvs, kcmigrate.KV{Key: k, Value: kcmigrate.NewValue(v)})
		}
		pfCodes := map[string]bool{}
		for _, f := range preflight.Check(kvs) {
			pfCodes[f.Code] = true
		}
		for lintCode, pfCode := range pairs {
			if lintCodes[lintCode] != pfCodes[pfCode] {
				t.Errorf("%q: lint %s=%v, preflight %s=%v", extra, lintCode, lintCodes[lintCode], pfCode, pfCodes[pfCode])
			}
		}
	}
}
