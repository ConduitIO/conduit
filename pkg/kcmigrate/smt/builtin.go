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

package smt

import (
	"strconv"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Classes with a translator in this version, without their $Key/$Value
// suffix. Each one ships with the Kafka Connect oracle cases that prove it
// exact (tests/migrate/smt-oracle, design decision 21):
// tests/migrate/smt-oracle/replay/translators_test.go fails when a class is
// translated without its diff, and when a chain of the oracle suites that has
// no diff is translated.
const (
	kcTransforms = "org.apache.kafka.connect.transforms."
	kcPredicates = kcTransforms + "predicates."

	classFilter      = kcTransforms + "Filter"
	classRegexRouter = kcTransforms + "RegexRouter"

	classTopicNameMatches  = kcPredicates + "TopicNameMatches"
	classHasHeaderKey      = kcPredicates + "HasHeaderKey"
	classRecordIsTombstone = kcPredicates + "RecordIsTombstone"
)

// Fixes many refusals share.
const (
	fixKeep = "Keep this connector on Kafka Connect, or replace the transform by hand with processors and remove it from the Kafka Connect config."
)

// Option names the translators read.
const (
	optRegex       = "regex"
	optReplacement = "replacement"
	optPattern     = "pattern"
	optHeaderName  = "name"
)

// collectionPath is what every topic expression of this version reads.
const collectionPath = Path(`.Metadata["opencdc.collection"]`)

func refuse(option, reason, fix string) (Result, error) {
	return Result{Refusal: &Refusal{Code: kcmigrate.CodeSMTUnsupported.Reason(), Reason: reason, Fix: fix, Option: option}}, nil
}

func refuseWith(r *Refusal) (Result, error) { return Result{Refusal: r}, nil }

// variantRefusal refuses a class written with a $Key/$Value suffix it does
// not have: Kafka Connect cannot load it and fails the connector.
func variantRefusal(t *SMT) *Refusal {
	if t.Side != SideNone {
		return &Refusal{
			Code:   kcmigrate.CodeSMTUnsupported.Reason(),
			Reason: "Kafka Connect has no class " + t.Class + " and fails the connector.",
			Fix:    "Set transforms." + t.Alias + ".type to " + t.Base + ", then re-run.",
		}
	}
	return nil
}

// translateFilter: Kafka Connect's Filter drops every record its predicate
// matches, and every record when it has none. A filter processor does the
// same with the predicate as its condition (the chain ANDs it in, negated
// for negate=true). It reads and writes nothing of the record.
func translateFilter(_ *Chain, t *SMT) (Result, error) {
	if r := variantRefusal(t); r != nil {
		return refuseWith(r)
	}
	return Result{Processors: []Processor{{Plugin: "filter"}}}, nil
}

// translateRegexRouter rewrites the topic expression (design, "Topic
// expression"): matches() then replaceFirst() on the topic, with the
// pattern and replacement translated (regex.go). With a predicate the
// topic is rewritten only for the records it matches. The expression is
// evaluated against the final record, so the chain refuses the router when
// a later transform writes what it reads.
func translateRegexRouter(c *Chain, t *SMT) (Result, error) {
	if r := variantRefusal(t); r != nil {
		return refuseWith(r)
	}
	pattern, ok := t.Option(optRegex)
	if !ok || pattern == "" {
		at := ""
		if ok {
			at = optRegex
		}
		return refuse(at, "regex is not set, and Kafka Connect rejects the config.", "Set transforms."+t.Alias+".regex, then re-run.")
	}
	replacement, ok := t.Option(optReplacement)
	if !ok {
		return refuse("", "replacement is not set, and Kafka Connect rejects the config.", "Set transforms."+t.Alias+".replacement, then re-run.")
	}
	topic, known := c.Topic()
	if !known {
		return refuseWith(c.TopicRefusal())
	}
	if c.Capability(roleDestination).TopicSetting == "" {
		return refuseWith(&Refusal{
			Code: kcmigrate.CodeTargetCapabilityMissing.Reason(),
			Reason: "The destination " + c.env.Destination + " has no setting that names a Kafka topic, so a rewritten topic has nowhere to go. " +
				"The S3 destination names objects from opencdc.collection only with a partitioner other than its default, and has no topic setting.",
			Fix: "Keep this connector on Kafka Connect, or remove the transform if the destination's own naming is acceptable.",
		})
	}
	re, why := translatePattern(pattern)
	if why != "" {
		return refuse(optRegex, "The regex is not translated: "+why+".", regexFix(t.Alias, optRegex))
	}
	rep, why := translateReplacement(replacement, re)
	if why != "" {
		return refuse(optReplacement, "The replacement is not translated: "+why+".", regexFix(t.Alias, optReplacement))
	}
	route := RegexRoute(re.pattern, rep, topic)
	if t.Predicate != "" {
		route = "ternary (" + route + ") (" + topic + ") (" + t.PredicateCondition + ")"
	}
	c.SetTopic(route)
	return Result{
		Claimed:       []string{optRegex, optReplacement},
		Reason:        "Rewrites the topic the destination writes to, as Kafka Connect's matches() then replaceFirst() does.",
		Reads:         []Path{collectionPath},
		UsesPredicate: t.Predicate != "",
	}, nil
}

func regexFix(alias, opt string) string {
	return "Rewrite transforms." + alias + "." + opt + " with constructs that mean the same in Java and Go (literals, classes, \\d \\w \\s, ^ $ \\b, quantifiers, groups and (?i)), or keep this connector on Kafka Connect."
}

// translateTopicNameMatches: Kafka Connect matches the whole topic against
// the pattern. The condition does the same on the topic expression at the
// position of the transform that names the predicate.
func translateTopicNameMatches(c *Chain, p *Predicate) (PredicateResult, error) {
	pattern, ok := p.Option(optPattern)
	if !ok || pattern == "" {
		return PredicateResult{Refusal: &Refusal{
			Code: kcmigrate.CodeSMTUnsupported.Reason(), Reason: "pattern is not set or is empty, and Kafka Connect rejects the config.",
			Fix: "Set predicates." + p.Alias + ".pattern, then re-run.",
		}}, nil
	}
	topic, known := c.Topic()
	if !known {
		return PredicateResult{Refusal: c.TopicRefusal()}, nil
	}
	re, why := translatePattern(pattern)
	if why != "" {
		return PredicateResult{Refusal: &Refusal{
			Code: kcmigrate.CodeSMTUnsupported.Reason(), Option: optPattern,
			Reason: "The pattern is not translated: " + why + ".", Fix: regexFix(p.Alias, optPattern),
		}}, nil
	}
	return PredicateResult{
		Condition: "regexMatch `^(?:" + re.pattern + ")$` (" + topic + ")",
		Claimed:   []string{optPattern},
		Reads:     []Path{collectionPath},
	}, nil
}

// translateHasHeaderKey: Kafka Connect matches a record with at least one
// header of that name, whatever its value (null included). Outside mirror
// mode the Kafka source writes every header as metadata
// kafka.header.<name> (a null value as ""), so the predicate is "that
// metadata key is present". A template cannot test a key of
// opencdc.Metadata for presence directly (index returns "" for a missing
// key and for an empty value alike, and sprig's hasKey does not take
// opencdc.Metadata), so the condition looks for the JSON-encoded key,
// preceded by { or , and followed by a colon, in the JSON-encoded metadata.
// JSON escapes every quote inside a string as \", so {" and ," occur only
// where a key starts, and a key that merely ends with the text (a header
// named a"kafka.header.X) does not match. It applies only on a sink chain
// from the Kafka source: on a source chain the headers are the ones its
// records are produced with.
func translateHasHeaderKey(c *Chain, p *Predicate) (PredicateResult, error) {
	name, ok := p.Option(optHeaderName)
	if !ok || name == "" {
		return PredicateResult{Refusal: &Refusal{
			Code: kcmigrate.CodeSMTUnsupported.Reason(), Reason: "name is not set or is empty, and Kafka Connect rejects the config.",
			Fix: "Set predicates." + p.Alias + ".name, then re-run.",
		}}, nil
	}
	prefix := c.Capability(roleSource).HeaderPrefix
	switch {
	case c.Scope() != rules.ScopeSink:
		return PredicateResult{Refusal: &Refusal{
			Code:   kcmigrate.CodeSMTUnsupported.Reason(),
			Reason: "On a source connector the headers are the ones its records are produced with (Debezium headers, MirrorMaker's replicated headers), which the Conduit source does not carry alike.",
			Fix:    fixKeep,
		}}, nil
	case prefix == "":
		return PredicateResult{Refusal: &Refusal{
			Code:   kcmigrate.CodeTargetCapabilityMissing.Reason(),
			Reason: "The source " + c.env.Source + " does not carry Kafka headers into the record metadata.",
			Fix:    fixKeep,
		}}, nil
	case c.MirrorMetadata():
		return PredicateResult{Refusal: &Refusal{
			Code:   kcmigrate.CodeTargetCapabilityMissing.Reason(),
			Reason: "The Kafka source runs in mirror mode, which leaves out the metadata entry of a header that is not valid UTF-8.",
			Fix:    fixKeep,
		}}, nil
	case !isPlainText(name):
		return PredicateResult{Refusal: &Refusal{
			Code: kcmigrate.CodeSMTUnsupported.Reason(), Option: optHeaderName,
			Reason: "The header name is not printable ASCII, and the condition cannot tell a header name that is not valid UTF-8 from one that is.",
			Fix:    fixKeep,
		}}, nil
	}
	key := strconv.Quote(prefix + name)
	return PredicateResult{
		Condition: `or (contains (print "{" (toJson ` + key + `) ":") (toJson .Metadata)) (contains (print "," (toJson ` + key + `) ":") (toJson .Metadata))`,
		Claimed:   []string{optHeaderName},
		Reads:     []Path{".Metadata"},
	}, nil
}

// isPlainText reports whether s is printable ASCII.
func isPlainText(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7E {
			return false
		}
	}
	return true
}

