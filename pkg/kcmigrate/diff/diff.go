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

package diff

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"sort"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Version is the version of the diff result contract (`diffVersion`). It
// bumps when a field is removed or renamed or a class changes meaning;
// adding a field keeps it. Consumers must ignore unknown fields.
const Version = 1

// Kind is how a key differs.
type Kind string

// Kinds.
const (
	KindAdded   Kind = "added"
	KindRemoved Kind = "removed"
	KindChanged Kind = "changed"
)

// Status is how a connector differs.
type Status string

// Statuses.
const (
	StatusAdded     Status = "added"
	StatusRemoved   Status = "removed"
	StatusChanged   Status = "changed"
	StatusUnchanged Status = "unchanged"
)

// FailOn values of Request.FailOn.
const (
	FailOnNone     = ""
	FailOnIdentity = "identity"
	FailOnBehavior = "behavior"
	FailOnAny      = "any"
)

// maxShown bounds a printed value.
const maxShown = 200

// Change is one key that differs.
type Change struct {
	Key  string `json:"key"`
	Kind Kind   `json:"kind"`
	// Class is identity, behavior, tuning or secret.
	Class string `json:"class"`
	// Old and New are the values, omitted for a secret key.
	Old *string `json:"old,omitempty"`
	New *string `json:"new,omitempty"`
	// Code is the change's code: kc.diff.<class>_changed.
	Code       string           `json:"code"`
	Message    string           `json:"message"`
	ConfigPath string           `json:"configPath"`
	Origin     kcmigrate.Origin `json:"origin"`
	Suggestion string           `json:"suggestion"`
}

// Connector is one paired (or unpaired) connector.
type Connector struct {
	// Name is the new version's name, or the old one's for a removed
	// connector.
	Name string `json:"name"`
	// OldName is set when a rename paired the two sides.
	OldName string `json:"oldName,omitempty"`
	Status  Status `json:"status"`
	// Class is the highest class among Changes; identity for an added or
	// removed connector; empty when unchanged.
	Class string `json:"class,omitempty"`
	// Code, Message and Suggestion are set for an added or removed connector.
	Code       string   `json:"code,omitempty"`
	Message    string   `json:"message,omitempty"`
	Suggestion string   `json:"suggestion,omitempty"`
	Changes    []Change `json:"changes"`
}

// Summary counts the differences.
type Summary struct {
	Connectors int `json:"connectors"`
	Added      int `json:"added"`
	Removed    int `json:"removed"`
	Changed    int `json:"changed"`
	Unchanged  int `json:"unchanged"`
	// Changes is the number of key-level changes; Identity, Behavior, Tuning
	// and Secret partition it.
	Changes  int `json:"changes"`
	Identity int `json:"identity"`
	Behavior int `json:"behavior"`
	Tuning   int `json:"tuning"`
	Secret   int `json:"secret"`
}

// add counts one connector and its changes.
func (s *Summary) add(c Connector) {
	s.Connectors++
	switch c.Status {
	case StatusAdded:
		s.Added++
	case StatusRemoved:
		s.Removed++
	case StatusChanged:
		s.Changed++
	case StatusUnchanged:
		s.Unchanged++
	}
	for _, ch := range c.Changes {
		s.Changes++
		switch ch.Class {
		case rules.DiffIdentity:
			s.Identity++
		case rules.DiffBehavior:
			s.Behavior++
		case rules.DiffSecret:
			s.Secret++
		default:
			s.Tuning++
		}
	}
}

// LintDelta is what the change did to the lint findings.
type LintDelta struct {
	Introduced []lint.Finding `json:"introduced"`
	Resolved   []lint.Finding `json:"resolved"`
	Unchanged  []lint.Finding `json:"unchanged"`
}

