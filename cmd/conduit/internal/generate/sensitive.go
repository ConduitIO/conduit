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
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	yamlparser "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
)

// Sensitive-data floor (drift section G4 of the generate design doc).
//
// The capability judge only checks what extraction learned: anything it left
// empty is not judged. For a request that touches sensitive data that is an
// exposure gap: a pipeline with no processor at all validates, matches, and
// delivers the column the user asked to protect. Earlier revisions of this
// floor looked for a protective VERB near a sensitive noun, and the verb and
// word-window heuristics kept leaking: "strip the phone numbers", "keep
// everything except the password", "The ssn is sensitive. Drop it." and
// "censor the ssn" all got through, and "hide the ssn" was cleared by an
// unrelated field.set.
//
// So the floor is keyed on the NOUN and fails closed. If the request
// mentions a sensitive noun, generation fails with
// generate.sensitive_intent_unverified unless, for every such noun, either:
//
//	(a) the generated pipeline has an unconditional field.exclude, or a
//	    field.set whose value is a constant literal or a template that reads
//	    no sensitive field (masksWithValue), whose configured field names
//	    that noun; or
//	(b) the caller passed Input.AllowSensitivePassthrough
//	    (--allow-sensitive-passthrough), which says in its own name that the
//	    sensitive fields flow through unmodified.
//
// Nothing else clears it. A verb never does: verbs only choose which
// processor the error suggests (suggestedSensitiveFix). A "keep" phrase never
// does. A standalone: plugin name never does, because a name proves nothing
// about which field the plugin touches; neither does custom.javascript,
// whose script is not a configured field. A processor with a condition never
// does, because it leaves the other records unprotected.
//
// The cost is false positives: "copy users including emails" now needs the
// opt-in. That is the intended trade. A false positive costs the user one
// flag or one retry; a miss ships the value the user named.

// Canonical sensitive nouns. mentionedSensitiveNouns returns these, the
// --json intent block reports them, and the field match compares them.
const (
	nounSSN            = "ssn"
	nounEmail          = "email"
	nounPassword       = "password"
	nounPhone          = "phone"
	nounCard           = "card"
	nounDOB            = "dob"
	nounAddress        = "address"
	nounIBAN           = "iban"
	nounAccount        = "account"
	nounToken          = "token"
	nounAPIKey         = "apikey"
	nounSecret         = "secret"
	nounCredential     = "credential"
	nounPassport       = "passport"
	nounLicense        = "license"
	nounNationalID     = "nationalid"
	nounRouting        = "routing"
	nounTaxID          = "taxid"
	nounHealth         = "health"
	nounBiometric      = "biometric"
	nounPrivateKey     = "privatekey"
	nounSecurityAnswer = "securityanswer"
)

// sensitivePhrase is a run of words (singular, lowercase) that names noun.
type sensitivePhrase struct {
	noun  string
	words []string
}

// sensitiveNounTable lists, per canonical noun, the phrases that name it, so
// "social security", "ssn" and "ssns" are one requirement and one field
// match. Phrases are singular; sensitiveWords singularizes the text it is
// compared with.
var sensitiveNounTable = []struct {
	noun    string
	phrases string // comma-separated
}{
	{nounSSN, "ssn, social security"},
	{nounEmail, "email, e mail"},
	{nounPassword, "password, passwd, pwd, passcode, passphrase"},
	{nounPhone, "phone, telephone"},
	{nounCard, "credit card, debit card, card number, creditcard, cardnumber, cc, ccn"},
	{nounDOB, "dob, date of birth, birth date, birthdate, birthday"},
	{nounAddress, "address"},
	{nounIBAN, "iban"},
	{nounAccount, "account number, accountnumber, bank account"},
	{nounToken, "token"},
	{nounAPIKey, "api key, apikey"},
	{nounSecret, "secret, client secret, clientsecret"},
	{nounCredential, "credential"},
	{nounPassport, "passport"},
	{nounLicense, "driver license, driver s license, drivers license, driving license, driverslicense, license number, licence number, licensenumber"},
	{nounNationalID, "national id, national identifier, national identification, nationalid, sin, nino, social insurance, national insurance"},
	{nounRouting, "routing number, routingnumber, routing no"},
	{nounTaxID, "tax id, taxid, tax identification, taxpayer id, ein, itin"},
	// Health words are matched after singular(): "diagnosis" reads "diagnosi".
	{nounHealth, "medical, health, diagnosi, diagnose, prescription"},
	{nounBiometric, "biometric, fingerprint, faceprint"},
	{nounPrivateKey, "private key, privatekey"},
	{nounSecurityAnswer, "security answer, security question, securityanswer"},
	{nounPII, "pii, personal data, personal information"},
}

