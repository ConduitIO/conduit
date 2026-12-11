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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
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
	// Every ClickHouse row is closed by #276 or #277.
	is.Equal(len(reg.Open("ConduitIO/conduit-connector-clickhouse")), 0)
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

// errNoBaseRegister is the one known case where there is nothing to compare
// against: the base commit exists and does not have the file yet.
var errNoBaseRegister = cerrors.New("the base commit does not have the file")

// baseRegister reads catalog/integrity-gaps.yaml at ref (see baseFile).
func baseRegister(dir, ref string) ([]byte, error) {
	return baseFile(dir, ref, "catalog/integrity-gaps.yaml")
}

// baseFile reads path at ref in the repository at dir. It fails closed: an
// unresolvable ref or any git failure is an error, and only a resolvable ref
// whose tree lacks the file returns errNoBaseRegister.
func baseFile(dir, ref, path string) ([]byte, error) {
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = dir
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, cerrors.Errorf("git %v: %w: %s", args, err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	if _, err := git("rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
		return nil, err
	}
	// ls-tree distinguishes "no such path" (empty output, exit 0) from a failure.
	out, err := git("ls-tree", ref, path)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, errNoBaseRegister
	}
	return git("show", ref+":"+path)
}

// TestRegisterEditAgainstBase runs CheckGapEdit in the required test job: the
// register in the tree is compared with the register of the commit the change is
// built on (the first parent of the merge commit CI checks out). A deleted,
// reclassified or reopened row fails the job. It fails closed: if no base can be
// read the test fails, except where the base commit exists and has no register.
// Locally, with no merge commit, set LABSCATALOG_BASE to the ref to compare with.
func TestRegisterEditAgainstBase(t *testing.T) {
	ref := os.Getenv("LABSCATALOG_BASE")
	if ref == "" {
		ref = "HEAD^1"
	}
	base, err := baseRegister("../..", ref)
	if cerrors.Is(err, errNoBaseRegister) {
		t.Log("the base commit has no register yet; nothing to compare")
		return
	}
	if err != nil {
		t.Fatalf("cannot read the base register (set LABSCATALOG_BASE=origin/main when not on a merge commit): %v", err)
	}
	b, err := ParseRegister(bytes.NewReader(base))
	if err != nil {
		t.Fatalf("base register does not parse: %v", err)
	}
	head, err := LoadRegister("../../catalog/integrity-gaps.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if p := CheckGapEdit(b, head); len(p) > 0 {
		t.Fatalf("forbidden register edits against the base commit: %v", p)
	}
}

// TestBaseRegisterFailsClosed: an unreadable base is an error, and only a
// commit without the file is the tolerated case.
func TestBaseRegisterFailsClosed(t *testing.T) {
	if _, err := baseRegister(t.TempDir(), "HEAD^1"); err == nil || cerrors.Is(err, errNoBaseRegister) {
		t.Fatalf("a directory that is not a repository was tolerated: %v", err)
	}
	repo := t.TempDir()
	run := func(args ...string) {
		cmd := exec.CommandContext(context.Background(), "git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "x")
	run("commit", "-q", "-m", "no register")
	if _, err := baseRegister(repo, "HEAD"); !cerrors.Is(err, errNoBaseRegister) {
		t.Fatalf("a base without the register: got %v, want errNoBaseRegister", err)
	}
	if _, err := baseRegister(repo, "HEAD^1"); err == nil || cerrors.Is(err, errNoBaseRegister) {
		t.Fatalf("a ref that does not resolve was tolerated: %v", err)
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
