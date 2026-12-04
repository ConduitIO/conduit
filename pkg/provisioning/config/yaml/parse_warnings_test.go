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

package yaml

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

// TestParseWithWarnings_MatchesParse is the AC-4 guard for `pipelines lint`:
// exposing the parser's warnings must NOT change the run/provisioning parse
// path. ParseWithWarnings must return the same pipelines and the same error as
// Parse for the same input — it only additionally returns the warnings that
// Parse's callers (via ParseConfigurations) merely log. TestParser_V1_Warnings
// separately locks that ParseConfigurations still logs those warnings unchanged.
//
// Pipelines are compared order-independently (normalizePipelines): the v1 config
// model stores pipelines/connectors/processors in Go maps (v1/model.go), and
// ToConfig iterates them to build slices, so two independent parses of the same
// file yield the same pipelines in a non-deterministic slice order. AC-4 is
// about "the same pipelines", not their incidental ordering — a raw
// element-wise DeepEqual across two separate parses flakes on that ordering.
func TestParseWithWarnings_MatchesParse(t *testing.T) {
	is := is.New(t)
	// pipelines1-success.yml is the fixture TestParser_V1_Warnings uses; it
	// parses successfully AND triggers several advisory warnings.
	const fixture = "./v1/testdata/pipelines1-success.yml"

	parseFile := func() ([]config.Pipeline, error) {
		f, err := os.Open(fixture)
		is.NoErr(err)
		defer f.Close()
		return NewParser(log.Nop()).Parse(context.Background(), f)
	}

	parsePipelines, parseErr := parseFile()

	f, err := os.Open(fixture)
	is.NoErr(err)
	defer f.Close()
	withWarnPipelines, warns, withWarnErr := NewParser(log.Nop()).ParseWithWarnings(context.Background(), f)

	// Same error outcome.
	is.Equal(parseErr == nil, withWarnErr == nil)

	// Same pipelines (identical parse result — run path unchanged), compared
	// order-independently since the v1 map-backed model yields a
	// non-deterministic slice order per parse.
	normalizePipelines(parsePipelines)
	normalizePipelines(withWarnPipelines)
	is.Equal(len(parsePipelines), len(withWarnPipelines))
	for i := range parsePipelines {
		is.True(reflect.DeepEqual(parsePipelines[i], withWarnPipelines[i]))
	}

	// And ParseWithWarnings additionally surfaces the advisory warnings.
	is.True(len(warns) > 0)
	for _, w := range warns {
		is.True(w.Message != "") // every warning carries a message
	}
}

// normalizePipelines sorts a parsed pipeline slice — and every connector,
// processor, and connector-nested processor within it — by ID, so two parses
// of the same config (which the v1 map-backed model orders non-deterministically)
// compare equal under reflect.DeepEqual. IDs are unique within their scope, so
// the sort is total.
func normalizePipelines(ps []config.Pipeline) {
	sort.Slice(ps, func(i, j int) bool { return ps[i].ID < ps[j].ID })
	for i := range ps {
		sort.Slice(ps[i].Processors, func(a, b int) bool { return ps[i].Processors[a].ID < ps[i].Processors[b].ID })
		sort.Slice(ps[i].Connectors, func(a, b int) bool { return ps[i].Connectors[a].ID < ps[i].Connectors[b].ID })
		for ci := range ps[i].Connectors {
			conn := ps[i].Connectors[ci]
			sort.Slice(conn.Processors, func(a, b int) bool { return conn.Processors[a].ID < conn.Processors[b].ID })
		}
	}
}

// TestParser_WarningsExposure_DoesNotChangeRunBehavior is the stronger AC-4
// guard (carried forward from the closed #2592): it asserts byte-for-byte that
// the run path (Parse -> ParseConfigurations, what conduit run uses) still LOGS
// the same warnings, while the new lint/dry-run path (ParseWithWarnings) RETURNS
// those same warnings and logs nothing. Unlike TestParseWithWarnings_MatchesParse
// (which compares parsed pipelines), this one locks the observable side effect —
// logging — that the warnings-exposure refactor must not change.
func TestParser_WarningsExposure_DoesNotChangeRunBehavior(t *testing.T) {
	is := is.New(t)
	const fixture = "./v1/testdata/pipelines1-success.yml"

	// The run path must keep logging warnings and must keep NOT returning them.
	var runLog bytes.Buffer
	runFile, err := os.Open(fixture)
	is.NoErr(err)
	defer runFile.Close()
	runPipelines, err := NewParser(log.New(zerolog.New(&runLog))).Parse(context.Background(), runFile)
	is.NoErr(err)
	is.True(len(runPipelines) > 0)

	wantRunLog := `{"level":"warn","component":"yaml.Parser","line":5,"column":5,"field":"unknownField","message":"field unknownField not found in type v1.Pipeline"}
{"level":"warn","component":"yaml.Parser","line":17,"column":9,"field":"processors","message":"the order of processors is non-deterministic in configuration files with version 1.x, please upgrade to version 2.x"}
{"level":"warn","component":"yaml.Parser","line":23,"column":5,"field":"processors","message":"the order of processors is non-deterministic in configuration files with version 1.x, please upgrade to version 2.x"}
{"level":"warn","component":"yaml.Parser","line":30,"column":5,"field":"dead-letter-queue","message":"field dead-letter-queue was introduced in version 1.1, please update the pipeline config version"}
{"level":"warn","component":"yaml.Parser","line":38,"column":1,"field":"version","value":"1.12","message":"unrecognized version 1.12, falling back to parser version 1.1"}
{"level":"warn","component":"yaml.Parser","line":51,"column":9,"field":"processors","message":"the order of processors is non-deterministic in configuration files with version 1.x, please upgrade to version 2.x"}
`
	is.Equal(runLog.String(), wantRunLog) // run's logged warnings unchanged by the refactor

	// The new lint/dry-run channel: same file, ParseWithWarnings — returns the
	// warnings instead of logging them, and logs nothing itself.
	var lintLog bytes.Buffer
	lintFile, err := os.Open(fixture)
	is.NoErr(err)
	defer lintFile.Close()
	lintPipelines, warnings, err := NewParser(log.New(zerolog.New(&lintLog))).ParseWithWarnings(context.Background(), lintFile)
	is.NoErr(err)
	is.Equal(len(lintPipelines), len(runPipelines)) // same parse result
	is.Equal(len(warnings), 6)                      // same 6 warnings, returned not logged
	is.Equal(lintLog.String(), "")                  // ParseWithWarnings never logs on its own

	is.Equal(warnings[0].Line, 5)
	is.Equal(warnings[0].Column, 5)
	is.Equal(warnings[0].Field, "unknownField")
}

