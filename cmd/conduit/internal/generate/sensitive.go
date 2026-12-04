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
//	    field.set whose value is a constant or a template made only of
//	    specific non-sensitive paths (masksWithValue), on the data field the
//	    request names: .Payload.After.<noun>, and .Payload.Before.<noun> too
//	    when the source may emit a before image (noBeforeSources), matching
//	    whole path segments, never substrings (fieldCovers); or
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
	nounIP             = "ip"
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
	{nounSSN, "ssn, social security, social sec, soc sec"},
	{nounEmail, "email, e mail, email address, emailaddress"},
	{nounPassword, "password, passwd, pwd, passcode, passphrase, pin, otp, one time password"},
	{nounPhone, "phone, telephone, mobile, cell number, cell phone, cellphone"},
	{nounCard, "credit card, debit card, card number, card no, creditcard, cardnumber, cc, ccn, cvv, cvv2, cvc, cvc2, pan"},
	{nounDOB, "dob, date of birth, birth date, birthdate, birthday"},
	{nounAddress, "address"},
	{nounIBAN, "iban"},
	{nounAccount, "account number, account no, accountnumber, bank account"},
	{nounToken, "token, jwt, auth header, authorization header"},
	{nounAPIKey, "api key, apikey, access key, accesskey"},
	{nounSecret, "secret, client secret, clientsecret"},
	{nounCredential, "credential"},
	{nounPassport, "passport"},
	{nounLicense, "driver license, driver s license, drivers license, driving license, driverslicense, license number, licensenumber, driver licence, driver s licence, drivers licence, driving licence, licence number, licencenumber"},
	{nounNationalID, "national id, national identifier, national identification, nationalid, sin, nino, social insurance, national insurance"},
	{nounRouting, "routing number, routingnumber, routing no"},
	{nounTaxID, "tax id, taxid, tax identification, taxpayer id, ein, itin"},
	// Health words are matched after singular(): "diagnosis" reads "diagnosi".
	{nounHealth, "medical, health, diagnosi, diagnose, prescription, phi"},
	{nounBiometric, "biometric, fingerprint, faceprint"},
	{nounPrivateKey, "private key, privatekey"},
	{nounSecurityAnswer, "security answer, security question, securityanswer"},
	{nounIP, "ip address, ipaddress, ip addr"},
	{nounPII, "pii, personal data, personal information, personal detail, personally identifiable, pci, sensitive data, sensitive field, sensitive column, confidential data, confidential field, confidential column"},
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

// dottedAcronym matches a spelled-out acronym: "D.O.B.", "S.S.N", "S-S-N".
var dottedAcronym = regexp.MustCompile(`(?i)\b(?:[a-z][.\-]){2,}[a-z]\b`)

