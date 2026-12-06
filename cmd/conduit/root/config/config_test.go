// Copyright © 2024 Meroxa, Inc.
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

package config

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/testutils"
	runcmd "github.com/conduitio/conduit/cmd/conduit/root/run"
	"github.com/conduitio/ecdysis"
	json "github.com/goccy/go-json"
	"github.com/matryer/is"
)

// newEcdysis builds commands with the decorator `conduit` wires for
// cecdysis.CommandWithResult (cmd/conduit/cli.Run), which supplies --json and
// the human rendering.
func newEcdysis() *ecdysis.Ecdysis {
	return ecdysis.New(ecdysis.WithDecorators(cecdysis.CommandWithResultDecorator{}))
}

func TestConfigWithFlags(t *testing.T) {
	testCases := []struct {
		name      string
		args      []string
		wantLines []string
	}{
		{
			name: "with flags (api, config, connectors, db, log)",
			args: []string{
				"--api.enabled=false",
				"--api.grpc.address", "localhost:9999",
				"--api.http.address", "localhost:8888",
				"--config.path", "/etc/conduit/config.yaml",
				"--connectors.path", "/opt/conduit/connectors",
				"--db.allowUnsyncedCommits=true",
				"--db.badger.path", "/var/lib/conduit/data.db",
				"--db.postgres.connection-string", "postgres://user:pass@localhost:5432/conduit",
				"--db.postgres.table", "my_conduit_store",
				"--db.sqlite.path", "/var/lib/conduit/conduit.sqlite",
				"--db.sqlite.table", "my_sqlite_store",
				"--db.type", "postgres",
				"--log.format", "json",
				"--log.level", "debug",
			},
			wantLines: []string{
				"config.path: /etc/conduit/config.yaml",
				"db.type: postgres",
				"db.allowUnsyncedCommits: true",
				"db.postgres.table: my_conduit_store",
				"db.sqlite.table: my_sqlite_store",
				"api.enabled: false",
				"api.http.address: localhost:8888",
				"api.grpc.address: localhost:9999",
				"log.level: debug",
				"log.format: json",
				"pipelines.exit-on-degraded: false",
				"pipelines.error-recovery.min-delay: 1s",
				"pipelines.error-recovery.max-delay: 10m0s",
				"pipelines.error-recovery.backoff-factor: 2",
				"pipelines.error-recovery.max-retries: -1",
				"pipelines.error-recovery.max-retries-window: 5m0s",
				"pipelines.error-recovery.max-same-record-retries: -1",
				"shutdown.timeout: 30s",
				"schema-registry.type: builtin",
				"preview.pipeline-arch-v2: false",
			},
		},
		{
			name: "with flags (pipelines, preview, processors, schema, dev)",
			args: []string{
				"--pipelines.error-recovery.backoff-factor", "5",
				"--pipelines.error-recovery.max-delay", "30m",
				"--pipelines.error-recovery.max-retries", "10",
				"--pipelines.error-recovery.max-retries-window", "15m",
				"--pipelines.error-recovery.min-delay", "5s",
				"--pipelines.exit-on-degraded=true",
				"--pipelines.path", "/var/lib/conduit/pipelines",
				"--preview.pipeline-arch-v2=true",
				"--processors.path", "/opt/conduit/processors",
				"--schema-registry.confluent.connection-string", "http://localhost:8888",
				"--schema-registry.type", "confluent",
				"--dev.blockprofile", "/tmp/block.prof",
				"--dev.cpuprofile", "/tmp/cpu.prof",
				"--dev.memprofile", "/tmp/mem.prof",
				"--dev.mutexprofile", "/tmp/mutex.prof",
			},
			wantLines: []string{
				"db.type: badger",
				"db.postgres.table: conduit_kv_store",
				"db.sqlite.table: conduit_kv_store",
				"api.enabled: true",
				"api.http.address: 127.0.0.1:8080",
				"api.grpc.address: 127.0.0.1:8084",
				"log.level: info",
				"log.format: cli",
				"processors.path: /opt/conduit/processors",
				"pipelines.path: /var/lib/conduit/pipelines",
				"pipelines.exit-on-degraded: true",
				"pipelines.error-recovery.min-delay: 5s",
				"pipelines.error-recovery.max-delay: 30m0s",
				"pipelines.error-recovery.backoff-factor: 5",
				"pipelines.error-recovery.max-retries: 10",
				"pipelines.error-recovery.max-retries-window: 15m0s",
				"pipelines.error-recovery.max-same-record-retries: -1",
				"schema-registry.type: confluent",
				"schema-registry.confluent.connection-string: http://localhost:8888",
				"preview.pipeline-arch-v2: true",
				"dev.cpuprofile: /tmp/cpu.prof",
				"dev.memprofile: /tmp/mem.prof",
				"dev.blockprofile: /tmp/block.prof",
				"dev.mutexprofile: /tmp/mutex.prof",
			},
		},
		{
			name: "default values (no flags)",
			args: []string{},
			wantLines: []string{
				"db.type: badger",
				"db.allowUnsyncedCommits: false",
				"db.postgres.table: conduit_kv_store",
				"db.sqlite.table: conduit_kv_store",
				"api.enabled: true",
				"api.http.address: 127.0.0.1:8080",
				"api.grpc.address: 127.0.0.1:8084",
				"log.level: info",
				"log.format: cli",
				"pipelines.exit-on-degraded: false",
				"pipelines.error-recovery.min-delay: 1s",
				"pipelines.error-recovery.max-delay: 10m0s",
				"pipelines.error-recovery.backoff-factor: 2",
				"pipelines.error-recovery.max-retries: -1",
				"pipelines.error-recovery.max-retries-window: 5m0s",
				"pipelines.error-recovery.max-same-record-retries: -1",
				"schema-registry.type: builtin",
				"preview.pipeline-arch-v2: false",
				// Host-egress ceiling is deny-all by default (the flag is
				// registered and reads false unless an operator opts in).
				"processors.egress.enabled: false",
				// Ambient credentials for built-in connectors are off by default.
				"connectors.ambient-credentials.enabled: false",
				"connectors.ambient-credentials.allow-proxy: false",
			},
		},
		{
			name: "ambient credentials flags",
			args: []string{
				"--connectors.ambient-credentials.enabled=true",
				"--connectors.ambient-credentials.allow-resources", "acme-ingest-prod",
				"--connectors.ambient-credentials.allow-resources", "acme-ingest-staging",
				"--connectors.ambient-credentials.allow-endpoints", "https://minio.internal:9000",
				"--connectors.ambient-credentials.allow-proxy=true",
			},
			wantLines: []string{
				"connectors.ambient-credentials.enabled: true",
				"connectors.ambient-credentials.allow-resources: [acme-ingest-prod acme-ingest-staging]",
				"connectors.ambient-credentials.allow-endpoints: [https://minio.internal:9000]",
				"connectors.ambient-credentials.allow-proxy: true",
			},
		},
		{
			name: "position reset flag (operator opt-in, pipeline IDs)",
			args: []string{
				"--pipelines.allow-position-reset=orders,billing",
				"--pipelines.allow-position-reset", "audit",
			},
			wantLines: []string{
				"pipelines.allow-position-reset: [orders billing audit]",
			},
		},
		{
			name: "egress ceiling flags",
			args: []string{
				"--processors.egress.enabled=true",
				"--processors.egress.allow", "api.openai.com",
				"--processors.egress.allow", "https://api.voyageai.com:443",
				"--processors.egress.secret-refs", "openai_api_key",
				"--processors.egress.timeout", "5s",
				"--processors.egress.max-response-bytes", "1048576",
			},
			wantLines: []string{
				"processors.egress.enabled: true",
				"processors.egress.allow: [api.openai.com https://api.voyageai.com:443]",
				"processors.egress.secret-refs: [openai_api_key]",
				"processors.egress.timeout: 5s",
				"processors.egress.max-response-bytes: 1048576",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)

			readFrom, writeTo, err := os.Pipe()
			is.NoErr(err)

			e := newEcdysis()
			cmd := e.MustBuildCobraCommand(&ConfigCommand{RunCmd: &runcmd.RunCommand{}})
			cmd.SetArgs(tc.args)
			cmd.SetOut(writeTo)
			cmd.SetErr(writeTo)

			err = cmd.Execute()
			is.NoErr(err)

			err = writeTo.Close()
			is.NoErr(err)

			var buf bytes.Buffer
			_, err = io.Copy(&buf, readFrom)
			is.NoErr(err)

			output := buf.String()
			is.True(output != "")

			outputLines := strings.Split(output, "\n")
			for _, line := range tc.wantLines {
				if !slices.Contains(outputLines, line) {
					t.Errorf("output does not contain expected line: %q", line)
				}
			}
		})
	}
}

