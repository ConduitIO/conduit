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
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/ui"
	"github.com/conduitio/conduit/cmd/conduit/root/migrate"
	"github.com/conduitio/conduit/pkg/conduit/exitcode"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/ecdysis"
)

var (
	_ cecdysis.CommandWithResultExitCode = (*LintCommand)(nil)
	_ ecdysis.CommandWithDocs            = (*LintCommand)(nil)
	_ ecdysis.CommandWithFlags           = (*LintCommand)(nil)
	_ ecdysis.CommandWithArgs            = (*LintCommand)(nil)
)

// LintFlags are the flags of `conduit kc lint`.
type LintFlags struct {
	Worker     string   `long:"worker" usage:"Kafka Connect worker properties file; supplies the client override policy and is linted itself"`
	Format     string   `long:"format" usage:"input format instead of detection: properties, json or rest-export"`
	Rule       []string `long:"rule" usage:"run only this rule (repeatable)"`
	Ignore     []string `long:"ignore" usage:"skip this rule (repeatable)"`
	Strict     bool     `long:"strict" usage:"also fail (exit 2) on warnings; info findings never fail"`
	ForCutover bool     `long:"for-cutover" usage:"raise the Debezium Postgres rules that block a safe cutover to errors"`
	Blockers   bool     `long:"migration-blockers" usage:"also report, as info findings, what conduit migrate kafka-connect would block on (runs a dry migration)"`
	Quiet      bool     `long:"quiet" short:"q" usage:"print only findings and the summary"`
	NoColor    bool     `long:"no-color" usage:"disable colored/glyph output even on a color-capable terminal"`
}

// LintCommand implements `conduit kc lint`.
type LintCommand struct {
	args  []string
	flags LintFlags

	stdin    io.Reader
	renderer *ui.Renderer
}

func (c *LintCommand) Usage() string { return "lint <input>..." }

func (c *LintCommand) Docs() ecdysis.Docs {
	return ecdysis.Docs{
		Short: "Lint Kafka Connect connector configs, including KIP-1188 override risks",
		Long: `Checks Kafka Connect connector configs offline and reports findings, each with a rule
code, the config path and file location of the key, and a suggested fix. Nothing is written and
no server is contacted. Inputs are the ones conduit migrate kafka-connect reads: files,
directories (their .json and .properties files) or - for standard input, as a .properties file,
a connector as the Connect REST API takes or returns it, a bare config map, or the output of
GET /connectors?expand=info.

Rules (severity):
` + ruleList() + `

KIP-1188 (Apache Kafka 4.2) adds the Allowlist connector client config override policy and makes
it the default from Kafka 5.0. With --worker, kc.lint.kip1188_override_risk and
kc.lint.client_override_policy check each producer.override.*, consumer.override.* and
admin.override.* key against the worker's policy and print the allowlist the connectors need.

Exit codes: 0 when there is no error finding (and, with --strict, no warning), 2 when there is
one or the input is bad, 1 on an internal error. With --json the result is the findings list.`,
		Example: "conduit kc lint connectors/\n" +
			"conduit kc lint --worker connect-distributed.properties connectors/orders.json\n" +
			"conduit kc lint --for-cutover --strict connectors/orders-cdc.json\n" +
			"conduit kc lint --migration-blockers connectors/orders.json\n" +
			"curl -s localhost:8083/connectors?expand=info | conduit kc lint - --json",
	}
}

func ruleList() string {
	var parts []string
	for _, r := range lint.Rules() {
		s := fmt.Sprintf("%s (%s", r.Code, r.Severity)
		if r.ErrorForCutover {
			s += "; error with --for-cutover"
		}
		parts = append(parts, s+")")
	}
	return "  " + strings.Join(parts, "\n  ")
}

func (c *LintCommand) Flags() []ecdysis.Flag { return ecdysis.BuildFlags(&c.flags) }

// Args records the inputs; ExecuteWithResult checks them, so a missing input
// is a coded error with an envelope under --json instead of cobra's silent
// exit.
func (c *LintCommand) Args(args []string) error {
	c.args = args
	return nil
}

func (c *LintCommand) ResultCommand() string { return "kc.lint" }

