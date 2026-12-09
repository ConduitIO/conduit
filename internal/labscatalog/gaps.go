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
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/yaml/v3"
)

// Gap classes. LOSS is a record acked and not delivered, or delivered as
// different data, with no error. CORRUPTION is silent change of delivered data.
// EXPOSURE is data shown to someone who must not see it.
const (
	ClassLoss       = "LOSS"
	ClassCorruption = "CORRUPTION"
	ClassExposure   = "EXPOSURE"

	StatusOpen  = "open"
	StatusFixed = "fixed"

	maxGapField = 400
	maxGapFile  = 1 << 20
)

var (
	gapConnectorRe   = regexp.MustCompile(`^(ConduitIO|conduitio-labs)/conduit-connector-[a-z0-9][a-z0-9-]{0,60}$`)
	gapIDRe          = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,63}$`)
	githubURLRe      = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100}/(issues|pull)/[0-9]{1,9}$`)
	regressionTestRe = regexp.MustCompile(`^Test[A-Za-z0-9_]{1,100}(/[A-Za-z0-9_./ -]{1,100})?$`)
	sourceRe         = regexp.MustCompile(`^[\x20-\x7e]{1,400}$`)
)

// Gap is one known data-integrity gap in a connector, from
// catalog/integrity-gaps.yaml. While Status is open the connector's outcome is
// data-integrity-open whatever its acceptance run says.
type Gap struct {
	// Connector is the repository the gap is in, "<owner>/conduit-connector-<name>",
	// under its current owner. A connector that moves keeps its rows under the new name.
	Connector string `yaml:"connector" json:"connector"`
	// ID is unique across the register and stable for ever; rows are never deleted.
	ID string `yaml:"id" json:"id"`
	// Class is LOSS, CORRUPTION or EXPOSURE. It cannot be changed by an edit.
	Class string `yaml:"class" json:"class"`
	// Issue is the GitHub issue that tracks the gap. Optional while Source is set:
	// an audit item with no issue is an open row linking the audit.
	Issue string `yaml:"issue,omitempty" json:"issue,omitempty"`
	// Source is where the gap was found: an issue, a design document and row, or an audit.
	Source string `yaml:"source" json:"source"`
	// Summary is one line saying what is lost or changed, shown on the page.
	Summary string `yaml:"summary" json:"summary"`
	// Status is open or fixed.
	Status string `yaml:"status" json:"status"`
	// FixedIn is the merged pull request or release that fixed the gap. Required when fixed.
	FixedIn string `yaml:"fixedIn,omitempty" json:"fixedIn,omitempty"`
	// RegressionTest names the test that fails without the fix. Required when fixed.
	RegressionTest string `yaml:"regressionTest,omitempty" json:"regressionTest,omitempty"`
	// Note is free text for a maintainer, for example why a suspected gap is listed open.
	Note string `yaml:"note,omitempty" json:"note,omitempty"`
}

// Register is catalog/integrity-gaps.yaml.
type Register []Gap

// ParseRegister decodes and validates a register. Unknown fields are an error,
// so a misspelled "status" cannot silently leave a row open or closed. It
// returns every problem found, joined.
func ParseRegister(r io.Reader) (Register, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxGapFile+1))
	if err != nil {
		return nil, cerrors.Errorf("read register: %w", err)
	}
	if len(data) > maxGapFile {
		return nil, cerrors.New("register is larger than 1 MiB")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var reg Register
	if err := dec.Decode(&reg); err != nil && !cerrors.Is(err, io.EOF) {
		return nil, cerrors.Errorf("decode register: %w", err)
	}
	if p := reg.Lint(); len(p) > 0 {
		return nil, cerrors.New(strings.Join(p, "; "))
	}
	return reg, nil
}

// LoadRegister reads and validates the register at path.
func LoadRegister(path string) (Register, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, cerrors.Errorf("open register: %w", err)
	}
	defer f.Close()
	return ParseRegister(f)
}

// Lint returns every problem with the register; empty means well formed.
func (reg Register) Lint() []string {
	var p []string
	seen := map[string]bool{}
	for i, g := range reg {
		at := "row " + g.ID
		if g.ID == "" {
			at = "row #" + strconv.Itoa(i+1)
		}
		if !gapIDRe.MatchString(g.ID) {
			p = append(p, at+": id must match "+gapIDRe.String())
		} else if seen[g.ID] {
			p = append(p, at+": duplicate id")
		}
		seen[g.ID] = true
		p = append(p, lintGap(g, at)...)
	}
	return p
}