// TestConfigAmbientCredentialsFromEnv checks the documented CONDUIT_* names of
// the ambient-credentials keys map to the config.
func TestConfigAmbientCredentialsFromEnv(t *testing.T) {
	is := is.New(t)
	t.Setenv("CONDUIT_CONNECTORS_AMBIENT_CREDENTIALS_ENABLED", "true")
	t.Setenv("CONDUIT_CONNECTORS_AMBIENT_CREDENTIALS_ALLOW_RESOURCES", "acme-ingest-prod")
	t.Setenv("CONDUIT_CONNECTORS_AMBIENT_CREDENTIALS_ALLOW_ENDPOINTS", "https://minio.internal:9000")
	t.Setenv("CONDUIT_CONNECTORS_AMBIENT_CREDENTIALS_ALLOW_PROXY", "true")

	readFrom, writeTo, err := os.Pipe()
	is.NoErr(err)
	e := newEcdysis()
	cmd := e.MustBuildCobraCommand(&ConfigCommand{RunCmd: &runcmd.RunCommand{}})
	cmd.SetArgs([]string{})
	cmd.SetOut(writeTo)
	cmd.SetErr(writeTo)
	is.NoErr(cmd.Execute())
	is.NoErr(writeTo.Close())
	var buf bytes.Buffer
	_, err = io.Copy(&buf, readFrom)
	is.NoErr(err)

	lines := strings.Split(buf.String(), "\n")
	for _, want := range []string{
		"connectors.ambient-credentials.enabled: true",
		"connectors.ambient-credentials.allow-resources: [acme-ingest-prod]",
		"connectors.ambient-credentials.allow-endpoints: [https://minio.internal:9000]",
		"connectors.ambient-credentials.allow-proxy: true",
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("output does not contain %q\n%s", want, buf.String())
		}
	}
}

