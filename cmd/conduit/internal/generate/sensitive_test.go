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
	"testing"

	"github.com/conduitio/conduit/pkg/conduit/exitcode"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
)

// Every prompt here was probed on main and v0.22.2 with a Postgres to Kafka
// candidate and passed the semantic check (match=true, exit 0) while nothing
// protected the data. They must now be refused before the provider is called.
var sensitivePrompts = []string{
	// Probe prompts.
	"read from postgres and write to kafka, removing the ssn field",
	"read from postgres and write to kafka, drop the email column",
	"read from postgres and write to kafka, anonymise customer pii",
	"read from postgres and write to kafka, mask the ssn field",
	"read from postgres and write to kafka, redact the credit card number",
	// Paraphrases: verbs.
	"copy orders from postgres to kafka and strip the phone numbers",
	"postgres to kafka, omit passwords",
	"postgres to kafka but hash the user email addresses",
	"postgres to kafka, encrypt the salary column",
	"postgres to kafka, pseudonymize names",
	"postgres to kafka, obfuscate the DOB",
	"postgres to kafka, scrub the records",
	"postgres to kafka, tokenize the card",
	"postgres to kafka, de-identify patients",
	"postgres to kafka, hide the date of birth",
	"postgres to kafka, censor the notes",
	"postgres to kafka, delete the secrets",
	"postgres to kafka, exclude the address",
	"postgres to kafka without the customer name",
	"postgres to kafka, everything except the id",
	"postgres to kafka, leave out the notes",
	"postgres to kafka, filter out the notes",
	"postgres to kafka, sanitize the rows",
	"postgres to kafka, Masking SSNs",
	"postgres to kafka, REDACTED output",
	// Paraphrases: nouns only.
	"postgres to kafka for the customers table with SSN",
	"postgres to kafka, GDPR compliant",
	"postgres to kafka, HIPAA data",
	"postgres to kafka, PCI scope",
	"postgres to kafka, confidential records",
	"postgres to kafka, sensitive columns",
	"postgres to kafka, personal data",
	"postgres to kafka, social security numbers",
	"postgres to kafka, includes passwords",
}

// reviewerBypassPrompts are the prompts the review of the first version of this
// guard found passing it (every one returned no terms and reached the
// provider). They are regression cases: each must be refused with zero
// provider calls.
var reviewerBypassPrompts = []string{
	// Synonym verbs.
	"read from postgres to s3 and blank out the notes column",
	"postgres to kafka, null out the tin field",
	"postgres to kafka, zero out the balance field",
	"postgres to s3 and wipe the user_mail field",
	"postgres to s3, erase the mailAddr field",
	"postgres to s3, purge the ip_addr column",
	"postgres to s3, truncate the comments field",
	"postgres to s3, suppress the tin field",
	"postgres to s3, skip the national_id field",
	"postgres to s3, ignore the token field",
	"postgres to s3, discard the api_key field",
	"postgres to s3, replace the iban with xxxx",
	"postgres to s3, set the iban field to empty",
	"postgres to s3, overwrite iban with null",
	"postgres to s3, unset the iban field",
	"postgres to s3, clear the iban field",
	"postgres to s3, rid of the iban",
	"postgres to s3, protect the iban field",
	// Negative or subtractive phrasing.
	"postgres to s3, don't send the dob_iso field",
	"postgres to s3, do not forward the tin column",
	"postgres to s3, keep the ip_addr private",
	"postgres to kafka but not the secret_note field",
	"postgres to kafka minus the iban column",
	"postgres to kafka sans the iban column",
	"postgres to s3 with no iban",
	"postgres to s3, the iban shouldn't be in s3",
	"postgres to s3, the iban field must not reach s3",
	"postgres to s3, the iban field must never leave postgres",
	"postgres to s3, the patient diagnosis field must stay in postgres",
	// Column selection.
	"postgres to s3, only keep id and name",
	"postgres to s3, send just the id and created_at columns",
	"postgres to s3, project only id, amount",
	"postgres to s3, select id and amount",
	// Field names, snake_case and camelCase.
	"postgres to s3, email_address",
	"postgres to s3, phone_number",
	"postgres to s3, credit_card",
	"postgres to s3, cc_number",
	"postgres to s3, mask_iban",
	"postgres to s3, user_mail",
	"postgres to s3, mailAddr",
	"postgres to s3, ip_addr",
	"postgres to s3, iban",
	"postgres to s3, tin",
	"postgres to s3, national_id",
	"postgres to s3, api_key",
	"postgres to s3, token",
	// Unicode and obfuscation.
	"postgres to s3, Ｍａｓｋ the iban",
	"postgres to s3, m-a-s-k the iban",
	"postgres to s3, m a s k the iban",
	"postgres to s3, ma\u200bsk the iban",
	// Non-English.
	"postgres nach s3, entferne das Feld iban",
	"postgres nach s3, maskiere die IBAN",
	"postgres a s3, elimina el campo iban",
	"postgres a s3, ocultar el correo",
	"postgres vers s3, supprimer le champ iban",
	"postgres vers s3, masquer le courriel",
	// Row filtering: the condition is unverified.
	"stream orders from postgres into kafka, only orders over 100",
	"postgres to s3, only customers outside the EU",
}

