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

package conduit

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/conduitio/yaml/v3"
)

// tier1-review is a REQUIRED status context, so a run that is cancelled before
// it posts leaves a head with no verdict and its PR cannot merge. This test
// EVALUATES the workflow's concurrency expressions for each trigger and checks
// the group and the cancel flag, so a wrong operator (`!=` for `==`) fails it.
//
// The bug it guards: the group fell back to the literal `backfill` for every
// event without a PR number, and a `workflow_dispatch` with `pr` set has none.
// Each per-PR dispatch then cancelled every other dispatch and the nightly
// backfill (71 runs ended `cancelled` by 2026-12-06).

type tier1Concurrency struct {
	Concurrency struct {
		Group            string `yaml:"group"`
		CancelInProgress string `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
}

func loadTier1Concurrency(t *testing.T) (group, cancel string) {
	t.Helper()
	b, err := os.ReadFile(".github/workflows/tier1-review.yml")
	if err != nil {
		t.Fatal(err)
	}
	var w tier1Concurrency
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	return w.Concurrency.Group, w.Concurrency.CancelInProgress
}

// exprEnv is the contexts the concurrency block reads. A missing key is null,
// as in Actions.
type exprEnv map[string]any

// evalTemplate expands every `${{ expr }}` in s, the way Actions renders a
// string, and returns the result.
func evalTemplate(s string, env exprEnv) (string, error) {
	var out strings.Builder
	for {
		i := strings.Index(s, "${{")
		if i < 0 {
			out.WriteString(s)
			return out.String(), nil
		}
		out.WriteString(s[:i])
		j := strings.Index(s[i:], "}}")
		if j < 0 {
			return "", fmt.Errorf("unterminated expression in %q", s)
		}
		v, err := evalExpr(s[i+3:i+j], env)
		if err != nil {
			return "", err
		}
		out.WriteString(str(v))
		s = s[i+j+2:]
	}
}

// evalExpr evaluates the subset of the Actions expression language the gate
// uses: contexts, string/boolean literals, `!=`, `==`, `&&`, `||`, parentheses.
func evalExpr(src string, env exprEnv) (any, error) {
	p := &exprParser{toks: tokenize(src), env: env}
	v := p.or()
	if p.err == nil && p.pos != len(p.toks) {
		p.err = fmt.Errorf("unexpected %q in %q", p.toks[p.pos], src)
	}
	return v, p.err
}

func tokenize(s string) []string {
	var toks []string
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == ' ' || c == '\n' || c == '\t':
			i++
		case c == '\'':
			j := i + 1
			for j < len(s) && s[j] != '\'' {
				j++
			}
			toks = append(toks, s[i:j+1])
			i = j + 1
		case strings.HasPrefix(s[i:], "||"), strings.HasPrefix(s[i:], "&&"),
			strings.HasPrefix(s[i:], "!="), strings.HasPrefix(s[i:], "=="):
			toks = append(toks, s[i:i+2])
			i += 2
		case c == '(' || c == ')':
			toks = append(toks, string(c))
			i++
		default:
			j := i
			for j < len(s) && strings.IndexByte(" \n\t()'|&!=", s[j]) < 0 {
				j++
			}
			if j == i {
				j = i + 1
			}
			toks = append(toks, s[i:j])
			i = j
		}
	}
	return toks
}

type exprParser struct {
	toks []string
	pos  int
	env  exprEnv
	err  error
}

func (p *exprParser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return ""
}

// or: `a || b` yields the first truthy operand, else the last one.
func (p *exprParser) or() any {
	v := p.and()
	for p.peek() == "||" {
		p.pos++
		r := p.and()
		if !truthy(v) {
			v = r
		}
	}
	return v
}

// and: `a && b` yields the first falsy operand, else the last one.
func (p *exprParser) and() any {
	v := p.eq()
	for p.peek() == "&&" {
		p.pos++
		r := p.eq()
		if truthy(v) {
			v = r
		}
	}
	return v
}

func (p *exprParser) eq() any {
	v := p.atom()
	for p.peek() == "==" || p.peek() == "!=" {
		op := p.toks[p.pos]
		p.pos++
		r := p.atom()
		e := looseEqual(v, r)
		if op == "!=" {
			e = !e
		}
		v = e
	}
	return v
}

func (p *exprParser) atom() any {
	if p.pos >= len(p.toks) {
		p.err = fmt.Errorf("expression ends early")
		return nil
	}
	tok := p.toks[p.pos]
	p.pos++
	switch {
	case tok == "(":
		v := p.or()
		if p.peek() != ")" {
			p.err = fmt.Errorf("missing )")
			return nil
		}
		p.pos++
		return v
	case strings.HasPrefix(tok, "'"):
		return strings.Trim(tok, "'")
	case tok == "true":
		return true
	case tok == "false":
		return false
	case tok == "null":
		return nil
	}
	v, ok := p.env[tok]
	if !ok && !strings.HasPrefix(tok, "github.") && !strings.HasPrefix(tok, "inputs.") {
		p.err = fmt.Errorf("unknown token %q", tok)
	}
	return v
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0 && !math.IsNaN(x)
	}
	return true
}

func toNumber(v any) float64 {
	switch x := v.(type) {
	case nil:
		return 0
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		return x
	case string:
		if x == "" {
			return 0
		}
		f, err := strconv.ParseFloat(x, 64)
		if err != nil {
			return math.NaN()
		}
		return f
	}
	return math.NaN()
}

// looseEqual follows Actions: same types compare directly (strings ignoring
// case), different types are both coerced to numbers.
func looseEqual(a, b any) bool {
	if sa, ok := a.(string); ok {
		if sb, ok := b.(string); ok {
			return strings.EqualFold(sa, sb)
		}
	}
	if fmt.Sprintf("%T", a) == fmt.Sprintf("%T", b) {
		return a == b
	}
	return toNumber(a) == toNumber(b)
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

// TestTier1ReviewConcurrency renders the group and the cancel flag for every
// trigger of the workflow and pins them.
func TestTier1ReviewConcurrency(t *testing.T) {
	group, cancel := loadTier1Concurrency(t)
	for _, tc := range []struct {
		name       string
		env        exprEnv
		wantGroup  string
		wantCancel bool
	}{
		{"pull_request_target on #12", exprEnv{"github.event_name": "pull_request_target", "github.event.pull_request.number": 12.0}, "tier1-review-12", true},
		{"issue_comment on PR #12", exprEnv{"github.event_name": "issue_comment", "github.event.issue.number": 12.0}, "tier1-review-12", true},
		{"issue_comment on plain issue #7", exprEnv{"github.event_name": "issue_comment", "github.event.issue.number": 7.0}, "tier1-review-7", true},
		{"schedule", exprEnv{"github.event_name": "schedule"}, "tier1-review-backfill", false},
		{"dispatch pr=12", exprEnv{"github.event_name": "workflow_dispatch", "inputs.pr": "12"}, "tier1-review-12", true},
		{"dispatch pr empty", exprEnv{"github.event_name": "workflow_dispatch", "inputs.pr": ""}, "tier1-review-backfill", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotGroup, err := evalTemplate(group, tc.env)
			if err != nil {
				t.Fatal(err)
			}
			if gotGroup != tc.wantGroup {
				t.Errorf("group = %q, want %q", gotGroup, tc.wantGroup)
			}
			c, err := evalTemplate(cancel, tc.env)
			if err != nil {
				t.Fatal(err)
			}
			if got := c == "true"; got != tc.wantCancel {
				t.Errorf("cancel-in-progress = %q, want %v: a per-PR run must cancel an older run "+
					"for the same PR, and the all-PRs backfill must queue", c, tc.wantCancel)
			}
		})
	}
}

// TestTier1ReviewPerPRDispatchNeverSharesTheBackfillGroup is the property the
// table is a sample of: no per-PR trigger renders the backfill group.
func TestTier1ReviewPerPRDispatchNeverSharesTheBackfillGroup(t *testing.T) {
	group, _ := loadTier1Concurrency(t)
	backfill, err := evalTemplate(group, exprEnv{"github.event_name": "schedule"})
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range []exprEnv{
		{"github.event_name": "workflow_dispatch", "inputs.pr": "1"},
		{"github.event_name": "workflow_dispatch", "inputs.pr": "12345"},
		{"github.event_name": "pull_request_target", "github.event.pull_request.number": 1.0},
	} {
		got, err := evalTemplate(group, env)
		if err != nil {
			t.Fatal(err)
		}
		if got == backfill {
			t.Errorf("%v renders the backfill group %q", env, got)
		}
	}
}