// sensitivePhrases is sensitiveNounTable flattened for matching.
var sensitivePhrases = func() []sensitivePhrase {
	var out []sensitivePhrase
	for _, e := range sensitiveNounTable {
		for _, p := range strings.Split(e.phrases, ",") {
			out = append(out, sensitivePhrase{noun: e.noun, words: strings.Fields(p)})
		}
	}
	return out
}()

// nounPII is the class-level noun: a request that protects "the data" or
// "pii" without naming a field. A processor on any sensitive field covers it.
const nounPII = "pii"

// classLevelVerbs protect records without naming a field. They carry the pii
// noun on their own. "mask the topic name" is still left alone by
// standaloneCue's denied-object rule.
var classLevelVerbs = []string{wordRedact, capMask, "anonymize", "anonymise", "pseudonymize", "pseudonymise"}

// maskingProcessors are the builtin processors that can remove or overwrite
// a configured field, with the setting that names it. Only these can satisfy
// the floor, and only through that setting.
var maskingProcessors = map[string]string{
	procFieldExclude: "fields",
	procFieldSet:     "field",
}

// wordBreak separates clauses in sensitiveWords so a phrase never spans one.
const wordBreak = "|"

// mentionedSensitiveNouns returns the canonical sensitive nouns text mentions, in
// order of first appearance, or nil. It is the floor's only question about a
// request: verbs, negation and sentence structure are deliberately not read.
func mentionedSensitiveNouns(text string) []string {
	words := sensitiveWords(text)
	var out []string
	add := func(n string) {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	for i := range words {
		for _, p := range sensitivePhrases {
			if i+len(p.words) <= len(words) && slices.Equal(words[i:i+len(p.words)], p.words) {
				add(p.noun)
			}
		}
	}
	if standaloneCue(promptWordsWithBreaks(text), classLevelVerbs) {
		add(nounPII)
	}
	return out
}

// sensitiveWords splits text into lowercase singular words. Identifiers are
// split at underscores and camelCase humps, so "user_password",
// "customerEmail" and "CustomerSSN" yield their parts; hyphens, spaces and
// apostrophes separate words, and any other punctuation is a wordBreak.
func sensitiveWords(text string) []string {
	var out []string
	var raw []rune
	flush := func() {
		if len(raw) == 0 {
			return
		}
		for _, w := range splitIdentifier(raw) {
			out = append(out, singular(w))
		}
		raw = raw[:0]
	}
	for _, r := range text {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			raw = append(raw, r)
		case r == '-' || r == '\'' || r == '\u2019' || (unicode.IsSpace(r) && r != '\n'):
			flush()
		default:
			flush()
			out = append(out, wordBreak)
		}
	}
	flush()
	return out
}

