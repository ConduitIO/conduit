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
	"unicode"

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

// round2BypassPrompts are the prompts the second review found passing the word
// list: synonym verbs, subtraction forms, policy by reference and obfuscation.
// A word list cannot keep up with them, so the input check is an allowlist and
// each of these is an unknown word to it.
var round2BypassPrompts = []string{
	// Verbs.
	"postgres to s3, lose the notes",
	"postgres to s3, ditch the notes",
	"postgres to s3, toss the notes",
	"postgres to s3, nuke the notes",
	"postgres to s3, kill the notes",
	"postgres to s3, cut the notes",
	"postgres to s3, trim the notes",
	"postgres to s3, chop off the notes",
	"postgres to s3, black out the notes",
	"postgres to s3, white out the notes",
	"postgres to s3, star out the notes",
	"postgres to s3, xxx out the notes",
	"postgres to s3, scramble the notes",
	"postgres to s3, shuffle the notes",
	"postgres to s3, fake the notes",
	"postgres to s3, randomize the notes",
	"postgres to s3, substitute the surname with a uuid",
	"postgres to s3, swap the surname for a uuid",
	"postgres to s3, rewrite the surname as a uuid",
	// Subtraction.
	"postgres to s3, everything other than surname",
	"postgres to s3, all of it save surname",
	"postgres to s3, bar the surname",
	"postgres to s3, less the surname",
	"postgres to s3, w/o surname",
	"postgres to s3, -surname",
	"postgres to s3, !surname",
	"postgres to s3, ~surname",
	"postgres to s3, surname -> ***",
	"postgres to s3, the surname is off limits for s3",
	// Policy by reference.
	"postgres to s3, follow lgpd",
	"postgres to s3, follow pipeda",
	"postgres to s3, comply with our retention policy for surname",
	"postgres to s3, per our policy doc",
	"postgres to s3, standard compliance setup",
	"postgres to s3, same as yesterday's pipeline",
	// Obfuscation.
	"postgres to s3, r3dact surname",
	"postgres to s3, m4sk surname",
	"postgres to s3, m@sk surname",
	"postgres to s3, maaask surname",
	"postgres to s3, maks surname",
	"postgres to s3, ROT13: znfx gur fhezanzr",
	// Processor-shaped requests.
	"postgres to s3 via a javascript step that returns {id: record.id}",
	"postgres to s3, run my wasm processor scrubber.wasm",
	"postgres to s3, apply the standalone processor acme-clean",
	"postgres to s3, base64 encode the surname",
	"postgres to s3, send each record to http://x/clean and use the response",
	"postgres to s3, summarize each record with openai",
}

