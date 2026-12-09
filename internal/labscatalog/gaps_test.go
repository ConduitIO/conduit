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

package labscatalog

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/matryer/is"
)

const goodGap = `
- connector: conduitio-labs/conduit-connector-snowflake
  id: snowflake-sd-1
  class: LOSS
  summary: "A field missing from record 1 is dropped."
  source: "audit row SD-1"
  status: open
`

func TestSeedRegisterIsValid(t *testing.T) {
	is := is.New(t)
	reg, err := LoadRegister("../../catalog/integrity-gaps.yaml")
	is.NoErr(err)
	count := map[string]int{}
	for _, g := range reg {
		if g.Status == StatusFixed {
			is.True(g.FixedIn != "" && g.RegressionTest != "") // a closed row names its fix and its test
		}
		count[g.Connector]++
	}
	// The audit in #3541: 13 LOSS-class rows in Snowflake, 8 in ClickHouse; the ClickHouse review added the
	// non-durable engine row.
	is.Equal(count["conduitio-labs/conduit-connector-snowflake"], 13)
	is.Equal(count["ConduitIO/conduit-connector-clickhouse"], 9)
	is.Equal(len(reg.Open("conduitio-labs/conduit-connector-snowflake")), 13)
	// CD-5 (DateTime64 precision) and CS-1 (ordering ties and late rows) stay open until their fixes land.
	is.Equal(len(reg.Open("ConduitIO/conduit-connector-clickhouse")), 2)
}

func TestParseRegisterRejects(t *testing.T) {
	cases := map[string]string{
		"unknown field":          strings.Replace(goodGap, "status: open", "status: open\n  stauts: fixed", 1),
		"bad class":              strings.Replace(goodGap, "LOSS", "LOUD", 1),
		"bad status":             strings.Replace(goodGap, "status: open", "status: documented", 1),
		"no issue and no source": strings.Replace(goodGap, `  source: "audit row SD-1"`+"\n", "", 1),
		"foreign owner":          strings.Replace(goodGap, "conduitio-labs/", "evil/", 1),
		"not a connector":        strings.Replace(goodGap, "conduit-connector-snowflake", "snowflake", 1),
		"bad id":                 strings.Replace(goodGap, "snowflake-sd-1", "Snowflake SD 1", 1),
		"issue not github":       strings.Replace(goodGap, "status: open", "issue: https://example.com/1\n  status: open", 1),
		"empty summary":          strings.Replace(goodGap, `"A field missing from record 1 is dropped."`, `""`, 1),
		"non-ascii summary":      strings.Replace(goodGap, "dropped", "droppéd", 1),
		"duplicate id":           goodGap + strings.TrimPrefix(goodGap, "\n"),
		"open with fixedIn":      strings.Replace(goodGap, "status: open", "status: open\n  fixedIn: https://github.com/ConduitIO/conduit/pull/1", 1),
		"fixed without a test":   strings.Replace(goodGap, "status: open", "status: fixed\n  fixedIn: https://github.com/ConduitIO/conduit/pull/1", 1),
		"fixed without the fix":  strings.Replace(goodGap, "status: open", "status: fixed\n  regressionTest: TestX", 1),
		"fixed with a non-test":  strings.Replace(goodGap, "status: open", "status: fixed\n  fixedIn: https://github.com/ConduitIO/conduit/pull/1\n  regressionTest: documented limitation", 1),
		"fixed with a branch":    strings.Replace(goodGap, "status: open", "status: fixed\n  fixedIn: main\n  regressionTest: TestX", 1),
	}
	for name, doc := range cases {
		if _, err := ParseRegister(strings.NewReader(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	fixed := strings.Replace(goodGap, "status: open", "status: fixed\n  fixedIn: https://github.com/ConduitIO/conduit-connector-snowflake/pull/9\n  regressionTest: TestWriter_FirstRecordSchema/second_record_extra_field", 1)
	if _, err := ParseRegister(strings.NewReader(fixed)); err != nil {
		t.Fatalf("a properly closed row is refused: %v", err)
	}
}

func TestCheckGapEdit(t *testing.T) {
	is := is.New(t)
	base, err := ParseRegister(strings.NewReader(goodGap))
	is.NoErr(err)
	clone := func() Register { return append(Register(nil), base...) }

	is.Equal(CheckGapEdit(base, base), []string(nil)) // no edit

	closed := clone()
	closed[0].Status, closed[0].FixedIn, closed[0].RegressionTest = StatusFixed, "https://github.com/ConduitIO/conduit-connector-snowflake/pull/9", "TestX"
	is.Equal(CheckGapEdit(base, closed), []string(nil)) // closing is the way out

	added := append(clone(), Gap{Connector: base[0].Connector, ID: "snowflake-new", Class: ClassLoss, Source: "x", Summary: "y", Status: StatusOpen})
	is.Equal(CheckGapEdit(base, added), []string(nil)) // adding a row is fine

	for name, head := range map[string]Register{
		"removed":      {},
		"reclassified": func() Register { h := clone(); h[0].Class = ClassCorruption; return h }(),
		"connector":    func() Register { h := clone(); h[0].Connector = "ConduitIO/conduit-connector-other"; return h }(),
		"summary":      func() Register { h := clone(); h[0].Summary = "documented limitation"; return h }(),
		"source":       func() Register { h := clone(); h[0].Source = "elsewhere"; return h }(),
	} {
		if len(CheckGapEdit(base, head)) == 0 {
			t.Errorf("%s: not detected", name)
		}
	}
	// A fixed row cannot be reopened or have its evidence swapped.
	if len(CheckGapEdit(closed, base)) == 0 {
		t.Error("reopening a fixed row not detected")
	}
	swapped := append(Register(nil), closed...)
	swapped[0].RegressionTest = "TestOther"
	if len(CheckGapEdit(closed, swapped)) == 0 {
		t.Error("swapping the regression test of a fixed row not detected")
	}
}

// TestRegisterEditAgainstBase runs CheckGapEdit in the required test job: the
// register in the tree is compared with the register of the commit the change is
// built on (the first parent of the merge commit CI checks out, else
// origin/main). A deleted, reclassified or reopened row fails the job. When no
// base is reachable (a shallow local clone) it skips; CI has one.
func TestRegisterEditAgainstBase(t *testing.T) {
	var base []byte
	for _, ref := range []string{"HEAD^1", "origin/main"} {
		out, err := exec.CommandContext(context.Background(), "git", "show", ref+":catalog/integrity-gaps.yaml").Output()
		if err == nil {
			base = out
			break
		}
	}
	if base == nil {
		t.Skip("no base commit reachable")
	}
	b, err := ParseRegister(bytes.NewReader(base))
	if err != nil {
		t.Skipf("base register not parseable by this version: %v", err)
	}
	head, err := LoadRegister("../../catalog/integrity-gaps.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if p := CheckGapEdit(b, head); len(p) > 0 {
		t.Fatalf("forbidden register edits against the base commit: %v", p)
	}
}

// TestRowDeletingDiffFails shows the check above bites: the seed register with
// one row removed, and with one row reclassified, both fail CheckGapEdit.
func TestRowDeletingDiffFails(t *testing.T) {
	reg, err := LoadRegister("../../catalog/integrity-gaps.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(CheckGapEdit(reg, reg[1:])) == 0 {
		t.Error("a deleted row was accepted")
	}
	re := append(Register(nil), reg...)
	re[0].Class = ClassCorruption
	if len(CheckGapEdit(reg, re)) == 0 {
		t.Error("a reclassified row was accepted")
	}
}
