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
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
)

// sensitivePipeline is a postgres to s3 pipeline that validates, optionally
// with one pipeline-level processor line (indented as a list item body).
func sensitivePipeline(processors string) string {
	base := `version: "2.2"
pipelines:
  - id: postgres-to-s3-customers
    status: running
    connectors:
      - id: source
        type: source
        plugin: "builtin:postgres"
        settings:
          url: "TODO"
          tables: "customers"
          cdcMode: auto
      - id: destination
        type: destination
        plugin: "builtin:s3"
        settings:
          aws.accessKeyId: "TODO"
          aws.secretAccessKey: "TODO"
          aws.region: "TODO"
          aws.bucket: "TODO"
          format: json
`
	if processors == "" {
		return base
	}
	return base + "    processors:\n" + processors
}

const (
	excludeSSN = `      - id: drop-ssn
        plugin: "builtin:field.exclude"
        settings:
          fields: ".Payload.After.ssn,.Payload.Before.ssn"
`
	excludeSSNAfterOnly = `      - id: drop-ssn-after
        plugin: "builtin:field.exclude"
        settings:
          fields: ".Payload.After.ssn"
`
	onlyFilter = `      - id: keep-active
        plugin: "builtin:filter"
        settings:
          condition: '{{ eq .Payload.After.status "active" }}'
`
	standaloneProc = `      - id: scrub
        plugin: "standalone:my-scrubber"
`
	standaloneEmbed = `      - id: embed
        plugin: "standalone:ai.embed"
`
	// setUnrelated is field-changing and touches no sensitive field, so it
	// must never clear a request about one.
	setUnrelated = `      - id: stamp
        plugin: "builtin:field.set"
        settings:
          field: ".Metadata.processed_at"
          value: "now"
`
	maskEmail = `      - id: mask-email-after
        plugin: "builtin:field.set"
        settings:
          field: ".Payload.After.email"
          value: "redacted"
      - id: mask-email-before
        plugin: "builtin:field.set"
        settings:
          field: ".Payload.Before.email"
          value: "redacted"
`
	conditionalExclude = `      - id: drop-ssn-sometimes
        plugin: "builtin:field.exclude"
        condition: '{{ eq .Payload.After.vip "no" }}'
        settings:
          fields: ".Payload.After.ssn,.Payload.Before.ssn"
`
	scriptProc = `      - id: js
        plugin: "builtin:custom.javascript"
        settings:
          script: "function process(r) { delete r.Payload.After.ssn; return r; }"
`
)

// setAt is a field.set on field with the given value, quoted for YAML.
func setAt(id, field, value string) string {
	return "      - id: " + id + "\n        plugin: \"builtin:field.set\"\n        settings:\n          field: \"" + field + "\"\n          value: '" + value + "'\n"
}

// setSSN is a field.set on the ssn on both sides of the record.
func setSSN(value string) string {
	return setAt("mask-ssn-after", ".Payload.After.ssn", value) + setAt("mask-ssn-before", ".Payload.Before.ssn", value)
}

// bothSides is a field.exclude over .Payload.After.<f> and .Payload.Before.<f>
// for each name.
func bothSides(names ...string) string {
	var paths []string
	for _, n := range names {
		paths = append(paths, ".Payload.After."+n, ".Payload.Before."+n)
	}
	return excludeFields(strings.Join(paths, ","))
}

// excludeFields is a field.exclude processor over the given fields.
func excludeFields(fields string) string {
	return "      - id: drop\n        plugin: \"builtin:field.exclude\"\n        settings:\n          fields: \"" + fields + "\"\n"
}

// A source that never emits a .Payload.Before image needs only the After side.
func TestGenerate_SensitiveFloor_SourceWithoutBefore(t *testing.T) {
	filePipeline := func(processors string) string {
		p := sensitivePipeline(processors)
		p = strings.Replace(p, `plugin: "builtin:postgres"`, `plugin: "builtin:file"`, 1)
		p = strings.Replace(p, "          url: \"TODO\"\n          tables: \"customers\"\n          cdcMode: auto\n", "          path: \"TODO\"\n", 1)
		return p
	}
	for _, tc := range []struct {
		name, processors string
		wantOK           bool
	}{
		{"after only, file source", excludeSSNAfterOnly, true},
		{"before only, file source", excludeFields(".Payload.Before.ssn"), false},
		{"nothing, file source", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			p := &fakeProvider{replies: []string{filePipeline(tc.processors)}}
			res, err := Generate(context.Background(), Input{Prompt: "copy file customers to s3 and drop the ssn", Provider: p, MaxAttempts: 1})
			is.True(res.Attempts[0].Report.OK())
			if tc.wantOK {
				is.NoErr(err)
				return
			}
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSensitiveIntentUnverified)
		})
	}
}

