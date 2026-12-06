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
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/ui"
	"github.com/conduitio/conduit/pkg/conduit/exitcode"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/conduitio/ecdysis"
)

var (
	_ cecdysis.CommandWithResultExitCode = (*KafkaConnectCommand)(nil)
	_ ecdysis.CommandWithDocs            = (*KafkaConnectCommand)(nil)
	_ ecdysis.CommandWithFlags           = (*KafkaConnectCommand)(nil)
	_ ecdysis.CommandWithArgs            = (*KafkaConnectCommand)(nil)
)

// KafkaConnectFlags are the flags of `conduit migrate kafka-connect`. The
// offset-import, cutover, REST and registry flags of the design arrive in
// later PRs.
type KafkaConnectFlags struct {
	Out        string   `long:"out" usage:"output directory" default:"./conduit-migration"`
	Force      bool     `long:"force" usage:"write into a non-empty --out directory, overwriting the migration files in it"`
	DryRun     bool     `long:"dry-run" usage:"produce the report only and write no files"`
	Worker     string   `long:"worker" usage:"Kafka Connect worker properties file that supplies defaults (converters, client security)"`
	Format     string   `long:"format" usage:"input format instead of detection: properties, json or rest-export"`
	Strict     bool     `long:"strict" usage:"also fail (exit 2) on approximated entries and accepted gaps"`
	AcceptGaps bool     `long:"accept-gaps" usage:"do not fail on blocking entries; record them in the report's acceptedGaps"`
	AcceptCode []string `long:"accept-gap-code" usage:"with --accept-gaps, also accept the entry or note with this code (repeatable); --accept-gaps alone does not accept kc.output_shape_differs (silent data coercion) or the transform chain codes kc.smt_unsupported, kc.smt_class_unverified, kc.smt_debezium_output (the pipeline would run without the chain Kafka Connect applied) and kc.smt_converter_default (the chain's values differ)"`
	Verbose    bool     `long:"verbose" usage:"also list keys that were translated with no remark"`
	Quiet      bool     `long:"quiet" short:"q" usage:"print only findings and the summary"`
	NoColor    bool     `long:"no-color" usage:"disable colored/glyph output even on a color-capable terminal"`
}

// KafkaConnectCommand implements `conduit migrate kafka-connect`.
type KafkaConnectCommand struct {
	args  []string
	flags KafkaConnectFlags

	stdin io.Reader
	// translators replaces the shipped SMT translators in tests that need a
	// chain to translate; no flag sets it, so production leaves it nil.
	translators *smt.Registry
	renderer    *ui.Renderer
	wrote       bool
	removed     []string
	written     []string
}

func (c *KafkaConnectCommand) Usage() string { return "kafka-connect <input>..." }

func (c *KafkaConnectCommand) Docs() ecdysis.Docs {
	return ecdysis.Docs{
		Short: "Translate Kafka Connect connectors into Conduit pipelines and a compatibility report",
		Long: `Reads Kafka Connect connector configs and writes, for each connector, a Conduit pipeline
and a compatibility report that lists every input key as translated, approximated (with the
difference) or unsupported (with the fix). No key is dropped: a key no rule knows is reported
as kc.key_unknown and blocks the migration.

Inputs are files, directories (their .json and .properties files) or - for standard input, in
any of these forms: a .properties file, a connector as the Connect REST API takes or returns it,
a bare config map, or the output of GET /connectors?expand=info&expand=status.

The command is offline: it reads its inputs and writes --out, nothing else. It exits 0 when no
entry blocks, 2 when one does (or on bad input), 3 when an output file cannot be written, and
1 on an internal error. With --dry-run it writes nothing and exits the same way. --force
replaces the files of an earlier run in --out, including pipeline files for connectors this
run no longer has; files migrate did not write are left alone.

A sink's pipeline reads in the consumer group Kafka Connect used for the sink (connect-<name>,
unless consumer.override.group.id or the worker's consumer.group.id sets another) and starts a
partition the group has no offset for at the beginning (Kafka Connect's auto.offset.reset=earliest
unless overridden), so it resumes where the Kafka Connect sink stopped. Stop the Kafka Connect
connector (stop or delete it; pausing keeps its group membership) and wait until the group has no
members before starting the pipeline; the report says so as kc.consumer_group_shared.

Single message transforms (transforms=) and predicates are translated per chain, all or
nothing: every SMT key gets its own entry, and if one transform of the chain cannot be translated
exactly, no processor of the chain is written and every key of the chain blocks, naming the
transform that refused it (with --accept-gaps and --accept-gap-code kc.smt_unsupported the pipeline runs without the chain). Settings of an
alias transforms= does not list, and predicates no transform names, are no-ops, as in Kafka Connect.
This version translates no SMT class yet; each one reports the release that maps it.

Connector classes this version migrates: ` + classList() + `.`,
		Example: "conduit migrate kafka-connect connectors/orders.json\n" +
			"conduit migrate kafka-connect --worker connect-distributed.properties ./connectors --dry-run\n" +
			"curl -s localhost:8083/connectors?expand=info | conduit migrate kafka-connect - --json",
	}
}