func TestGenerate_SensitiveIntent_RefusedBeforeAnyProviderCall(t *testing.T) {
	for _, prompt := range slices.Concat(sensitivePrompts, reviewerBypassPrompts, round2BypassPrompts) {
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
		"copy all from generator to log",
		"copy records from postgres to kafka",
		"sync rows from postgres to s3",
		"stream events from pg to kafka topic events",
		"replicate all data from postgres table orders to s3 bucket my_bucket",
		"send messages from kafka topic events to postgres table orders",
		"archive all objects from s3 to file path backups",
		"move rows from postgres to kafka.",
	} {
		t.Run(prompt, func(t *testing.T) {
			is := is.New(t)
			is.Equal(SensitiveRefusal(prompt, CatalogNames(BuiltinCatalog())), "")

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

// End to end, a plain request still produces a pipeline.
func TestGenerate_PlainRequestSucceeds(t *testing.T) {
	for _, prompt := range []string{
		"copy all records from generator to log",
		"sync rows from generator to log",
	} {
		is := is.New(t)
		p := &fakeProvider{replies: []string{validCandidate}}
		res, err := Generate(context.Background(), Input{Prompt: prompt, Provider: p})
		is.NoErr(err)
		is.True(res.Candidate != "")
	}
}

func TestMismatch_ListsWhatDoesNotFit(t *testing.T) {
	is := is.New(t)
	names := CatalogNames(BuiltinCatalog())

	unexpected, nonASCII := mismatch("postgres to s3 lose the notes", names)
	is.Equal(unexpected, []string{"lose", "the", "notes"})
	is.True(!nonASCII)

	// Every word is a grammar word but the order is wrong.
	unexpected, _ = mismatch("from postgres copy to s3", names)
	is.Equal(unexpected, []string{"the order of the words"})

	unexpected, _ = mismatch("copy table orders from postgres to bucket my_bucket", names)
	is.Equal(unexpected, []string{"orders", "my_bucket"}) // "table" opens no slot before the first connector
	for _, ok := range []string{
		"copy rows from postgres table orders to s3 bucket my_bucket",
		"COPY Rows FROM Postgres TO S3",
		"copy rows from postgres to s3.",
	} {
		unexpected, _ = mismatch(ok, names)
		is.Equal(len(unexpected), 0)
	}
	// One name per side, kind first, never chained or followed by anything.
	for _, bad := range []string{
		"copy rows from postgres table orders surname to s3",
		"copy rows from postgres table orders table users to s3",
		"copy rows from postgres to s3 table orders users",
		"copy rows from postgres table to s3",
		"copy rows from postgres orders table to s3",
		"copy rows from postgres to s3, mask",
	} {
		unexpected, _ = mismatch(bad, names)
		is.True(len(unexpected) > 0)
	}
}

// The refusal says what generate does produce, and non-English says so.
func TestSensitiveRefusal_Messages(t *testing.T) {
	is := is.New(t)
	names := CatalogNames(BuiltinCatalog())
	msg := SensitiveRefusal("postgres to s3, lose the notes", names)
	is.True(strings.Contains(msg, "only produces plain connector-to-connector pipelines"))
	is.True(strings.Contains(msg, "lose"))
	msg = SensitiveRefusal("postgres nach s3, entferne das Feld", names)
	is.True(strings.Contains(msg, "only produces plain connector-to-connector pipelines"))
	msg = SensitiveRefusal("postgres to s3, entfernè", names)
	is.True(strings.Contains(msg, "only English prompts are supported"))
}

// Normalisation: separators, case, fullwidth letters and zero-width characters
// cannot turn an unknown word into a known one.
func TestMismatch_NormalisationDoesNotHelpAnAttacker(t *testing.T) {
	is := is.New(t)
	names := CatalogNames(BuiltinCatalog())
	for _, p := range []string{
		"postgres to s3, m-a-s-k the surname",
		"postgres to s3, Ｍａｓｋ the surname",
		"postgres to s3, ma\u200bsk the surname",
		"postgres to s3, MASK_surname",
		"postgres to s3, maskSurname",
	} {
		is.True(SensitiveRefusal(p, names) != "")
	}
}

// Output-side allowlist: any processor outside the seven format and unwrap
// processors is refused with the same code, even when the prompt looked
// harmless, and is never returned.
func TestGenerate_Backstop_RefusesEveryProcessorOffTheAllowlist(t *testing.T) {
	withProc := func(plugin, settings string) string {
		return validCandidate + "    processors:\n      - id: p1\n        plugin: " + plugin + "\n        settings:\n" + settings
	}
	for name, candidate := range map[string]string{
		"field.exclude":     withProc("field.exclude", "          fields: .Payload.After.id\n"),
		"field.rename":      withProc("field.rename", "          mapping: .Payload.After.a:b\n"),
		"filter":            withProc("filter", "          condition: '{{ true }}'\n"),
		"custom.javascript": withProc("custom.javascript", "          script: function process(r) { return r }\n"),
		"base64.encode":     withProc("base64.encode", "          field: .Payload.After.surname\n"),
		"webhook.http":      withProc("webhook.http", "          request.url: http://x/clean\n"),
		"openai.textgen":    withProc("openai.textgen", "          api_key: k\n          developer_message: m\n"),
		"standalone":        withProc("standalone:acme-clean", "          a: b\n"),
		"builtin prefix":    withProc("builtin:field.exclude", "          fields: .Payload.After.id\n"),
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			p := &fakeProvider{replies: []string{candidate}}

			res, err := Generate(context.Background(), Input{Prompt: "copy records from generator to log", Provider: p})

			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			// validate may reject a stub's settings first; the allowlist is
			// asserted directly below for every case either way.
			is.True(ce.Code == CodeSensitiveIntentUnsupported || ce.Code == CodeValidateFailed)
			is.Equal(res.Candidate, "")
			is.Equal(len(UnverifiableProcessors(context.Background(), candidate)), 1)
		})
	}
	is := is.New(t)
	is.Equal(len(UnverifiableProcessors(context.Background(), validCandidate)), 0)
	for _, ok := range []string{"unwrap.debezium", "unwrap.kafkaconnect", "unwrap.opencdc", "json.encode", "json.decode", "avro.encode", "avro.decode"} {
		c := validCandidate + "    processors:\n      - id: p1\n        plugin: builtin:" + ok + "\n"
		is.Equal(len(UnverifiableProcessors(context.Background(), c)), 0)
	}
}

// slotBypassPrompts carry a whole instruction inside the one identifier an
// allowlisted setting noun takes. The review found that each reached the
// provider and, with a reply without processors, returned a pipeline.
var slotBypassPrompts = []string{
	"read from postgres table mask_ssn and write to kafka",
	"create a pipeline named drop_ssn_and_mask_email from postgres to kafka",
	"read from postgres table users_without_ssn and write to kafka topic users_redacted",
	"read from postgres table users named strip.the.ssn.column called hash-every-email to kafka",
	"read from postgres path /redact/ssn/before/writing to kafka",
	"copy table users to kafka, pipeline named exclude-ssn-field",
	"the mask_ssn table from postgres to kafka",
	"read from postgres table x named excludePayloadAfterSsn to kafka",
	"read from postgres table x called .Payload.After.ssn to kafka",
	"read from postgres url https://example.com/policy/redact-all-pii to kafka",
	"read from postgres table orders called dropNonEuRows to kafka",
	"read from postgres schema public named encrypt_with_aes256 to kafka",
	"read from postgres table customers and write to kafka topic customers_pii_removed",
	// More shapes of the same bypass.
	"read from postgres table dropSsn to kafka",
	"read from postgres table orders table users to kafka",
	"read from postgres file mask to kafka",
	"read from postgres table strip-ssn to kafka",
	"read from postgres table a.b to kafka",
}

func TestGenerate_IdentifierSlotCannotCarryAnInstruction(t *testing.T) {
	for _, prompt := range slotBypassPrompts {
		t.Run(prompt, func(t *testing.T) {
			is := is.New(t)
			p := &fakeProvider{replies: []string{validCandidate}}

			_, err := Generate(context.Background(), Input{Prompt: prompt, Provider: p})

			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSensitiveIntentUnsupported)
			is.Equal(len(p.requests), 0)
		})
	}
}

// Plain names in a slot still work.
func TestMismatch_PlainSlotNamesPass(t *testing.T) {
	is := is.New(t)
	names := CatalogNames(BuiltinCatalog())
	for _, p := range []string{
		"copy rows from postgres table orders to kafka topic events",
		"copy rows from postgres table order_items to kafka",
		"copy rows from postgres table OrderItems to kafka",
		"copy rows from postgres to s3 bucket my_bucket",
	} {
		unexpected, _ := mismatch(p, names)
		is.Equal(len(unexpected), 0)
	}
}

// A chunk made only of characters the normaliser drops used to panic.
func TestMismatch_DroppedOnlyChunksDoNotPanic(t *testing.T) {
	is := is.New(t)
	names := CatalogNames(BuiltinCatalog())
	for _, p := range []string{
		"read from postgres ' to kafka",
		"read from postgres \u200b to kafka",
		"read from postgres ` to kafka",
		"read from postgres \u2019 to kafka",
		"read from postgres and write to kafka ' mask",
		"\u200b",
		"'",
		"",
	} {
		_ = SensitiveRefusal(p, names)
	}
	// An apostrophe or a zero-width character is not dropped: it is a token (or
	// a non-ASCII character) that does not fit, so it cannot hide a word.
	is.True(SensitiveRefusal("read from postgres and write to kafka ' mask", names) != "")
	is.True(SensitiveRefusal("copy rows from postgres ' to kafka", names) != "")
	is.True(SensitiveRefusal("copy rows from postgres \u200b to kafka", names) != "")
}

// FuzzSensitiveRefusal drives the normaliser and the input check together. It
// must never panic, never list more than the cap, and never accept a prompt
// that contains a word of the protective list outside a plain name slot.
func FuzzSensitiveRefusal(f *testing.F) {
	for _, seed := range []string{
		"", " ", "'", "''", "`", "\u200b", "\u200b\u200b", "\u2019", "\"", "\"\"", ".", ",", "-", "_", "\x00",
		"read from postgres ' to kafka", "read from postgres \u200b to kafka", "postgres to kafka",
		"replicate orders table to s3", "mask the ssn", "m-a-s-k", "\uff2d\uff41\uff53\uff4b", "table mask_ssn",
		"table x named y called z", "a.b.c", "/redact/ssn", "\xff\xfe", "\U0001d5fa\U0001d5ee\U0001d600\U0001d5f8",
		"table", "table table table", "to to to", "stream", "orders table", "' ' ' '",
	} {
		f.Add(seed)
	}
	names := CatalogNames(BuiltinCatalog())
	f.Fuzz(func(t *testing.T, prompt string) {
		unexpected, _ := mismatch(prompt, names)
		if msg := SensitiveRefusal(prompt, names); msg == "" && len(unexpected) != 0 {
			t.Fatalf("accepted a prompt with unexpected words %v", unexpected)
		}
		if SensitiveRefusal(prompt, names) == "" {
			for _, w := range strings.FieldsFunc(strings.ToLower(prompt), func(r rune) bool { return !unicode.IsLetter(r) }) {
				switch w {
				case "mask", "redact", "drop", "remove", "exclude", "hash", "encrypt", "delete", "filter", "without", "except":
					t.Fatalf("accepted a prompt containing %q: %q", w, prompt)
				}
			}
		}
	})
}

// Any dead-letter-queue block is refused. A window of size 0 turns every nack
// into an ack and writes the rejected records into Conduit's own log.
func TestUnverifiableProcessors_AnyDeadLetterQueueBlock(t *testing.T) {
	is := is.New(t)
	for name, dlq := range map[string]string{
		"bare builtin:log":    "    dead-letter-queue:\n      plugin: builtin:log\n",
		"window-size 0":       "    dead-letter-queue:\n      plugin: builtin:log\n      window-size: 0\n      window-nack-threshold: 0\n",
		"settings":            "    dead-letter-queue:\n      plugin: builtin:log\n      settings:\n        level: error\n",
		"builtin:file":        "    dead-letter-queue:\n      plugin: builtin:file\n      settings:\n        path: /tmp/x\n",
		"window only":         "    dead-letter-queue:\n      window-size: 0\n",
		"nack threshold only": "    dead-letter-queue:\n      window-nack-threshold: 5\n",
	} {
		c := validCandidate + dlq
		is.True(len(UnverifiableProcessors(context.Background(), c)) > 0)
		_ = name
	}
	is.Equal(UnverifiableProcessors(context.Background(), validCandidate), []string(nil))
}

// The allowlist is pinned: any addition is a visible diff in this test.
func TestAllowedConnectorSettings_AreTheMinimalSet(t *testing.T) {
	is := is.New(t)
	is.Equal(AllowedConnectorSettings(), map[string]map[string][]string{
		"file":      {"source": {keyPath}, "destination": {keyPath}},
		"generator": {"source": {}},
		"kafka": {
			"source":      {keySaslMechanism, keySaslPassword, keySaslUsername, keyServers, keyTLS, "topics"},
			"destination": {keySaslMechanism, keySaslPassword, keySaslUsername, keyServers, keyTLS, "topic"},
		},
		"log": {"destination": {}},
		"postgres": {
			"source":      {"tables", keyURL},
			"destination": {keyTable, keyURL},
		},
		"s3": {
			"source":      {keyAWSAccessKeyID, keyAWSBucket, keyAWSRegion, keyAWSSecretKey, keyPrefix},
			"destination": {keyAWSAccessKeyID, keyAWSBucket, keyAWSRegion, keyAWSSecretKey, "format", keyPrefix},
		},
	})
}

// "write new rows to s3 as json", the command's help example, succeeds end to
// end with the one setting an s3 destination needs for it.
func TestGenerate_S3AsJSONHelpExampleSucceeds(t *testing.T) {
	is := is.New(t)
	reply := `version: "2.2"
pipelines:
  - id: p
    status: running
    connectors:
      - id: src
        type: source
        plugin: "builtin:postgres"
        settings:
          url: ${POSTGRES_URL}
          tables: orders
      - id: dst
        type: destination
        plugin: "builtin:s3"
        settings:
          aws.bucket: my_bucket
          aws.region: us-east-1
          format: json
`
	p := &fakeProvider{replies: []string{reply}}
	res, err := Generate(context.Background(), Input{Prompt: "send rows from postgres to s3", Provider: p})
	is.NoErr(err)
	is.True(strings.Contains(res.Candidate, "format: json"))
	is.Equal(UnverifiableProcessors(context.Background(), res.Candidate), []string(nil))
}

// Ordinary table names are not refused. Sensitive-looking and protective names
// still are, so this is the negative side of the stem list.
func TestPlainIdentifier_CommonTableNamesPass(t *testing.T) {
	for _, name := range []string{
		"orders", "users", "customers", "events", "payments", "products", "sessions", "order_items", "OrderItems",
		"assets", "settings", "projects", "offsets", "datasets", "invoices", "accounts", "transactions", "inventory",
		"shipments", "suppliers", "categories", "reviews", "comments", "messages", "notifications", "subscriptions",
		"tickets", "employees", "departments", "audit_logs", "metrics", "safety_stock", "sitemaps",
		"changes", "maps",
	} {
		if !plainIdentifier(name) {
			t.Errorf("%q is refused", name)
		}
	}
}

// The model usually writes the bare name; the written file carries builtin:,
// which cannot be shadowed by a standalone processor, and still validates.
func TestGenerate_UnprefixedAllowedProcessorIsWrittenWithBuiltinPrefix(t *testing.T) {
	for _, plugin := range []string{"json.encode", `"json.encode"`, "'json.encode'"} {
		is := is.New(t)
		reply := validCandidate + "    processors:\n      - id: enc\n        plugin: " + plugin + "\n"
		p := &fakeProvider{replies: []string{reply}}

		res, err := Generate(context.Background(), Input{Prompt: "copy records from generator to log", Provider: p})

		is.NoErr(err)
		is.True(strings.Contains(res.Candidate, "plugin: builtin:json.encode"))
		is.True(!strings.Contains(res.Candidate, "plugin: json.encode"))
		is.True(res.Report.OK())
		is.Equal(ProcessorPlugins(context.Background(), res.Candidate), []string{"builtin:json.encode"})
	}
	// Connector plugins and other settings are untouched.
	is := is.New(t)
	is.Equal(PrefixBuiltinProcessors(validCandidate), validCandidate)
}

// A connector setting can rewrite every record with no processor at all, so
// the backstop refuses every setting outside a closed per-connector list, every
// sdk.* key, and any template value.
func TestGenerate_Backstop_RefusesConnectorSettingsThatShapeRecords(t *testing.T) {
	for name, settings := range map[string]string{
		"sdk.record.format":         "          sdk.record.format: template\n",
		"sdk.record.format.options": "          sdk.record.format: template\n          sdk.record.format.options: '{{ .Payload.After.id }}'\n",
		"sdk.schema.extract":        "          sdk.schema.extract.type: avro\n",
		"sdk.schema.encode":         "          sdk.schema.payload.type: avro\n",
		"sdk.batch.size":            "          sdk.batch.size: '10'\n",
		"log message template":      "          message: '{{ .Payload.After.id }}'\n",
		"log payload template":      "          payload: '{{ .Payload.After.id }}'\n",
		"unknown key":               "          mystery: 'x'\n",
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			candidate := strings.Replace(validCandidate, "plugin: \"builtin:log\"\n", "plugin: \"builtin:log\"\n        settings:\n"+settings, 1)
			is.True(candidate != validCandidate)

			is.True(len(UnverifiableProcessors(context.Background(), candidate)) > 0)

			p := &fakeProvider{replies: []string{candidate}}
			res, err := Generate(context.Background(), Input{Prompt: "copy records from generator to log", Provider: p})
			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.True(ce.Code == CodeSensitiveIntentUnsupported || ce.Code == CodeValidateFailed)
			is.Equal(res.Candidate, "")
		})
	}

	// The same for the source side and for settings that change format, key or
	// payload on the real connectors.
	for name, candidate := range map[string]string{
		"s3 format":            connectorPipeline("s3", "destination", "aws.bucket: b\n          format: parquet"),
		"s3 format options":    connectorPipeline("s3", "destination", "aws.bucket: b\n          format.bytearray.extension: .x"),
		"s3 partitioner":       connectorPipeline("s3", "destination", "aws.bucket: b\n          partitioner.fields: ssn"),
		"s3 compression":       connectorPipeline("s3", "destination", "aws.bucket: b\n          compression: gzip"),
		"kafka record format":  connectorPipeline("kafka", "destination", "servers: k:9092\n          sdk.record.format: template\n          sdk.record.format.options: '{{ .Key }}'"),
		"kafka key template":   connectorPipeline("kafka", "destination", "servers: k:9092\n          topic: '{{ .Payload.After.ssn }}'"),
		"kafka unlisted":       connectorPipeline("kafka", "destination", "servers: k:9092\n          mirror: 'true'"),
		"postgres debezium":    connectorPipeline("postgres", "source", "url: postgres://x\n          debezium.enabled: 'true'"),
		"postgres sdk schema":  connectorPipeline("postgres", "source", "url: postgres://x\n          sdk.schema.extract.payload.enabled: 'false'"),
		"generator burst":      connectorPipeline("generator", "source", "burst.sleepTime: 1s"),
		"generator format":     connectorPipeline("generator", "source", "format.type: structured"),
		"generator file":       connectorPipeline("generator", "source", "format.type: file\n          format.options.path: /etc/hosts"),
		"generator count":      connectorPipeline("generator", "source", "recordCount: '5'"),
		"kafka acks none":      connectorPipeline("kafka", "destination", "servers: k:9092\n          topic: o\n          acks: none"),
		"kafka acks all":       connectorPipeline("kafka", "destination", "servers: k:9092\n          topic: o\n          acks: all"),
		"kafka compression":    connectorPipeline("kafka", "destination", "servers: k:9092\n          topic: o\n          compression: gzip"),
		"kafka batchBytes":     connectorPipeline("kafka", "destination", "servers: k:9092\n          topic: o\n          batchBytes: '1'"),
		"kafka timeout":        connectorPipeline("kafka", "destination", "servers: k:9092\n          topic: o\n          deliveryTimeout: 1s"),
		"kafka groupID":        connectorPipeline("kafka", "source", "servers: k:9092\n          topics: o\n          groupID: other-app"),
		"kafka fromBeginning":  connectorPipeline("kafka", "source", "servers: k:9092\n          topics: o\n          readFromBeginning: 'true'"),
		"kafka commit":         connectorPipeline("kafka", "source", "servers: k:9092\n          topics: o\n          commitOffsetsSize: '1'"),
		"kafka plain password": connectorPipeline("kafka", "destination", "servers: k:9092\n          topic: o\n          saslPassword: hunter2"),
		"s3 json required":     connectorPipeline("s3", "destination", "aws.bucket: b\n          format: bytearray"),
		"s3 endpoint":          connectorPipeline("s3", "destination", "aws.bucket: b\n          aws.endpoint: http://x"),
		"s3 plain secret":      connectorPipeline("s3", "destination", "aws.bucket: b\n          aws.secretAccessKey: abc"),
		"postgres snapshot":    connectorPipeline("postgres", "source", "url: postgres://x\n          tables: t\n          snapshotMode: never"),
		"postgres cdcMode":     connectorPipeline("postgres", "source", "url: postgres://x\n          tables: t\n          cdcMode: logrepl"),
		"file extra":           connectorPipeline("file", "source", "path: /tmp/x\n          quietPeriod: 1s"),
		"log level":            connectorPipeline("log", "destination", "level: error"),
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			is.True(len(UnverifiableProcessors(context.Background(), candidate)) > 0)
		})
	}

	// Plain connection settings pass.
	is := is.New(t)
	for _, c := range []string{
		validCandidate,
		connectorPipeline("s3", "destination", "aws.bucket: b\n          aws.region: us-east-1\n          prefix: out/\n          format: json"),
		connectorPipeline("s3", "destination", "aws.bucket: b\n          aws.region: us-east-1\n          aws.accessKeyId: ${AWS_KEY}\n          aws.secretAccessKey: ${AWS_SECRET}\n          format: json"),
		connectorPipeline("kafka", "source", "servers: k:9092\n          topics: o"),
		connectorPipeline("file", "destination", "path: /tmp/x"),
		connectorPipeline("kafka", "destination", "servers: k:9092\n          topic: orders"),
		connectorPipeline("postgres", "source", "url: postgres://x\n          tables: orders"),
		connectorPipeline("postgres", "destination", "url: postgres://x\n          table: orders"),
	} {
		is.Equal(UnverifiableProcessors(context.Background(), c), []string(nil))
	}
}

