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
	"slices"
	"strings"
)

// Sensitive-data requests are refused before any provider call.
//
// The semantic checker cannot yet prove that a removal, mask or redaction was
// applied to the right field: it checks connector roles and capability tags
// (a field.exclude of ANY field satisfies "remove the ssn"), and a request
// with no processors at all passes. A generated pipeline that silently keeps
// the data the user asked to protect is an exposure, so until verification is
// structural (the field the request names must be the field a processor
// removes) the command fails closed: a request that mentions a protective
// action or a sensitive field is refused, not generated and not judged.
//
// This is a keyword match on purpose. It over-refuses ("drop duplicates",
// "the address of the broker"), and that is the accepted trade for a Preview
// command: a false refusal costs one hand-written processor, a false pass
// leaks a record field. There is no opt-in flag; an opt-in that is off by
// default is not a resolution.

// sensitiveVerbs are protective actions, matched as whole words in every
// inflection listed. Each entry is a regexp fragment without anchors.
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
	`de-?identif(?:y|ies|ied|ying|ication)`,
	`hid(?:e|es|ing|den)|hid`,
	`censor(?:s|ed|ing)?`,
	`saniti[sz](?:e|es|ed|ing)`,
	`nullif(?:y|ies|ied|ying)`,
	`without`,
	`except`,
	`leave(?:s)? out|leaving out|left out`,
	`filter(?:s|ed|ing)? out`,
	`take(?:s|n)? out|took out|taking out`,
	`get(?:s)? rid of|getting rid of`,
}

// sensitiveNouns are fields and regimes that mark a request as being about
// protected data, whatever the verb.
var sensitiveNouns = []string{
	`ssns?`,
	`social[ -]security`,
	`e-?mails?`,
	`passwords?`,
	`passwd`,
	`phones?`,
	`cards?`, // also covers "credit card" and "card number"
	`dob`,
	`date[ -]of[ -]birth`,
	`birth ?dates?`,
	`address(?:es)?`,
	`pii`,
	`personal(?:ly)?`,
	`sensitive`,
	`confidential`,
	`salary|salaries`,
	`passports?`,
	`tax[ -]ids?`,
	`gdpr`,
	`hipaa`,
	`pci`,
}

var sensitiveRE = regexp.MustCompile(
	`\b(?:` + strings.Join(sensitiveVerbs, `|`) + `|` + strings.Join(sensitiveNouns, `|`) + `)\b`)

// SensitiveTerms returns the distinct protective verbs and sensitive nouns
// found in prompt, lower-cased and in order of first appearance. An empty
// result means the prompt makes no request this command refuses.
func SensitiveTerms(prompt string) []string {
	var terms []string
	for _, m := range sensitiveRE.FindAllString(strings.ToLower(prompt), -1) {
		if !slices.Contains(terms, m) {
			terms = append(terms, m)
		}
	}
	return terms
}