func classList() string {
	e, err := rules.Builtin()
	if err != nil || len(e.Classes()) == 0 {
		return "none yet"
	}
	return strings.Join(e.Classes(), ", ")
}

func (c *KafkaConnectCommand) Flags() []ecdysis.Flag { return ecdysis.BuildFlags(&c.flags) }

// Args records the inputs. No input is checked in ExecuteWithResult, so it
// is a coded usage error with an envelope under --json instead of cobra's
// silent exit.
func (c *KafkaConnectCommand) Args(args []string) error {
	c.args = args
	return nil
}

func (c *KafkaConnectCommand) ResultCommand() string { return "migrate.kafka-connect" }

func (c *KafkaConnectCommand) ExecuteWithResult(ctx context.Context) (cecdysis.Outcome, error) {
	out := io.Discard
	stdin := c.stdin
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
		ce.Suggestion = "pass files, directories, or - for standard input, for example: conduit migrate kafka-connect connectors/"
		return cecdysis.Outcome{}, ce
	}
	format, err := kcmigrate.ParseFormat(c.flags.Format)
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	inputs, worker, err := readInputs(c.args, c.flags.Worker, stdin)
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	res, err := Run(ctx, migrate.Request{
		Inputs: inputs, Worker: worker, Format: format,
		Strict: c.flags.Strict, AcceptGaps: c.flags.AcceptGaps, AcceptCodes: c.flags.AcceptCode,
		Translators: c.translators,
	})
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	if !c.flags.DryRun {
		removed, err := writeOutputs(c.flags.Out, res.Files, c.flags.Force)
		if err != nil {
			return cecdysis.Outcome{}, err
		}
		c.removed = removed
		c.wrote = true
		for _, f := range res.Files {
			c.written = append(c.written, f.Path)
		}
	}
	return cecdysis.Outcome{OK: res.OK, Summary: res.Report.Summary, Result: res.Report}, nil
}

// ExitCode reduces the findings to the exit code: 2 (validation) when the
// run is not OK, else 0.
func (c *KafkaConnectCommand) ExitCode(outcome cecdysis.Outcome) int {
	if outcome.OK {
		return exitcode.OK
	}
	return exitcode.Validation
}

// Render prints one block per connector with its findings (every entry that
// is not plainly translated, all entries with --verbose), then the summary
// and one line saying what to do next.
func (c *KafkaConnectCommand) Render(outcome cecdysis.Outcome) string {
	rep, _ := outcome.Result.(*kcmigrate.Report)
	if rep == nil {
		return ""
	}
	if c.renderer == nil {
		c.renderer = ui.NewRenderer(io.Discard, true)
	}
	var b strings.Builder
	for _, rc := range rep.Connectors {
		c.renderConnector(&b, rc)
	}
	s := rep.Summary
	fmt.Fprintf(&b, "Summary: %d keys · %d translated · %d approximated · %d unsupported · %d blocking\n",
		s.Keys, s.Translated, s.Approximated, s.Unsupported, s.Blocking)
	c.renderNextStep(&b, rep, outcome.OK)
	if !c.flags.Quiet {
		c.renderFiles(&b)
	}
	return b.String()
}