// sensitiveWords splits text into lowercase singular words. Identifiers are
// split at underscores and camelCase humps, so "user_password",
// "customerEmail" and "CustomerSSN" yield their parts; hyphens, spaces and
// apostrophes separate words, and any other punctuation is a wordBreak.
func sensitiveWords(text string) []string {
	text = dottedAcronym.ReplaceAllStringFunc(text, func(m string) string {
		return strings.NewReplacer(".", "", "-", "").Replace(m)
	})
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

// side is where a field lives in a record.
type side int

const (
	sideAfter side = iota
	sideBefore
)

// noBeforeSources are builtin sources known to emit records with no
// .Payload.Before image. Any other source (a CDC source, a standalone plugin,
// a name this table does not know) is assumed to emit one, so the floor asks
// for both sides: masking only .After leaves .Before exposed.
var noBeforeSources = map[string]bool{connGenerator: true, connFile: true, "s3": true}

// uncoveredSensitiveNouns returns the nouns no processor in candidate covers
// (condition (a) of the floor), in the order given. A candidate that does not
// parse covers nothing. Every pipeline in the candidate must cover a noun, so
// a second pipeline cannot leak what the first protects.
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
	var missing []string
	for _, p := range pipelines {
		after, before := coveredNouns(allProcessors(p), idents)
		needBefore := sourceEmitsBefore(p)
		for _, n := range nouns {
			covered := nounCovered(n, after) && (!needBefore || nounCovered(n, before))
			if !covered && !slices.Contains(missing, n) {
				missing = append(missing, n)
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(nouns), func(n string) bool { return !slices.Contains(missing, n) })
}

// sourceEmitsBefore reports whether any source of p may emit a .Payload.Before
// image: every source not in noBeforeSources.
func sourceEmitsBefore(p config.Pipeline) bool {
	for _, c := range p.Connectors {
		if c.Type == config.TypeSource && !noBeforeSources[builtinProcessorName(c.Plugin)] {
			return true
		}
	}
	return false
}

// nounCovered reports whether n is among covered. The class noun pii is
// covered by a processor on any sensitive field: the request names no field,
// so no field can be matched to it more exactly.
func nounCovered(n string, covered []string) bool {
	if n == nounPII {
		return len(covered) > 0
	}
	return slices.Contains(covered, n) || slices.Contains(covered, wholeContainer)
}

// wholeContainer stands in a covered set for a field.exclude of the whole
// .Payload.After (or .Before) image, which removes every field on that side.
const wholeContainer = "*"

// promptIdentifiers returns the compound identifiers in prompt (words with an
// underscore or a camelCase hump), normalized by identKey.
func promptIdentifiers(prompt string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(prompt, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	}) {
		if strings.Contains(w, "_") || len(splitIdentifier([]rune(w))) > 1 {
			out[identKey(w)] = true
		}
	}
	return out
}

// identKey lowercases an identifier and drops its underscores.
func identKey(s string) string {
	return strings.ReplaceAll(strings.ToLower(s), "_", "")
}

// coveredNouns returns the sensitive nouns covered on the After and Before
// side by the unconditional masking processors in procs. Only maskingProcessors
// count, only through their field setting; a processor with a condition
// protects only the records it matches, so it covers nothing; and a field.set
// counts only if masksWithValue proves its value masks. A covering path is
// .Payload.After.<field> or .Payload.Before.<field> where the whole segment
// is the noun (fieldCovers): .Metadata.ssn, .Key.ssn, ssn_verified and
// .Payload.Before.ssn alone (for the After side) do not cover it.
func coveredNouns(procs []config.Processor, idents map[string]bool) (after, before []string) {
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
		for _, f := range strings.Split(p.Settings[key], ",") {
			sd, nouns, ok := fieldCovers(strings.TrimSpace(f), name == procFieldExclude, idents)
			if !ok {
				continue
			}
			if sd == sideAfter || sd < 0 {
				after = appendUnique(after, nouns...)
			}
			if sd == sideBefore || sd < 0 {
				before = appendUnique(before, nouns...)
			}
		}
	}
	return after, before
}

func appendUnique(dst []string, v ...string) []string {
	for _, x := range v {
		if !slices.Contains(dst, x) {
			dst = append(dst, x)
		}
	}
	return dst
}

// fieldCovers parses a configured field path. It returns the side (or -1 for
// both, from an exclude of the whole .Payload) and the nouns the path covers.
// ok is false for any path it does not recognize as a data field, which
// covers nothing.
func fieldCovers(field string, isExclude bool, idents map[string]bool) (sd side, nouns []string, ok bool) {
	segs := strings.Split(strings.TrimPrefix(field, "."), ".")
	if len(segs) < 1 || !strings.EqualFold(segs[0], "Payload") {
		return 0, nil, false
	}
	if len(segs) == 1 {
		return -1, []string{wholeContainer}, isExclude
	}
	switch {
	case strings.EqualFold(segs[1], "After"):
		sd = sideAfter
	case strings.EqualFold(segs[1], "Before"):
		sd = sideBefore
	default:
		return 0, nil, false
	}
	if len(segs) == 2 {
		return sd, []string{wholeContainer}, isExclude
	}
	if len(segs) > 3 {
		return 0, nil, false // a nested path covers a nested value, not the field
	}
	return sd, segmentNouns(segs[2], idents), true
}

