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

package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/diff"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	json "github.com/goccy/go-json"
	"github.com/matryer/is"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	kcPG          = "name=orders\nconnector.class=io.debezium.connector.postgresql.PostgresConnector\n"
	kcNew         = kcPG + "database.password=literal\ntasks.max=3\nproducer.override.linger.ms=5\n"
	kcWorkerProps = "connector.client.config.override.policy=Allowlist\nconnector.client.config.override.allowlist=client.id\n"
)

func kcCall(t *testing.T, name string, args map[string]any) *sdkmcp.CallToolResult {
	t.Helper()
	is := is.New(t)
	cs := connectTestClient(t, NewServer(Config{}))
	res, err := cs.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
	is.NoErr(err)
	return res
}

func inputs(name, content string) []map[string]any {
	return []map[string]any{{"name": name, "content": content}}
}

// kc_lint returns what lint.Lint returns for the same content: one engine,
// two adapters (the parity rule of the mapping design).
func TestKCLint_SameEngineAsTheCLI(t *testing.T) {
	is := is.New(t)
	res := kcCall(t, ToolKCLint, map[string]any{
		"inputs": inputs("orders.properties", kcNew),
		"worker": map[string]any{"name": "worker.properties", "content": kcWorkerProps},
	})
	is.True(!res.IsError)
	env := decodeStructuredContent[Result[*lint.Result]](t, res)
	is.Equal(env.OK, false) // a plaintext secret is an error

	engine, err := rules.Builtin()
	is.NoErr(err)
	want, err := lint.Lint(context.Background(), engine, lint.Request{
		Inputs: []kcmigrate.Input{{Name: "orders.properties", Content: []byte(kcNew)}},
		Worker: &kcmigrate.Input{Name: "worker.properties", Content: []byte(kcWorkerProps)},
	})
	is.NoErr(err)
	wb, _ := json.Marshal(want)
	gb, _ := json.Marshal(env.Result)
	is.Equal(string(gb), string(wb))

	codes := map[string]bool{}
	for _, f := range env.Result.Findings {
		codes[f.Code] = true
		is.True(f.Suggestion != "")
	}
	is.True(codes["kc.lint.plaintext_secret"] && codes["kc.lint.kip1188_override_risk"])
}

func TestKCLint_Options(t *testing.T) {
	is := is.New(t)
	res := kcCall(t, ToolKCLint, map[string]any{
		"inputs": inputs("orders.properties", kcNew),
		"rules":  []string{"kc.lint.tasks_max_exceeds_source_limit"},
		"strict": true,
	})
	env := decodeStructuredContent[Result[*lint.Result]](t, res)
	is.Equal(len(env.Result.Findings), 1)
	is.Equal(env.OK, false) // strict: the warning fails

	res = kcCall(t, ToolKCLint, map[string]any{"inputs": inputs("orders.properties", kcNew), "migration_blockers": true})
	env = decodeStructuredContent[Result[*lint.Result]](t, res)
	blockers := 0
	for _, f := range env.Result.Findings {
		if f.Code == "kc.lint.migration_blocker" {
			blockers++
		}
	}
	is.True(blockers > 0) // the preview ran the same migration the CLI runs
}

func TestKCLint_HardErrorsCarryCodes(t *testing.T) {
	is := is.New(t)
	for name, tc := range map[string]struct {
		args map[string]any
		code string
	}{
		"no input":     {map[string]any{"inputs": []map[string]any{}}, "migrate.input_unrecognized"},
		"unknown rule": {map[string]any{"inputs": inputs("a.properties", kcPG), "rules": []string{"nope"}}, "kc.lint.rule_unknown"},
		"bad format":   {map[string]any{"inputs": inputs("a.properties", kcPG), "format": "xml"}, "migrate.input_unrecognized"},
		"bad json":     {map[string]any{"inputs": inputs("a.json", `{"name":`)}, "migrate.input_unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			res := kcCall(t, ToolKCLint, tc.args)
			is.True(res.IsError)
			env := decodeStructuredContent[Result[*lint.Result]](t, res)
			is.True(!env.OK && env.Error != nil)
			is.Equal(env.Error.Code, tc.code)
			is.True(env.Error.Suggestion != "")
		})
	}
}

func TestKCDiff_SameEngineAsTheCLI(t *testing.T) {
	is := is.New(t)
	res := kcCall(t, ToolKCDiff, map[string]any{
		"old":     inputs("orders.properties", kcPG+"tasks.max=1\n"),
		"new":     inputs("orders.properties", kcNew),
		"fail_on": "behavior",
	})
	is.True(!res.IsError)
	env := decodeStructuredContent[Result[*diff.Result]](t, res)
	is.Equal(env.OK, false) // an added behavior key, at --fail-on behavior

	engine, err := rules.Builtin()
	is.NoErr(err)
	want, err := diff.Diff(context.Background(), engine, diff.Request{
		Old:    []kcmigrate.Input{{Name: "orders.properties", Content: []byte(kcPG + "tasks.max=1\n")}},
		New:    []kcmigrate.Input{{Name: "orders.properties", Content: []byte(kcNew)}},
		FailOn: "behavior",
	})
	is.NoErr(err)
	wb, _ := json.Marshal(want)
	gb, _ := json.Marshal(env.Result)
	is.Equal(string(gb), string(wb))
	is.True(env.Result.Registry == nil) // config diff only: no registry section
}

