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
	"unicode"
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

// Coverage is decided per record path, in processor order, by the walk in
// sensitive_chain.go; the targets beyond this table (identifiers and "<name>
// field" phrases the request wrote) come from sensitive_targets.go; and a
// protective verb that names no target at all is refused as
// generate.sensitive_intent_unsupported (the blanket, sensitive_blanket.go).
// The description above is the per-path rule; the chain file adds ordering,
// per-destination and per-source scope, and exposure.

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
	nounName           = "name"
	nounSalary         = "salary"
	nounGender         = "gender"
	nounRace           = "race"
	nounReligion       = "religion"
	nounNationality    = "nationality"
	nounOrientation    = "orientation"
	nounMarital        = "marital"
	nounZip            = "zip"
	nounGeo            = "geolocation"
	nounSession        = "session"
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
	{nounSSN, "ssn, ss number, ss no, social security, social sec, soc sec, seguro social, sozialversicherungsnummer, securite sociale"},
	{nounEmail, "email, e mail, email address, emailaddress, mail address, mailaddress, mail addr, mailaddr, user mail, usermail, customer mail, client mail, correo, correo electronico, courriel, user email, customer email"},
	{nounPassword, "password, passwd, pwd, passcode, passphrase, pin code, pin number, otp, one time password, contrasena, passwort, kennwort, mot de passe"},
	{nounPhone, "phone, telephone, tel, tel number, tel no, contact number, mobile number, mobile phone, cell number, cell phone, cellphone, msisdn, imsi, imei, telefono, telefonnummer, numero de telephone"},
	{nounCard, "credit card, debit card, card number, card no, creditcard, cardnumber, card, cc, ccn, cvv, cvv2, cvc, cvc2, security code, tarjeta, kreditkarte, kreditkartennummer, carte bancaire"},
	{nounDOB, "dob, date of birth, birth date, birthdate, birthday, fecha de nacimiento, geburtsdatum"},
	{nounAddress, "address, direccion, adresse, anschrift, street address, home address, billing address, shipping address"},
	{nounIBAN, "iban"},
	{nounAccount, "account number, account no, accountnumber, bank account, bank detail, bank info, bank information, banking detail"},
	// "token" alone is ordinary ("token counts", "token bucket"): see bareToken.
	{nounToken, "access token, auth token, authentication token, bearer token, refresh token, api token, session token, id token, oauth token, token secret, jwt, auth header, authorization header"},
	{nounAPIKey, "api key, apikey, access key, accesskey, aws key, aws access key, aws access key id, access key id, accesskeyid, aws secret, aws secret key, secret access key, secretaccesskey, aws credential"},
	{nounSecret, "secret, client secret, clientsecret"},
	{nounCredential, "credential"},
	{nounPassport, "passport"},
	{nounLicense, "driver license, driver s license, drivers license, driving license, driverslicense, license number, licensenumber, driver licence, driver s licence, drivers licence, driving licence, licence number, licencenumber"},
	{nounNationalID, "national id, national identifier, national identification, nationalid, sin number, nino, social insurance, national insurance"},
	{nounRouting, "routing number, routingnumber, routing no"},
	{nounTaxID, "tax id, taxid, tax identification, taxpayer id, ein, itin"},
	// Health words are matched after singular(): "diagnosis" reads "diagnosi".
	// Ambiguous bare words ("mobile", "health", "medical", "pin", "sin",
	// "fingerprint") are sensitive only in these compounds: "mobile app events",
	// "health check results", "pin the version" and "sin(x)" are ordinary.
	{nounHealth, "health data, health record, health info, health information, health condition, health history, health insurance, medical data, medical record, medical info, medical information, medical condition, medical history, medical insurance, diagnosi, prescription, phi"},
	{nounBiometric, "biometric, fingerprint data, fingerprint template, fingerprint scan, fingerprint image, fingerprint record, fingerprint info, faceprint"},
	{nounPrivateKey, "private key, privatekey"},
	{nounSecurityAnswer, "security answer, security question, securityanswer"},
	{nounIP, "ip address, ipaddress, ip addr, ipaddr, client ip, user ip, source ip, remote ip, visitor ip, customer ip, ipv4, ipv6, ip v4, ip v6"},
	{nounName, "full name, fullname, first name, firstname, last name, lastname, given name, family name, surname, maiden name, legal name, customer name, client name, patient name, person name, employee name, user name, username, nombre completo, nom complet"},
	{nounSalary, "salary, salarie, compensation, wage, income, payroll, salario, gehalt, salaire"},
	{nounGender, "gender, sex, genero, geschlecht"},
	{nounRace, "race, ethnicity, ethnic origin, racial origin"},
	{nounReligion, "religion, religious belief, religion belief, religiose"},
	{nounNationality, "nationality, citizenship"},
	{nounOrientation, "sexual orientation, political opinion, political belief, trade union membership"},
	{nounMarital, "marital status, marriage status"},
	{nounZip, "zip, zipcode, zip code, postal code, postcode, postalcode, plz, postleitzahl, codigo postal"},
	{nounGeo, "geolocation, geo location, geoloc, latitude, longitude, gps, gps coordinate, lat long, lat lng"},
	{nounSession, "session id, sessionid, session identifier, auth cookie, session cookie, cookie"},
	{nounPII, "pii, personal data, personal information, personal info, personal detail, personally identifiable, pci, pci data, cardholder data, cardholder information, cardholder, sensitive information, sensitive info, confidential information, confidential info, sensitive data, sensitive field, sensitive column, confidential data, confidential field, confidential column"},
}