// masksWithValue is an allowlist: only a constant, or a template whose every
// field reference is a specific non-sensitive path, counts.
func TestMasksWithValue(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"***", true},
		{"", true},
		{"redacted", true},
		{`{{ "***" }}`, true},
		{"{{ .Payload.After.id }}", true},
		{"{{ upper .Payload.After.id }}", true},
		{`{{ printf "%s-x" .Metadata.source }}`, true},
		{"{{ $ }}", false},
		{"{{ toJson $ }}", false},
		{"{{ $ | toJson }}", false},
		{"{{ ( $ ) }}", false},
		{"{{ . }}", false},
		{"{{ .Payload }}", false},
		{"{{ .Payload.After }}", false},
		{"{{ .Key }}", false},
		{"{{ toJson .Payload.After }}", false},
		{`{{ index .Payload.After "ssn" }}`, false},
		{"{{ .Payload.After.ssn }}", false},
		{"{{ .Payload.Before.email }}", false},
		{"a{{ .Payload.After.id }}b{{ . }}", false},
		{"{{ if . }}x{{ end }}", false},
		{"{{ range . }}x{{ end }}", false},
		{"{{ $x := .Payload.After.id }}", false},
		{"{{ nope .Payload.After.id }}", false},
		{"{{ .Payload.After.id", false},
	} {
		if got := masksWithValue(tc.value); got != tc.want {
			t.Errorf("masksWithValue(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// The noun table. The floor is noun-based: any sensitive noun in the request
// requires a covering processor or the opt-in, whatever verb sits beside it.
// A request that names no sensitive noun is not touched. Every sentence the
// reviewer of #3589 found leaking is a row here.
func TestMentionedSensitiveNouns(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		want   []string
	}{
		// The reviewer's sentences.
		{"copy postgres customers to s3 and strip the phone numbers", []string{nounPhone}},
		{"copy postgres customers to s3 and remove the credit cards", []string{nounCard}},
		{"copy postgres customers to s3 and drop the dob", []string{nounDOB}},
		{"drop the date of birth", []string{nounDOB}},
		{"removing the social security number", []string{nounSSN}},
		{"remove the api_key", []string{nounAPIKey}},
		{"remove the credentials", []string{nounCredential}},
		{"remove user_password", []string{nounPassword}},
		{"the user_ssn column", []string{nounSSN}},
		{"strip the home address", []string{nounAddress}},
		{"remove customer emails", []string{nounEmail}},
		{"hide customer emails", []string{nounEmail}},
		{"The ssn is sensitive. Drop it.", []string{nounSSN}},
		{"keep everything except the password", []string{nounPassword}},
		{"pass everything through except the password", []string{nounPassword}},
		{"minus the password", []string{nounPassword}},
		{"with no ssn", []string{nounSSN}},
		{"don't include the ssn", []string{nounSSN}},
		{"do not forward the password", []string{nounPassword}},
		{"keep the ssn out of the output", []string{nounSSN}},
		{"leave out the password", []string{nounPassword}},
		{"filter out the password", []string{nounPassword}},
		{"censor the ssn", []string{nounSSN}},
		{"erase the password", []string{nounPassword}},
		{"encrypt the credit card number", []string{nounCard}},
		{"tokenize the card number", []string{nounCard}},
		{"null out the dob", []string{nounDOB}},
		{"hide the ssn", []string{nounSSN}},
		{"remove SSN's", []string{nounSSN}},
		{"with SSNs removed", []string{nounSSN}},
		{"excluding passwords", []string{nounPassword}},
		{"Strip PII.", []string{nounPII}},
		// No masking intent at all: the noun alone is enough.
		{"copy users including emails", []string{nounEmail}},
		{"export customers with their phone and address", []string{nounPhone, nounAddress}},
		{"send an email when the pipeline fails", []string{nounEmail}},
		{"rename the token field to api_token", []string{nounToken}},
		{"the ssn column is indexed, copy the table to s3", []string{nounSSN}},
		// Forms.
		{"copy the customerEmail and userPassword fields", []string{nounEmail, nounPassword}},
		{"copy the CustomerSSN field", []string{nounSSN}},
		{"keep the passwd, pwd and passwords", []string{nounPassword}},
		{"include the iban and the account number", []string{nounIBAN, nounAccount}},
		{"include the api key and the access token", []string{nounAPIKey, nounToken}},
		{"include the birthdate and the cc", []string{nounDOB, nounCard}},
		{"include the e-mail and the mailing addresses", []string{nounEmail, nounAddress}},
		// The widened table: plural, snake_case and camelCase forms.
		{"include the passport and passports", []string{nounPassport}},
		{"include the driver's license and the drivers_license", []string{nounLicense}},
		{"include the license number", []string{nounLicense}},
		{"include the driverLicense and licenceNumber", []string{nounLicense}},
		{"include the national ID and the nationalId", []string{nounNationalID}},
		{"include the SIN and the NINO", []string{nounNationalID}},
		{"include the routing number and routingNumber", []string{nounRouting}},
		{"include the tax ID, the taxId, the EIN and the ITIN", []string{nounTaxID}},
		{"include the medical history and the health_status", []string{nounHealth}},
		{"include the diagnosis and the diagnoses", []string{nounHealth}},
		{"include the biometric template and the fingerprints", []string{nounBiometric}},
		{"include the private key and the privateKeys", []string{nounPrivateKey}},
		{"include the client secret and clientSecret", []string{nounSecret}},
		{"include the security answer and securityAnswers", []string{nounSecurityAnswer}},
		{"include the birthday", []string{nounDOB}},
		// Item 3: common English phrasing.
		{"include the mobile number and the cell number", []string{nounPhone}},
		{"include the CVV, the CVC and the cvv2", []string{nounCard}},
		{"include the PAN and the card no", []string{nounCard}},
		{"include the PHI", []string{nounHealth}},
		{"include the access key and the accessKey", []string{nounAPIKey}},
		{"include the drivers licence and the driving licence", []string{nounLicense}},
		{"include the licence number", []string{nounLicense}},
		{"include the IP address", []string{nounIP, nounAddress}},
		{"include the ipAddress", []string{nounIP, nounAddress}},
		{"include the account no", []string{nounAccount}},
		{"include the personally identifiable information", []string{nounPII}},
		{"include the PCI data", []string{nounPII}},
		{"include the sensitive fields and confidential columns", []string{nounPII}},
		{"include the personal details", []string{nounPII}},
		{"include the JWT and the authorization header", []string{nounToken}},
		{"include the PIN and the OTP", []string{nounPassword}},
		{"include the D.O.B. and the S.S.N.", []string{nounDOB, nounSSN}},
		{"include the S-S-N", []string{nounSSN}},
		{"include the soc sec and the social sec no", []string{nounSSN}},
		{"include the emailaddress", []string{nounEmail}},
		// Round 4.
		{"include the security code", []string{nounCard}},
		{"include the contact number", []string{nounPhone}},
		{"include the SS number and the SS#", []string{nounSSN}},
		{"include the SS #", []string{nounSSN}},
		{"include the tel and the telephone", []string{nounPhone}},
		{"include the tel_no", []string{nounPhone}},
		{"include the personal info and cardholder data", []string{nounPII}},
		{"include the sensitive information", []string{nounPII}},
		// "tel" is a whole word only.
		{"copy the hotel, retell and intelligence columns", nil},
		// A named field beside a class verb is not generic.
		{"mask the ssn", []string{nounSSN}},
		// No sensitive noun.
		{"read from postgres and write new rows to s3 as json", nil},
		// A protective verb that governs no field is the generic category
		// (the blanket of #3685): it cannot be verified, so it is never ordinary.
		{"remove duplicates before writing to s3", []string{nounPII}},
		{"filter out test events", []string{nounPII}},
		{"use hash partitioning for the topic", []string{nounPII}},
		{"mask the topic name in the logs", []string{nounPII}},
		{"copy postgres customers to s3", nil},
		{"include the status and the customer id", nil},
	} {
		if got := canonicalNouns(tc.prompt); !slices.Equal(got, tc.want) {
			t.Errorf("canonicalNouns(%q) = %v, want %v", tc.prompt, got, tc.want)
		}
	}
}

// canonicalNouns is mentionedSensitiveNouns without the request-named
// "field:<name>" targets, which have their own tests.
func canonicalNouns(prompt string) []string {
	var out []string
	for _, n := range mentionedSensitiveNouns(prompt) {
		if _, isField := fieldTargetName(n); !isField {
			out = append(out, n)
		}
	}
	return out
}

// Class-level requests carry no noun but protect the whole record; they take
// the floor too, covered by a processor on any sensitive field.
func TestMentionedSensitiveNouns_ClassLevelVerbsImplyPII(t *testing.T) {
	for _, p := range []string{
		"anonymize customer records from postgres to s3",
		"copy postgres customers to s3 and redact the data",
		"anonymise customer records",
	} {
		if got := mentionedSensitiveNouns(p); !slices.Equal(got, []string{nounPII}) {
			t.Errorf("mentionedSensitiveNouns(%q) = %v, want [pii]", p, got)
		}
	}
}

// Every processor named as able to change a field must exist in this binary,
// or the check would silently accept nothing (or reject a real processor).
func TestFieldChangingProcessors_AreRealBuiltins(t *testing.T) {
	known := BuiltinProcessorRefs()
	for name := range maskingProcessors {
		if _, ok := known[name]; !ok {
			t.Errorf("%q is not a builtin processor in this binary", name)
		}
	}
}

// Drift section G4. Any sensitive noun in the request fails closed unless a
// masking, exclusion or redaction processor is configured on a field that
// matches that noun, or the user passed --allow-sensitive-passthrough. The
// verb, the keep phrases and a standalone plugin name never waive it.
func TestGenerate_SensitiveFloor(t *testing.T) {
	const copyTo = "copy postgres customers to s3 and "
	for _, tc := range []struct {
		name      string
		prompt    string
		candidate string
		wantOK    bool
	}{
		// The reviewer's sentences, no processor: each shipped unchecked.
		{"strip the phone numbers", copyTo + "strip the phone numbers", sensitivePipeline(""), false},
		{"remove the credit cards", copyTo + "remove the credit cards", sensitivePipeline(""), false},
		{"drop the dob", copyTo + "drop the dob", sensitivePipeline(""), false},
		{"remove customer emails", copyTo + "remove customer emails", sensitivePipeline(""), false},
		{"remove user_password", copyTo + "remove user_password", sensitivePipeline(""), false},
		{"keep everything except the password", copyTo + "keep everything except the password", sensitivePipeline(""), false},
		{"don't include the ssn", copyTo + "don't include the ssn", sensitivePipeline(""), false},
		{"sentence break and pronoun", copyTo + "write json. The ssn is sensitive. Drop it.", sensitivePipeline(""), false},
		{"censor", copyTo + "censor the ssn", sensitivePipeline(""), false},
		{"erase", copyTo + "erase the password", sensitivePipeline(""), false},
		{"encrypt", copyTo + "encrypt the credit card number", sensitivePipeline(""), false},
		{"tokenize", copyTo + "tokenize the card number", sensitivePipeline(""), false},
		{"null out", copyTo + "null out the dob", sensitivePipeline(""), false},
		// Weak passes the reviewer demonstrated.
		{"hide the ssn, unrelated field.set", copyTo + "hide the ssn", sensitivePipeline(setUnrelated), false},
		{"anonymize, standalone ai.embed", "anonymize customer records from postgres to s3", sensitivePipeline(standaloneEmbed), false},
		{"anonymize the data, standalone scrubber", copyTo + "anonymize the data", sensitivePipeline(standaloneProc), false},
		// No masking intent: the noun alone fails closed.
		{"including emails, no processor", "copy postgres users to s3 including emails", sensitivePipeline(""), false},
		{"including emails, unrelated processor", "copy postgres users to s3 including emails", sensitivePipeline(onlyFilter), false},
		// Field-level matching.
		{"ssn requested, email excluded", copyTo + "remove the ssn", sensitivePipeline(bothSides("email")), false},
		{"ssn and email requested, only ssn excluded", copyTo + "remove the ssn and the email", sensitivePipeline(excludeSSN), false},
		{"conditional exclude does not cover every record", copyTo + "remove the ssn", sensitivePipeline(conditionalExclude), false},
		{"javascript cannot be matched to a field", copyTo + "remove the ssn", sensitivePipeline(scriptProc), false},
		{"remove the ssn, field.exclude", copyTo + "remove the ssn", sensitivePipeline(excludeSSN), true},
		{"social security, field.exclude on ssn", copyTo + "drop the social security number", sensitivePipeline(excludeSSN), true},
		{"snake_case field", copyTo + "remove user_password", sensitivePipeline(bothSides("user_password")), true},
		{"several fields in one exclude", copyTo + "remove the ssn and the email", sensitivePipeline(bothSides("ssn", "email")), true},
		{"hide the email, field.set mask", copyTo + "hide the email", sensitivePipeline(maskEmail), true},
		{"redact pii, exclude on a sensitive field", copyTo + "redact pii", sensitivePipeline(excludeSSN), false},
		{"redact pii, only a filter", copyTo + "redact pii", sensitivePipeline(onlyFilter), false},
		{"anonymize, field.exclude: no field is named", "anonymize customer records from postgres to s3", sensitivePipeline(excludeSSN), false},
		// field.set counts only when its value masks.
		{"mask ssn, constant literal", copyTo + "include the ssn", sensitivePipeline(setSSN("***")), true},
		{"mask ssn, identity template", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ .Payload.After.ssn }}")), false},
		{"mask ssn, identity template, odd spacing", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{.Payload.After.ssn}}")), false},
		{"mask ssn, template copying another sensitive field", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ .Payload.After.email }}")), false},
		{"mask ssn, template inside a literal", copyTo + "mask the ssn", sensitivePipeline(setSSN("xxx-{{ .Payload.After.user_ssn }}")), false},
		{"mask ssn, index reaches any field", copyTo + "mask the ssn", sensitivePipeline(setSSN(`{{ index .Payload.After "s" }}`)), false},
		{"mask ssn, whole record", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ .Payload.After }}")), false},
		{"mask ssn, bare dot", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ . }}")), false},
		{"mask ssn, template on a non-sensitive field", copyTo + "include the ssn", sensitivePipeline(setSSN("{{ .Payload.After.id }}")), true},
		{"field.exclude always counts", copyTo + "mask the ssn", sensitivePipeline(excludeSSN), true},
		// Item 1: nothing that reads the record broadly counts as masking.
		{"toJson $", copyTo + "set the ssn field to a placeholder", sensitivePipeline(setSSN("{{ toJson $ }}")), false},
		{"$ alone", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ $ }}")), false},
		{"$ piped to toJson", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ $ | toJson }}")), false},
		{"$ in parentheses", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ ( $ ) }}")), false},
		{"toJson on .Payload", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ toJson .Payload }}")), false},
		{"unknown function", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ sha256 .Payload.After.id }}")), false},
		{"variable assignment", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ $x := .Payload.After.id }}{{ $x }}")), false},
		{"if reads broadly", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ if . }}x{{ end }}")), false},
		{"unterminated action", copyTo + "mask the ssn", sensitivePipeline(setSSN("{{ .Payload.After.id")), false},
		{"specific path with a safe function", copyTo + "include the ssn", sensitivePipeline(setSSN(`{{ upper .Payload.After.id }}`)), true},
		// Item 2: the covered field is the data field the request names.
		{"exclude on .Metadata.ssn", copyTo + "drop the ssn", sensitivePipeline(excludeFields(".Metadata.ssn")), false},
		{"exclude on .Key.ssn", copyTo + "drop the ssn", sensitivePipeline(excludeFields(".Key.ssn")), false},
		{"exclude on .Payload.Before.ssn only", copyTo + "drop the ssn", sensitivePipeline(excludeFields(".Payload.Before.ssn")), false},
		{"exclude on .Payload.After.ssn_verified", copyTo + "drop the ssn", sensitivePipeline(bothSides("ssn_verified")), false},
		{"exclude on a prefixed ssn field", copyTo + "drop the ssn", sensitivePipeline(bothSides("old_ssn")), false},
		{"set on .Metadata.ssn_masked", copyTo + "hide the ssn", sensitivePipeline(setAt("m", ".Metadata.ssn_masked", "***")), false},
		{"pii cleared by .Metadata.email_flag", "anonymize customer records from postgres to s3", sensitivePipeline(excludeFields(".Metadata.email_flag")), false},
		{"nested path covers a nested value", copyTo + "drop the ssn", sensitivePipeline(excludeFields(".Payload.After.profile.ssn,.Payload.Before.profile.ssn")), false},
		{"exclude on .Payload.After only, CDC source", copyTo + "drop the ssn", sensitivePipeline(excludeSSNAfterOnly), false},
		{"set on After only, CDC source", copyTo + "hide the ssn", sensitivePipeline(setAt("m", ".Payload.After.ssn", "***")), false},
		{"exclude on both sides, CDC source", copyTo + "drop the ssn", sensitivePipeline(excludeSSN), true},
		{"exclude of the whole After and Before", copyTo + "drop the ssn", sensitivePipeline(excludeFields(".Payload.After,.Payload.Before")), true},
		{"exclude of the whole payload", copyTo + "drop the ssn", sensitivePipeline(excludeFields(".Payload")), true},
		{"set of the whole After is not an exclude", copyTo + "hide the ssn", sensitivePipeline(setAt("m", ".Payload.After", "***")), false},
		{"snake_case field named by the request only", copyTo + "drop the ssn", sensitivePipeline(bothSides("user_ssn")), false},
		{"camelCase field named by the request", copyTo + "drop customerEmail", sensitivePipeline(bothSides("customerEmail")), true},
		{"social_security field covers ssn", copyTo + "drop the ssn", sensitivePipeline(bothSides("social_security")), true},
		// The widened table, through the whole path.
		{"passport, no processor", copyTo + "drop the passport numbers", sensitivePipeline(""), false},
		{"passport, exclude", copyTo + "drop the passport", sensitivePipeline(bothSides("passport_number")), true},
		{"tax id, exclude on taxId", copyTo + "remove the tax id", sensitivePipeline(bothSides("taxId")), true},
		{"diagnosis, no processor", copyTo + "keep the diagnosis", sensitivePipeline(""), false},
		// No noun: untouched.
		{"no noun, no processor", "copy postgres customers to s3", sensitivePipeline(""), true},
		{"no noun, filter", "copy postgres customers to s3 keeping only the active ones", sensitivePipeline(onlyFilter), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			p := &fakeProvider{replies: []string{tc.candidate}}
			res, err := Generate(context.Background(), Input{Prompt: tc.prompt, Provider: p, MaxAttempts: 1})
			if len(res.Attempts) == 0 && !tc.wantOK {
				// Refused before any provider call: the request names no field
				// the floor could verify (a class verb with no field), which
				// is the blanket refusal, never a pass.
				ce, ok := conduiterr.Get(err)
				is.True(ok)
				is.Equal(ce.Code, CodeSensitiveIntentUnsupported)
				is.Equal(len(p.requests), 0)
				return
			}
			is.True(res.Attempts[0].Report.OK()) // validates either way; only the floor differs
			if tc.wantOK {
				is.NoErr(err)
				is.Equal(res.SensitiveRequest, len(mentionedSensitiveNouns(tc.prompt)) > 0)
				return
			}
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSensitiveIntentUnverified)
			is.Equal(ce.ConfigPath, "/pipelines/0/processors")
			is.True(!res.Attempts[0].Semantic.Match)
			is.True(res.Attempts[0].Semantic.SensitiveIssue != "")
			// The fix names both ways out.
			is.True(strings.Contains(ce.Suggestion, "field.exclude") || strings.Contains(ce.Suggestion, "name the fields"))
			is.True(strings.Contains(ce.Suggestion, "--allow-sensitive-passthrough"))
		})
	}
}

