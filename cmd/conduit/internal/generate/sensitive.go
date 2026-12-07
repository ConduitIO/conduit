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
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/conduitio/conduit/pkg/foundation/log"
	yamlparser "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
	"golang.org/x/text/unicode/norm"
)

// Requests that shape or protect data are refused, not generated.
//
// The semantic checker cannot prove that a removal, mask, rename or filter
// was applied to the right field or with the right condition: it checks
// connector roles and capability tags (a field.exclude of ANY field satisfies
// "remove the ssn"), and a request with no processors at all passes. A
// generated pipeline that silently keeps the data the user asked to protect is
// an exposure, so the command fails closed. There are three layers, because a
// word list over natural language is never complete:
//
//  1. an input check on a normalised prompt (this file's word lists, a
//     non-English refusal, and the intents ExtractIntent can name);
//  2. an output backstop (UnverifiableProcessors): a candidate that contains
//     any field.* or filter processor is refused, whatever the prompt said,
//     because the field or condition it targets cannot be verified;
//  3. no opt-in flag. An opt-in that is off by default is not a resolution.
//
// All three over-refuse on purpose ("drop duplicates", "the address of the
// broker", any request for a filter). That is the accepted trade for a Preview
// command: a false refusal costs one hand-written processor, a false pass
// leaks a record field.

// sensitiveVerbs are protective or shaping actions, matched as whole words in
// the inflections listed. Each entry is a regexp fragment without anchors.
var sensitiveVerbs = []string{
	`mask(?:s|ed|ing)?`,
	`redact(?:s|ed|ing|ion|ions)?`,
	`remov(?:e|es|ed|ing|al)`,
	`drop(?:s|ped|ping)?`,
	`exclud(?:e|es|ed|ing)`,
	`strip(?:s|ped|ping)?`,
	`delet(?:e|es|ed|ing|ion)`,
	`omit(?:s|ted|ting)?`,
	`hash(?:es|ed|ing)?`,
	`encrypt(?:s|ed|ing|ion)?`,
	`anonymi[sz](?:e|es|ed|ing|ation)`,
	`pseudonymi[sz](?:e|es|ed|ing|ation)`,
	`obfuscat(?:e|es|ed|ing|ion)`,
	`scrub(?:s|bed|bing)?`,
	`tokeni[sz](?:e|es|ed|ing|ation)`,
	`identif(?:y|ies|ied|ying|ication)`, // de-identify splits into "de" "identify"
	`hid(?:e|es|ing|den)|hid`,
	`censor(?:s|ed|ing)?`,
	`saniti[sz](?:e|es|ed|ing)`,
	`nullif(?:y|ies|ied|ying)`,
	`blank(?:s|ed|ing)?`,
	`null(?:s|ed|ing)?`,
	`zero(?:s|ed|ing|es)?`,
	`wip(?:e|es|ed|ing)`,
	`eras(?:e|es|ed|ing|ure)`,
	`purg(?:e|es|ed|ing)`,
	`truncat(?:e|es|ed|ing)`,
	`suppress(?:es|ed|ing)?`,
	`skip(?:s|ped|ping)?`,
	`ignor(?:e|es|ed|ing)`,
	`discard(?:s|ed|ing)?`,
	`clear(?:s|ed|ing)?`,
	`unset(?:s|ting)?`,
	`overwrit(?:e|es|ing)|overwritten|overwrote`,
	`replac(?:e|es|ed|ing)`,
	`protect(?:s|ed|ing|ion)?`,
	`rid`,
	`leav(?:e|es|ing)|left`, // "leave out", "leave off"
	`fil?ter(?:s|ed|ing)?`,
	`renam(?:e|es|ed|ing)`,
	`sets?|setting`,
	`convert(?:s|ed|ing)?`,
	`tak(?:e|es|ing)|took`, // "take out"
}

