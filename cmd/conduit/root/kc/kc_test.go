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

package kc

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/testutils"
	"github.com/conduitio/conduit/pkg/conduit/exitcode"
	"github.com/conduitio/ecdysis"
	json "github.com/goccy/go-json"
	"github.com/matryer/is"
	"github.com/spf13/cobra"
)

type run struct {
	cmd    *cobra.Command
	stdout string
	err    error
}

func execute(t *testing.T, cmd ecdysis.Command, stdin string, args ...string) run {
	t.Helper()
	switch c := cmd.(type) {
	case *LintCommand:
		c.stdin = strings.NewReader(stdin)
	case *DiffCommand:
		c.stdin = strings.NewReader(stdin)
	}
	cobraCmd := ecdysis.New(ecdysis.WithDecorators(cecdysis.CommandWithResultDecorator{})).MustBuildCobraCommand(cmd)
	var out bytes.Buffer
	cobraCmd.SetOut(&out)
	cobraCmd.SetErr(&out)
	cobraCmd.SetArgs(args)
	executed, err := cobraCmd.ExecuteC()
	return run{cmd: executed, stdout: out.String(), err: err}
}

func lintRun(t *testing.T, stdin string, args ...string) run {
	t.Helper()
	return execute(t, &LintCommand{}, stdin, args...)
}

func diffRun(t *testing.T, args ...string) run {
	t.Helper()
	return execute(t, &DiffCommand{}, "", args...)
}

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// exit is the process exit code: a classified hard error's, or the one the
// decorator recorded for a domain failure.
func (r run) exit() int {
	if r.err != nil {
		return exitcode.ExitCode(r.err)
	}
	if code, ok := cecdysis.ResultExitCode(r.cmd); ok {
		return code
	}
	return 0
}

