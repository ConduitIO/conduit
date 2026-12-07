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
	"regexp"
	"strings"
	"unicode"
)

// Request targets: which fields a protective request names.
//
// A noun table alone trails every paraphrase ("customer name", "user_mail",
// "mailAddr" all missed it), so the floor also takes its targets from the
// request's own words. For every protective verb (the blanket vocabulary) the
// text it governs is read for:
//
//   - sensitive nouns from the table (sensitiveNounTable);
//   - identifiers the request wrote out (user_mail, mailAddr, customer_ssn);
//   - "<words> field/column/attribute/property" phrases ("the customer name
//     field", "the gender, race and religion columns").
//
// Identifiers and phrases become "field:<name>" targets. A processor covers a
// "field:<name>" target only through a path segment whose name is that name
// (customer_name, customerName), so a field.exclude on an unrelated field never
// satisfies a request about another one, whatever the capability judge says.
//
// A protective verb whose text names nothing at all ("drop duplicates",
// "de-identify customer rows", "remove everything else") has no field the
// floor could verify. That is not a pass: unmappedProtectiveTerms reports it
// and Generate refuses with generate.sensitive_intent_unsupported before any
// provider call (the blanket refusal of #3685 survives for exactly these).

// fieldTargetPrefix marks a request-named field among the nouns.
const fieldTargetPrefix = "field:"

// fieldHeads are the words that say the words before them name a field.
var fieldHeads = wordSet("field column attribute property")

// stopWords end a field phrase when walking back from its head: the phrase
// is only the words directly before the head, after the last of these.
var stopWords = wordSet("from to in into of on with within for at by as then that which who is are be should must will would can could if when where after before also so not just and or but " +
	"read write send copy keep take make get set add use run create build stream sync move load export import publish consume produce pipeline records record rows row table tables data " +
	"postgres kafka s3 file generator log mysql redis")

// determiners are skipped, and they end the item before them: "the email, the
// phone and the ssn fields" is three items.
var determiners = wordSet("the a an all any each every their its this that these those only my our your his her some both")

// contrastCuts end the text a verb governs on the right: "remove the ssn but
// keep the id field" does not target the id.
var contrastCut = regexp.MustCompile(`(?i)\b(?:but|while|however|whereas|although|though|keep(?:s|ing)?|retain(?:s|ing)?|preserv(?:e|es|ing)|includ(?:e|es|ing)|copy(?:ing)?|pass(?:es|ing)?|forward(?:s|ing)?|leav(?:e|es|ing) (?:the|all|every|it)|manten(?:er|ga)|behalte(?:n)?|garde(?:r)?)\b`)

// clauseBreak ends a request clause.
var clauseBreak = regexp.MustCompile(`[;!?\n]|\.(?:\s|$)`)

// verbRegions returns, for each protective verb in prompt, the text it
// governs: the text after the verb up to the end of its clause or a contrast
// word, or, when that holds nothing, the text before it back to the previous
// clause break ("the ssn field should be removed"). The original-case text is
// returned so identifiers keep their camelCase.
func verbRegions(prompt string) [][2]string {
	folded := foldAccents(prompt)
	lower := strings.ToLower(folded)
	if len(lower) != len(folded) {
		folded = lower // exotic case mapping changed the length; offsets win over case
	}
	var out [][2]string
	for _, m := range blanketVerbRE.FindAllStringIndex(lower, -1) {
		after := folded[m[1]:]
		if loc := clauseBreak.FindStringIndex(after); loc != nil {
			after = after[:loc[0]]
		}
		if loc := contrastCut.FindStringIndex(after); loc != nil {
			after = after[:loc[0]]
		}
		before := folded[:m[0]]
		if !pronounOnly(after) {
			if locs := clauseBreak.FindAllStringIndex(before, -1); len(locs) > 0 {
				before = before[locs[len(locs)-1][1]:]
			}
		}
		// else: "The ssn is sensitive. Drop it." The verb governs a pronoun,
		// so the text it refers to is anywhere before it.
		// The verb is part of both regions: a bare "token" or "mobile" is
		// sensitive beside a removal verb ("remove the token").
		verb := folded[m[0]:m[1]]
		out = append(out, [2]string{verb + " " + after, before + " " + verb})
	}
	return out
}

// pronounOnly reports whether text is nothing but pronouns and filler: the
// verb governs something said earlier.
func pronounOnly(text string) bool {
	words := strings.Fields(strings.ToLower(text))
	if len(words) == 0 {
		return false
	}
	for _, w := range words {
		w = strings.Trim(w, ",.;:!?")
		if !wordSet("it them this that these those they please too also all")[w] {
			return false
		}
	}
	return true
}

// requestFieldTargets returns the "field:<name>" targets the request names
// around its protective verbs, in order of first appearance.
func requestFieldTargets(prompt string) []string {
	var out []string
	for _, r := range verbRegions(prompt) {
		// The text before the verb is read only when the text after it
		// names nothing ("the ssn field should be removed"); otherwise it is
		// the rest of the request ("read from MyTable, drop the ssn").
		names := fieldNamesIn(r[0])
		if len(names) == 0 && len(nounsIn(r[0], false)) == 0 {
			names = fieldNamesIn(r[1])
		}
		for _, name := range names {
			out = appendUnique(out, fieldTargetPrefix+name)
		}
	}
	return out
}

// productNames are CamelCase product names that are not field identifiers.
var productNames = wordSet("postgresql mysql mongodb dynamodb bigquery clickhouse elasticsearch opensearch rabbitmq mariadb sqlserver cosmosdb timescaledb singlestore cockroachdb planetscale snowflake motherduck duckdb jetstream pubsub eventbridge kinesis redshift databricks")