// Result is the diff result: the `result` of the --json envelope, whose
// `summary` is Result.Summary.
type Result struct {
	DiffVersion int         `json:"diffVersion"`
	Old         Side        `json:"old"`
	New         Side        `json:"new"`
	FailOn      string      `json:"failOn,omitempty"`
	Summary     Summary     `json:"summary"`
	Connectors  []Connector `json:"connectors"`
	Lint        LintDelta   `json:"lint"`
	// Registry is set by [Check] when a registry was consulted.
	Registry *Registry `json:"registry,omitempty"`
	// OK is false when a change is at or above FailOn, or the registry says
	// a schema is incompatible. Not serialized: the envelope's ok carries it.
	OK bool `json:"-"`

	// state is what Check needs; unexported, so it is never serialized.
	state *state
}

// state is the parsed input behind a Result.
type state struct {
	pairs  []pair
	worker *kcmigrate.Worker
}

// Side describes one version of the configs.
type Side struct {
	Inputs     []string `json:"inputs"`
	Connectors int      `json:"connectors"`
}

// Request is one diff run.
type Request struct {
	Old, New []kcmigrate.Input
	// Worker is an optional worker properties file, applied to both sides:
	// kc lint's override-policy rules and converter defaults read it.
	Worker *kcmigrate.Input
	// Format overrides detection for every input.
	Format kcmigrate.Format
	// FailOn is "", identity, behavior or any.
	FailOn string
}

// rank orders the classes by how much they matter; --fail-on thresholds are
// ranks. secret sits above tuning and below behavior: a rotated credential
// is not a behavior change, and is still not nothing.
func rank(class string) int {
	switch class {
	case rules.DiffIdentity:
		return 4
	case rules.DiffBehavior:
		return 3
	case rules.DiffSecret:
		return 2
	default:
		return 1
	}
}

func threshold(failOn string) (int, error) {
	switch failOn {
	case FailOnNone:
		return 1 << 30, nil
	case FailOnIdentity:
		return rank(rules.DiffIdentity), nil
	case FailOnBehavior:
		return rank(rules.DiffBehavior), nil
	case FailOnAny:
		return 1, nil
	default:
		ce := conduiterr.New(CodeFailOnInvalid, fmt.Sprintf("%q is not a --fail-on level", failOn))
		ce.ConfigPath = "--fail-on"
		ce.Suggestion = "use identity, behavior or any"
		return 0, ce
	}
}

// parsed is one side's connectors.
type parsed struct {
	connectors []kcmigrate.Connector
	labels     []string
}

func parseSide(side string, ins []kcmigrate.Input, format kcmigrate.Format) (parsed, error) {
	var p parsed
	for _, in := range ins {
		cs, err := kcmigrate.ParseConnectors(in, format)
		if err != nil {
			return parsed{}, lint.ScrubError(err)
		}
		p.connectors = append(p.connectors, cs...)
		p.labels = append(p.labels, in.Name)
	}
	if len(p.connectors) == 0 {
		ce := conduiterr.New(CodeSideEmpty, "the "+side+" version has no connector config")
		ce.ConfigPath = side
		ce.Suggestion = "pass a connector config file, a directory of them, or - for standard input on each side"
		return parsed{}, ce
	}
	return p, nil
}

const keyName = "name"

// disp is the connector's name as output shows it; see lint.DisplayName.
func disp(c kcmigrate.Connector) string { return lint.DisplayName(nameOf(c), c.File) }

func nameOf(c kcmigrate.Connector) string {
	if c.Name != "" {
		return c.Name
	}
	return c.File
}

// pair is a connector in both versions, or in one.
type pair struct {
	old, new *kcmigrate.Connector
}

// pairConnectors matches connectors by name. Exactly one unmatched connector
// on each side is a rename of the same connector, which kc diff reports as an
// identity change of "name" rather than a removal plus an addition; any
// other count stays added and removed, because guessing which is which would
// hide a removal.
func pairConnectors(oldC, newC []kcmigrate.Connector) []pair {
	used := make([]bool, len(oldC))
	var out []pair
	var unmatchedNew []int
	for i := range newC {
		found := -1
		for j := range oldC {
			if !used[j] && nameOf(oldC[j]) == nameOf(newC[i]) {
				found = j
				break
			}
		}
		if found < 0 {
			unmatchedNew = append(unmatchedNew, i)
			out = append(out, pair{new: &newC[i]})
			continue
		}
		used[found] = true
		out = append(out, pair{old: &oldC[found], new: &newC[i]})
	}
	var unmatchedOld []int
	for j := range oldC {
		if !used[j] {
			unmatchedOld = append(unmatchedOld, j)
		}
	}
	if len(unmatchedNew) == 1 && len(unmatchedOld) == 1 {
		for i := range out {
			if out[i].old == nil && out[i].new == &newC[unmatchedNew[0]] {
				out[i].old = &oldC[unmatchedOld[0]]
			}
		}
		unmatchedOld = nil
	}
	for _, j := range unmatchedOld {
		out = append(out, pair{old: &oldC[j]})
	}
	return out
}