func TestKCDiff_NeverEchoesASecret(t *testing.T) {
	is := is.New(t)
	res := kcCall(t, ToolKCDiff, map[string]any{
		"old": inputs("o.properties", kcPG+"database.password=CANARY-aaa\n"),
		"new": inputs("n.properties", kcPG+"database.password=CANARY-bbb\n"),
	})
	b, err := json.Marshal(res.StructuredContent)
	is.NoErr(err)
	is.True(!strings.Contains(string(b), "CANARY"))
	for _, c := range res.Content {
		if tc, ok := c.(*sdkmcp.TextContent); ok {
			is.True(!strings.Contains(tc.Text, "CANARY"))
		}
	}
}

func TestKCDiff_HardErrorsCarryCodes(t *testing.T) {
	is := is.New(t)
	res := kcCall(t, ToolKCDiff, map[string]any{"old": inputs("o.properties", kcPG), "new": []map[string]any{}})
	is.True(res.IsError)
	env := decodeStructuredContent[Result[*diff.Result]](t, res)
	is.Equal(env.Error.Code, "kc.diff.side_empty")

	res = kcCall(t, ToolKCDiff, map[string]any{"old": inputs("o.properties", kcPG), "new": inputs("n.properties", kcPG), "fail_on": "all"})
	env = decodeStructuredContent[Result[*diff.Result]](t, res)
	is.Equal(env.Error.Code, "kc.diff.fail_on_invalid")
}

// The tools take no network or credential argument.
func TestKCDiff_HasNoRegistryArguments(t *testing.T) {
	is := is.New(t)
	cs := connectTestClient(t, NewServer(Config{}))
	tools, err := cs.ListTools(context.Background(), &sdkmcp.ListToolsParams{})
	is.NoErr(err)
	for _, tool := range tools.Tools {
		if tool.Name != ToolKCDiff && tool.Name != ToolKCLint {
			continue
		}
		b, err := json.Marshal(tool.InputSchema)
		is.NoErr(err)
		for _, banned := range []string{"registry", "url", "auth", "schema_file"} {
			is.True(!strings.Contains(strings.ToLower(string(b)), banned))
		}
	}
}

func TestKCDiffAndLint_NeverEchoAnUnclassifiedValue(t *testing.T) {
	is := is.New(t)
	oldC, newC := kcPG, kcPG
	for _, k := range []string{"gcs.credentials.json", "keyfile", "headers", "x.unknown.setting", "producer.override.ssl.keystore.key", "transforms.x.headers", "driver.url", "connection.url", "connection.parameters", "value.converter.basic.auth.user.info", "topics", "name"} {
		oldC += k + "=Authorization: Bearer CANARY-" + k + "-OLD\n"
		newC += k + "=Authorization: Bearer CANARY-" + k + "-NEW\n"
	}
	for name, args := range map[string]map[string]any{
		ToolKCDiff: {"old": inputs("o.properties", oldC), "new": inputs("n.properties", newC)},
		ToolKCLint: {"inputs": inputs("n.properties", newC), "migration_blockers": true},
	} {
		res := kcCall(t, name, args)
		b, err := json.Marshal(res)
		is.NoErr(err)
		if i := strings.Index(string(b), "CANARY"); i >= 0 {
			t.Fatalf("%s leaks: %s", name, string(b)[max(0, i-150):i+30])
		}
	}
}

func TestKCTools_KeyNamesAreNeverEchoed(t *testing.T) {
	is := is.New(t)
	pem := "MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKgwggSkPEMLINE"
	conn := kcPG + pem + "=\nproducer.override." + pem + "2=1\nhunter2=\ns3cretpass=x\n"
	bad := `{"name":"orders","` + pem + `4":"v","config":{}}`
	for name, args := range map[string]map[string]any{
		ToolKCDiff + "/keys": {"old": inputs("o.properties", kcPG), "new": inputs("n.properties", conn)},
		ToolKCDiff + "/err":  {"old": inputs("o.json", bad), "new": inputs("n.properties", kcPG)},
		ToolKCLint + "/keys": {"inputs": inputs("n.properties", conn), "migration_blockers": true},
		ToolKCLint + "/err":  {"inputs": inputs("bad.json", bad)},
	} {
		tool, _, _ := strings.Cut(name, "/")
		res := kcCall(t, tool, args)
		b, err := json.Marshal(res)
		is.NoErr(err)
		for _, leak := range []string{"PEMLINE", "hunter2", "s3cretpass"} {
			if i := strings.Index(string(b), leak); i >= 0 {
				t.Fatalf("%s leaks %s: %s", name, leak, string(b)[max(0, i-150):i+30])
			}
		}
	}
}