// translateRecordIsTombstone is not translated in this version.
//
// On a Debezium source before an unwrap point, Kafka Connect's predicate
// matches only Debezium's own tombstone after a delete, which native CDC does
// not emit (the output-shape note covers it), so the design translates it to a
// constant false. No committed oracle case shows that: the goldens apply the
// predicate to hand-written records, and to real Debezium events only after
// ExtractField of after (pg-envelope), which this version does not translate.
// A translation without its diff is refused, so a delete's handling after an
// unwrap point is settled together with the unwrap SMTs.
//
// On a sink or MirrorMaker chain the Kafka source writes a null Kafka value
// and an empty one alike, so a tombstone cannot be told from an empty record.
func translateRecordIsTombstone(c *Chain, _ *Predicate) (PredicateResult, error) {
	if !c.SchemaMode() {
		return PredicateResult{Refusal: &Refusal{
			Code:   kcmigrate.CodeTargetCapabilityMissing.Reason(),
			Reason: "The Kafka source writes a null Kafka value and an empty one alike, so a tombstone cannot be told from an empty record.",
			Fix:    fixKeep,
		}}, nil
	}
	return PredicateResult{Refusal: &Refusal{
		Code: kcmigrate.CodeSMTUnsupported.Reason(),
		Reason: "A tombstone on a Debezium source depends on whether an unwrap transform ran before the predicate and on its delete mode. " +
			"This version translates no unwrap transform, and no oracle case shows what the predicate matches on a real Debezium envelope before one.",
		Fix: fixKeep,
	}}, nil
}