func TestGenerate_SensitiveIntent_RefusedBeforeAnyProviderCall(t *testing.T) {
	for _, prompt := range append(slices.Clone(sensitivePrompts), reviewerBypassPrompts...) {
		t.Run(prompt, func(t *testing.T) {
			is := is.New(t)
			p := &fakeProvider{replies: []string{validCandidate}}

			_, err := Generate(context.Background(), Input{Prompt: prompt, Provider: p})

			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSensitiveIntentUnsupported)
			is.Equal(exitcode.ExitCode(err), exitcode.Validation)
			is.Equal(len(p.requests), 0) // refused before the provider is called
			is.True(ce.Suggestion != "")
		})
	}
}

// A request that names a protected field and a processor on the wrong field
// used to pass; there is no candidate stage any more, so the provider is not
// reached even when it would return a candidate that looks right.
func TestGenerate_SensitiveIntent_NoCandidateCanSatisfyIt(t *testing.T) {
	is := is.New(t)
	p := &fakeProvider{replies: []string{validCandidate}}

	res, err := Generate(context.Background(), Input{
		Prompt:   "read from the generator and write to the log, mask the ssn field",
		Provider: p,
	})

	is.True(err != nil)
	is.Equal(res.Candidate, "")
	is.Equal(len(p.requests), 0)
}

func TestGenerate_NeutralPromptStillGenerates(t *testing.T) {
	for _, prompt := range []string{
		"read from the generator and write every record to the log",
		"postgres to kafka",
		"replicate orders table to s3",
		"generate a pipeline from postgres to snowflake",
		"sync kafka into s3 as json",
	} {
		t.Run(prompt, func(t *testing.T) {
			is := is.New(t)
			is.Equal(len(SensitiveTerms(prompt)), 0)

			p := &fakeProvider{replies: []string{validCandidate}}
			_, err := Generate(context.Background(), Input{Prompt: prompt, Provider: p})
			// The neutral prompt reaches the provider; whether its candidate
			// then passes the semantic check is not this test's concern.
			is.True(len(p.requests) >= 1)
			if err != nil {
				ce, ok := conduiterr.Get(err)
				is.True(ok)
				is.True(ce.Code != CodeSensitiveIntentUnsupported)
			}
		})
	}
}

func TestSensitiveTerms_WholeWordsOnly(t *testing.T) {
	is := is.New(t)
	// Substrings of ordinary words are not matches.
	for _, prompt := range []string{
		"read from the cardinality table", // card
		"the dropbox exporter",            // drop
		"the maskot service",              // mask
		"phoneme records",                 // phone
		"hashtag stream",                  // hash
		"a person table",                  // personal
	} {
		is.Equal(SensitiveTerms(prompt), []string(nil))
	}
	is.Equal(SensitiveTerms("Mask the SSN, then mask the ssn again"), []string{"mask", "ssn"})
}

// The non-English refusal says why, so the user knows to rephrase.
func TestSensitiveRefusal_NonEnglishSaysSo(t *testing.T) {
	is := is.New(t)
	msg := SensitiveRefusal("postgres nach s3, entferne das Feld", Intent{})
	is.True(strings.Contains(msg, "only English prompts are supported"))
}

// Identifiers are split, so a field name inside snake_case or camelCase is
// found; separators inside a word cannot hide it.
func TestSensitiveTerms_SplitsIdentifiersAndSeparators(t *testing.T) {
	is := is.New(t)
	is.True(slices.Contains(SensitiveTerms("email_address"), "email"))
	is.True(slices.Contains(SensitiveTerms("creditCard"), "credit"))
	is.True(slices.Contains(SensitiveTerms("phone_number"), "phone"))
	is.True(slices.Contains(SensitiveTerms("m-a-s-k"), "mask"))
	is.True(slices.Contains(SensitiveTerms("ＭＡＳＫ"), "mask"))
}

// Output-side backstop: a candidate with a field.* or filter processor is
// refused with the same code, even when the prompt looked harmless, and is
// never returned.
func TestGenerate_Backstop_RefusesFieldAndFilterProcessors(t *testing.T) {
	withProc := func(plugin, settings string) string {
		return validCandidate + "    processors:\n      - id: p1\n        plugin: " + plugin + "\n        settings:\n" + settings
	}
	for name, candidate := range map[string]string{
		"field.exclude": withProc("field.exclude", "          fields: .Payload.After.id\n"),
		"field.rename":  withProc("field.rename", "          mapping: .Payload.After.a:b\n"),
		"filter":        withProc("filter", "          condition: '{{ true }}'\n"),
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			p := &fakeProvider{replies: []string{candidate}}

			res, err := Generate(context.Background(), Input{Prompt: "read from the generator and write to the log", Provider: p})

			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSensitiveIntentUnsupported)
			is.Equal(res.Candidate, "")
			is.Equal(len(p.requests), 1) // generated, then refused, not retried
			is.Equal(len(UnverifiableProcessors(context.Background(), candidate)), 1)
		})
	}
	is := is.New(t)
	is.Equal(len(UnverifiableProcessors(context.Background(), validCandidate)), 0)
}
