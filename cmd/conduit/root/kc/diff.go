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
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/conduitio/conduit/cmd/conduit/cecdysis"
	"github.com/conduitio/conduit/cmd/conduit/internal/ui"
	"github.com/conduitio/conduit/cmd/conduit/root/migrate"
	"github.com/conduitio/conduit/pkg/conduit/exitcode"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/diff"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/registry"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/ecdysis"
)

var (
	_ cecdysis.CommandWithResultExitCode = (*DiffCommand)(nil)
	_ ecdysis.CommandWithDocs            = (*DiffCommand)(nil)
	_ ecdysis.CommandWithFlags           = (*DiffCommand)(nil)
	_ ecdysis.CommandWithArgs            = (*DiffCommand)(nil)
)

// Flag names, used as the config path of an error about the flag.
const (
	flagRegistryURL  = "--registry-url"
	flagRegistryAuth = "--registry-auth"
	flagSchema       = "--schema"
)

// maxSchemaBytes bounds a --schema file.
const maxSchemaBytes = 1 << 20

// DiffFlags are the flags of `conduit kc diff`.
type DiffFlags struct {
	Worker       string   `long:"worker" usage:"Kafka Connect worker properties file, applied to both versions: supplies converter defaults and the client override policy"`
	Format       string   `long:"format" usage:"input format instead of detection: properties, json or rest-export"`
	FailOn       string   `long:"fail-on" usage:"exit 2 when a change is at or above this class: identity, behavior or any (default: never, a diff is a report)"`
	RegistryURL  string   `long:"registry-url" usage:"Schema Registry URL; the only network access kc diff makes, read-only"`
	RegistryAuth string   `long:"registry-auth" usage:"registry credential as a ${VAR} reference to an environment variable holding user:password or a 'Bearer <token>' value"`
	Schema       []string `long:"schema" usage:"SUBJECT=FILE: a schema the new version will write, checked for compatibility against the subject's latest version (repeatable; .proto is Protobuf, .schema.json is JSON Schema, anything else Avro)"`
	Quiet        bool     `long:"quiet" short:"q" usage:"print only changes and the summary"`
	NoColor      bool     `long:"no-color" usage:"disable colored/glyph output even on a color-capable terminal"`
}

// DiffCommand implements `conduit kc diff`.
type DiffCommand struct {
	args  []string
	flags DiffFlags

	stdin    io.Reader
	renderer *ui.Renderer
}

func (c *DiffCommand) Usage() string { return "diff <old> <new>" }

func (c *DiffCommand) Docs() ecdysis.Docs {
	return ecdysis.Docs{
		Short: "Diff two versions of Kafka Connect connector configs and check schema compatibility",
		Long: `Compares the connector configs under <old> with those under <new>, each a file, a directory
or - for standard input, in any format conduit kc lint reads. The comparison is semantic: a
.properties file and the same connector as JSON are equal, key order does not matter, and the
value Kafka Connect would use (the last occurrence of a key) is the one compared.

Connectors are paired by name; one unmatched connector on each side is read as a rename. Each
changed key is classified from the migration rule data:

  identity   decides where state or data lives (name, topic.prefix, slot.name, converters, ...)
  behavior   changes what the connector does to records; keys no rule knows are classified here
  tuning     no data effect (batch sizes, intervals, timeouts)
  secret     a credential; reported as changed, never printed

Values are printed only for an exact-name allowlist of keys and only when the value has that key's own shape
(an enum from a fixed set, digits, true or false, a known class, a short lowercase identifier); every other
key is reported as added, removed or changed with no value. URLs and tokens are never printed. Unknown key
names are never printed: a key is named only when the migration rule data lists it by exact name, else it is
<unknown key #n> with its file and line.

The result also lists the kc lint findings the change introduced, resolved or left alone.

--fail-on turns the diff into a CI check: identity fails on identity changes and added or removed
connectors, behavior on those and behavior changes, any on every change. Without it only an
incompatible schema fails the run.

With --registry-url, kc diff derives the subjects each version writes (TopicNameStrategy only; it
says when it cannot), reports subjects that appear or disappear, and checks every --schema
SUBJECT=FILE against the subject's latest registered version at the level the registry holds for
it. Only read-only requests are made: GET of a subject and its config, and the compatibility
evaluation, which registers nothing. A registry that cannot be reached fails the run (exit 3); it
is never reported as compatible.

Exit codes: 0 when no change is at or above --fail-on and no schema is incompatible, 2 when one
is or the input is bad, 3 when the registry is unreachable or refuses the credential, 1 on an
internal error.`,
		Example: "conduit kc diff connectors/orders.json.old connectors/orders.json\n" +
			"conduit kc diff --fail-on identity old/ new/\n" +
			"conduit kc diff --registry-url http://registry:8081 --registry-auth '${REGISTRY_AUTH}' \\\n" +
			"    --schema orders-value=schemas/orders.avsc old/ new/",
	}
}