// TestParseWithWarnings_RenamedField_CarriesFix is AC-1's golden test for
// the repair v1 starter set's item #1 (design doc
// 20260712-repair-command.md §6): a processor's deprecated "type" field
// (2.2's rename to "plugin") produces a warning carrying
// config.CodeFieldRenamed and a Fix whose ConfigPath is the full,
// document-rooted JSON pointer to the old field (real slice indices, not
// wildcards) and whose Value is the new field's key name.
func TestParseWithWarnings_RenamedField_CarriesFix(t *testing.T) {
	is := is.New(t)

	const src = `version: "2.2"
pipelines:
  - id: p1
    status: running
    processors:
      - id: proc1
        type: base64.encode
`
	_, warns, err := NewParser(log.Nop()).ParseWithWarnings(context.Background(), strings.NewReader(src))
	is.NoErr(err)

	var found *Warning
	for i := range warns {
		if warns[i].Code == config.CodeFieldRenamed.Reason() {
			found = &warns[i]
		}
	}
	is.True(found != nil)
	is.True(found.Fix != nil)
	is.Equal(found.Fix.ConfigPath, "/pipelines/0/processors/0/type")
	is.Equal(found.Fix.Op, "remove")
	is.Equal(found.Fix.Value, "plugin")
}

// TestParseWithWarnings_RenamedField_SurvivesGRPCStatusRoundTrip is AC-2 for
// item #1's producer: the rename Fix survives ConduitError -> gRPC
// status.Status -> ConduitError, via the same conversion validate/lint
// findings use for a coded error (findingFromError in
// cmd/conduit/internal/validate wraps a Warning's Code/Fix into exactly
// this shape when Code is set).
func TestParseWithWarnings_RenamedField_SurvivesGRPCStatusRoundTrip(t *testing.T) {
	is := is.New(t)

	const src = `version: "2.2"
pipelines:
  - id: p1
    status: running
    processors:
      - id: proc1
        type: base64.encode
`
	_, warns, err := NewParser(log.Nop()).ParseWithWarnings(context.Background(), strings.NewReader(src))
	is.NoErr(err)

	var w Warning
	for _, ww := range warns {
		if ww.Code == config.CodeFieldRenamed.Reason() {
			w = ww
		}
	}
	is.True(w.Fix != nil)

	code, ok := conduiterr.LookupCode(w.Code)
	is.True(ok)
	orig := conduiterr.New(code, w.Message)
	orig.Fix = w.Fix

	got := conduiterr.FromStatus(conduiterr.ToStatus(orig))
	is.Equal(got.Fix, orig.Fix)
	is.Equal(got.Code.Reason(), orig.Code.Reason())
}

// TestParse_AllowPositionReset: the pipeline-level opt-in to a position reset
// is read from a 2.3 file, defaults to false, and in an older-version file it
// is read but warned about (the field was introduced in 2.3).
func TestParse_AllowPositionReset(t *testing.T) {
	is := is.New(t)
	file := func(version, field string) string {
		return "version: \"" + version + "\"\npipelines:\n  - id: p1\n    status: running\n" + field
	}

	cfgs, warns, err := NewParser(log.Nop()).ParseWithWarnings(context.Background(),
		strings.NewReader(file("2.3", "    allow-position-reset: true\n")))
	is.NoErr(err)
	is.True(cfgs[0].AllowPositionReset)
	is.Equal(len(warns), 0)

	cfgs, _, err = NewParser(log.Nop()).ParseWithWarnings(context.Background(), strings.NewReader(file("2.3", "")))
	is.NoErr(err)
	is.True(!cfgs[0].AllowPositionReset)

	_, warns, err = NewParser(log.Nop()).ParseWithWarnings(context.Background(),
		strings.NewReader(file("2.2", "    allow-position-reset: true\n")))
	is.NoErr(err)
	found := false
	for _, w := range warns {
		if strings.Contains(w.Message, "allow-position-reset was introduced in version 2.3") {
			found = true
		}
	}
	is.True(found)
}
