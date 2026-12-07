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

func TestGenerate_SensitiveIntent_RefusedBeforeAnyProviderCall(t *testing.T) {
	for _, prompt := range sensitivePrompts {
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
		"stream orders from postgres into kafka, only orders over 100",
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