// The explicit opt-in waives the floor, loudly: the result still says the
// request carried sensitive nouns and that they flow through unmodified.
func TestGenerate_AllowSensitivePassthrough(t *testing.T) {
	is := is.New(t)
	p := &fakeProvider{replies: []string{sensitivePipeline("")}}

	res, err := Generate(context.Background(), Input{
		Prompt:                    "copy postgres users to s3 including emails",
		Provider:                  p,
		MaxAttempts:               1,
		AllowSensitivePassthrough: true,
	})

	is.NoErr(err)
	is.True(res.SensitiveRequest)
	is.True(res.SensitivePassthrough)
	is.Equal(res.SensitiveNouns, []string{nounEmail})
}

// The opt-in is only reported when it was used: a request with no noun, or
// one a processor covers, is not a passthrough.
func TestGenerate_PassthroughOnlyReportedWhenUsed(t *testing.T) {
	is := is.New(t)

	res, err := Generate(context.Background(), Input{
		Prompt:                    "copy postgres customers to s3",
		Provider:                  &fakeProvider{replies: []string{sensitivePipeline("")}},
		MaxAttempts:               1,
		AllowSensitivePassthrough: true,
	})
	is.NoErr(err)
	is.True(!res.SensitivePassthrough)

	res, err = Generate(context.Background(), Input{
		Prompt:                    "copy postgres customers to s3 and remove the ssn",
		Provider:                  &fakeProvider{replies: []string{sensitivePipeline(excludeSSN)}},
		MaxAttempts:               1,
		AllowSensitivePassthrough: true,
	})
	is.NoErr(err)
	is.True(!res.SensitivePassthrough)
}

