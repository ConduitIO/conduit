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

package generate

import (
	"context"
	"slices"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	yamlparser "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
)

// Structural verification of the protective step.
//
// A record reaches a destination along one path: the source connector's
// processors, then the pipeline's processors, then the destination
// connector's processors (Conduit's order). A target (a table noun or a
// request-named field) is covered only if EVERY source-to-destination path of
// EVERY pipeline in the candidate protects it, on .Payload.After and, where
// that source may emit one, .Payload.Before. A masking processor on one
// destination, or on a second source, protects only the paths it sits on.
//
// The chain is read in order, so a later processor can undo an earlier one:
//
//   - field.exclude and a constant field.set, both unconditional, cover a field;
//   - a later field.set with a non-masking value, a field.rename onto the
//     name, or a field.convert of it uncovers it again;
//   - a decode, unwrap, hoist, flatten, split or clone may rebuild the
//     payload, so everything covered before it must be covered again after it;
//   - a processor this file does not know (custom.javascript, webhook.http,
//     the AI processors, any standalone plugin) can do anything: it uncovers
//     everything, and a target it runs while not yet covered is EXPOSED, because
//     it may have read the value and sent it somewhere no later exclude can
//     reach. The same holds for a field.set that copies the field into another
//     one, and a field.rename that moves the field away: the original name is
//     gone, but the value is not.
//
// Anything the walk cannot prove is uncovered. That is Invariant 6 applied to
// the generated pipeline: never silently keep data the user asked to remove.

// nonRestoringProcessors neither write a covered field back nor read one
// out: they drop records or encode what is already there.
var nonRestoringProcessors = map[string]bool{
	procFilter: true, "error": true,
	"json.encode": true, "base64.encode": true, "avro.encode": true,
	"protobuf.encode": true, "debezium.encode": true,
}

// restructuringProcessors may rebuild the payload from another field
// (a decoded string, an unwrapped envelope), so coverage does not survive
// them; they do not copy a field elsewhere.
var restructuringProcessors = map[string]bool{
	"json.decode": true, "base64.decode": true, "avro.decode": true,
	"protobuf.decode": true, "unwrap.debezium": true, "unwrap.kafkaconnect": true,
	"unwrap.opencdc": true, "field.hoist": true, "flatten": true,
	"split": true, "clone": true,
}

// pathCoverage is the protection state along one record path.
type pathCoverage struct {
	after, before map[string]bool
	exposed       map[string]bool
	targets       []string
	idents        map[string]bool
	wanted        map[string]string
	needBefore    bool
}

func newPathCoverage(targets []string, idents map[string]bool, needBefore bool) *pathCoverage {
	return &pathCoverage{
		after: map[string]bool{}, before: map[string]bool{}, exposed: map[string]bool{},
		targets: targets, idents: idents, wanted: wantedFieldKeys(targets), needBefore: needBefore,
	}
}

func (c *pathCoverage) side(sd side) map[string]bool {
	if sd == sideBefore {
		return c.before
	}
	return c.after
}

// covered reports whether n is protected at this point of the path.
func (c *pathCoverage) covered(n string) bool {
	if n == nounPII {
		return false
	}
	ok := func(m map[string]bool) bool { return m[n] || m[wholeContainer] }
	return ok(c.after) && (!c.needBefore || ok(c.before))
}

// clear forgets all coverage.
func (c *pathCoverage) clear() {
	c.after = map[string]bool{}
	c.before = map[string]bool{}
}

// expose marks each of only that is not covered right now as read before it
// was protected.
func (c *pathCoverage) expose(only []string) {
	for _, n := range c.targets {
		if slices.Contains(only, n) && !c.covered(n) {
			c.exposed[n] = true
		}
	}
}

// exposeAll marks every target that is not covered right now as read.
func (c *pathCoverage) exposeAll() {
	c.expose(c.targets)
}

// fieldRef splits a configured field path into the side(s) it names, the
// target nouns of its field segment, and whether it names a whole image.
// ok is false for a path outside .Payload.After/.Before (a key, metadata, an
// operation), which cannot hold or restore a payload field.
func (c *pathCoverage) fieldRef(field string) (sides []side, nouns []string, whole, ok bool) {
	segs := strings.Split(strings.TrimPrefix(strings.TrimSpace(field), "."), ".")
	if len(segs) == 0 || !strings.EqualFold(segs[0], "Payload") {
		return nil, nil, false, false
	}
	if len(segs) == 1 {
		return []side{sideAfter, sideBefore}, nil, true, true
	}
	switch {
	case strings.EqualFold(segs[1], "After"):
		sides = []side{sideAfter}
	case strings.EqualFold(segs[1], "Before"):
		sides = []side{sideBefore}
	default:
		return []side{sideAfter, sideBefore}, nil, true, true
	}
	if len(segs) == 2 {
		return sides, nil, true, true
	}
	return sides, segmentNouns(segs[2], c.idents, c.wanted), false, true
}

// cover protects the fields named by a comma-separated field list.
func (c *pathCoverage) cover(fields string, isExclude bool) {
	for _, f := range strings.Split(fields, ",") {
		sides, nouns, whole, ok := c.fieldRef(f)
		if !ok {
			continue
		}
		if whole && !isExclude {
			continue // a constant field.set of a whole image is not removal
		}
		for _, sd := range sides {
			if whole {
				c.side(sd)[wholeContainer] = true
				continue
			}
			for _, n := range nouns {
				c.side(sd)[n] = true
			}
		}
	}
}