func lintGap(g Gap, at string) []string {
	var p []string
	if !gapConnectorRe.MatchString(g.Connector) {
		p = append(p, at+": connector must be <ConduitIO|conduitio-labs>/conduit-connector-<name>")
	}
	switch g.Class {
	case ClassLoss, ClassCorruption, ClassExposure:
	default:
		p = append(p, at+": class must be LOSS, CORRUPTION or EXPOSURE")
	}
	if g.Issue == "" && g.Source == "" {
		p = append(p, at+": needs an issue or a source")
	}
	if g.Issue != "" && !githubURLRe.MatchString(g.Issue) {
		p = append(p, at+": issue must be a GitHub issue or pull request URL")
	}
	if g.Source != "" && !sourceRe.MatchString(g.Source) {
		p = append(p, at+": source must be 1 to 400 printable ASCII characters")
	}
	if strings.TrimSpace(g.Summary) == "" || len(g.Summary) > maxGapField || !isPrintable(g.Summary) {
		p = append(p, at+": summary must be 1 to 400 printable ASCII characters")
	}
	if g.Note != "" && (len(g.Note) > maxGapField || !isPrintable(g.Note)) {
		p = append(p, at+": note must be at most 400 printable ASCII characters")
	}
	return append(p, lintStatus(g, at)...)
}

func lintStatus(g Gap, at string) []string {
	var p []string
	switch g.Status {
	case StatusOpen:
		if g.FixedIn != "" || g.RegressionTest != "" {
			p = append(p, at+": an open row cannot carry fixedIn or regressionTest")
		}
	case StatusFixed:
		// A row is closed by the fix and the test that would have caught it, not by
		// editing the class or writing "documented limitation" (October 2026 rules).
		if !githubURLRe.MatchString(g.FixedIn) {
			p = append(p, at+": a fixed row needs fixedIn, the merged pull request URL")
		}
		if !regressionTestRe.MatchString(g.RegressionTest) {
			p = append(p, at+": a fixed row needs regressionTest, the name of a Go test")
		}
	default:
		p = append(p, at+": status must be open or fixed")
	}
	return p
}

// Open returns the open rows for a connector, sorted by id.
func (reg Register) Open(connector string) []Gap {
	var out []Gap
	for _, g := range reg {
		if g.Connector == connector && g.Status == StatusOpen {
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// CheckGapEdit compares the register before and after a change and returns
// every edit the rules forbid: a row removed, a row's connector, class, issue,
// source or summary rewritten, or a fixed row reopened. Rows may be added,
// opened rows may be closed (Lint then demands the fix and the test), and an
// issue may be added where there was none. It is what makes "closing a row"
// the only way out, and a reclassification impossible.
func CheckGapEdit(base, head Register) []string {
	var p []string
	byID := map[string]Gap{}
	for _, g := range head {
		byID[g.ID] = g
	}
	for _, b := range base {
		h, ok := byID[b.ID]
		switch {
		case !ok:
			p = append(p, "row "+b.ID+": removed; rows are never deleted, close it with a fix and a regression test")
			continue
		case h.Connector != b.Connector:
			p = append(p, "row "+b.ID+": connector changed")
		case h.Class != b.Class:
			p = append(p, "row "+b.ID+": class changed from "+b.Class+" to "+h.Class+"; a row is closed, not reclassified")
		case b.Issue != "" && h.Issue != b.Issue:
			p = append(p, "row "+b.ID+": issue changed")
		case h.Source != b.Source:
			p = append(p, "row "+b.ID+": source changed")
		case h.Summary != b.Summary:
			p = append(p, "row "+b.ID+": summary changed")
		}
		if b.Status == StatusFixed && h.Status != StatusFixed {
			p = append(p, "row "+b.ID+": a fixed row was reopened; add a new row for the regression")
		}
		if b.Status == StatusFixed && (h.FixedIn != b.FixedIn || h.RegressionTest != b.RegressionTest) {
			p = append(p, "row "+b.ID+": fixedIn or regressionTest of a fixed row changed")
		}
	}
	sort.Strings(p)
	return p
}

func isPrintable(s string) bool {
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}