func (c *DiffCommand) Flags() []ecdysis.Flag { return ecdysis.BuildFlags(&c.flags) }

func (c *DiffCommand) Args(args []string) error {
	c.args = args
	return nil
}

func (c *DiffCommand) ResultCommand() string { return "kc.diff" }

func (c *DiffCommand) ExecuteWithResult(ctx context.Context) (cecdysis.Outcome, error) {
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

	if len(c.args) != 2 {
		ce := conduiterr.New(kcmigrate.CodeInputUnrecognized, fmt.Sprintf("kc diff takes exactly two inputs, the old and the new version, and got %d", len(c.args)))
		ce.Suggestion = "pass the old and the new connector config, for example: conduit kc diff old/ new/"
		return cecdysis.Outcome{}, ce
	}
	if c.args[0] == "-" && c.args[1] == "-" {
		ce := conduiterr.New(kcmigrate.CodeInputUnreadable, "standard input is given for both versions")
		ce.ConfigPath = "<new>"
		ce.Suggestion = "pass - for at most one version"
		return cecdysis.Outcome{}, ce
	}
	format, err := kcmigrate.ParseFormat(c.flags.Format)
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	// Validate everything that can be wrong with the flags before any read.
	client, candidates, err := c.registry()
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	oldIn, worker, err := migrate.ReadInputs(c.args[:1], c.flags.Worker, stdin)
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	newIn, _, err := migrate.ReadInputs(c.args[1:], "", stdin)
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	engine, err := rules.Builtin()
	if err != nil {
		return cecdysis.Outcome{}, conduiterr.Wrap(conduiterr.CodeInternal, "the embedded migration rules are invalid", err)
	}
	res, err := diff.Diff(ctx, engine, diff.Request{Old: oldIn, New: newIn, Worker: worker, Format: format, FailOn: c.flags.FailOn})
	if err != nil {
		return cecdysis.Outcome{}, err
	}
	// The registry section exists only when a registry was asked for: a
	// config diff has no business reporting on subjects of a deployment that
	// may not use a registry at all.
	if client != nil {
		if err := diff.Check(ctx, engine, &res, client, candidates); err != nil {
			return cecdysis.Outcome{}, err
		}
	}
	return cecdysis.Outcome{OK: res.OK, Summary: res.Summary, Result: &res}, nil
}

var envRef = regexp.MustCompile(`^\$\{(?:env:)?([A-Za-z_][A-Za-z0-9_]*)\}$`)