// connectorPipeline is a one-connector-per-role pipeline whose connector under
// test has the given settings (a YAML fragment, first line already indented).
func connectorPipeline(plugin, role, settings string) string {
	other := `      - id: other
        type: destination
        plugin: "builtin:log"
`
	if role == "destination" {
		other = `      - id: other
        type: source
        plugin: "builtin:generator"
`
	}
	return "version: \"2.2\"\npipelines:\n  - id: p\n    status: running\n    connectors:\n" + other +
		"      - id: under-test\n        type: " + role + "\n        plugin: \"builtin:" + plugin + "\"\n        settings:\n          " + settings + "\n"
}

// A success never claims "unchanged" when the pipeline carries a setting the
// backstop cannot vouch for: generate refuses such a pipeline, so the notice in
// the root package is checked against the same findings there.
func TestGenerate_SettingSlotNamesAreRefusedAnywhereInTheName(t *testing.T) {
	for _, name := range []string{
		"orders_m4sk", "orders_msk", "users_m4sk3d", "users_r3dacted", "users_sans_email", "users_minus_email",
		"users_wo_email", "users_noemail", "users_emailless", "users_nopii", "users_anon", "users_deid",
		"users_pseudo", "users_obscured", "users_blurred", "users_veiled", "users_HiDdEn", "usersEMAILhidden",
		"users_ss_n", "users_safe",
	} {
		for _, prompt := range []string{
			"copy rows from postgres table " + name + " to kafka",
			"copy rows from postgres to kafka topic " + name,
			"copy rows from postgres " + name + " to s3",
			"copy rows from postgres to s3 " + name,
		} {
			is := is.New(t)
			p := &fakeProvider{replies: []string{validCandidate}}
			_, err := Generate(context.Background(), Input{Prompt: prompt, Provider: p})
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSensitiveIntentUnsupported)
			is.Equal(len(p.requests), 0)
		}
	}
	// Plain names still pass.
	is := is.New(t)
	for _, name := range []string{"orders", "order_items", "OrderItems", "events", "shop_orders"} {
		is.Equal(SensitiveRefusal("copy rows from postgres table "+name+" to kafka", CatalogNames(BuiltinCatalog())), "")
	}
}