// The suggestion is one concrete form and names the opt-in. A generic category
// asks the user to name the fields.
func TestSuggestedSensitiveFix(t *testing.T) {
	is := is.New(t)
	fix := suggestedSensitiveFix("mask the ssn", []string{nounSSN})
	is.True(strings.Contains(fix, `.Payload.After.ssn,.Payload.Before.ssn`))
	is.True(strings.Contains(fix, "field.exclude"))
	is.True(!strings.Contains(fix, "field.set")) // the judge accepts only field.exclude for a mask request
	is.True(strings.Contains(fix, "--allow-sensitive-passthrough"))

	generic := suggestedSensitiveFix("protect pii", []string{nounPII})
	is.True(strings.Contains(generic, "name the fields"))
	is.True(strings.Contains(generic, "--allow-sensitive-passthrough"))
	is.True(!strings.Contains(generic, "field.exclude")) // no field to put in one
}

var suggestedFields = regexp.MustCompile(`fields: "([^"]+)"`)

// Apply the suggestion and the pipeline it describes passes both the capability
// judge and the floor, for every noun with a proposed field and every verb. A
// field.set mask passed the floor and failed the judge before this.
func TestSuggestedFix_RoundTrips(t *testing.T) {
	for _, row := range sensitiveNounTable {
		field, ok := nounField[row.noun]
		if !ok {
			continue
		}
		phrase := strings.Split(row.phrases, ",")[0]
		for _, verb := range []string{"mask", "redact", "hide", "remove", "drop", "censor", "exclude"} {
			t.Run(row.noun+"/"+verb, func(t *testing.T) {
				is := is.New(t)
				prompt := "copy postgres customers to s3 and " + verb + " the " + strings.TrimSpace(phrase)
				is.Equal(mentionedSensitiveNouns(prompt)[0], row.noun)

				_, err := Generate(context.Background(), Input{
					Prompt: prompt, MaxAttempts: 1,
					Provider: &fakeProvider{replies: []string{sensitivePipeline("")}},
				})
				ce, ok := conduiterr.Get(err)
				is.True(ok)
				m := suggestedFields.FindStringSubmatch(ce.Suggestion)
				is.True(m != nil)
				is.True(strings.Contains(m[1], ".Payload.After."+field) && strings.Contains(m[1], ".Payload.Before."+field))

				res, err := Generate(context.Background(), Input{
					Prompt: prompt, MaxAttempts: 1,
					Provider: &fakeProvider{replies: []string{sensitivePipeline(excludeFields(m[1]))}},
				})
				is.NoErr(err)
				is.True(res.Attempts[0].Semantic.Match)
			})
		}
	}
}

