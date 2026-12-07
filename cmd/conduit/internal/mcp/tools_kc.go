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

	migratecmd "github.com/conduitio/conduit/cmd/conduit/root/migrate"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/diff"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// KCLintArgs is the kc_lint tool's input: the content-in form of
// `conduit kc lint`'s arguments and flags. Every flag of the CLI is here:
// the command is offline and writes nothing, so there is no flag to hold
// back.
type KCLintArgs struct {
	Inputs            []KCMigrateInput `json:"inputs" jsonschema:"the connector configs to lint, by content (never a server path)"`
	Worker            *KCMigrateInput  `json:"worker,omitempty" jsonschema:"an optional Kafka Connect worker properties file, by content; supplies the client override policy and is linted itself"`
	Format            string           `json:"format,omitempty" jsonschema:"input format instead of detection: properties, json or rest-export"`
	Rules             []string         `json:"rules,omitempty" jsonschema:"run only these rule codes, for example kc.lint.plaintext_secret"`
	Ignore            []string         `json:"ignore,omitempty" jsonschema:"skip these rule codes"`
	Strict            bool             `json:"strict,omitempty" jsonschema:"also fail on warnings; info findings never fail"`
	ForCutover        bool             `json:"for_cutover,omitempty" jsonschema:"raise the Debezium Postgres rules that block a safe cutover to errors"`
	MigrationBlockers bool             `json:"migration_blockers,omitempty" jsonschema:"also report what migrate would block on, as info findings"`
}

// KCDiffArgs is the kc_diff tool's input: the content-in form of `conduit kc
// diff` without the registry flags. Not exposed, by decision (mapping design,
// "MCP tool parity": "kc_diff: config diff only"): --registry-url,
// --registry-auth and --schema, because they make network requests from the
// server host and carry a credential; an agent that needs the registry check
// runs the CLI.
type KCDiffArgs struct {
	Old    []KCMigrateInput `json:"old" jsonschema:"the old version of the connector configs, by content"`
	New    []KCMigrateInput `json:"new" jsonschema:"the new version of the connector configs, by content"`
	Worker *KCMigrateInput  `json:"worker,omitempty" jsonschema:"an optional Kafka Connect worker properties file, by content, applied to both versions"`
	Format string           `json:"format,omitempty" jsonschema:"input format instead of detection: properties, json or rest-export"`
	FailOn string           `json:"fail_on,omitempty" jsonschema:"fail the run on a change at this level: identity, behavior or any; empty never fails on a change"`
}

func kcInputs(in []KCMigrateInput) []kcmigrate.Input {
	out := make([]kcmigrate.Input, len(in))
	for i, f := range in {
		out[i] = kcmigrate.Input{Name: f.Name, Content: []byte(f.Content)}
	}
	return out
}

func kcWorker(w *KCMigrateInput) *kcmigrate.Input {
	if w == nil {
		return nil
	}
	return &kcmigrate.Input{Name: w.Name, Content: []byte(w.Content)}
}

func kcEngine() (*rules.Engine, error) {
	e, err := rules.Builtin()
	if err != nil {
		return nil, conduiterr.Wrap(conduiterr.CodeInternal, "the embedded migration rules are invalid", err)
	}
	return e, nil
}

// kcLint implements the kc_lint (read) tool: the same lint.Lint the CLI
// calls, content-in. Always registered (Mutates: false).
func (s *server) kcLint(ctx context.Context, _ *sdkmcp.CallToolRequest, in KCLintArgs) (*sdkmcp.CallToolResult, Result[*lint.Result], error) {
	format, err := kcmigrate.ParseFormat(in.Format)
	if err != nil {
		return toolErr[*lint.Result](err)
	}
	engine, err := kcEngine()
	if err != nil {
		return toolErr[*lint.Result](err)
	}
	req := lint.Request{
		Inputs: kcInputs(in.Inputs), Worker: kcWorker(in.Worker), Format: format,
		Rules: in.Rules, Ignore: in.Ignore, Strict: in.Strict, ForCutover: in.ForCutover,
	}
	if in.MigrationBlockers {
		req.Preview = migratecmd.Preview
	}
	res, err := lint.Lint(ctx, engine, req)
	if err != nil {
		return toolErr[*lint.Result](err)
	}
	return toolOK(res.OK, &res, res.Summary)
}

// kcDiff implements the kc_diff (read) tool: the same diff.Diff the CLI
// calls, config diff only, content-in. Always registered (Mutates: false).
func (s *server) kcDiff(ctx context.Context, _ *sdkmcp.CallToolRequest, in KCDiffArgs) (*sdkmcp.CallToolResult, Result[*diff.Result], error) {
	format, err := kcmigrate.ParseFormat(in.Format)
	if err != nil {
		return toolErr[*diff.Result](err)
	}
	engine, err := kcEngine()
	if err != nil {
		return toolErr[*diff.Result](err)
	}
	res, err := diff.Diff(ctx, engine, diff.Request{
		Old: kcInputs(in.Old), New: kcInputs(in.New), Worker: kcWorker(in.Worker), Format: format, FailOn: in.FailOn,
	})
	if err != nil {
		return toolErr[*diff.Result](err)
	}
	return toolOK(res.OK, &res, res.Summary)
}