// sensitiveNegations are negation and subtraction words. A request that says
// what to leave out, or to keep only some columns, is a request to keep data
// away from the destination. They are refused on their own: a request that
// names a field and negates something is the common way to ask for removal,
// and the field is often a name no noun list contains.
var sensitiveNegations = []string{
	`not`, `no`, `never`, `nor`, `none`, `nothing`,
	`dont`, `doesnt`, `didnt`, `shouldnt`, `mustnt`, `wont`, `cant`, `cannot`, `isnt`, `arent`,
	`without`, `except`, `excepting`, `but`, `minus`, `sans`, `besides`, `apart`,
	`only`, `just`, `solely`, `merely`, `keep|keeps|keeping|kept`, `select|selects|selecting`,
	`project|projects|projecting`, `must`, `should`, `stay|stays`, `avoid|avoids|avoiding`,
	`prevent|prevents|preventing`, `leak|leaks|leaking`,
}

// sensitiveFieldRefs are words that point at a field of the record. The
// request then names data this command cannot verify a processor touches.
var sensitiveFieldRefs = []string{
	`fields?`, `columns?`, `cols?`, `attributes?`, `propert(?:y|ies)`, `payload`, `keys?`,
}

// sensitiveNouns are fields and regimes that mark a request as being about
// protected data, whatever the verb. They are matched against split
// identifiers, so email_address, creditCard and phone_number all hit.
var sensitiveNouns = []string{
	`ssns?`,
	`social`, `security`,
	`e?mails?`, `mailaddr`,
	`passwords?`, `passwd`, `pwd`,
	`phones?`, `mobile`,
	`cards?`, `credit`, `debit`, `cc`, `ccn`, `cvv`, `cvc`,
	`dob`, `birth`, `birthday`, `birthdate`,
	`address(?:es)?`, `addr`, `ip`,
	`pii`, `personal(?:ly)?`, `private`, `privacy`, `sensitive`, `confidential`, `secrets?`,
	`salary|salaries`, `income`, `balance`,
	`passports?`, `tax`, `tin`, `ein`, `iban`, `swift`, `national`, `licen[cs]e`,
	`tokens?`, `api`,
	`patient`, `diagnos[ie]s`, `medical`, `health`,
	`gdpr`, `hipaa`, `pci`, `ccpa`, `sox`,
}

var sensitiveRE = regexp.MustCompile(`\b(?:` +
	strings.Join(sensitiveVerbs, `|`) + `|` +
	strings.Join(sensitiveNegations, `|`) + `|` +
	strings.Join(sensitiveFieldRefs, `|`) + `|` +
	strings.Join(sensitiveNouns, `|`) + `)\b`)

// foreignWords are common German, Spanish and French function words and
// protective verbs written in plain ASCII, which the non-ASCII check cannot see
// ("ocultar el correo"). Only English prompts are supported, so a request in
// another language is refused rather than read as if its protective words were
// absent. The list is not exhaustive; it covers the languages the review
// probed, and anything with accents or another script is caught by the
// non-ASCII check.
var foreignRE = regexp.MustCompile(`\b(?:der|die|das|und|nach|ohne|nicht|kein|keine|feld|spalte|entfern\w*|maskier\w*|loesch\w*|verschl\w*|` +
	`el|los|las|del|para|con|sin|campo|columna|correo|elimin\w*|ocultar|borrar|enmascarar|quitar|cifrar|anonimizar|` +
	`le|les|des|vers|pas|sauf|champ|colonne|courriel|supprim\w*|masquer|chiffrer)\b`)

// promptTokens normalises prompt into lower-case ASCII words and reports
// whether it contains a non-ASCII letter after normalisation.
//
// Normalisation: NFKC (fullwidth "Ｍａｓｋ" becomes "Mask"), Unicode format
// characters dropped (zero-width joiners cannot split a word), apostrophes
// dropped ("don't" becomes "dont"), identifiers split on every non-letter
// (underscore, hyphen, dot, digit) and on camelCase boundaries, a separator-
// free copy of each split chunk added ("m-a-s-k" reads as "mask"), and runs of
// single letters merged ("m a s k").
func promptTokens(prompt string) (tokens []string, nonASCII bool) {
	for _, chunk := range strings.FieldsFunc(norm.NFKC.String(prompt), unicode.IsSpace) {
		var clean []rune
		for _, r := range chunk {
			switch {
			case unicode.Is(unicode.Cf, r), r == '\'', r == '\u2019', r == '\u2018', r == '`':
				continue
			case unicode.IsLetter(r) && r > unicode.MaxASCII:
				nonASCII = true
			}
			clean = append(clean, r)
		}
		parts := splitIdentifier(clean)
		tokens = append(tokens, parts...)
		if len(parts) > 1 {
			tokens = append(tokens, strings.Join(parts, ""))
		}
	}
	return mergeSingles(tokens), nonASCII
}

