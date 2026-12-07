# generate refuses requests to remove or mask data

`conduit generate` is a Preview command. Its check that a generated pipeline does what was asked looks at
connector roles and processor kinds. It does not check which field a processor removes, so "remove the ssn
field" used to pass with no processor, or with a `field.exclude` on a different field, and the command exited 0.

It now refuses before calling the provider.

## Symptom

`conduit generate` exits 2 with `generate.sensitive_intent_unsupported`. With `--json`, the error envelope carries
that code and the matched words. No file is written and no provider call is made.

## Diagnosis

The prompt contains a protective verb (mask, redact, remove, drop, exclude, strip, delete, omit, hash, encrypt,
anonymise, pseudonymise, obfuscate, scrub, tokenise, de-identify, hide, censor, sanitise, "without", "except",
"leave out", "filter out") or a sensitive noun (ssn, social security, email, password, phone, card, date of
birth, address, passport, tax id, pii, personal, sensitive, confidential, salary, gdpr, hipaa, pci). Words are
matched whole, in any case. The error message lists what matched.

The match is a keyword check and over-refuses on purpose. "Drop duplicates" and "the address of the broker" are
refused as well. A refusal costs you one hand-written processor. A false pass would put a field you asked to
protect into the destination.

## Remediation

1. Rephrase the request without the protective step or the field name, and generate the pipeline.
2. Add the protection by hand. To remove a field, add a `field.exclude` processor for both
   `.Payload.After.<field>` and `.Payload.Before.<field>` (the before image is what update and delete records
   carry).
3. Run `conduit pipelines validate <file>`, then inspect a few records from a test run before deploying.

There is no flag or setting that turns the refusal off. It is removed when generate can verify, from the
generated pipeline, that the field a request names is the field a processor removes.