// TestConfigRedactsAPIToken checks that `conduit config` never prints the API
// token, however it was supplied, while still showing that one is set. The
// token is read from the documented CONDUIT_API_TOKEN environment variable.
func TestConfigRedactsAPIToken(t *testing.T) {
	const secret = "0123456789abcdef-secret-token-value"
	for name, setup := range map[string]func(t *testing.T) []string{
		"env":  func(t *testing.T) []string { t.Setenv("CONDUIT_API_TOKEN", secret); return nil },
		"flag": func(*testing.T) []string { return []string{"--api.token", secret} },
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			args := setup(t)

			readFrom, writeTo, err := os.Pipe()
			is.NoErr(err)
			cmd := newEcdysis().MustBuildCobraCommand(&ConfigCommand{RunCmd: &runcmd.RunCommand{}})
			cmd.SetArgs(args)
			cmd.SetOut(writeTo)
			cmd.SetErr(writeTo)
			is.NoErr(cmd.Execute())
			is.NoErr(writeTo.Close())
			var buf bytes.Buffer
			_, err = io.Copy(&buf, readFrom)
			is.NoErr(err)

			out := buf.String()
			is.True(!strings.Contains(out, secret))
			is.True(slices.Contains(strings.Split(out, "\n"), "api.token: [redacted]"))
		})
	}
}