// renderConnector prints one connector's block: its findings, then a blank
// line. A connector with no findings is skipped under --quiet.
func (c *KafkaConnectCommand) renderConnector(b *strings.Builder, rc kcmigrate.ReportConnector) {
	var shown []kcmigrate.Entry
	for _, e := range rc.Entries {
		if c.flags.Verbose || e.Status != kcmigrate.StatusTranslated || e.Code != "" || e.Blocking {
			shown = append(shown, e)
		}
	}
	if len(shown) == 0 && len(rc.Notes) == 0 && c.flags.Quiet {
		return
	}
	fmt.Fprintf(b, "%s  %s  ->  %s\n", rc.Name, rc.Class, targetText(rc))
	for _, e := range shown {
		ui.RenderFinding(b, c.glyph(e.Status, e.Blocking), e.Code, e.Key, e.Origin.String()+": "+e.Reason, e.Fix)
	}
	for _, n := range rc.Notes {
		ui.RenderFinding(b, c.glyph(kcmigrate.StatusApproximated, n.Blocking), n.Code, "", n.Reason, n.Fix)
	}
	fmt.Fprintln(b)
}

// renderNextStep prints the one line that says what to do after a failed run.
func (c *KafkaConnectCommand) renderNextStep(b *strings.Builder, rep *kcmigrate.Report, ok bool) {
	switch {
	case ok:
	case rep.Summary.Blocking > 0 && !c.flags.AcceptGaps:
		fmt.Fprintln(b, "Fix the ✗ items above, then re-run.")
	case c.flags.AcceptGaps && len(namedAcceptanceMissing(rep, c.flags.AcceptCode)) > 0:
		missing := namedAcceptanceMissing(rep, c.flags.AcceptCode)
		fmt.Fprintf(b, "--accept-gaps does not accept a note that reports silent data coercion, or a transform chain that is not translated or whose values would differ (the pipeline would run without it); accept each by code: --accept-gap-code %s (see the ✗ findings above).\n",
			strings.Join(missing, " --accept-gap-code "))
	default:
		fmt.Fprintln(b, "--strict: the ⚠ items above and any accepted gaps fail the run.")
	}
}

func (c *KafkaConnectCommand) glyph(status kcmigrate.Status, blocking bool) string {
	switch {
	case blocking:
		return c.renderer.Glyph(ui.StatusFail)
	case status == kcmigrate.StatusTranslated:
		return c.renderer.Glyph(ui.StatusPass)
	default:
		return c.renderer.Glyph(ui.StatusWarn)
	}
}

func targetText(rc kcmigrate.ReportConnector) string {
	switch {
	case rc.Role == kcmigrate.RoleWorker:
		return "worker settings"
	case rc.Pipeline == "":
		return "no pipeline"
	case rc.Target != nil:
		return fmt.Sprintf("%s source, %s destination (%s)", rc.Target.Source, rc.Target.Destination, rc.PipelineStatus)
	default:
		return rc.Pipeline
	}
}

// renderFiles says what the run wrote and removed.
func (c *KafkaConnectCommand) renderFiles(b *strings.Builder) {
	if len(c.removed) > 0 {
		fmt.Fprintf(b, "Removed %d files of an earlier run from %s: %s.\n", len(c.removed), c.flags.Out, strings.Join(c.removed, ", "))
	}
	if c.wrote {
		fmt.Fprintf(b, "Wrote %d files to %s: %s.\n", len(c.written), c.flags.Out, strings.Join(c.written, ", "))
	} else {
		fmt.Fprintln(b, "Dry run: no files written.")
	}
}

// namedAcceptanceMissing returns the codes of the blocking entries and notes
// that need a named acceptance and are not named in accepted, once each, in
// report order.
func namedAcceptanceMissing(rep *kcmigrate.Report, accepted []string) []string {
	var missing []string
	add := func(code string) {
		if !slices.Contains(accepted, code) && !slices.Contains(missing, code) {
			missing = append(missing, code)
		}
	}
	for _, c := range rep.Connectors {
		for _, e := range c.Entries {
			if migrate.NeedsNamedAcceptanceEntry(e) {
				add(e.Code)
			}
		}
		for _, n := range c.Notes {
			if migrate.NeedsNamedAcceptance(n) {
				add(n.Code)
			}
		}
	}
	return missing
}