// segmentNouns returns the nouns a single field name is, as a whole: its
// words equal one noun phrase exactly ("ssn", "social_security",
// "date_of_birth", with an optional trailing "number"), or the name is a compound identifier the request itself
// wrote ("user_password"). A name that only contains a noun ("ssn_verified",
// "email_flag") is a different field and covers nothing.
func segmentNouns(seg string, idents map[string]bool) []string {
	words := sensitiveWords(seg)
	var out []string
	// A trailing "number" is the same field ("passport_number").
	if n := len(words); n > 1 && (words[n-1] == "number" || words[n-1] == "no" || words[n-1] == "num") {
		words = words[:n-1]
	}
	for _, p := range sensitivePhrases {
		if slices.Equal(words, p.words) && !slices.Contains(out, p.noun) {
			out = append(out, p.noun)
		}
	}
	if idents[identKey(seg)] {
		for _, n := range mentionedSensitiveNouns(seg) {
			out = appendUnique(out, n)
		}
	}
	return out
}

// templateAction matches one {{ ... }} action in a field.set value.
var templateAction = regexp.MustCompile(`\{\{(.*?)\}\}`)

// fieldReference matches a field reference such as .Payload.After.id.
var fieldReference = regexp.MustCompile(`\.[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*`)

// literalOrString matches a quoted string or a number inside an action.
var literalOrString = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|`[^`]*`|\\b[0-9]+(?:\\.[0-9]+)?\\b")

// safeFunctions are the only functions an action may call. They transform
// their arguments and cannot read the record on their own.
var safeFunctions = map[string]bool{"upper": true, "lower": true, "trim": true, "print": true, "printf": true, "toString": true}

// masksWithValue reports whether a field.set value overwrites the field
// without carrying sensitive data back in. It is an allowlist: a constant
// literal passes, and a template passes only if every field reference it
// makes is a specific, non-sensitive path (.Payload.After.<field>,
// .Payload.Before.<field>, .Metadata.<key> or .Key.<field>) and every other
// word is a quoted string, a number, punctuation or a safeFunctions name.
// Anything it cannot prove safe does not count: `$`, `.`, `.Payload`,
// `.Payload.After`, `toJson`, `index`, `if`, `range`, variables and unknown
// functions all read the record broadly.
func masksWithValue(value string) bool {
	actions := templateAction.FindAllStringSubmatch(value, -1)
	if len(actions) == 0 {
		return !strings.Contains(value, "{{")
	}
	// Text outside the actions is literal; an unterminated "{{" is not.
	if strings.Contains(templateAction.ReplaceAllString(value, ""), "{{") {
		return false
	}
	for _, a := range actions {
		body := literalOrString.ReplaceAllString(a[1], " ")
		for _, ref := range fieldReference.FindAllString(body, -1) {
			if !specificDataPath(ref) || len(mentionedSensitiveNouns(ref)) > 0 {
				return false
			}
		}
		rest := fieldReference.ReplaceAllString(body, " ")
		for _, tok := range strings.FieldsFunc(rest, func(r rune) bool {
			return unicode.IsSpace(r) || r == '(' || r == ')' || r == '|'
		}) {
			if !safeFunctions[tok] {
				return false
			}
		}
	}
	return true
}

// specificDataPath reports whether ref names one specific value rather than a
// container: at least a field under .Payload.After/.Before, or a key under
// .Metadata or .Key.
func specificDataPath(ref string) bool {
	segs := strings.Split(strings.TrimPrefix(ref, "."), ".")
	switch strings.ToLower(segs[0]) {
	case "payload":
		return len(segs) >= 3 && (strings.EqualFold(segs[1], "After") || strings.EqualFold(segs[1], "Before"))
	case "metadata", "key":
		return len(segs) >= 2
	}
	return false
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