// TestConfigAllowUnsyncedCommitsFromFile: db.allowUnsyncedCommits is read from
// the config file under db: (issue #3470), not only from the flag.
func TestConfigAllowUnsyncedCommitsFromFile(t *testing.T) {
	is := is.New(t)

	path := filepath.Join(t.TempDir(), "conduit.yaml")
	is.NoErr(os.WriteFile(path, []byte("db:\n  allowUnsyncedCommits: true\n"), 0o600))

	readFrom, writeTo, err := os.Pipe()
	is.NoErr(err)
	e := newEcdysis()
	cmd := e.MustBuildCobraCommand(&ConfigCommand{RunCmd: &runcmd.RunCommand{}})
	cmd.SetArgs([]string{"--config.path", path})
	cmd.SetOut(writeTo)
	cmd.SetErr(writeTo)
	is.NoErr(cmd.Execute())
	is.NoErr(writeTo.Close())

	var buf bytes.Buffer
	_, err = io.Copy(&buf, readFrom)
	is.NoErr(err)
	is.True(slices.Contains(strings.Split(buf.String(), "\n"), "db.allowUnsyncedCommits: true"))
}

// TestConfigPositionResetFromEnvAndFile checks that the operator opt-in
// pipelines.allow-position-reset is settable through the environment variable
// and the config file key the runbook names, not only the flag.
func TestConfigPositionResetFromEnvAndFile(t *testing.T) {
	run := func(t *testing.T, args ...string) []string {
		t.Helper()
		is := is.New(t)
		readFrom, writeTo, err := os.Pipe()
		is.NoErr(err)
		e := newEcdysis()
		cmd := e.MustBuildCobraCommand(&ConfigCommand{RunCmd: &runcmd.RunCommand{}})
		cmd.SetArgs(args)
		cmd.SetOut(writeTo)
		cmd.SetErr(writeTo)
		is.NoErr(cmd.Execute())
		is.NoErr(writeTo.Close())
		var buf bytes.Buffer
		_, err = io.Copy(&buf, readFrom)
		is.NoErr(err)
		return strings.Split(buf.String(), "\n")
	}

	t.Run("env", func(t *testing.T) {
		t.Setenv("CONDUIT_PIPELINES_ALLOW_POSITION_RESET", "orders,billing")
		if !slices.Contains(run(t), "pipelines.allow-position-reset: [orders billing]") {
			t.Error("CONDUIT_PIPELINES_ALLOW_POSITION_RESET is not read")
		}
	})
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "conduit.yaml")
		is.New(t).NoErr(os.WriteFile(path, []byte("pipelines:\n  allow-position-reset:\n    - orders\n    - billing\n"), 0o600))
		if !slices.Contains(run(t, "--config.path", path), "pipelines.allow-position-reset: [orders billing]") {
			t.Error("pipelines.allow-position-reset is not read from the config file")
		}
	})
}

// TestConfigShutdownTimeout checks that shutdown.timeout is settable through
// the flag, the CONDUIT_SHUTDOWN_TIMEOUT environment variable and the config
// file key the runbook names, and that an unparsable duration is refused rather
// than read as zero (#3492).
func TestConfigShutdownTimeout(t *testing.T) {
	run := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		var buf bytes.Buffer
		cmd := ecdysis.New().MustBuildCobraCommand(&ConfigCommand{RunCmd: &runcmd.RunCommand{}})
		cmd.SetArgs(args)
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		err := cmd.Execute()
		return buf.String(), err
	}
	has := func(out, line string) bool { return slices.Contains(strings.Split(out, "\n"), line) }

	t.Run("default", func(t *testing.T) {
		out, err := run(t)
		if err != nil || !has(out, "shutdown.timeout: 30s") {
			t.Fatalf("err=%v\n%s", err, out)
		}
	})
	t.Run("flag", func(t *testing.T) {
		out, err := run(t, "--shutdown.timeout", "90s")
		if err != nil || !has(out, "shutdown.timeout: 1m30s") {
			t.Fatalf("err=%v\n%s", err, out)
		}
	})
	t.Run("env", func(t *testing.T) {
		t.Setenv("CONDUIT_SHUTDOWN_TIMEOUT", "2m")
		out, err := run(t)
		if err != nil || !has(out, "shutdown.timeout: 2m0s") {
			t.Fatalf("err=%v\n%s", err, out)
		}
	})
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "conduit.yaml")
		if err := os.WriteFile(path, []byte("shutdown:\n  timeout: 45s\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := run(t, "--config.path", path)
		if err != nil || !has(out, "shutdown.timeout: 45s") {
			t.Fatalf("err=%v\n%s", err, out)
		}
	})
	t.Run("unparsable", func(t *testing.T) {
		if out, err := run(t, "--shutdown.timeout", "soon"); err == nil {
			t.Fatalf("flag: want an error, got none\n%s", out)
		}
		t.Setenv("CONDUIT_SHUTDOWN_TIMEOUT", "soon")
		if out, err := run(t); err == nil {
			t.Fatalf("env: want an error, got none\n%s", out)
		}
	})
}