// Diff compares the two versions. A non-nil error is a hard failure (bad
// input, an invalid --fail-on); differences are in the Result.
func Diff(ctx context.Context, engine *rules.Engine, req Request) (Result, error) {
	limit, err := threshold(req.FailOn)
	if err != nil {
		return Result{}, err
	}
	all := append(append([]kcmigrate.Input(nil), req.Old...), req.New...)
	if req.Worker != nil {
		all = append(all, *req.Worker)
	}
	if err := kcmigrate.CheckLimits(all); err != nil {
		return Result{}, err
	}
	oldP, err := parseSide("old", req.Old, req.Format)
	if err != nil {
		return Result{}, err
	}
	newP, err := parseSide("new", req.New, req.Format)
	if err != nil {
		return Result{}, err
	}

	res := Result{
		DiffVersion: Version, FailOn: req.FailOn,
		Old:        Side{Inputs: oldP.labels, Connectors: len(oldP.connectors)},
		New:        Side{Inputs: newP.labels, Connectors: len(newP.connectors)},
		Connectors: []Connector{},
	}
	renames := map[string]string{} // real old name -> real new name, for the lint delta; never display names, which can collide
	worst := 0
	pairs := pairConnectors(oldP.connectors, newP.connectors)
	res.state = &state{pairs: pairs}
	if req.Worker != nil {
		w, err := kcmigrate.ParseWorker(*req.Worker)
		if err != nil {
			return Result{}, lint.ScrubError(err)
		}
		res.state.worker = &w
	}
	for _, p := range pairs {
		c := compare(engine, p)
		if p.old != nil && p.new != nil && nameOf(*p.old) != nameOf(*p.new) {
			renames[nameOf(*p.old)] = nameOf(*p.new)
		}
		res.Connectors = append(res.Connectors, c)
		res.Summary.add(c)
		if c.Class != "" && rank(c.Class) > worst {
			worst = rank(c.Class)
		}
	}

	res.Lint, err = lintDelta(ctx, engine, req, renames)
	if err != nil {
		return Result{}, err
	}
	res.OK = worst < limit
	return res, nil
}