type envelope struct {
	Command string          `json:"command"`
	OK      bool            `json:"ok"`
	Summary json.RawMessage `json:"summary"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code       string `json:"code"`
		Message    string `json:"message"`
		Suggestion string `json:"suggestion"`
		ConfigPath string `json:"configPath"`
	} `json:"error"`
}

func (r run) envelope(t *testing.T) envelope {
	t.Helper()
	is := is.New(t)
	is.NoErr(testutils.ValidateEnvelope([]byte(r.stdout)))
	var env envelope
	is.NoErr(json.Unmarshal([]byte(r.stdout), &env))
	return env
}

const (
	pg      = "name=orders\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n"
	avroSet = "key.converter=io.confluent.connect.avro.AvroConverter\nvalue.converter=io.confluent.connect.avro.AvroConverter\n"
)

func TestLint_JSONEnvelopeAndExitCodes(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	bad := write(t, dir, "bad.properties", pg+"database.password=literal\n")
	clean := write(t, dir, "clean.properties", pg+"database.password=${env:PW}\n")

	r := lintRun(t, "", bad, "--json")
	is.NoErr(r.err)
	env := r.envelope(t)
	is.Equal(env.Command, "kc.lint")
	is.True(!env.OK)
	is.True(env.Error == nil) // findings are not a hard error
	is.Equal(r.exit(), exitcode.Validation)
	var res struct {
		LintVersion int `json:"lintVersion"`
		Findings    []struct {
			Code, Severity, ConfigPath, Suggestion string
			Origin                                 struct{ File string }
		}
	}
	is.NoErr(json.Unmarshal(env.Result, &res))
	is.Equal(res.LintVersion, 1)
	is.Equal(res.Findings[0].Code, "kc.lint.plaintext_secret")
	is.Equal(res.Findings[0].ConfigPath, "/config/database.password")
	is.Equal(res.Findings[0].Origin.File, "bad.properties")
	is.True(res.Findings[0].Suggestion != "")

	r = lintRun(t, "", clean, "--json")
	is.NoErr(r.err)
	is.True(r.envelope(t).OK)
	is.Equal(r.exit(), exitcode.OK)

	// A warning passes, and fails under --strict.
	warn := write(t, dir, "warn.properties", pg+"tasks.max=3\n")
	is.Equal(lintRun(t, "", warn).exit(), exitcode.OK)
	is.Equal(lintRun(t, "", warn, "--strict").exit(), exitcode.Validation)
	// ... and --ignore silences the rule.
	is.Equal(lintRun(t, "", warn, "--strict", "--ignore", "kc.lint.tasks_max_exceeds_source_limit").exit(), exitcode.OK)
}

func TestLint_HumanOutput(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	p := write(t, dir, "orders.properties", pg+"database.password=pw-CANARY-7\n")
	r := lintRun(t, "", p, "--no-color")
	is.NoErr(r.err)
	for _, want := range []string{"orders", "kc.lint.plaintext_secret", "/config/database.password", "orders.properties:3:1:", "→", "Summary:", "Fix the errors above"} {
		is.True(strings.Contains(r.stdout, want))
	}
	is.True(!strings.Contains(r.stdout, "CANARY")) // never the value
}

func TestLint_StdinDirectoryAndWorker(t *testing.T) {
	is := is.New(t)
	r := lintRun(t, pg+"tasks.max=3\n", "-", "--json")
	is.NoErr(r.err)
	is.True(strings.Contains(r.stdout, "stdin"))

	dir := t.TempDir()
	write(t, dir, "in/a.properties", pg+"producer.override.linger.ms=5\n")
	w := write(t, dir, "worker.properties", "connector.client.config.override.policy=None\n")
	r = lintRun(t, "", filepath.Join(dir, "in"), "--worker", w, "--json")
	is.NoErr(r.err)
	is.True(strings.Contains(r.stdout, "kc.lint.client_override_policy"))
}

func TestLint_MigrationBlockersAreOptIn(t *testing.T) {
	is := is.New(t)
	p := write(t, t.TempDir(), "orders.properties", pg)
	is.True(!strings.Contains(lintRun(t, "", p, "--json").stdout, "migration_blocker"))
	is.True(strings.Contains(lintRun(t, "", p, "--json", "--migration-blockers").stdout, "migration_blocker"))
}

func TestLint_HardErrors(t *testing.T) {
	dir := t.TempDir()
	good := write(t, dir, "g.properties", pg)
	bad := write(t, dir, "b.json", `{"name":`)
	for _, tc := range []struct {
		name string
		args []string
		code string
	}{
		{"no input", []string{"--json"}, "migrate.input_unrecognized"},
		{"missing file", []string{filepath.Join(dir, "nope"), "--json"}, "migrate.input_unreadable"},
		{"bad json", []string{bad, "--json"}, "migrate.input_unreadable"},
		{"unknown rule", []string{good, "--rule", "kc.lint.nope", "--json"}, "kc.lint.rule_unknown"},
		{"bad format", []string{good, "--format", "xml", "--json"}, "migrate.input_unrecognized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			r := lintRun(t, "", tc.args...)
			is.True(r.err != nil)
			env := r.envelope(t)
			is.True(!env.OK && env.Error != nil)
			is.Equal(env.Error.Code, tc.code)
			is.True(env.Error.Suggestion != "") // every error says what to do
			is.Equal(r.exit(), exitcode.Validation)
		})
	}
}

func TestDiff_JSONEnvelopeAndFailOn(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	o := write(t, dir, "old/orders.properties", pg+"slot.name=a\npoll.interval.ms=1\n")
	n := write(t, dir, "new/orders.properties", pg+"slot.name=b\npoll.interval.ms=2\n")

	r := diffRun(t, o, n, "--json")
	is.NoErr(r.err)
	env := r.envelope(t)
	is.Equal(env.Command, "kc.diff")
	is.True(env.OK) // a diff is a report
	is.Equal(r.exit(), exitcode.OK)
	var res struct {
		DiffVersion int `json:"diffVersion"`
		Connectors  []struct {
			Name, Status string
			Changes      []struct{ Key, Class, Code string }
		}
		Registry any `json:"registry"`
	}
	is.NoErr(json.Unmarshal(env.Result, &res))
	is.Equal(res.DiffVersion, 1)
	is.Equal(len(res.Connectors[0].Changes), 2)
	is.True(res.Registry == nil) // no registry flag, no registry section

	r = diffRun(t, o, n, "--json", "--fail-on", "identity")
	is.NoErr(r.err)
	is.True(!r.envelope(t).OK)
	is.Equal(r.exit(), exitcode.Validation)

	is.Equal(diffRun(t, o, o, "--fail-on", "any").exit(), exitcode.OK)

	r = diffRun(t, o, n, "--no-color")
	for _, want := range []string{"orders  changed", "kc.diff.identity_changed", "/config/slot.name", `changed from "a" to "b"`, "Summary:"} {
		is.True(strings.Contains(r.stdout, want))
	}
}

func TestDiff_HardErrors(t *testing.T) {
	dir := t.TempDir()
	o := write(t, dir, "o.properties", pg)
	for _, tc := range []struct {
		name string
		args []string
		code string
		exit int
	}{
		{"one input", []string{o, "--json"}, "migrate.input_unrecognized", exitcode.Validation},
		{"both stdin", []string{"-", "-", "--json"}, "migrate.input_unreadable", exitcode.Validation},
		{"bad fail-on", []string{o, o, "--fail-on", "all", "--json"}, "kc.diff.fail_on_invalid", exitcode.Validation},
		{"missing side", []string{o, filepath.Join(dir, "nope"), "--json"}, "migrate.input_unreadable", exitcode.Validation},
		{"schema without registry", []string{o, o, "--schema", "a=b", "--json"}, "kc.diff.registry_url_invalid", exitcode.Validation},
		{"url with credentials", []string{o, o, "--registry-url", "https://u:pw@r:8081", "--json"}, "kc.diff.registry_url_invalid", exitcode.Validation},
		{"literal registry auth", []string{o, o, "--registry-url", "http://r:8081", "--registry-auth", "user:secretpw", "--json"}, "kc.diff.registry_auth_invalid", exitcode.Validation},
		{"unset auth variable", []string{o, o, "--registry-url", "http://r:8081", "--registry-auth", "${KC_TEST_UNSET_VAR}", "--json"}, "kc.diff.registry_auth_invalid", exitcode.Validation},
		{"bad schema arg", []string{o, o, "--registry-url", "http://r:8081", "--schema", "nofile", "--json"}, "kc.diff.schema_invalid", exitcode.Validation},
		{"unreadable schema", []string{o, o, "--registry-url", "http://r:8081", "--schema", "s=" + filepath.Join(dir, "nope.avsc"), "--json"}, "kc.diff.schema_invalid", exitcode.Validation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			r := diffRun(t, tc.args...)
			is.True(r.err != nil)
			env := r.envelope(t)
			is.True(env.Error != nil)
			is.Equal(env.Error.Code, tc.code)
			is.True(env.Error.Suggestion != "")
			is.Equal(r.exit(), tc.exit)
			is.True(!strings.Contains(r.stdout, "secretpw") && !strings.Contains(r.stdout, ":pw@")) // no credential echoed
		})
	}
}

// fakeRegistry: orders-value is at version 2 with BACKWARD; a schema file
// containing BREAKING is incompatible.
func fakeRegistry(auth *string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*auth = r.Header.Get("Authorization")
		p := r.URL.EscapedPath()
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/subjects/orders-"):
			_, _ = w.Write([]byte(`{"version":2}`))
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/config/"):
			_, _ = w.Write([]byte(`{"compatibilityLevel":"BACKWARD"}`))
		case r.Method == http.MethodPost && p == "/compatibility/subjects/orders-value/versions/latest":
			b := new(bytes.Buffer)
			_, _ = b.ReadFrom(r.Body)
			if strings.Contains(b.String(), "BREAKING") {
				_, _ = w.Write([]byte(`{"is_compatible":false,"messages":["field removed"]}`))
				return
			}
			_, _ = w.Write([]byte(`{"is_compatible":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error_code":40401}`))
		}
	})
}

