# generate refuses requests to remove, mask or shape data

`conduit generate` is a Preview command. Its check that a generated pipeline does what was asked looks at
connector roles and processor kinds. It does not check which field a processor removes or what a filter lets
through, so "remove the ssn field" used to pass with no processor, or with a `field.exclude` on a different
field, and the command exited 0.

It now refuses, in two places, and prefers false positives. Many harmless requests are refused too.

## Symptom

`conduit generate` exits 2 with `generate.sensitive_intent_unsupported`. With `--json`, the error envelope carries
that code, a message that says what matched, and the suggestion below. No file is written.

## Diagnosis

Check 1, before any provider call (no provider is called). The prompt is normalised: NFKC, lower case,
identifiers split on `_`, `-`, `.`, digits and camelCase, separators inside a word ignored (`m-a-s-k` reads as
`mask`). It is refused when it:

- is not in English: it contains a non-ASCII letter, or common German, Spanish or French words;
- contains a protective or shaping verb: mask, redact, remove, drop, exclude, strip, delete, omit, hash, encrypt,
  anonymise, pseudonymise, obfuscate, scrub, tokenise, identify (de-identify), hide, censor, sanitise, blank, null,
  zero, wipe, erase, purge, truncate, suppress, skip, ignore, discard, clear, unset, overwrite, replace, protect,
  rid, leave, filter, rename, set, convert, take;
- says what to leave out or keep: not, no, never, don't, without, except, but, minus, sans, only, just, keep,
  select, project, must, should, stay, avoid, prevent, leak;
- refers to a field: field, column, attribute, property, payload, key;
- contains a sensitive noun, also inside an identifier (`email_address`, `credit_card`, `phone_number`, `user_mail`,
  `mailAddr`, `api_key`): ssn, social security, email, mail, password, phone, card, credit, cc, cvv, dob, birth,
  address, ip, pii, personal, private, sensitive, confidential, secret, salary, income, balance, passport, tax,
  tin, iban, national, token, api, patient, diagnosis, medical, health, gdpr, hipaa, pci;
- or implies a mask, filter, rename, set or convert step to the intent reader.

Check 2, after generation. If the generated pipeline contains any `field.*` or `filter` processor, at pipeline or
connector level, it is refused and not written, whatever the prompt said. generate cannot verify the field a
processor targets or the condition of a filter.

"Drop duplicates", "only orders over 100" and "the address of the broker" are refused. A refusal costs you one
hand-written processor. A false pass would put a field you asked to protect into the destination.

## Remediation

1. Rephrase the request in English without the protective step, the negation or the field name, for example
   "read from postgres and write to s3", and generate the pipeline.
2. Add the protection or the filter by hand. To remove a field, add a `field.exclude` processor for both
   `.Payload.After.<field>` and `.Payload.Before.<field>` (the before image is what update and delete records
   carry).
3. Run `conduit pipelines validate <file>`, then inspect a few records from a test run before deploying.

There is no flag or setting that turns the refusals off. They are removed when generate can verify, from the
generated pipeline, that the field a request names is the field a processor removes.