// splitIdentifier lowercases raw and splits it at underscores and camelCase
// boundaries ("SSNValue" is "ssn", "value").
func splitIdentifier(raw []rune) []string {
	var parts []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range raw {
		if r == '_' {
			flush()
			continue
		}
		if len(cur) > 0 && unicode.IsUpper(r) {
			prev := raw[i-1]
			nextLower := i+1 < len(raw) && unicode.IsLower(raw[i+1])
			// An acronym's plural ("SSNs") is not a hump before "s".
			if nextLower && raw[i+1] == 's' && (i+2 == len(raw) || !unicode.IsLower(raw[i+2])) {
				nextLower = false
			}
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return parts
}

// singular strips a plural: "ssns", "emails", "addresses", "credentials".
func singular(w string) string {
	switch {
	case strings.HasSuffix(w, "sses"):
		return w[:len(w)-2]
	case len(w) > 2 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		return w[:len(w)-1]
	}
	return w
}

// uncoveredSensitiveNouns returns the nouns no processor in candidate covers
// (condition (a) of the floor), in the order given. A candidate that does not
// parse covers nothing. Every pipeline in the candidate must cover a noun, so
// a second pipeline cannot leak what the first protects.
func uncoveredSensitiveNouns(ctx context.Context, nouns []string, candidate string) []string {
	pipelines, _ := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	if len(pipelines) == 0 {
		return slices.Clone(nouns)
	}
	var missing []string
	for _, p := range pipelines {
		covered := coveredNouns(allProcessors(p))
		for _, n := range nouns {
			if !nounCovered(n, covered) && !slices.Contains(missing, n) {
				missing = append(missing, n)
			}
		}
	}
	// Keep the request's order.
	return slices.DeleteFunc(slices.Clone(nouns), func(n string) bool { return !slices.Contains(missing, n) })
}

// nounCovered reports whether n is among covered. The class noun pii is
// covered by a processor on any sensitive field: the request names no field,
// so no field can be matched to it more exactly.
func nounCovered(n string, covered []string) bool {
	if n == nounPII {
		return len(covered) > 0
	}
	return slices.Contains(covered, n)
}

// coveredNouns returns the sensitive nouns named by the configured field of
// every unconditional masking processor in procs. Only maskingProcessors
// count, only through their field setting, and a processor with a condition
// protects only the records it matches, so it covers nothing.
func coveredNouns(procs []config.Processor) []string {
	var out []string
	for _, p := range procs {
		name := builtinProcessorName(p.Plugin)
		key, ok := maskingProcessors[name]
		if !ok || strings.TrimSpace(p.Condition) != "" {
			continue
		}
		// field.exclude always removes the field. field.set masks it only if
		// the value does not carry the sensitive data back in.
		if name == procFieldSet && !masksWithValue(p.Settings["value"]) {
			continue
		}
		for _, n := range sensitiveNounsInField(p.Settings[key]) {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out
}

// templateAction matches one {{ ... }} action in a field.set value.
var templateAction = regexp.MustCompile(`\{\{(.*?)\}\}`)

// fieldReference matches a field reference such as .Payload.After.ssn.
var fieldReference = regexp.MustCompile(`\.[A-Za-z_][A-Za-z0-9_.]*`)

// wholeRecordRefs are references that can carry any field, including the
// protected one: a template that reads them is not known to mask anything.
var wholeRecordRefs = []string{".payload", ".payload.after", ".payload.before", ".key", ".metadata", ".position", ".operation"}

// masksWithValue reports whether a field.set value overwrites the field
// without carrying sensitive data back in. A constant literal ("***") does.
// A template does only if it reads no sensitive field and no whole-record
// reference, and uses neither index nor a bare dot, which can reach any field
// by name or by position. "{{ .Payload.After.ssn }}" sets the field to
// itself and masks nothing; neither does a template copying another
// sensitive field.
func masksWithValue(value string) bool {
	actions := templateAction.FindAllStringSubmatch(value, -1)
	if len(actions) == 0 {
		return true
	}
	if len(sensitiveNounsInField(value)) > 0 {
		return false
	}
	for _, a := range actions {
		body := a[1]
		for _, tok := range strings.Fields(body) {
			switch strings.Trim(tok, "()|") {
			case ".", "index", "slice", "call", "get", "printf", "with", "range":
				return false
			}
		}
		for _, ref := range fieldReference.FindAllString(body, -1) {
			if slices.Contains(wholeRecordRefs, strings.ToLower(strings.TrimRight(ref, "."))) {
				return false
			}
		}
	}
	return true
}

// sensitiveNounsInField is sensitiveNouns for a configured field path. It
// skips the class-level verb rule, which is about prompts.
func sensitiveNounsInField(field string) []string {
	words := sensitiveWords(field)
	var out []string
	for i := range words {
		for _, p := range sensitivePhrases {
			if p.noun != nounPII && i+len(p.words) <= len(words) && slices.Equal(words[i:i+len(p.words)], p.words) && !slices.Contains(out, p.noun) {
				out = append(out, p.noun)
			}
		}
	}
	return out
}

// maskVerbs and excludeVerbs only choose which processor the error
// suggests. They never decide whether the floor applies.
var (
	maskVerbs = inflectAll([]string{
		capMask, wordRedact, "hide", "censor", "anonymize", "anonymise", "obfuscate", "hash",
		"encrypt", "tokenize", "tokenise", "conceal", "pseudonymize", "pseudonymise", "scramble",
	})
	excludeVerbs = inflectAll([]string{
		wordRemove, wordDrop, wordExclude, wordStrip, "delete", "omit", "erase", "purge", "suppress", procFilter,
	})
)

// suggestedSensitiveFix is the error's Suggestion: the processor the request's
// verb points at, and the explicit opt-in. Both ways out are always named.
func suggestedSensitiveFix(prompt string, nouns []string) string {
	mask, exclude := false, false
	for _, w := range promptWords(prompt) {
		mask = mask || maskVerbs[w]
		exclude = exclude || excludeVerbs[w]
	}
	step := "add a field.exclude processor whose fields setting names the field, to remove it"
	if mask && !exclude {
		step = "add a field.set processor on the field to overwrite it with a masked value, or a field.exclude processor to remove it"
	}
	return step + " (without a condition), or pass --allow-sensitive-passthrough to accept that " +
		strings.Join(nouns, ", ") + " flow through unmodified"
}

// sensitiveIssue is the message for a request that mentions sensitive nouns
// no processor covers. It names the nouns from this file's table, never text
// copied from the prompt, so it is safe to feed back to the model.
func sensitiveIssue(nouns []string, fix string) string {
	return "the request mentions sensitive data (" + strings.Join(nouns, ", ") +
		") but the pipeline has no unconditional field.exclude or field.set processor whose field names it, " +
		"so the protective step could not be verified: " + fix
}