// uncover marks the field written by a processor as no longer protected. A
// write to a whole image, or to a container of the field, uncovers the image.
func (c *pathCoverage) uncover(field string) {
	sides, nouns, whole, ok := c.fieldRef(field)
	if !ok {
		return
	}
	for _, sd := range sides {
		m := c.side(sd)
		if whole {
			clear(m)
			continue
		}
		delete(m, wholeContainer) // the image is no longer wholly removed
		for _, n := range nouns {
			delete(m, n)
		}
	}
}

// exposeByReference exposes every target a template reads while it is not yet
// covered, and every target when the template reads a whole record or image
// ($, ., .Payload, .Payload.After, toJson, range, ...).
func (c *pathCoverage) exposeByReference(value string) {
	if !strings.Contains(value, "{{") {
		return
	}
	for _, a := range templateAction.FindAllStringSubmatch(value, -1) {
		body := literalOrString.ReplaceAllString(a[1], " ")
		refs := fieldReference.FindAllString(body, -1)
		rest := fieldReference.ReplaceAllString(body, " ")
		broad := strings.ContainsAny(rest, "$") || strings.Contains(" "+rest+" ", " . ")
		for _, ref := range refs {
			if !specificDataPath(ref) {
				broad = true
				continue
			}
			segs := strings.Split(strings.TrimPrefix(ref, "."), ".")
			if strings.EqualFold(segs[0], "payload") {
				c.expose(segmentNouns(segs[2], c.idents, c.wanted))
			}
		}
		if broad {
			c.exposeAll()
		}
	}
}

// apply advances the coverage state past one processor.
func (c *pathCoverage) apply(p config.Processor) {
	name := builtinProcessorName(p.Plugin)
	conditional := strings.TrimSpace(p.Condition) != ""
	switch {
	case name == procFieldExclude:
		if !conditional {
			c.cover(p.Settings["fields"], true)
		}
	case name == procFieldSet:
		value := p.Settings["value"]
		c.exposeByReference(value)
		switch {
		case !masksWithValue(value):
			c.uncover(p.Settings["field"])
		case !conditional:
			c.cover(p.Settings["field"], false)
		}
	case name == "field.rename":
		pairs := strings.Split(p.Settings["mapping"], ",")
		for _, pair := range pairs {
			old, newName, ok := strings.Cut(strings.TrimSpace(pair), ":")
			if !ok {
				c.opaque()
				return
			}
			sides, nouns, _, okRef := c.fieldRef(old)
			if !okRef {
				continue
			}
			c.expose(nouns) // the value moves; the old name being empty is not protection
			parent := old[:strings.LastIndexByte(old, '.')+1]
			if len(sides) == 1 && strings.Count(strings.TrimPrefix(old, "."), ".") == 2 {
				c.uncover(parent + strings.TrimSpace(newName))
			}
		}
	case name == "field.convert":
		c.uncover(p.Settings["field"])
	case nonRestoringProcessors[name]:
	case restructuringProcessors[name]:
		c.clear()
	default:
		// Unknown or standalone: it may read and copy anything, and restore
		// anything. Invariant 6: it proves nothing.
		c.opaque()
	}
}

func (c *pathCoverage) opaque() {
	c.exposeAll()
	c.clear()
}

// uncoveredSensitiveNouns returns the targets no record path of candidate
// protects, in the order given. A candidate that does not parse covers
// nothing, and neither does one with no source or no destination. A pipeline
// whose dead-letter queue is anything but the built-in log can write the
// unprotected record elsewhere when a processor fails, so it covers nothing.
//
// prompt supplies the compound identifiers the request wrote out
// ("user_password", "customerEmail"): a field whose whole name is one of them
// is the field the request named.
func uncoveredSensitiveNouns(ctx context.Context, prompt string, nouns []string, candidate string) []string {
	pipelines, _ := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	if len(pipelines) == 0 {
		return slices.Clone(nouns)
	}
	idents := promptIdentifiers(prompt)
	missing := map[string]bool{}
	for _, p := range pipelines {
		var sources, dests []config.Connector
		for _, c := range p.Connectors {
			switch c.Type {
			case config.TypeSource:
				sources = append(sources, c)
			case config.TypeDestination:
				dests = append(dests, c)
			}
		}
		if len(sources) == 0 || len(dests) == 0 || dlqMayLeak(p.DLQ) {
			for _, n := range nouns {
				missing[n] = true
			}
			continue
		}
		for _, s := range sources {
			needBefore := !noBeforeSources[builtinProcessorName(s.Plugin)]
			for _, d := range dests {
				c := newPathCoverage(nouns, idents, needBefore)
				chain := make([]config.Processor, 0, len(s.Processors)+len(p.Processors)+len(d.Processors))
				chain = append(chain, s.Processors...)
				chain = append(chain, p.Processors...)
				chain = append(chain, d.Processors...)
				for _, proc := range chain {
					c.apply(proc)
				}
				for _, n := range nouns {
					if c.exposed[n] || !c.covered(n) {
						missing[n] = true
					}
				}
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(nouns), func(n string) bool { return !missing[n] })
}

// dlqMayLeak reports whether a pipeline's dead-letter queue can carry a record
// that failed before its protective processor ran. Only the built-in log
// (the default) is trusted not to.
func dlqMayLeak(d config.DLQ) bool {
	name := builtinProcessorName(d.Plugin)
	return strings.TrimSpace(d.Plugin) != "" && name != connLog
}