// Generic categories name no field: always the coded error, with or without a
// processor, waived only by the opt-in, and the suggestion asks for the fields.
func TestGenerate_GenericCategoriesAlwaysFail(t *testing.T) {
	const copyTo = "copy postgres customers to s3 including the "
	for _, phrase := range []string{
		"sensitive information", "personal info", "PII", "confidential data", "cardholder data", "PCI data",
		"sensitive info", "personal information", "personally identifiable information",
	} {
		for _, procs := range []string{"", excludeSSN, bothSides("ssn", "email", "password"), excludeFields(".Payload")} {
			t.Run(phrase, func(t *testing.T) {
				is := is.New(t)
				p := &fakeProvider{replies: []string{sensitivePipeline(procs)}}
				_, err := Generate(context.Background(), Input{Prompt: copyTo + phrase, Provider: p, MaxAttempts: 1})
				ce, ok := conduiterr.Get(err)
				is.True(ok)
				is.Equal(ce.Code, CodeSensitiveIntentUnverified)
				is.True(strings.Contains(ce.Suggestion, "name the fields"))
				is.True(strings.Contains(ce.Suggestion, "--allow-sensitive-passthrough"))

				p = &fakeProvider{replies: []string{sensitivePipeline(procs)}}
				res, err := Generate(context.Background(), Input{Prompt: copyTo + phrase, Provider: p, MaxAttempts: 1, AllowSensitivePassthrough: true})
				is.NoErr(err)
				is.True(res.SensitivePassthrough)
			})
		}
	}
}