// registry builds the registry client and the schema candidates from the
// flags. It reads no connector input.
func (c *DiffCommand) registry() (*registry.Client, []diff.Candidate, error) {
	if c.flags.RegistryURL == "" {
		if c.flags.RegistryAuth != "" || len(c.flags.Schema) > 0 {
			ce := conduiterr.New(diff.CodeRegistryURLInvalid, "--registry-auth and --schema need --registry-url")
			ce.ConfigPath = flagRegistryURL
			ce.Suggestion = "pass --registry-url, or drop the registry flags"
			return nil, nil, ce
		}
		return nil, nil, nil
	}
	var auth string
	if c.flags.RegistryAuth != "" {
		m := envRef.FindStringSubmatch(c.flags.RegistryAuth)
		if m == nil {
			// A literal credential here would sit in shell history and the
			// process list. The flag value is not echoed.
			ce := conduiterr.New(diff.CodeRegistryAuthInvalid, "--registry-auth is not a ${VAR} reference")
			ce.ConfigPath = flagRegistryAuth
			ce.Suggestion = "export the credential and pass its name: --registry-auth '${REGISTRY_AUTH}'"
			return nil, nil, ce
		}
		v := strings.TrimSpace(os.Getenv(m[1]))
		if v == "" {
			ce := conduiterr.New(diff.CodeRegistryAuthInvalid, "the environment variable "+m[1]+" is not set or is empty")
			ce.ConfigPath = flagRegistryAuth
			ce.Suggestion = "export " + m[1] + " as user:password or 'Bearer <token>'"
			return nil, nil, ce
		}
		auth = authHeader(v)
	}
	client, err := registry.New(c.flags.RegistryURL, auth)
	if err != nil {
		ce := conduiterr.New(diff.CodeRegistryURLInvalid, "--registry-url: "+err.Error())
		ce.ConfigPath = flagRegistryURL
		ce.Suggestion = "pass the registry's base URL, for example http://registry:8081; credentials go in --registry-auth"
		return nil, nil, ce
	}
	var cands []diff.Candidate
	seen := map[string]bool{}
	for _, s := range c.flags.Schema {
		cand, err := readCandidate(s)
		if err != nil {
			return nil, nil, err
		}
		if seen[cand.Subject] {
			ce := conduiterr.New(diff.CodeSchemaInvalid, "--schema names the subject "+cand.Subject+" twice")
			ce.ConfigPath = flagSchema
			ce.Suggestion = "pass one schema per subject"
			return nil, nil, ce
		}
		seen[cand.Subject] = true
		cands = append(cands, cand)
	}
	return client, cands, nil
}

// authHeader turns the credential into an Authorization header value:
// "Basic ..." and "Bearer ..." are used as they are, anything else is
// user:password for Basic.
func authHeader(v string) string {
	if strings.HasPrefix(v, "Bearer ") || strings.HasPrefix(v, "Basic ") {
		return v
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(v))
}

// readCandidate parses SUBJECT=FILE and reads the file.
func readCandidate(arg string) (diff.Candidate, error) {
	subj, file, ok := strings.Cut(arg, "=")
	if !ok || subj == "" || file == "" {
		ce := conduiterr.New(diff.CodeSchemaInvalid, fmt.Sprintf("--schema %q is not SUBJECT=FILE", arg))
		ce.ConfigPath = flagSchema
		ce.Suggestion = "pass --schema orders-value=schemas/orders.avsc"
		return diff.Candidate{}, ce
	}
	f, err := os.Open(file)
	if err != nil {
		ce := conduiterr.New(diff.CodeSchemaInvalid, "--schema "+subj+": cannot read "+file)
		ce.ConfigPath = flagSchema
		ce.Suggestion = "check that the file exists and is readable"
		return diff.Candidate{}, ce
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSchemaBytes+1))
	if err != nil || len(b) > maxSchemaBytes || len(b) == 0 {
		ce := conduiterr.New(diff.CodeSchemaInvalid, fmt.Sprintf("--schema %s: %s is empty, unreadable or larger than %d bytes", subj, file, maxSchemaBytes))
		ce.ConfigPath = flagSchema
		ce.Suggestion = "pass the schema file the new version will register"
		return diff.Candidate{}, ce
	}
	typ := diff.SchemaAvro
	switch name := strings.ToLower(filepath.Base(file)); {
	case strings.HasSuffix(name, ".proto"):
		typ = diff.SchemaProtobuf
	case strings.HasSuffix(name, ".schema.json"):
		typ = diff.SchemaJSON
	}
	return diff.Candidate{Subject: subj, Schema: string(b), Type: typ}, nil
}