// compare diffs one pair.
func compare(engine *rules.Engine, p pair) Connector {
	switch {
	case p.old == nil:
		n := disp(*p.new)
		return Connector{
			Name: n, Status: StatusAdded, Class: rules.DiffIdentity, Code: CodeConnectorAdded.Reason(), Changes: []Change{},
			Message:    n + " exists only in the new version",
			Suggestion: "confirm the connector should be created, and that its slot, consumer group and topics do not collide with an existing connector",
		}
	case p.new == nil:
		n := disp(*p.old)
		return Connector{
			Name: n, Status: StatusRemoved, Class: rules.DiffIdentity, Code: CodeConnectorRemoved.Reason(), Changes: []Change{},
			Message:    n + " exists only in the old version",
			Suggestion: "confirm the connector should stop; its offsets, replication slot and consumer group are left behind and need cleanup",
		}
	}
	oldCfg, newCfg := effective(withName(*p.old)), effective(withName(*p.new))
	class := p.new.Class
	if class == "" {
		class = p.old.Class
	}
	keys := make([]string, 0, len(oldCfg)+len(newCfg))
	for k := range oldCfg {
		keys = append(keys, k)
	}
	for k := range newCfg {
		if _, ok := oldCfg[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	out := Connector{Name: disp(*p.new), Status: StatusUnchanged, Changes: []Change{}}
	if nameOf(*p.old) != nameOf(*p.new) {
		out.OldName = disp(*p.old)
	}
	unknown := 0 // numbers the placeholders of this connector
	for _, k := range keys {
		o, hasOld := oldCfg[k]
		n, hasNew := newCfg[k]
		if hasOld && hasNew && sameValue(o.Value, n.Value) {
			continue
		}
		var kind Kind
		switch {
		case !hasOld:
			kind = KindAdded
		case !hasNew:
			kind = KindRemoved
		default:
			kind = KindChanged
		}
		ch := change(engine, class, k, &unknown, kind, o, hasOld, n, hasNew)
		out.Changes = append(out.Changes, ch)
		if rank(ch.Class) > rank(out.Class) || out.Class == "" {
			out.Class = ch.Class
		}
	}
	if len(out.Changes) > 0 {
		out.Status = StatusChanged
	}
	return out
}

// withName returns the connector's config with its name as a "name" key. The
// REST form carries the name outside "config", the properties form inside it,
// and the two are the same connector; adding the key makes them compare equal.
func withName(c kcmigrate.Connector) []kcmigrate.KV {
	for _, kv := range c.Config {
		if kv.Key == keyName {
			return c.Config
		}
	}
	if c.Name == "" {
		return c.Config
	}
	return append(append([]kcmigrate.KV(nil), c.Config...), kcmigrate.KV{Key: keyName, Value: kcmigrate.NewValue(c.Name), Origin: kcmigrate.Origin{File: c.File}})
}

func sameValue(a, b kcmigrate.Value) bool {
	// Constant time over digests, so a secret's comparison does not leak
	// where the values first differ.
	da, db := sha256.Sum256([]byte(a.Reveal())), sha256.Sum256([]byte(b.Reveal()))
	return subtle.ConstantTimeCompare(da[:], db[:]) == 1
}

func change(engine *rules.Engine, class, key string, unknown *int, kind Kind, o kcmigrate.KV, hasOld bool, n kcmigrate.KV, hasNew bool) Change {
	info := engine.KeyInfo(class, key)
	cls := info.Diff
	if !info.Known || cls == "" {
		cls = rules.DiffBehavior // over-report: never default to tuning
	}
	origin := n.Origin
	if !hasNew {
		origin = o.Origin
	}
	secret := lint.IsSecret(info, key) || (hasOld && lint.LooksSecret(o.Value.Reveal())) || (hasNew && lint.LooksSecret(n.Value.Reveal()))
	if secret {
		cls = rules.DiffSecret
	}
	// Output names the key by its label: only a key the rule data knows by
	// exact name is printed; every other key is a numbered placeholder.
	known := lint.PrintableKey(func(k string) bool { return engine.ExactKey(class, k) }, key)
	if !known {
		*unknown++
	}
	kl := lint.KeyLabel(known, key, *unknown)
	shownKey := ""
	if known {
		shownKey = key
	}
	ch := Change{Key: kl, Kind: kind, Class: cls, ConfigPath: "/config/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(kl), Origin: lint.SafeOrigin(origin, shownKey)}
	// Fail closed. A value is printed only for a key on the exact-name
	// allowlist (printable.go) whose values are also of a safe shape. Rule
	// data, prefix rules and "known key" never make a value printable: a
	// prefix such as transforms. or producer.override. covers keys that hold
	// credentials. Everything else reports only added, removed or changed.
	// Invariant 6 / exposure: guard: diff-print-allowlist-only tests=TestDiff_NeverPrints
	switch {
	case secret:
		ch.Message = kl + " " + verb(kind) + " (secret, value not shown)"
	case printable(engine, key, o.Value.Reveal(), hasOld) && printable(engine, key, n.Value.Reveal(), hasNew):
		if hasOld {
			ch.Old = shown(o.Value.Reveal())
		}
		if hasNew {
			ch.New = shown(n.Value.Reveal())
		}
		ch.Message = valueMessage(kl, kind, ch.Old, ch.New)
	case !info.Known:
		ch.Message = kl + " " + verb(kind) + " (value not shown; no rule data knows this key, so it is classified behavior)"
	default:
		ch.Message = kl + " " + verb(kind) + " (value not shown)"
	}
	ch.Code, ch.Suggestion = classText(cls)
	return ch
}

func verb(kind Kind) string {
	switch kind {
	case KindAdded:
		return "was added"
	case KindRemoved:
		return "was removed"
	case KindChanged:
		return "changed"
	}
	return "changed"
}

func valueMessage(key string, kind Kind, oldV, newV *string) string {
	switch {
	case kind == KindChanged && oldV != nil && newV != nil:
		return fmt.Sprintf("%s changed from %q to %q", key, *oldV, *newV)
	case kind == KindAdded && newV != nil:
		return fmt.Sprintf("%s was added with value %q", key, *newV)
	case kind == KindRemoved && oldV != nil:
		return fmt.Sprintf("%s was removed (it was %q)", key, *oldV)
	}
	return key + " " + verb(kind)
}

// classText is the code and the suggestion of a change class.
func classText(class string) (code, suggestion string) {
	switch class {
	case rules.DiffIdentity:
		return CodeIdentityChanged.Reason(), "this key decides where state or data lives: a new slot, consumer group, topic or subject restarts from scratch or orphans consumers; confirm it is intended and plan the cutover"
	case rules.DiffBehavior:
		return CodeBehaviorChanged.Reason(), "this changes what the connector does to records; review it before deploying"
	case rules.DiffSecret:
		return CodeSecretChanged.Reason(), "keep the credential in a config provider reference; kc diff never shows a secret, only that it changed"
	default:
		return CodeTuningChanged.Reason(), "no data effect; deploy as usual"
	}
}

func shown(v string) *string {
	v = strings.ToValidUTF8(v, "?")
	if r := []rune(v); len(r) > maxShown {
		v = string(r[:maxShown]) + "..."
	}
	return &v
}

func effective(kvs []kcmigrate.KV) map[string]kcmigrate.KV {
	m := make(map[string]kcmigrate.KV, len(kvs))
	for _, kv := range kvs {
		m[kv.Key] = kv
	}
	return m
}

// lintDelta lints both sides and classifies each finding as introduced,
// resolved or unchanged. A finding is identified by rule, connector and key,
// so a changed line number does not make it new; a renamed connector's old
// findings are matched under its new name.
func lintDelta(ctx context.Context, engine *rules.Engine, req Request, renames map[string]string) (LintDelta, error) {
	oldR, err := lint.Lint(ctx, engine, lint.Request{Inputs: req.Old, Worker: req.Worker, Format: req.Format})
	if err != nil {
		return LintDelta{}, err
	}
	newR, err := lint.Lint(ctx, engine, lint.Request{Inputs: req.New, Worker: req.Worker, Format: req.Format})
	if err != nil {
		return LintDelta{}, err
	}
	// A finding is identified by rule, real connector and real key, never by
	// what output shows: two connectors can share a display name, and an
	// unknown key is only a numbered placeholder.
	id := func(f lint.Finding, rename bool) string {
		conn := f.ConnectorKey
		if to, ok := renames[conn]; ok && rename {
			conn = to
		}
		return f.Code + "\x00" + conn + "\x00" + f.KeyID
	}
	inOld, inNew := map[string]bool{}, map[string]bool{}
	for _, f := range oldR.Findings {
		inOld[id(f, true)] = true
	}
	for _, f := range newR.Findings {
		inNew[id(f, false)] = true
	}
	d := LintDelta{Introduced: []lint.Finding{}, Resolved: []lint.Finding{}, Unchanged: []lint.Finding{}}
	for _, f := range newR.Findings {
		if inOld[id(f, false)] {
			d.Unchanged = append(d.Unchanged, f)
		} else {
			d.Introduced = append(d.Introduced, f)
		}
	}
	for _, f := range oldR.Findings {
		if !inNew[id(f, true)] {
			d.Resolved = append(d.Resolved, f)
		}
	}
	return d, nil
}