// regionNamesTarget reports whether text names a field: a table noun, an
// identifier or a field phrase.
func regionNamesTarget(text string) bool {
	return hasConcreteTarget(nounsIn(text, false)) || len(fieldNamesIn(text)) > 0
}

// unmappedProtectiveTerms returns the blanket terms the floor cannot map to a
// concrete field: a protective verb whose governed text names no field, or a
// blanket term with no noun-table, identifier or phrase mapping anywhere in
// the request. An empty result means every protective term has a target.
func unmappedProtectiveTerms(prompt string) []string {
	var out []string
	lower := strings.ToLower(foldAccents(prompt))
	verbs := blanketVerbRE.FindAllStringIndex(lower, -1)
	regions := verbRegions(prompt)
	for i, m := range verbs {
		if i < len(regions) && !regionNamesTarget(regions[i][0]) && !regionNamesTarget(regions[i][1]) {
			out = appendUnique(out, lower[m[0]:m[1]])
		}
	}
	// A blanket noun with no mapping at all: the table is a superset of the
	// blanket nouns (TestSensitiveFloor_NeverNarrowerThanTheBlanket), so this
	// only fires if the two drift apart, and then it fails closed.
	if len(nounsIn(prompt, false)) == 0 && len(requestFieldTargets(prompt)) == 0 {
		for _, m := range blanketNounRE.FindAllString(lower, -1) {
			out = appendUnique(out, m)
		}
	}
	return out
}

// token is one whitespace-separated word of a request region.
type token struct {
	text  string // trimmed of surrounding punctuation, original case
	comma bool   // a comma or semicolon followed it
}

// tokenize splits text into tokens, trimming punctuation but keeping the
// underscores and dots inside identifiers and paths.
func tokenize(text string) []token {
	var out []token
	for _, raw := range strings.Fields(text) {
		comma := strings.HasSuffix(raw, ",") || strings.HasSuffix(raw, ";")
		t := strings.TrimFunc(raw, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
		})
		if t != "" {
			out = append(out, token{text: t, comma: comma})
		}
	}
	return out
}

// fieldNamesIn returns the field names text names by identifier or by field
// phrase, as written (identifiers) or joined with underscores (phrases).
func fieldNamesIn(text string) []string {
	toks := tokenize(text)
	var out []string
	for i, t := range toks {
		if name, ok := identifierName(t.text); ok {
			out = appendUnique(out, name)
			continue
		}
		lw := strings.ToLower(t.text)
		if !fieldHeads[lw] && !fieldHeads[strings.TrimSuffix(lw, "s")] {
			continue
		}
		for _, item := range phraseItemsBefore(toks, i) {
			out = appendUnique(out, item)
		}
	}
	return out
}

// identifierName reports whether word is an identifier the request wrote out
// (snake_case, camelCase, or the last segment of a dotted path) and returns
// the field name.
func identifierName(word string) (string, bool) {
	if i := strings.LastIndexByte(word, '.'); i >= 0 {
		word = word[i+1:]
	}
	if len(word) < 2 || !unicode.IsLetter([]rune(word)[0]) || productNames[strings.ToLower(word)] {
		return "", false
	}
	if strings.Contains(word, "_") && strings.Trim(word, "_") != "" {
		return word, true
	}
	if len(splitIdentifier([]rune(word))) > 1 {
		// "SSNs" and plain capitalised words are not humps (splitIdentifier
		// treats an acronym plural as one part).
		return word, true
	}
	return "", false
}

// maxPhraseWords bounds a field phrase ("the customer billing name field").
const maxPhraseWords = 3

// phraseItemsBefore walks back from the field head at toks[head] collecting
// the list of items it governs ("email, phone and ssn fields" is three).
// Each item is up to maxPhraseWords words, lower-cased and joined with an
// underscore. An item that is itself a sensitive-noun phrase is left to the
// noun table (it is checked there), except that it is never dropped silently:
// the noun is required either way.
func phraseItemsBefore(toks []token, head int) []string {
	var items []string
	var cur []string
	flush := func() {
		if len(cur) == 0 {
			return
		}
		phrase := strings.Join(cur, " ")
		cur = nil
		if len(nounsIn(phrase, false)) > 0 {
			return
		}
		if len(phrase) < 2 {
			return
		}
		items = append(items, strings.ReplaceAll(phrase, " ", "_"))
	}
	for j := head - 1; j >= 0; j-- {
		w := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(toks[j].text, "'s"), "’s"))
		if j < head-1 && toks[j].comma {
			flush() // a comma after toks[j] separates it from the item after
		}
		switch {
		case w == "and" || w == "or":
			flush()
			continue
		case determiners[w]:
			flush()
			continue
		case stopWords[w] || blanketVerbRE.MatchString(w):
			flush()
			return items
		}
		if _, isIdent := identifierName(toks[j].text); isIdent {
			flush()
			continue // identifiers are named on their own
		}
		if len(cur) >= maxPhraseWords {
			flush()
			return items
		}
		cur = append([]string{w}, cur...)
	}
	flush()
	return items
}

// fieldTargetName returns the name of a "field:<name>" noun, and false for a
// table noun.
func fieldTargetName(noun string) (string, bool) {
	return strings.CutPrefix(noun, fieldTargetPrefix)
}

// wantedFieldKeys maps identKey(name) to the noun for every field target in
// nouns, which is how a path segment is recognized as a requested field.
func wantedFieldKeys(nouns []string) map[string]string {
	out := map[string]string{}
	for _, n := range nouns {
		if name, ok := fieldTargetName(n); ok {
			out[identKey(name)] = n
		}
	}
	return out
}