func TestDiff_Registry(t *testing.T) {
	is := is.New(t)
	var auth string
	srv := httptest.NewServer(fakeRegistry(&auth))
	defer srv.Close()
	t.Setenv("KC_TEST_REGISTRY_AUTH", "svc:pa55")

	dir := t.TempDir()
	conn := "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=orders\n" + avroSet
	o := write(t, dir, "old/s.properties", conn)
	n := write(t, dir, "new/s.properties", conn)
	good := write(t, dir, "good.avsc", `{"type":"string"}`)
	broken := write(t, dir, "broken.avsc", "BREAKING")
	common := []string{o, n, "--registry-url", srv.URL, "--registry-auth", "${KC_TEST_REGISTRY_AUTH}", "--json"}

	r := diffRun(t, append(common, "--schema", "orders-value="+good)...)
	is.NoErr(r.err)
	env := r.envelope(t)
	is.True(env.OK)
	is.Equal(auth, "Basic c3ZjOnBhNTU=") // user:password becomes Basic auth
	is.True(!strings.Contains(r.stdout, "pa55") && !strings.Contains(r.stdout, "c3ZjOnBhNTU"))
	is.True(strings.Contains(r.stdout, `"compatibility": "BACKWARD"`) || strings.Contains(r.stdout, `"compatibility":"BACKWARD"`))

	r = diffRun(t, append(common, "--schema", "orders-value="+broken)...)
	is.NoErr(r.err)
	is.True(!r.envelope(t).OK)
	is.Equal(r.exit(), exitcode.Validation)
	is.True(strings.Contains(r.stdout, "kc.diff.schema_incompatible"))

	// A subject the registry does not have is information, not a failure.
	r = diffRun(t, append(common, "--schema", "unknown-value="+good)...)
	is.NoErr(r.err)
	is.True(r.envelope(t).OK)
	is.True(strings.Contains(r.stdout, "kc.diff.subject_not_registered"))
}