func (c *LintCommand) ExecuteWithResult(ctx context.Context) (cecdysis.Outcome, error) {
	out, stdin := io.Discard, c.stdin
	if cmd := ecdysis.CobraCmdFromContext(ctx); cmd != nil {
		out = cmd.OutOrStdout()
		if stdin == nil {
			stdin = cmd.InOrStdin()
		}
	}
	if stdin == nil {
		stdin = os.Stdin
	}
	c.renderer = ui.NewRenderer(out, c.flags.NoColor)

	if len(c.args) == 0 {
		ce := conduiterr.New(kcmigrate.CodeInputUnrecognized, "no input: pass at least one connector config")
		ce.Suggestion = "pass files, directories, or - for standard input, for example: conduit kc lint connectors/"
		return cecdysis.Outcome{}, ce
	}
	format, err := kcmigrate.ParseFormat(c.flags.Format)
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	inputs, worker, err := migrate.ReadInputs(c.args, c.flags.Worker, stdin)
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	engine, err := rules.Builtin()
	if err != nil {
		return cecdysis.Outcome{}, conduiterr.Wrap(conduiterr.CodeInternal, "the embedded migration rules are invalid", err)
	}
	req := lint.Request{
		Inputs: inputs, Worker: worker, Format: format,
		Rules: c.flags.Rule, Ignore: c.flags.Ignore, Strict: c.flags.Strict, ForCutover: c.flags.ForCutover,
	}
	if c.flags.Blockers {
		req.Preview = migrate.Preview
	}
	res, err := lint.Lint(ctx, engine, req)
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	return cecdysis.Outcome{OK: res.OK, Summary: res.Summary, Result: &res}, nil
}

// ExitCode is 2 (validation) when the run is not OK, else 0.
func (c *LintCommand) ExitCode(outcome cecdysis.Outcome) int {
	if outcome.OK {
		return exitcode.OK
	}
	return exitcode.Validation
}

// Render prints the findings grouped by connector, then a summary line.
func (c *LintCommand) Render(outcome cecdysis.Outcome) string {
	res, _ := outcome.Result.(*lint.Result)
	if res == nil {
		return ""
	}
	if c.renderer == nil {
		c.renderer = ui.NewRenderer(io.Discard, true)
	}
	var b strings.Builder
	last, first := "\x00", true
	for _, f := range res.Findings {
		if f.Connector != last || first {
			if !first {
				fmt.Fprintln(&b)
			}
			if f.Connector != "" {
				fmt.Fprintln(&b, f.Connector)
			}
			last, first = f.Connector, false
		}
		loc := f.ConfigPath
		ui.RenderFinding(&b, c.glyph(f.Severity), f.Code, loc, locate(f.Origin)+f.Message, f.Suggestion)
	}
	if len(res.Findings) > 0 {
		fmt.Fprintln(&b)
	}
	s := res.Summary
	fmt.Fprintf(&b, "Summary: %d connectors · %d findings · %d errors · %d warnings · %d info\n", s.Connectors, s.Findings, s.Errors, s.Warnings, s.Infos)
	switch {
	case outcome.OK && s.Findings == 0:
		fmt.Fprintln(&b, "No findings.")
	case !outcome.OK && s.Errors == 0:
		fmt.Fprintln(&b, "--strict: the warnings above fail the run.")
	case !outcome.OK:
		fmt.Fprintln(&b, "Fix the errors above, then re-run.")
	}
	return b.String()
}

func (c *LintCommand) glyph(s lint.Severity) string {
	switch s {
	case lint.SeverityError:
		return c.renderer.Glyph(ui.StatusFail)
	case lint.SeverityWarning:
		return c.renderer.Glyph(ui.StatusWarn)
	case lint.SeverityInfo:
		return infoGlyph(c.renderer)
	}
	return infoGlyph(c.renderer)
}

func infoGlyph(r *ui.Renderer) string {
	if r.Glyphs() {
		return "ℹ"
	}
	return "i"
}

// locate prefixes a message with where the key is in the user's file.
func locate(o kcmigrate.Origin) string {
	if o.File == "" || (o.Line == 0 && o.Pointer == "") {
		return ""
	}
	return o.String() + ": "
}
