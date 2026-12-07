# generate refuses requests it cannot verify protect the data

`conduit generate` is a Preview command. A request to remove, mask or protect data is verified structurally:
every field the request names has to be removed or masked on every record path of the generated pipeline. Two
coded errors report what it could not verify.

## `generate.sensitive_intent_unverified`

The request names fields, and the generated pipeline does not protect all of them on all paths.

### Symptom

`conduit generate` exits 2. The message lists the fields (a sensitive word such as `ssn` or `email`, or a field
the request named like `customer_name`). With `--json`, the error envelope carries the code, the config path
`/pipelines/0/processors` and a suggestion. No file is written.

### Diagnosis

A field counts as protected only if, on every source-to-destination path of every pipeline, an unconditional
`field.exclude` (or a `field.set` with a constant value) names it on `.Payload.After.<field>` and, when the source
can emit a before image (every source except generator, file and s3), on `.Payload.Before.<field>`. A processor on
one destination, or on one of two sources, covers only its own paths. Order matters: a later `field.rename` onto
the name, a `field.set`, a `field.convert`, or a decode or unwrap processor voids the protection, and a rename
or copy of the field before the exclude leaves the copy. A processor that generate cannot read
(`custom.javascript`, `webhook.http`, an AI processor, any `standalone:` plugin) proves nothing. A dead-letter
queue other than the built-in log can carry the unprotected record, so it covers nothing.

### Remediation

1. Add the processor the suggestion names, on the field names your schema uses, then regenerate or edit the
   pipeline by hand and run `conduit pipelines validate`.
2. Name the column the way your schema does (`customer_name`, `user_mail`). A request that says "the customer
   name field" is checked against a field called `customer_name`.
3. If the data really is meant to flow through, pass `--allow-sensitive-passthrough`. `--json` then reports
   `intent.verified: false` and `intent.sensitivePassthrough: true`.

## `generate.sensitive_intent_unsupported`

A protective verb (mask, redact, remove, drop, exclude, strip, delete, omit, hash, encrypt, anonymise,
pseudonymise, obfuscate, scrub, tokenise, de-identify, hide, censor, sanitise, "without", "except", "leave out",
"filter out", and the Spanish, German and French equivalents) governs nothing the check can map to a field:
"drop duplicates", "de-identify customer rows", "remove everything else", "redact the output".

### Symptom

Exit 2, no provider call, no file. The error lists the matched verbs.

### Diagnosis

This is the blanket refusal that shipped first, kept for exactly the requests that cannot be verified. It
over-refuses on purpose ("drop duplicates" is refused too): a refusal costs one flag or one hand-written
processor, and a false pass would put a field you asked to protect into the destination.

### Remediation

1. Name the fields: "remove the ssn and the customer_email field".
2. Or generate the pipeline without that step and add a `field.exclude` for both `.Payload.After.<field>` and
   `.Payload.Before.<field>` by hand, then run `conduit pipelines validate`.
3. Or pass `--allow-sensitive-passthrough` to accept that the data is not verified (`intent.verified: false`).