func TestDiff_RegistryDownIsExit3(t *testing.T) {
	dir := t.TempDir()
	conn := "name=s\nconnector.class=io.confluent.connect.s3.S3SinkConnector\ntopics=orders\n" + avroSet
	o := write(t, dir, "o.properties", conn)

	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{{"unavailable", 503, "kc.diff.registry_unreachable"}, {"unauthorized", 401, "kc.diff.registry_rejected"}} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
			defer srv.Close()
			r := diffRun(t, o, o, "--registry-url", srv.URL, "--json")
			is.True(r.err != nil)
			env := r.envelope(t)
			is.True(!env.OK && env.Error != nil)
			is.Equal(env.Error.Code, tc.code)
			is.True(env.Error.Suggestion != "" && env.Error.ConfigPath != "")
			is.Equal(r.exit(), exitcode.Environment) // never a pass, never exit 0
		})
	}

	is := is.New(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	r := diffRun(t, o, o, "--registry-url", url, "--json")
	is.True(r.err != nil)
	is.Equal(r.envelope(t).Error.Code, "kc.diff.registry_unreachable")
	is.Equal(r.exit(), exitcode.Environment)
}

func TestDiff_SecretsNeverPrinted(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	o := write(t, dir, "o.properties", pg+"database.password=CANARY-one\n")
	n := write(t, dir, "n.properties", pg+"database.password=CANARY-two\n")
	for _, args := range [][]string{{o, n}, {o, n, "--json"}} {
		r := diffRun(t, args...)
		is.True(!strings.Contains(r.stdout, "CANARY"))
	}
}

func TestKC_GroupListsBothCommands(t *testing.T) {
	is := is.New(t)
	cmd := ecdysis.New(ecdysis.WithDecorators(cecdysis.CommandWithResultDecorator{})).MustBuildCobraCommand(&KCCommand{})
	var names []string
	for _, c := range cmd.Commands() {
		names = append(names, c.Name())
	}
	is.Equal(names, []string{"diff", "lint"})
}

func TestDiff_NeverPrintsAnUnclassifiedValue(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	oldC, newC := pg, pg
	for _, k := range []string{"gcs.credentials.json", "keyfile", "headers", "x.unknown.setting", "producer.override.ssl.keystore.key", "transforms.x.headers", "driver.url", "connection.url", "connection.parameters", "value.converter.basic.auth.user.info", "topics", "name"} {
		oldC += k + "=Authorization: Bearer CANARY-" + k + "-OLD\n"
		newC += k + "=Authorization: Bearer CANARY-" + k + "-NEW\n"
	}
	o := write(t, dir, "o.properties", oldC)
	n := write(t, dir, "n.properties", newC)
	for _, args := range [][]string{{o, n}, {o, n, "--json"}, {o, n, "--json", "--fail-on", "any"}} {
		is.True(!strings.Contains(diffRun(t, args...).stdout, "CANARY"))
	}
	// kc lint prints no value either, on a finding or a hard error.
	for _, args := range [][]string{{n}, {n, "--json"}, {n, "--rule", "kc.lint.nope", "--json"}} {
		is.True(!strings.Contains(lintRun(t, "", args...).stdout, "CANARY"))
	}
}

// Key names are input: a PEM pasted without continuation lines makes each
// base64 line a key name.
func TestKeyNamesAreNeverPrinted(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	pem := "MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKgwggSkPEMLINE"
	conn := pg + pem + "=\nproducer.override." + pem + "2=1\nhunter2=\ns3cretpass=x\n"
	o := write(t, dir, "o.properties", pg+pem+"=\n")
	n := write(t, dir, "n.properties", conn)
	js := write(t, dir, "c.json", `{"name":"orders","config":{"connector.class":"x","`+pem+`3":"v"}}`)
	bad := write(t, dir, "bad.json", `{"name":"orders","`+pem+`4":"v","config":{}}`)
	w := write(t, dir, "w.properties", pem+"5=1\n")
	for _, args := range [][]string{
		{n}, {n, "--json"}, {n, "--migration-blockers", "--json"}, {js, "--json"}, {n, "--worker", w, "--json"}, {bad, "--json"},
	} {
		out := lintRun(t, "", args...).stdout
		is.True(!strings.Contains(out, "PEMLINE") && !strings.Contains(out, "MIIEvg") && !strings.Contains(out, "hunter2") && !strings.Contains(out, "s3cretpass"))
	}
	for _, args := range [][]string{{o, n}, {o, n, "--json"}, {o, n, "--json", "--fail-on", "any"}, {js, js, "--json"}, {o, bad, "--json"}} {
		out := diffRun(t, args...).stdout
		is.True(!strings.Contains(out, "PEMLINE") && !strings.Contains(out, "MIIEvg") && !strings.Contains(out, "hunter2") && !strings.Contains(out, "s3cretpass"))
	}
	r := diffRun(t, o, n, "--json")
	is.True(strings.Contains(r.stdout, "unknown key #")) // reported, as a placeholder
}