// ExitCode is 2 (validation) when the run is not OK, else 0. Hard failures
// (bad input, an unreachable registry) carry their own classified exit code.
func (c *DiffCommand) ExitCode(outcome cecdysis.Outcome) int {
	if outcome.OK {
		return exitcode.OK
	}
	return exitcode.Validation
}

// Render prints each connector's changes, the lint delta, the registry
// findings and a summary line.
func (c *DiffCommand) Render(outcome cecdysis.Outcome) string {
	res, _ := outcome.Result.(*diff.Result)
	if res == nil {
		return ""
	}
	if c.renderer == nil {
		c.renderer = ui.NewRenderer(io.Discard, true)
	}
	var b strings.Builder
	for _, cn := range res.Connectors {
		if cn.Status == diff.StatusUnchanged {
			if !c.flags.Quiet {
				fmt.Fprintf(&b, "%s  unchanged\n\n", cn.Name)
			}
			continue
		}
		head := cn.Name
		if cn.OldName != "" {
			head = cn.OldName + " -> " + cn.Name
		}
		fmt.Fprintf(&b, "%s  %s\n", head, cn.Status)
		if cn.Code != "" {
			ui.RenderFinding(&b, c.classGlyph(cn.Class), cn.Code, "", cn.Message, cn.Suggestion)
		}
		for _, ch := range cn.Changes {
			ui.RenderFinding(&b, c.classGlyph(ch.Class), ch.Code, ch.ConfigPath, locate(ch.Origin)+ch.Message, ch.Suggestion)
		}
		fmt.Fprintln(&b)
	}
	if n := len(res.Lint.Introduced); n > 0 {
		fmt.Fprintln(&b, "Lint findings the change introduced:")
		for _, f := range res.Lint.Introduced {
			ui.RenderFinding(&b, c.severityGlyph(f.Severity), f.Code, f.ConfigPath, locate(f.Origin)+f.Message, f.Suggestion)
		}
		fmt.Fprintln(&b)
	}
	if r := res.Registry; r != nil && len(r.Findings) > 0 {
		fmt.Fprintln(&b, "Schema registry:")
		for _, f := range r.Findings {
			ui.RenderFinding(&b, c.severityGlyph(f.Severity), f.Code, f.ConfigPath, f.Message, f.Suggestion)
		}
		fmt.Fprintln(&b)
	}
	s := res.Summary
	fmt.Fprintf(&b, "Summary: %d connectors · %d added · %d removed · %d changed · %d unchanged · %d key changes (%d identity, %d behavior, %d tuning, %d secret) · lint: %d introduced, %d resolved\n",
		s.Connectors, s.Added, s.Removed, s.Changed, s.Unchanged, s.Changes, s.Identity, s.Behavior, s.Tuning, s.Secret, len(res.Lint.Introduced), len(res.Lint.Resolved))
	switch {
	case !outcome.OK && res.FailOn != "":
		fmt.Fprintf(&b, "--fail-on %s: a change at that level, or an incompatible schema, fails the run.\n", res.FailOn)
	case !outcome.OK:
		fmt.Fprintln(&b, "A schema is incompatible with its subject's latest version; fix it before deploying.")
	case s.Changes == 0 && s.Added+s.Removed == 0:
		fmt.Fprintln(&b, "No differences.")
	}
	return b.String()
}

func (c *DiffCommand) classGlyph(class string) string {
	switch class {
	case rules.DiffIdentity:
		return c.renderer.Glyph(ui.StatusFail)
	case rules.DiffBehavior, rules.DiffSecret:
		return c.renderer.Glyph(ui.StatusWarn)
	default:
		return c.renderer.Glyph(ui.StatusPass)
	}
}

func (c *DiffCommand) severityGlyph(s lint.Severity) string {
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