// The retry loop feeds the finding back, naming the code, and a corrected
// second candidate is accepted.
func TestGenerate_SensitiveIntentIsCorrectedInsideTheBudget(t *testing.T) {
	is := is.New(t)
	p := &fakeProvider{replies: []string{sensitivePipeline(""), sensitivePipeline(excludeSSN)}}
	prompt := "export postgres customer records to s3 and remove the ssn"

	res, err := Generate(context.Background(), Input{Prompt: prompt, Provider: p})

	is.NoErr(err)
	is.Equal(len(p.requests), 2)
	is.True(strings.Contains(p.requests[1].Prompt, "generate.sensitive_intent_unverified"))
	is.True(strings.Contains(res.Candidate, "field.exclude"))
}

// The sensitive finding survives the feedback cap even with many other
// issues, because it is listed first.
func TestFeedbackFromSemantic_SensitiveIssueSurvivesTheCap(t *testing.T) {
	is := is.New(t)
	issues := make([]string, MaxFeedbackFindings+3)
	for i := range issues {
		issues[i] = "missing required capability"
	}
	fb := FeedbackFromSemantic(SemanticResult{Issues: issues, SensitiveIssue: sensitiveIssue([]string{nounSSN}, "fix")})

	is.Equal(len(fb.Items), MaxFeedbackFindings)
	is.Equal(fb.Items[0].Code, CodeSensitiveIntentUnverified.String())
	is.Equal(fb.Truncated, 4)
}

// A candidate that cannot be parsed has no processor, so it fails closed.
func TestUncoveredSensitiveNouns_UnparsableCandidate(t *testing.T) {
	is := is.New(t)
	is.Equal(uncoveredSensitiveNouns(context.Background(), "", []string{nounSSN}, ": : not yaml ["), []string{nounSSN})
	is.Equal(len(uncoveredSensitiveNouns(context.Background(), "", []string{nounSSN}, sensitivePipeline(excludeSSN))), 0)
}

// The judge accepts only field.exclude for a "mask" request, so a field.set
// constant is not offered as the fix: it clears the floor but not the judge.
func TestGenerate_MaskRequestWithFieldSetFailsTheJudge(t *testing.T) {
	is := is.New(t)
	p := &fakeProvider{replies: []string{sensitivePipeline(setSSN("***"))}}
	_, err := Generate(context.Background(), Input{Prompt: "copy postgres customers to s3 and mask the ssn", Provider: p, MaxAttempts: 1})
	is.True(err != nil)
	is.True(!strings.Contains(suggestedSensitiveFix("mask the ssn", []string{nounSSN}), "field.set"))
}

// Generic categories are detected structurally: a qualifier within three words
// before a head. One table covers the full cross product, the reviewer's
// phrases, the number-suffix forms, the window edge and ordinary requests that
// must not trip it.
func TestGenericCategory_Structural(t *testing.T) {
	qualifiers := []string{
		"private", "personal", "sensitive", "confidential", "protected", "identifying", "identifiable",
		"regulated", "contact", "customer-identifying", "secret", "restricted",
	}
	heads := []string{"data", "info", "information", "details", "fields", "columns", "attributes", "records", "values"}

	type row struct {
		prompt string
		want   []string
	}
	var rows []row
	for _, q := range qualifiers {
		for _, h := range heads {
			rows = append(rows, row{"copy postgres customers to s3 including the " + q + " " + h, nil}) // want filled below
		}
	}
	for i := range rows {
		rows[i].want = []string{nounPII}
	}
	// "secret" is also a noun on its own.
	for i := range rows {
		if strings.Contains(rows[i].prompt, " secret ") {
			rows[i].want = []string{nounSecret, nounPII}
		}
	}
	rows = append(rows,
		// The reviewer's phrases.
		row{"include the private data", []string{nounPII}},
		row{"include the contact details", []string{nounPII}},
		row{"include the contact info", []string{nounPII}},
		row{"include the protected data", []string{nounPII}},
		row{"include the identifying information", []string{nounPII}},
		row{"include the card #", []string{nounCard}},
		// Number-suffix forms for nouns already in the table.
		row{"include the card no", []string{nounCard}},
		row{"include the card num", []string{nounCard}},
		row{"include the ssn #", []string{nounSSN}},
		row{"include the account no", []string{nounAccount}},
		row{"include the account #", []string{nounAccount}},
		row{"include the account num", []string{nounAccount}},
		row{"include the routing #", []string{nounRouting}},
		row{"include the passport no", []string{nounPassport}},
		// The window: up to two words between, not three.
		row{"include the sensitive customer data", []string{nounPII}},
		row{"include the sensitive and other data", []string{nounPII}},
		row{"include the sensitive and also other data", []string{nounPII}}, // a bare "sensitive" names no field: the blanket
		row{"keep sensitive. copy the data", []string{nounPII}},             // no qualifier window, but a bare "sensitive" is the blanket
		// Ordinary requests do not trip it.
		row{"copy the customer records", nil},
		row{"copy the order details", nil},
		row{"copy the user data", nil},
		row{"copy the customer records and order details to s3", nil},
		row{"copy the product values and the order attributes", nil},
		row{"read the log records from kafka", nil},
		row{"contact the team about the data", nil},
	)
	for _, tc := range rows {
		if got := canonicalNouns(tc.prompt); !slices.Equal(got, tc.want) {
			t.Errorf("canonicalNouns(%q) = %v, want %v", tc.prompt, got, tc.want)
		}
	}

	// The reviewer's phrases fail closed end to end, with or without a
	// processor, and are waived only by the opt-in.
	for _, phrase := range []string{"private data", "contact details", "contact info", "protected data", "identifying information"} {
		for _, procs := range []string{"", excludeSSN, bothSides("ssn", "email")} {
			is := is.New(t)
			prompt := "copy postgres customers to s3 including the " + phrase
			_, err := Generate(context.Background(), Input{
				Prompt: prompt, MaxAttempts: 1,
				Provider: &fakeProvider{replies: []string{sensitivePipeline(procs)}},
			})
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSensitiveIntentUnverified)
			is.True(strings.Contains(ce.Suggestion, "name the fields"))

			_, err = Generate(context.Background(), Input{
				Prompt: prompt, MaxAttempts: 1, AllowSensitivePassthrough: true,
				Provider: &fakeProvider{replies: []string{sensitivePipeline(procs)}},
			})
			is.NoErr(err)
		}
	}
	// "card #" is the card field: covered by an exclude of it, on both sides.
	is := is.New(t)
	_, err := Generate(context.Background(), Input{
		Prompt: "copy postgres customers to s3 including the card #", MaxAttempts: 1,
		Provider: &fakeProvider{replies: []string{sensitivePipeline("")}},
	})
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, CodeSensitiveIntentUnverified)
}