// runConfig runs `conduit config` with args and returns its stdout.
func runConfig(t *testing.T, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	cmd := newEcdysis().MustBuildCobraCommand(&ConfigCommand{RunCmd: &runcmd.RunCommand{}})
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("conduit config %v: %v\n%s", args, err, out.String())
	}
	return out.String()
}

// TestConfigJSON: `conduit config --json` is accepted (CLAUDE.md: every command
// supports --json; before this it failed with "unknown flag: --json") and emits
// the shared envelope with the effective configuration under result.config.
func TestConfigJSON(t *testing.T) {
	is := is.New(t)

	out := runConfig(t, "--json", "--db.type", "postgres", "--log.level", "debug", "--pipelines.error-recovery.max-retries", "7")
	is.NoErr(testutils.ValidateEnvelope([]byte(out)))

	var got struct {
		Command string `json:"command"`
		OK      bool   `json:"ok"`
		Result  struct {
			Config map[string]any `json:"config"`
		} `json:"result"`
	}
	is.NoErr(json.Unmarshal([]byte(out), &got))
	is.Equal(got.Command, "config")
	is.True(got.OK)

	c := got.Result.Config
	is.Equal(c["db.type"], "postgres")
	is.Equal(c["log.level"], "debug")
	// Typed, not stringified: a script compares a bool to a bool and a number
	// to a number.
	is.Equal(c["api.enabled"], true)
	is.Equal(c["pipelines.error-recovery.max-retries"], float64(7))
	// A duration reads like the text output ("10m0s"), not as nanoseconds.
	is.Equal(c["pipelines.error-recovery.max-delay"], "10m0s")
}

// TestConfigJSONMatchesText: every setting the text output prints is in the JSON
// with the same value, so the two outputs cannot drift apart.
func TestConfigJSONMatchesText(t *testing.T) {
	is := is.New(t)

	args := []string{"--connectors.ambient-credentials.allow-resources", "acme-ingest-prod"}
	text := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(runConfig(t, args...)), "\n") {
		k, v, ok := strings.Cut(line, ": ")
		is.True(ok)
		text[k] = v
	}

	var got struct {
		Result struct {
			Config map[string]any `json:"config"`
		} `json:"result"`
	}
	is.NoErr(json.Unmarshal([]byte(runConfig(t, append([]string{"--json"}, args...)...)), &got))

	is.Equal(len(got.Result.Config), len(text))
	for k, want := range text {
		v, ok := got.Result.Config[k]
		if !ok {
			t.Errorf("--json output lacks %q", k)
			continue
		}
		if list, isList := v.([]any); isList {
			strs := make([]string, len(list))
			for i, e := range list {
				strs[i] = e.(string)
			}
			v = "[" + strings.Join(strs, " ") + "]"
		}
		if n, isNum := v.(float64); isNum {
			v = strconv.FormatFloat(n, 'f', -1, 64)
		}
		is.Equal(fmt.Sprintf("%v", v), want)
	}
	// An unset list is [], as the text output prints it, not null.
	is.Equal(got.Result.Config["connectors.ambient-credentials.allow-endpoints"], []any{})
}

// TestConfigJSONRedactsAPIToken: the API token is "[redacted]" in --json as in
// the text output, however it was supplied.
func TestConfigJSONRedactsAPIToken(t *testing.T) {
	const secret = "0123456789abcdef-secret-token-value"
	is := is.New(t)

	out := runConfig(t, "--json", "--api.token", secret)
	is.True(!strings.Contains(out, secret))

	var got struct {
		Result struct {
			Config map[string]any `json:"config"`
		} `json:"result"`
	}
	is.NoErr(json.Unmarshal([]byte(out), &got))
	is.Equal(got.Result.Config["api.token"], "[redacted]")
}