// canonicalWord folds the abbreviations of "number" ("no", "num", "nbr", and
// "#" via sensitiveWords) into it, so "card no", "card #" and "account num"
// are the phrases "card number" and "account number".
func canonicalWord(w string) string {
	switch w {
	case "no", "num", "nbr":
		return "number"
	}
	return w
}

// sensitivePhrases is sensitiveNounTable flattened for matching.
var sensitivePhrases = func() []sensitivePhrase {
	var out []sensitivePhrase
	for _, e := range sensitiveNounTable {
		for _, p := range strings.Split(e.phrases, ",") {
			words := strings.Fields(p)
			for i := range words {
				words[i] = canonicalWord(words[i])
			}
			out = append(out, sensitivePhrase{noun: e.noun, words: words})
		}
	}
	return out
}()

// nounPII is the generic-category noun ("sensitive information", "PCI data",
// "pii", or a class verb with no field named). It names no field, so nothing
// covers it (nounCovered): only the opt-in waives it.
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
	out := nounsIn(text, false)
	out = appendUnique(out, requestFieldTargets(text)...)
	// A protective verb that governs nothing the floor can name ("redact
	// everything else") leaves part of the request unverifiable: the generic
	// category, which no processor can be shown to cover.
	if len(unmappedProtectiveTerms(text)) > 0 {
		out = appendUnique(out, nounPII)
	}
	return out
}

// hasConcreteTarget reports whether nouns holds a target a processor could be
// checked against, that is anything but the generic category.
func hasConcreteTarget(nouns []string) bool {
	return slices.ContainsFunc(nouns, func(n string) bool { return n != nounPII })
}