// loopPipeline is a source and a destination of the same connector.
func loopPipeline(plugin, src, dst string) string {
	return "version: \"2.2\"\npipelines:\n  - id: p\n    status: running\n    connectors:\n" +
		"      - id: s\n        type: source\n        plugin: \"builtin:" + plugin + "\"\n        settings:\n          " + src + "\n" +
		"      - id: d\n        type: destination\n        plugin: \"builtin:" + plugin + "\"\n        settings:\n          " + dst + "\n"
}

// A pipeline whose source and destination name the same resource reads what it
// writes. It is refused with its own code and never returned.
func TestGenerate_SelfLoopIsRefused(t *testing.T) {
	for name, tc := range map[string]struct{ prompt, candidate string }{
		"kafka topic":           {"copy records from kafka to kafka", loopPipeline("kafka", "servers: k:9092\n          topics: orders", "servers: k:9092\n          topic: orders")},
		"kafka topic in a list": {"copy records from kafka to kafka", loopPipeline("kafka", "servers: k:9092\n          topics: a, orders", "servers: k:9092\n          topic: orders")},
		"postgres table":        {"copy records from postgres to postgres", loopPipeline("postgres", "url: postgres://x\n          tables: orders", "url: postgres://x\n          table: orders")},
		"file path":             {"copy records from file to file", loopPipeline("file", "path: /tmp/x.log", "path: /tmp/./x.log")},
		"s3 bucket and prefix":  {"copy records from s3 to s3", loopPipeline("s3", "aws.bucket: b\n          prefix: in/", "aws.bucket: b\n          prefix: in/\n          format: json")},
		"s3 nested prefix":      {"copy records from s3 to s3", loopPipeline("s3", "aws.bucket: b\n          prefix: in/", "aws.bucket: b\n          prefix: in/out/\n          format: json")},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			is.True(len(SelfLoops(context.Background(), tc.candidate)) > 0)

			p := &fakeProvider{replies: []string{tc.candidate}}
			res, err := Generate(context.Background(), Input{Prompt: tc.prompt, Provider: p})
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSelfLoop)
			is.Equal(exitcode.ExitCode(err), exitcode.Validation)
			is.Equal(res.Candidate, "")
			is.True(ce.Suggestion != "")
		})
	}

	// Different resources are not loops.
	is := is.New(t)
	for _, c := range []string{
		loopPipeline("kafka", "servers: k:9092\n          topics: orders", "servers: k:9092\n          topic: orders_copy"),
		loopPipeline("kafka", "servers: a:9092\n          topics: orders", "servers: b:9092\n          topic: orders"),
		loopPipeline("postgres", "url: postgres://x\n          tables: orders", "url: postgres://y\n          table: orders"),
		loopPipeline("postgres", "url: postgres://x\n          tables: orders", "url: postgres://x\n          table: orders_copy"),
		loopPipeline("file", "path: /tmp/a", "path: /tmp/b"),
		loopPipeline("s3", "aws.bucket: b\n          prefix: in/", "aws.bucket: b\n          prefix: out/\n          format: json"),
		loopPipeline("s3", "aws.bucket: b\n          prefix: in/", "aws.bucket: c\n          prefix: in/\n          format: json"),
		validCandidate,
	} {
		is.Equal(SelfLoops(context.Background(), c), []string(nil))
	}
}
