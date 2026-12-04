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
	"strings"

	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/provisioning/config"
)

// Sensitive-intent check (drift section G4 of the generate design doc).
//
// The capability judge only checks what extraction learned: anything it left
// empty is not judged. For most requests that is the right, generous default.
// For a request to remove or mask sensitive data it is an exposure gap: a
// pipeline with no processor at all validates, matches, and delivers the
// column the user asked to protect. So this check is a floor under the
// capability judge, and it fails CLOSED. When the request carries a
// sensitive-data cue and the candidate has no processor able to change a
// field, the verdict is not a match, whatever extraction found, and the final
// failure is generate.sensitive_intent_unverified rather than a pipeline that
// the tool calls valid.
//
// What the check does not do: it does not prove the processor covers the
// field the user named. It proves a field-changing processor is present, and
// the capability judge still demands field.exclude for the cues it extracts.

// sensitiveCueNouns are the values a request protects. "emails" (plural) is
// absent on purpose: "drop emails flagged as spam" is a filter on records,
// and rejecting its correct pipeline is the failure #2943 is about.
// "email" in the singular is the field.
var sensitiveCueNouns = []string{"ssn", "ssns", "pii", "password", "passwords", "secret", "secrets", "token", "tokens", "email"}

// protectiveVerbs remove, hide or rewrite a value. A sensitive noun near one
// is a cue. The list lives here, in one table, and TestSensitiveCue holds
// both what it catches and what it must leave alone.
var protectiveVerbs = []string{
	wordRedact, capMask, wordRemove, wordDrop, wordExclude, "anonymize", "anonymise",
	"hash", "obfuscate", "scrub", wordStrip, "delete", "omit", "hide",
}

// standaloneProtective cue on their own: they only ever mean hiding data.
var standaloneProtective = []string{wordRedact, capMask, "anonymize", "anonymise"}

// fieldChangingProcessors can remove or change a field's value, so a
// candidate carrying one is not the empty-handed shape this check refuses.
// A standalone: reference is unknown to the catalog and may do anything, so
// it counts too (the same call hasCapability makes in the other direction).
var fieldChangingProcessors = map[string]bool{
	procFieldExclude:    true,
	procFieldSet:        true,
	"field.rename":      true,
	"field.convert":     true,
	"custom.javascript": true,
}

// sensitiveCue returns the cue that makes prompt a request to remove or mask
// sensitive data, or "" when it carries none.
func sensitiveCue(prompt string) string {
	tokens := promptWordsWithBreaks(prompt)

	forms := inflectAll(standaloneProtective)
	if standaloneCue(tokens, standaloneProtective) {
		for _, w := range tokens {
			if forms[w] {
				return w
			}
		}
	}

	nouns := map[string]bool{}
	for _, n := range sensitiveCueNouns {
		nouns[n] = true
	}
	verbs := inflectAll(protectiveVerbs)
	for i, w := range tokens {
		isNoun := nouns[w]
		// "credit card" is two words: the second is the noun.
		if w == "card" && i > 0 && tokens[i-1] == "credit" {
			isNoun = true
		}
		if !isNoun {
			continue
		}
		// Fail closed: a protective verb anywhere in the noun's clause (up to
		// a sentence break) is a cue. Distance and any keep verb in between do
		// not clear it; a false positive costs a retry, a miss ships the value.
		for _, dir := range []int{-1, 1} {
			for j := i + dir; j >= 0 && j < len(tokens) && tokens[j] != breakStop; j += dir {
				if verbs[tokens[j]] {
					return w
				}
			}
		}
		// "without the password column" reads as dropping it.
		for j := max(0, i-withoutWindow-1); j < i; j++ {
			if tokens[j] == "without" {
				return w
			}
		}
	}
	return ""
}

// hasFieldChangingProcessor reports whether any of procs is a processor from
// fieldChangingProcessors or a standalone reference.
func hasFieldChangingProcessor(procs []config.Processor) bool {
	for _, p := range procs {
		if fieldChangingProcessors[builtinProcessorName(p.Plugin)] {
			return true
		}
		if plugin.FullName(p.Plugin).PluginType() == plugin.PluginTypeStandalone {
			return true
		}
	}
	return false
}

// sensitiveIssue is the message for a request with a sensitive cue and no
// field-changing processor. It names the cue from this file's table, never
// text copied from the prompt, so it is safe to feed back to the model.
func sensitiveIssue(cue string) string {
	return "the request asks to remove or mask sensitive data (cue " + strings.ToLower(cue) +
		") but the pipeline has no processor that removes or changes a field, so the protective step " +
		"could not be verified: add a field.exclude processor for the field the request names"
}