// nounsIn is mentionedSensitiveNouns. fieldName is true when text is a field
// name rather than a request, where a bare "token" is the token field.
func nounsIn(text string, fieldName bool) []string {
	words := sensitiveWords(text)
	var out []string
	add := func(n string) {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	// Acronyms that are ordinary words in lower case (a pin, a sin) are bare
	// sensitive terms only in capitals: "drop the PIN", "drop the SIN".
	for _, m := range capsAcronym.FindAllString(text, -1) {
		add(capsAcronymNoun[strings.TrimSuffix(m, "s")])
	}
	// "pin" and "sin" inside a snake_case or camelCase identifier (user_pin,
	// userPin, customer_sin) are the field: the ambiguity is a property of
	// prose words. The other compound-only nouns match through their
	// compounds, which the identifier split already exposes (pin_code,
	// health_data).
	for _, tok := range identifierTokens.FindAllString(text, -1) {
		parts := splitIdentifier([]rune(tok))
		if len(parts) < 2 {
			continue
		}
		for _, p := range parts {
			switch p {
			case "pin":
				add(nounPassword)
			case "sin":
				add(nounNationalID)
			}
		}
	}
	if bareWord(words, nounToken, tokenOrdinaryFollowers, fieldName) {
		add(nounToken)
	}
	// Ambiguous bare words, sensitive beside a field head or a removal verb:
	// "drop the mobile field" counts, "mobile app events" does not.
	for _, n := range bareAmbiguousNouns(words, fieldName) {
		add(n)
	}
	for i := range words {
		for _, p := range sensitivePhrases {
			if i+len(p.words) <= len(words) && slices.Equal(words[i:i+len(p.words)], p.words) {
				add(p.noun)
			}
		}
	}
	// Regimes and generic wording name no field at all (GDPR, HIPAA, CCPA,
	// "personal", "sensitive", "confidential"): the generic category, which
	// nothing can be shown to cover. Beside a named noun they are description
	// ("the ssn is sensitive"), so the noun alone is checked.
	if len(out) == 0 && slices.ContainsFunc(words, func(w string) bool { return genericBareWords[w] }) {
		add(nounPII)
	}
	// Structural generic category: a qualifier within genericWindow words
	// before a head ("private data", "contact details", "identifying
	// information") names a class of fields, not a field. This replaces
	// listing the phrases one by one.
	if isGenericCategory(words) {
		add(nounPII)
	}
	// A class-level verb with no field named ("anonymize the records")
	// protects an unnamed set of fields: the generic category.
	if len(out) == 0 && (standaloneCue(promptWordsWithBreaks(text), classLevelVerbs) || classLevelWord(words)) {
		add(nounPII)
	}
	return out
}

// identifierTokens matches word-shaped runs; those with an underscore or a
// camelCase hump are identifiers.
var identifierTokens = regexp.MustCompile(`[A-Za-z0-9_]+`)

// capsAcronym matches the case-sensitive acronyms PIN, SIN, PHI and PAN.
var capsAcronym = regexp.MustCompile(`\b(?:PIN|SIN|PHI|PAN)s?\b`)

var capsAcronymNoun = map[string]string{"PIN": nounPassword, "SIN": nounNationalID, "PHI": nounHealth, "PAN": nounCard}

// tokenVerbs remove or mask a value. A bare "token" next to one of them in the
// same clause is the token field being removed ("remove the token column").
// Without one it is ordinary ("token counts", "token bucket", "token usage").
// This is chosen over compound-only: compound-only misses "drop the token
// column" and "mask the token", the worse error; the cost here is that a
// request that only mentions the field ("copy users with their tokens") is
// not caught, which the compound forms and a "token field/column" cover.
var tokenVerbs = inflectAll(strings.Fields(
	"remove drop exclude except without minus strip delete omit erase purge suppress mask redact hide censor anonymize anonymise obfuscate scrub hash encrypt conceal"))

// tokenOrdinaryFollowers make a bare "token" a count or a limit, not a value.
var tokenOrdinaryFollowers = wordSet("count usage bucket limit rate metric budget quota")

// tokenFieldHeads follow "token" when it names the field.
var tokenFieldHeads = wordSet("field column value string attribute")

// bareAmbiguousNouns returns the nouns of the ambiguous bare words ("mobile",
// "mail") that words use as a field.
func bareAmbiguousNouns(words []string, fieldName bool) []string {
	var out []string
	if bareWord(words, "mobile", mobileOrdinaryFollowers, fieldName) {
		out = append(out, nounPhone)
	}
	if bareWord(words, "mail", mailOrdinaryFollowers, fieldName) {
		out = append(out, nounEmail)
	}
	return out
}

// mobileOrdinaryFollowers and mailOrdinaryFollowers make a bare "mobile" or
// "mail" ordinary ("mobile app events", "mail server").
var (
	mobileOrdinaryFollowers = wordSet("app application device platform sdk web browser user agent os version traffic event client push notification network carrier game site website first banking wallet")
	mailOrdinaryFollowers   = wordSet("server queue service relay merge order box gun chimp client")
)

// genericBareWords are regimes and generic qualifiers that name no field.
var genericBareWords = wordSet("gdpr hipaa ccpa glba ferpa coppa personal personally sensitive confidential")

// classLevelWord reports a class-level protective word that carries no field:
// tokenize, de-identify, pseudonymize (also in their other spellings), which
// protect an unnamed set of fields like anonymize does.
func classLevelWord(words []string) bool {
	for i, w := range words {
		switch {
		case strings.HasPrefix(w, "tokeniz"), strings.HasPrefix(w, "tokenis"),
			strings.HasPrefix(w, "deidentif"), strings.HasPrefix(w, "pseudonymi"),
			strings.HasPrefix(w, "anonymi"), strings.HasPrefix(w, "anonimiz"):
			return true
		case strings.HasPrefix(w, "identif") && i > 0 && words[i-1] == "de":
			return true
		}
	}
	return false
}

// bareWord reports whether words hold a bare word that is the sensitive
// field: a field name, the word followed by a field head ("token field"), or
// a removal or mask verb in the same clause. A word followed by one of
// ordinary is never sensitive.
func bareWord(words []string, word string, ordinary map[string]bool, fieldName bool) bool {
	for i, w := range words {
		if w != word {
			continue
		}
		if i+1 < len(words) && ordinary[words[i+1]] {
			continue
		}
		if fieldName || (i+1 < len(words) && tokenFieldHeads[words[i+1]]) {
			return true
		}
		for _, dir := range []int{-1, 1} {
			for j := i + dir; j >= 0 && j < len(words) && words[j] != wordBreak; j += dir {
				if tokenVerbs[words[j]] {
					return true
				}
			}
		}
	}
	return false
}

// ssHash matches the shorthand "SS#".
var ssHash = regexp.MustCompile(`(?i)\bss\s*#`)

// genericQualifiers and genericHeads (singular forms, as sensitiveWords
// produces them) make a generic category when a qualifier stands within
// genericWindow words before a head. "customer-identifying" is covered by
// "identifying". An ordinary request ("customer records", "order details",
// "user data") has no qualifier and does not match.
var (
	genericQualifiers = wordSet("private personal sensitive confidential protected identifying identifiable regulated contact secret restricted")
	genericHeads      = wordSet("data info information detail field column attribute record value identifier id identity")
)

// pronounHeads stand for the fields a qualifier picks out: "remove anything
// sensitive", "keep the sensitive ones". pronounQualifiers drop "contact" and
// "secret", which are ordinary verbs or nouns beside these words ("contact
// all customers").
var (
	pronounHeads      = wordSet("anything everything all whatever stuff one")
	pronounQualifiers = wordSet("private personal sensitive confidential protected identifying identifiable regulated restricted")
)

// wordSet builds a set from space-separated words.
func wordSet(words string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(words) {
		out[w] = true
	}
	return out
}

// genericWindow is how many words may sit between a qualifier and its head,
// counting the qualifier itself: the qualifier is within 3 words before.
const genericWindow = 3

// isGenericCategory reports whether words (from sensitiveWords) contain a
// qualifier within genericWindow words before a head, without crossing a
// clause break.
func isGenericCategory(words []string) bool {
	for i, w := range words {
		switch {
		case genericHeads[w]:
			if qualifierNear(words, i, genericQualifiers, -1) || qualifierLinked(words, i) {
				return true
			}
		case pronounHeads[w]:
			// "sensitive stuff", "the sensitive ones", "anything sensitive",
			// "everything that is private". "one" takes only a qualifier before.
			if qualifierNear(words, i, pronounQualifiers, -1) || (w != "one" && qualifierNear(words, i, pronounQualifiers, 1)) {
				return true
			}
		}
	}
	return false
}

// linkingWords sit between a head and a following qualifier: "fields that are
// confidential", "records marked as sensitive", "columns considered private".
var linkingWords = wordSet("that which are is be marked considered deemed as to being flagged")

// qualifierLinked reports whether a qualifier follows words[i] after at most
// genericWindow linking words, all inside one clause.
func qualifierLinked(words []string, i int) bool {
	for j, n := i+1, 0; j < len(words) && n <= genericWindow && words[j] != wordBreak; j, n = j+1, n+1 {
		if genericQualifiers[words[j]] {
			return n > 0
		}
		if !linkingWords[words[j]] {
			return false
		}
	}
	return false
}

// qualifierNear reports whether a word of quals sits within genericWindow
// words of words[i] in direction dir (-1 before, 1 after), without crossing a
// clause break.
func qualifierNear(words []string, i int, quals map[string]bool, dir int) bool {
	for j, n := i+dir, 0; j >= 0 && j < len(words) && n < genericWindow && words[j] != wordBreak; j, n = j+dir, n+1 {
		if quals[words[j]] {
			return true
		}
	}
	return false
}

// dottedAcronym matches a spelled-out acronym: "D.O.B.", "S.S.N", "S-S-N".
var dottedAcronym = regexp.MustCompile(`(?i)\b(?:[a-z][.\-]){2,}[a-z]\b`)

// sensitiveWords splits text into lowercase singular words. Identifiers are
// split at underscores and camelCase humps, so "user_password",
// "customerEmail" and "CustomerSSN" yield their parts; hyphens, spaces and
// apostrophes separate words, and any other punctuation is a wordBreak.
func sensitiveWords(text string) []string {
	text = foldAccents(text)
	text = ssHash.ReplaceAllString(text, "ssn")
	text = strings.ReplaceAll(text, "#", " number ")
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
			out = append(out, canonicalWord(singular(w)))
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

// noSingular are words ending in "s" that are not plurals.
var noSingular = wordSet("aws gps sms ios dns cas ms")

// singular strips a plural: "ssns", "emails", "addresses", "credentials".
func singular(w string) string {
	switch {
	case w == "diagnoses": // not the verb "diagnose"
		return "diagnosi"
	case noSingular[w]: // acronyms ending in s ("aws", "gps"), not plurals
		return w
	case strings.HasSuffix(w, "sses"):
		return w[:len(w)-2]
	case strings.HasSuffix(w, "us"): // "minus", "status": not plurals
		return w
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

func appendUnique(dst []string, v ...string) []string {
	for _, x := range v {
		if !slices.Contains(dst, x) {
			dst = append(dst, x)
		}
	}
	return dst
}

// exactFieldNouns are field names that are the sensitive value when they are
// the whole name, whatever the ambiguity of the bare word in prose.
var exactFieldNouns = map[string]string{
	"pan": nounCard, "name": nounName, "mail": nounEmail, "mobile": nounPhone,
	"ip": nounIP, "pin": nounPassword, "sin": nounNationalID, nounToken: nounToken,
}

// segmentNouns returns the nouns a single field name is, as a whole: its
// words equal one noun phrase exactly ("ssn", "social_security",
// "date_of_birth", with an optional trailing "number"), or the name is a compound identifier the request itself
// wrote ("user_password"). A name that only contains a noun ("ssn_verified",
// "email_flag") is a different field and covers nothing.
func segmentNouns(seg string, idents map[string]bool, wanted map[string]string) []string {
	words := sensitiveWords(seg)
	stripped := words
	// A trailing "number" is the same field ("passport_number").
	if n := len(words); n > 1 && (words[n-1] == "number" || words[n-1] == "no" || words[n-1] == "num") {
		stripped = words[:n-1]
	}
	var out []string
	for _, p := range sensitivePhrases {
		if (slices.Equal(words, p.words) || slices.Equal(stripped, p.words)) && !slices.Contains(out, p.noun) {
			out = append(out, p.noun)
		}
	}
	if idents[identKey(seg)] {
		for _, n := range nounsIn(seg, true) {
			out = appendUnique(out, n)
		}
	}
	// A field the request named (field:<name>) is covered only by a segment
	// of that exact name (customer_name, customerName).
	if n, ok := wanted[identKey(seg)]; ok {
		out = appendUnique(out, n)
	}
	// A field named exactly pin, sin or token is that value; the ambiguity
	// of the bare words is a property of requests, not of field names.
	if len(words) == 1 {
		if n, ok := exactFieldNouns[words[0]]; ok {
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

// nounField is the field name suggestedSensitiveFix proposes for each noun.
// Each is a name segmentNouns reads back as that noun, so the suggested
// processor satisfies the floor (TestSuggestedFix_RoundTrips holds that).
var nounField = map[string]string{
	nounSSN: nounSSN, nounEmail: "email", nounPassword: "password", nounPhone: "phone",
	nounCard: "card_number", nounDOB: "date_of_birth", nounAddress: "address", nounIBAN: "iban",
	nounAccount: "account_number", nounToken: "access_token", nounAPIKey: "api_key", nounSecret: nounSecret,
	nounCredential: "credential", nounPassport: "passport", nounLicense: "license_number",
	nounNationalID: "national_id", nounRouting: "routing_number", nounTaxID: "tax_id",
	nounHealth: "health_data", nounBiometric: "biometric", nounPrivateKey: "private_key",
	nounSecurityAnswer: "security_answer", nounIP: "ip_address",
	nounName: "full_name", nounSalary: "salary", nounGender: "gender", nounRace: "race",
	nounReligion: "religion", nounNationality: "nationality", nounOrientation: "sexual_orientation",
	nounMarital: "marital_status", nounZip: "zip_code", nounGeo: "geolocation", nounSession: "session_id",
}

// suggestedSensitiveFix is the error's Suggestion. It is one concrete form:
// an unconditional field.exclude on both the After and Before side of each
// named noun's field, which is also the one form the capability judge accepts
// for a "mask" request (capabilityProcessors maps mask to field.exclude, so a
// field.set mask would pass this floor and fail the judge). The verb never
// changes it. A generic category (pii) names no field, so the user is asked
// to name them. The explicit opt-in is always named.
func suggestedSensitiveFix(_ string, nouns []string) string {
	var paths []string
	generic := false
	for _, n := range nouns {
		f, ok := nounField[n]
		if name, isField := fieldTargetName(n); isField {
			f, ok = name, true // a field the request named: exclude it by that name
		}
		if !ok {
			generic = true
			continue
		}
		paths = append(paths, ".Payload.After."+f, ".Payload.Before."+f)
	}
	var steps []string
	if len(paths) > 0 {
		steps = append(steps, "add a field.exclude processor with no condition and settings fields: \""+
			strings.Join(paths, ",")+"\" (rename the fields to match your schema)")
	}
	if generic {
		steps = append(steps, "name the fields to remove instead of a category such as sensitive information, personal info or PII (for example \"remove the ssn and the email\"); no processor can be shown to cover an unnamed field")
	}
	return strings.Join(steps, "; ") + "; or pass --allow-sensitive-passthrough to accept that " +
		displayNouns(nouns) + " flow through unmodified"
}

// displayNouns joins nouns for a message, without the field: marker.
func displayNouns(nouns []string) string {
	out := make([]string, len(nouns))
	for i, n := range nouns {
		out[i] = strings.TrimPrefix(n, fieldTargetPrefix)
	}
	return strings.Join(out, ", ")
}

// sensitiveIssue is the message for a request that mentions sensitive nouns
// no processor covers. It names the nouns from this file's table, never text
// copied from the prompt, so it is safe to feed back to the model.
func sensitiveIssue(nouns []string, fix string) string {
	return "the request mentions sensitive data (" + displayNouns(nouns) +
		") but the pipeline has no unconditional field.exclude or field.set processor whose field names it, " +
		"so the protective step could not be verified: " + fix
}