// splitIdentifier splits on non-letters and camelCase boundaries and
// lower-cases every part.
func splitIdentifier(rs []rune) []string {
	var parts []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range rs {
		if !unicode.IsLetter(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && len(cur) > 0 {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if unicode.IsLower(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return parts
}

// mergeSingles joins runs of two or more one-letter tokens ("m a s k") and
// keeps the originals' order.
func mergeSingles(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for i := 0; i < len(tokens); {
		j := i
		for j < len(tokens) && len(tokens[j]) == 1 {
			j++
		}
		if j-i >= 2 {
			out = append(out, strings.Join(tokens[i:j], ""))
			i = j
			continue
		}
		out = append(out, tokens[i])
		i++
	}
	return out
}

// SensitiveTerms returns the distinct protective verbs, negations, field
// references and sensitive nouns found in the normalised prompt, in order of
// first appearance. An empty result means the input check finds nothing.
func SensitiveTerms(prompt string) []string {
	tokens, _ := promptTokens(prompt)
	var terms []string
	for _, m := range sensitiveRE.FindAllString(strings.Join(tokens, " "), -1) {
		if !slices.Contains(terms, m) {
			terms = append(terms, m)
		}
	}
	return terms
}

// shapingCapabilities are the intents ExtractIntent can name whose target
// (which field, which condition) generate cannot verify.
var shapingCapabilities = []string{capMask, capFilter, capRename, capSet, capConvert}

// SensitiveRefusal returns why prompt must be refused before any provider
// call, or "" when the input check finds nothing. intent is ExtractIntent's
// read of the same prompt.
func SensitiveRefusal(prompt string, intent Intent) string {
	tokens, nonASCII := promptTokens(prompt)
	if nonASCII || foreignRE.MatchString(strings.Join(tokens, " ")) {
		return "the request contains non-English text; only English prompts are supported for now, because the check for requests to remove or protect data reads English only"
	}
	var reasons []string
	if terms := SensitiveTerms(prompt); len(terms) > 0 {
		reasons = append(reasons, "words: "+strings.Join(terms, ", "))
	}
	for _, c := range intent.Capabilities {
		if slices.Contains(shapingCapabilities, c) {
			reasons = append(reasons, "intent: "+c)
		}
	}
	if len(reasons) == 0 {
		return ""
	}
	return fmt.Sprintf("generate cannot yet verify requests to remove, mask, filter or otherwise shape data (%s), so it refuses them rather than write a pipeline that may still carry that data",
		strings.Join(reasons, "; "))
}

// UnverifiableProcessors is the output-side backstop. It returns the plugins
// of any field.* or filter processor in candidate, at pipeline or connector
// level. generate cannot verify which field such a processor touches or what a
// filter lets through, and a candidate that has one came from a prompt the
// input check did not catch. An unparseable candidate returns nothing: it has
// not passed validate, so it is never returned to the caller.
func UnverifiableProcessors(ctx context.Context, candidate string) []string {
	pipelines, _ := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	var found []string
	for _, p := range pipelines {
		for _, proc := range allProcessors(p) {
			name := strings.ToLower(strings.TrimPrefix(proc.Plugin, "builtin:"))
			if (strings.HasPrefix(name, "field.") || strings.Contains(name, "filter")) && !slices.Contains(found, name) {
				found = append(found, name)
			}
		}
	}
	return found
}