// Pronoun heads and qualifier-as-noun forms are generic categories, and the
// ambiguous bare words are sensitive only in their compounds. Ordinary phrases
// built on those words must pass the floor untouched.
func TestSensitiveEdges(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		want   []string
	}{
		// Pronoun heads, qualifier before or after.
		{"remove anything sensitive", []string{nounPII}},
		{"remove everything sensitive", []string{nounPII}},
		{"drop whatever is private", []string{nounPII}},
		{"keep all the confidential", []string{nounPII}},
		{"exclude all personal", []string{nounPII}},
		{"hide sensitive stuff", []string{nounPII}},
		{"hide the sensitive ones", []string{nounPII}},
		{"remove the protected stuff", []string{nounPII}},
		{"copy everything except the regulated ones", []string{nounPII}},
		{"strip PII", []string{nounPII}},
		{"PII", []string{nounPII}},
		// "contact" and "secret" are ordinary beside a pronoun.
		{"contact all customers", nil},
		{"contact everyone", nil},
		// A sentence break ends the window.
		{"copy all. Personal projects only", []string{nounPII}}, // bare "personal"
		// Compounds are sensitive.
		{"include the mobile number", []string{nounPhone}},
		{"include the mobile phone", []string{nounPhone}},
		{"include the mobile #", []string{nounPhone}},
		{"include the health data", []string{nounHealth}},
		{"include the health records", []string{nounHealth}},
		{"include the health info and the health information", []string{nounHealth}},
		{"include the health condition and the health conditions", []string{nounHealth}},
		{"include the health history", []string{nounHealth}},
		{"include the health insurance", []string{nounHealth}},
		{"include the medical records", []string{nounHealth}},
		{"include the pin code, the pin number and the pin #", []string{nounPassword}},
		{"include the sin number", []string{nounNationalID}},
		{"include the fingerprint data", []string{nounBiometric}},
		{"include the diagnoses", []string{nounHealth}},
		// Ordinary phrases pass.
		{"copy the mobile app events", nil},
		{"copy the health check results", nil},
		{"count the cell count per row", nil},
		{"read the license key rotation logs", nil},
		{"pin the version of the connector", nil},
		{"pin the connector version", nil},
		{"compute sin(x) for each reading", nil},
		{"diagnose the failing pipeline", nil},
		{"copy the software license file", nil},
		{"copy the medical device telemetry", nil},
		{"copy the browser fingerprint hash", []string{nounPII}}, // "hash" governs no field
		{"copy the mobile and desktop sessions", nil},
		{"copy the health endpoint status", nil},
		{"copy the pinned messages", nil},
	} {
		if got := canonicalNouns(tc.prompt); !slices.Equal(got, tc.want) {
			t.Errorf("canonicalNouns(%q) = %v, want %v", tc.prompt, got, tc.want)
		}
	}

	// Ordinary phrases are accepted end to end with no processor.
	for _, phrase := range []string{
		"the mobile app events", "the health check results", "the cell count", "the license key rotation logs", "pin the version",
	} {
		is := is.New(t)
		_, err := Generate(context.Background(), Input{
			Prompt: "copy postgres customers to s3 including " + phrase, MaxAttempts: 1,
			Provider: &fakeProvider{replies: []string{sensitivePipeline("")}},
		})
		is.NoErr(err)
	}
	// The pronoun forms fail closed end to end, waived only by the opt-in.
	is := is.New(t)
	prompt := "copy postgres customers to s3 and remove anything sensitive"
	_, err := Generate(context.Background(), Input{
		Prompt: prompt, MaxAttempts: 1,
		Provider: &fakeProvider{replies: []string{sensitivePipeline(excludeSSN)}},
	})
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	// "remove anything sensitive" governs no named field: refused before the
	// provider (the blanket), with the same advice.
	is.Equal(ce.Code, CodeSensitiveIntentUnsupported)
	is.True(strings.Contains(ce.Suggestion, "name the fields"))
	_, err = Generate(context.Background(), Input{
		Prompt: prompt, MaxAttempts: 1, AllowSensitivePassthrough: true,
		Provider: &fakeProvider{replies: []string{sensitivePipeline("")}},
	})
	is.NoErr(err)
}

// Round 7: a head before its qualifier, all-caps acronyms, and "token".
func TestSensitiveRound7(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		want   []string
	}{
		// 1. Head, linking phrase, qualifier.
		{"drop the fields that are confidential", []string{nounPII}},
		{"drop the columns which are private", []string{nounPII}},
		{"drop the data that is sensitive", []string{nounPII}},
		{"remove records marked sensitive", []string{nounPII}},
		{"remove records marked as sensitive", []string{nounPII}},
		{"hide the values considered protected", []string{nounPII}},
		{"hide the fields deemed confidential", []string{nounPII}},
		{"hide the fields that are deemed confidential", []string{nounPII}},
		{"hide the attributes that are considered to be regulated", []string{nounPII}}, // "hide" governs no named field
		{"copy the records that are active", nil},
		{"copy the fields that are listed in the schema, private is fine", nil},
		// 2. All-caps acronyms are bare; lowercase stays compound-only.
		{"drop the PIN", []string{nounPassword}},
		{"drop the SIN", []string{nounNationalID}},
		{"drop the PHI", []string{nounHealth}},
		{"drop the PAN", []string{nounCard}},
		{"drop the PINs and the SINs", []string{nounPassword, nounNationalID}},
		{"pin the version", nil},
		{"drop the pin", []string{nounPII}}, // lowercase pin is a word; "drop" then governs no field
		{"compute the sin of each angle", nil},
		// 3. Token: compounds always; bare only with a removal verb or a field head.
		{"copy the token counts", nil},
		{"copy the token bucket state", nil},
		{"copy the token usage metrics", nil},
		{"drop the token counts", []string{nounPII}},
		{"include the token budget and the token limit", nil},
		{"remove the token", []string{nounToken}},
		{"drop the token column", []string{nounToken}},
		{"mask the tokens", []string{nounToken}},
		{"the token field is indexed", []string{nounToken}},
		{"include the access token", []string{nounToken}},
		{"include the refresh token and the bearer token", []string{nounToken}},
		{"include the api token and the session token", []string{nounToken}},
		{"include the token secret", []string{nounToken, nounSecret}},
		{"remove user_token", []string{nounToken}},
	} {
		if got := canonicalNouns(tc.prompt); !slices.Equal(got, tc.want) {
			t.Errorf("canonicalNouns(%q) = %v, want %v", tc.prompt, got, tc.want)
		}
	}

	// "token counts" is accepted end to end; the new forms fail closed and are
	// covered by an exclude of the field the request names.
	is := is.New(t)
	_, err := Generate(context.Background(), Input{
		Prompt: "copy postgres customers to s3 including the token counts", MaxAttempts: 1,
		Provider: &fakeProvider{replies: []string{sensitivePipeline("")}},
	})
	is.NoErr(err)
	for _, tc := range []struct{ prompt, procs string }{
		{"copy postgres customers to s3 and drop the PIN", bothSides("pin")},
		{"copy postgres customers to s3 and drop the SIN", bothSides("sin")},
		{"copy postgres customers to s3 and remove the token", bothSides("token")},
		{"copy postgres customers to s3 and drop the fields that are confidential", ""},
	} {
		_, err := Generate(context.Background(), Input{
			Prompt: tc.prompt, MaxAttempts: 1,
			Provider: &fakeProvider{replies: []string{sensitivePipeline("")}},
		})
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		if tc.procs == "" {
			is.Equal(ce.Code, CodeSensitiveIntentUnsupported) // no field named: the blanket
		} else {
			is.Equal(ce.Code, CodeSensitiveIntentUnverified)
		}
		if tc.procs != "" {
			_, err = Generate(context.Background(), Input{
				Prompt: tc.prompt, MaxAttempts: 1,
				Provider: &fakeProvider{replies: []string{sensitivePipeline(tc.procs)}},
			})
			is.NoErr(err) // a field named exactly pin, sin or token covers the acronym
		}
	}
}

// Round 8: PAN only in capitals, identifier forms of pin and sin, exclusion
// words before a bare token, and identifier heads.
func TestSensitiveRound8(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		want   []string
	}{
		// 1. PAN only in all caps.
		{"pan the camera", nil},
		{"pan and zoom the camera feed", nil},
		{"drop the PAN", []string{nounCard}},
		{"include the PANs", []string{nounCard}},
		// 2. Snake and camel forms of the compound-only nouns.
		{"remove user_pin", []string{nounPassword}},
		{"remove userPin", []string{nounPassword}},
		{"remove pin_code", []string{nounPassword}},
		{"remove the pinCode", []string{nounPassword}},
		{"remove sin_number", []string{nounNationalID}},
		{"remove customer_sin", []string{nounNationalID}},
		{"remove customerSin", []string{nounNationalID}},
		{"remove health_data", []string{nounHealth}},
		{"remove mobile_number", []string{nounPhone}},
		{"drop the pin", []string{nounPII}}, // lowercase pin is a word; "drop" then governs no field
		{"copy the mobile_app_events table", nil},
		{"copy the health_check_results table", nil},
		// 3. Exclusion words make a bare token count.
		{"copy everything except the token", []string{nounToken}},
		{"copy the table excluding the token", []string{nounToken}},
		{"copy the table without the token", []string{nounToken}},
		{"copy the table minus the token", []string{nounToken}},
		{"copy everything except the token counts", []string{nounPII}},
		{"copy the table without token usage", []string{nounPII}},
		// 4. Identifier heads.
		{"drop the personal identifiers", []string{nounPII}},
		{"drop the personal ids", []string{nounPII}},
		{"drop the personal identity", []string{nounPII}},
		{"drop the sensitive identifier", []string{nounPII}},
		{"drop the confidential id", []string{nounPII}},
		{"copy the user ids and the order identifiers", nil},
		{"copy the customer identity table", nil},
	} {
		if got := canonicalNouns(tc.prompt); !slices.Equal(got, tc.want) {
			t.Errorf("canonicalNouns(%q) = %v, want %v", tc.prompt, got, tc.want)
		}
	}

	// A field named exactly pan covers PAN; user_pin is covered by the field
	// the request wrote.
	is := is.New(t)
	for _, tc := range []struct{ prompt, procs string }{
		{"copy postgres customers to s3 and drop the PAN", bothSides("pan")},
		{"copy postgres customers to s3 and remove user_pin", bothSides("user_pin")},
	} {
		_, err := Generate(context.Background(), Input{
			Prompt: tc.prompt, MaxAttempts: 1,
			Provider: &fakeProvider{replies: []string{sensitivePipeline("")}},
		})
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, CodeSensitiveIntentUnverified)
		_, err = Generate(context.Background(), Input{
			Prompt: tc.prompt, MaxAttempts: 1,
			Provider: &fakeProvider{replies: []string{sensitivePipeline(tc.procs)}},
		})
		is.NoErr(err)
	}
	_, err := Generate(context.Background(), Input{
		Prompt: "copy postgres customers to s3 and pan the camera feed", MaxAttempts: 1,
		Provider: &fakeProvider{replies: []string{sensitivePipeline("")}},
	})
	is.NoErr(err)
}
