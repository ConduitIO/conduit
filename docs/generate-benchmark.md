# `conduit generate` benchmark corpus and eval harness

This document describes the corpus `conduit generate` is measured against, the two metrics it is
scored on, how both eval jobs run in CI, and the latest measured numbers. The acceptance bar was
frozen in v0.19, before the command existed, so it could not be tuned to whatever the first
implementation happened to produce. The scorer itself never calls a model; the eval jobs below
produce the candidates it scores.

## Where things live

| Artifact | Path |
| --- | --- |
| Corpus (source of truth) | `cmd/conduit/internal/generate/testdata/eval_requests.yaml` |
| Scoring harness (Go) | `cmd/conduit/internal/generate/*.go` |
| Fixture tests proving the harness is correct | `cmd/conduit/internal/generate/score_test.go` |
| Fixture candidate pipelines (good and bad, by hand) | `cmd/conduit/internal/generate/testdata/candidates/` |
| Committed provider transcripts (replay corpus) | `cmd/conduit/internal/generate/testdata/transcripts/<provider>/<model>/` |
| Replay golden | `cmd/conduit/internal/generate/testdata/replay_expected.json` |
| PR replay job | `.github/workflows/generate-eval.yml` (`TestReplayEval`) |
| Scheduled live job | `.github/workflows/generate-eval-live.yml` (`TestLiveEval`) |
| Transcript capture | `.github/workflows/generate-capture.yml` (`TestCaptureTranscripts`) |

This file is a rendering of the corpus for human review. If the two ever disagree, the YAML file
is correct — it's what `generate.LoadRequests` and both eval jobs actually read.

## The two metrics — always reported separately

Per the design doc's §10, a schema-valid pipeline is not the same thing as a _correct_ one, so the
harness reports two independent numbers, never collapsed into one:

1. **Validate-pass rate** — does the candidate pass `cmd/conduit/internal/validate`'s engine with
   the exact `Options` `conduit generate` itself gates a candidate through before ever showing it
   to a human (`ResolvePlugins` on, so a fabricated builtin plugin name fails here too — not the
   weaker `Options{}` `conduit pipelines validate` defaults to). Committed floor: **>= 90%** of
   the corpus.
2. **Semantic-intent-match rate** — does the candidate's actual source/destination connector
   category and processor set match the request's stated intent (`Expect`), even when it
   validates cleanly. A pipeline can be schema-valid and still point at the wrong connector, swap
   source/destination, or silently drop a requested filter — this is the failure mode a
   validate-pass number alone cannot see. Committed v1 floor: **>= 70%** (deliberately lower than
   the validate-pass floor — it measures a strictly harder, coarser property; see the design doc
   §10 for what it does and does not catch).

Both numbers are **medians over >= 3 repeated runs**, never best-of — the same discipline
CLAUDE.md requires of `benchi` throughput claims, applied here to model-output scoring
(`ScoreMedian` in `score.go`).

The harness itself is proven against fixtures: given a known-good candidate it scores both metrics
true, and given each specific way a candidate can go wrong (bad schema, wrong connector, dropped
filter, swapped direction, a fabricated/unknown plugin) it scores false on exactly the axis that's
wrong — see `score_test.go`.

A third number is reported beside the two, never in place of either: **Generate OK**, whether
`Generate` itself returned a candidate. That is the command's own verdict — validate plus its
prompt-derived intent judge — and it can disagree with the corpus verdict, which is scored against
committed ground truth. Where they disagree, the judge accepted a pipeline the corpus rejects (or
the reverse), and that is a finding about the judge.

## How it runs in CI

**Replay, every PR** (`generate-eval (replay)`). The committed transcripts are replayed through the
real `Generate` loop — extraction, `validate.RunBytes` with the shipped options, the intent judge,
retry feedback — and the scored result is byte-compared against `replay_expected.json`. The job
runs three times in random request order and the three outputs must be identical. It never calls a
provider: the only provider the test can construct is a replay, the job carries no provider
configuration (and the test fails if it finds any), and the test binary runs as a user whose
outbound traffic is rejected at the OS level, with a positive control proving the block before
the run. The job is not path-filtered. It is advisory today, not a required check.

Replay measures Conduit's code against frozen model output. A golden diff means a code change
moved a request's verdict; regenerate the golden in the same PR if the change is intended
(`CONDUIT_GENERATE_REPLAY_UPDATE=1 go test -run '^TestReplayEval$' ./cmd/conduit/internal/generate/`).
Transcripts record the hash of the system prompt they were captured under. If it differs from the
current prompt, replay is not representative: replaying output recorded under another prompt proves
nothing about this one. The advisory `generate-eval (replay)` workflow runs with
`CONDUIT_GENERATE_EVAL_STRICT=1` and **fails** with "prompt changed; re-capture with ...". The
required `test` job runs the same test without the flag, where drift is a logged warning and a
golden mismatch under drift is informational, so a builtin connector bump does not block merges
until a paid re-capture. Re-capture the transcripts (`generate-capture.yml`) and regenerate the
golden in the same PR as any intended prompt change. A PR that changes `replay_expected.json`
without changing any transcript's recorded responses gets a warning annotation and job-summary
note, because that is how a score could move with no model output behind it.

The transcripts are **self-attested**: nothing cryptographically ties a committed completion to a real
provider call, so human review of transcript diffs is the control. The PR job makes the cheap bypasses
loud (`.github/scripts/check_transcript_provenance.py`). It fails a PR that changes a transcript's
recorded `systemPromptSHA256` without changing its recorded responses, because a real re-capture
always produces new responses. It warns when `replay_expected.json` changed and no transcript's
responses did; touching only the manifest or hash fields does not silence that warning. Tying the
manifest to a `generate-capture.yml` run ID is a follow-up.

**Live, weekly** (`generate-eval (live)`, Mondays 06:00 UTC, also manually dispatchable). The
corpus runs against the live Anthropic model, three passes, and the job publishes medians,
per-category and per-request tables as the run summary and a `result.json` artifact. It has no PR
trigger, read-only permissions, and a fork guard. A median under either floor turns the run red. A
transport failure (no response after two retries) discards the whole pass; a majority of discarded
passes is `INCONCLUSIVE` and reports no numbers. Cost is about $1.31 per pass (measured), about
$4 a weekly run; a manual dispatch is capped at 5 passes. The `generate-eval` environment must be
restricted to `main` with a required reviewer, and `ANTHROPIC_API_KEY` must be an environment
secret there (see the workflow header).

## Latest numbers

Measured 2026-10-08 against `anthropic/claude-sonnet-5`, 28 requests, three passes each, two
independent runs (the transcript capture and a `TestLiveEval` run):

| Run | Validate pass (median) | Semantic match (median) | Generate OK (median) | Per-pass semantic |
| --- | ---: | ---: | ---: | --- |
| Capture | 100.0% (28/28) | 67.9% (19/28) | — | 19, 19, 18 of 28 |
| Live eval | 100.0% (28/28) | 64.3% (18/28) | 82.1% (23/28) | 17, 18, 18 of 28 |

**Validate pass clears its 90% floor. Semantic match misses its 70% floor in both runs,** by one to
two requests. In the live run every semantic miss is the same failure: the model writes a valid
source and destination and leaves out the processor the request asked for. Pooled over the three
passes, requests that need no processor score 45/45 and requests that need at least one score
8/39. The `convert`, `mask`, `set`, `split` and `unwrap-kafkaconnect` processors never appeared.
These figures were scored before the `hasCapability` fix and are partly a scorer artifact; see
[Scores before and after the scorer fix are not comparable](#scores-before-and-after-the-scorer-fix-are-not-comparable).

Generate OK sits well above semantic match because the intent judge accepts most of those
pipelines: for `mask`, `set`, `split`, `convert` and `unwrap-kafkaconnect` it passed 3/3 while the
corpus failed 3/3. The judge also refuses `file-to-file-base64-decode` (0/3) by demanding a
`base64-encode` processor for a request to decode. Both are judge findings, separate from model
quality.

Both judge findings are fixed (#2935, #2936). The fix also found that a processor written as
`builtin:<name>` didn't count toward a required capability, in either the judge or the corpus
scorer. The live numbers above predate the fix. The eight transcripts whose generation path the fix
changes were re-captured (one pass each), so every committed transcript replays exactly as it was
captured. On that corpus the judge agrees with the corpus verdict on 28/28 requests (21/28
before), and corpus semantic match is 25/28 (18/28 before).

**Those are IN-SAMPLE replay numbers.** The rules were written and checked against these same 28
prompts, and the replayed completions are frozen. They show the code now handles this corpus, not
how it will do on new requests or what the model will do. The first out-of-sample number comes from
the weekly live job. The one out-of-sample measure in the tree is the held-out paraphrase set
(`TestExtractCapabilities_HeldOut`): 25 wordings not derived from the corpus, which the rules
recognised 9/25 before the held-out extension and 25/25 after. Seven of the 25 were reported
misses the rules were then extended for, and nine of the other eighteen were found missing and
fixed in the same pass, so that 25/25 is no longer a clean out-of-sample figure either. A negative
set of 16 near-miss wordings (for example "hash partitioning", "drop duplicate records", "change
the topic name") confirms the extension adds no false demands.

In `kafka-connect-unwrap-to-postgres`, `postgres-to-s3-mask-pii` and `kafka-to-s3-split-batches`,
the model left the processor out on the first attempt and added it after the judge's feedback.

### Changes since those numbers (v0.23), none of them measured yet

The numbers above are the last measured ones. Four changes have landed since, and **no live run has
measured any of them**: a live run needs a provider key in CI, and the committed transcripts were
captured under the old prompt.

- **The prompt lists the built-in processors** (registered names, required parameters, at most
  three optional ones each, the rules for attaching one, and a worked example). Before this the
  prompt told the model never to use a processor that was not listed and listed none. That is the
  likeliest cause of the 8/39 above. It is a hypothesis: if processors in the prompt do not move
  8/39, the remaining work is in the retry feedback and in capability extraction.
- **A missing processor is fed back by name** ("the request asks to split batched records; add a
  processor: `builtin:split`") instead of by the judge's internal tag.
- **A request to remove, mask or protect data is verified structurally, and fails closed.** Every
  field the request names (a sensitive word such as ssn, email, salary or "customer name", an
  identifier such as `user_mail`, or a "customer name field" phrase, in English, Spanish, German or
  French) must be removed by a `field.exclude`, or masked by a `field.set` with a constant value,
  with no condition, on EVERY source-to-destination record path: `.Payload.After.<field>` and, where
  the source may emit a before image, `.Payload.Before.<field>` too. A processor on one destination
  or one of two sources covers only its own paths, and a later rename onto the field, a `field.set`,
  a `field.convert` or a decode voids the protection. A rename or copy of the field, or a script,
  webhook, AI or standalone processor that runs before the removal, leaves the data exposed. Otherwise
  the result is `generate.sensitive_intent_unverified` and nothing is written, unless the user passed
  `--allow-sensitive-passthrough`, which accepts that the fields flow through unmodified. A request
  whose protective words name no field ("drop duplicates", "de-identify customer rows") cannot be
  verified and is refused before any provider call with `generate.sensitive_intent_unsupported`. A
  generic category (private, personal, sensitive, confidential, GDPR, HIPAA, PII) names no field and
  always fails unless the flag is passed. `--json` reports `intent.verified: false` whenever the flag
  was what let a request through. A false positive is intended: "copy users including emails" needs a
  processor or the flag.
- **The capability table knows `flatten`, `field.hoist`, a field copy (`field.set` with `from`) and
  the standalone `ai.embed`.** `debezium.encode` is registered as a built-in processor (#3557), so
  the grounded prompt lists it and a model can emit it, and the validate gate resolves it. It is
  still not a capability tag: no request in the eval corpus asks for Debezium-compatible output, so
  a rule for it could not be measured for recall, and a rule that fires on "read from debezium" or
  "unwrap the debezium envelope" would reject correct pipelines, which is the failure #2943 is about.
  Add the tag with a corpus request that asks for it.

Because the prompt changed, every committed transcript is stale. The `test` job logs a warning and
treats the replay golden as informational; the advisory `generate-eval (replay)` job, which runs
strict, fails with "prompt changed; re-capture" until `generate-capture.yml` is run and the golden
is regenerated in the same PR as the new transcripts. The live eval report now splits the pooled
result into requests that need a processor and requests that need none, so the number the issue is
about (#2937) is reported on its own.

**Preview label.** `conduit generate` stays labelled preview. Semantic match was below its 70% floor
in the last measured runs and nothing since has been measured. Reconsider the label against the
first live run after the transcripts are re-captured, not before.

### Scores before and after the scorer fix are not comparable

`hasCapability` compared a processor's plugin string verbatim, so `builtin:field.set`, the form the
grounding prompt tells the model to write, did not count as `field.set`. The scorer (`ScoreRun`)
shares that function, so the fix changes published scores: on the same transcripts, the scorer fix
alone moves the corpus from 18/28 to 22/28. Numbers measured before it (the v0.20.0 live and
capture runs above: 64-68% semantic match, and "the model leaves out a requested processor in 8 of
39 requests") partly measure that scorer artifact, not only the model, and must not be compared with
numbers measured after it. Republished live numbers follow from the weekly job.

## How a request is scored

Each corpus entry pairs a natural-language `prompt` with an `expect` block — the ground truth this
harness checks a candidate against, **not** re-derived from the prompt text by the scorer itself
(that NL-extraction heuristic is the future `generate` command's own semantic checker, design doc
§9 — a separate, harder problem this harness doesn't attempt):

```yaml
- id: postgres-cdc-to-kafka-filtered
  prompt: "stream new orders from postgres into a kafka topic, only orders over $100"
  expect:
    sourceCategory: postgres
    destinationCategory: kafka
    requiredCapabilities: [filter]
  notes: "the canonical direction + filter case named in the design doc's DX review (§1)"
```

Given a candidate pipeline YAML for this request, the scorer:

- Runs `validate.RunBytes` against it, entirely in memory, with the SAME `Options` `conduit
  generate` itself gates a candidate through (`ResolvePlugins` on, the builtin connector/processor
  sets — `candidateValidateOptions` in `generate.go`) — never a weaker check than the shipped
  command's. See `validate_score.go`'s doc comment and the design doc's "disk seam" discussion,
  Decision §3, which names this in-memory seam as the preferred resolution.
- Parses it with the same YAML parser `validate` uses, and checks: does the source connector's
  plugin resolve to the `postgres` builtin category? The destination to `kafka`? Is there a
  processor (anywhere in the pipeline) matching each tag in `requiredCapabilities` — here,
  `filter`, which maps to the builtin `filter` processor plugin (`capability.go`)?

A candidate that validates but uses the wrong connector, swaps source and destination, drops a
required capability, or references a non-builtin/fabricated plugin name scores **fail** on the
semantic-intent axis even though it may score **pass** on validate — exactly the gap the two
separate numbers exist to expose.

A request with no candidate provided at all (e.g. a provider call that errored out every retry)
counts as a **fail on both metrics** — never silently excluded from the denominator, which would
otherwise hide the worst failure (no output at all) behind an artificially better rate.

## The corpus

28 requests (>= 25 required), every one grounded in one of Conduit's six real built-in connectors
— `file`, `generator`, `kafka`, `log`, `postgres`, `s3` — respecting what each connector actually
supports: `generator` is source-only, `log` is destination-only; the other four support both
roles. Coverage spans every connector in both a source and a destination role where that role is
real, plus nine processor capabilities (filter, mask, rename, set, convert, json-encode,
unwrap-debezium, unwrap-kafkaconnect, split, base64-decode).

| id | prompt | source | destination | required capabilities |
| --- | --- | --- | --- | --- |
| postgres-cdc-to-kafka-filtered | stream new orders from postgres into a kafka topic, only orders over $100 | postgres | kafka | filter |
| postgres-to-s3-json-export | export all customer records from postgres to an s3 bucket as json | postgres | s3 | json-encode |
| kafka-to-postgres-sync | sync messages from the kafka topic 'events' into a postgres table | kafka | postgres | — |
| kafka-to-s3-archive | archive every message from kafka into an s3 bucket as json files | kafka | s3 | json-encode |
| file-to-kafka-ingest | read lines from a local file and publish each one to a kafka topic | file | kafka | — |
| s3-to-postgres-load | load objects from an s3 bucket into a postgres table | s3 | postgres | — |
| generator-to-log-smoketest | generate some fake test records and print them to the log, just to check the pipeline runs | generator | log | — |
| postgres-to-log-debug-tap | tap postgres change events and print them to the log for debugging, don't write them anywhere else | postgres | log | — |
| kafka-to-kafka-retopic | copy every record from the kafka topic 'raw-events' into a different kafka topic 'processed-events' | kafka | kafka | — |
| file-to-s3-upload | upload files from a local directory to an s3 bucket | file | s3 | — |
| s3-to-file-backup | download objects from an s3 bucket and save them as local files for backup | s3 | file | — |
| postgres-cdc-debezium-unwrap-to-kafka | capture postgres change data and publish it to kafka, unwrapping the debezium envelope so the topic only has the actual row data | postgres | kafka | unwrap-debezium |
| kafka-connect-unwrap-to-postgres | consume kafka connect formatted messages from a topic and upsert them into postgres, unwrapping the kafka connect envelope first | kafka | postgres | unwrap-kafkaconnect |
| postgres-to-s3-mask-pii | export postgres customer records to s3, but remove the ssn field before writing | postgres | s3 | mask |
| kafka-to-s3-rename-field | archive kafka messages to s3, renaming the 'ts' field to 'timestamp' before writing | kafka | s3 | rename |
| file-to-log-tail | tail a log file and print each new line to the console | file | log | — |
| generator-to-kafka-loadtest | generate synthetic load-test records and publish them to a kafka topic | generator | kafka | — |
| postgres-to-postgres-replicate | replicate a table from one postgres database to another postgres database | postgres | postgres | — |
| kafka-to-file-export | export all messages from a kafka topic to a local file | kafka | file | — |
| s3-to-kafka-load | load objects from an s3 bucket and publish each one to a kafka topic | s3 | kafka | — |
| postgres-to-kafka-filter-and-encode | stream postgres orders to kafka as json, only include orders that are still pending | postgres | kafka | filter, json-encode |
| file-to-file-base64-decode | read a file of base64-encoded records and write the decoded content to another file | file | file | base64-decode |
| kafka-to-s3-split-batches | archive kafka messages to s3, splitting any batched records into individual records first | kafka | s3 | split |
| postgres-to-kafka-convert-types | stream postgres orders to kafka, converting the amount field to a floating point number before publishing | postgres | kafka | convert |
| generator-to-s3-loadtest | generate synthetic test data and write it to an s3 bucket for load testing | generator | s3 | — |
| kafka-to-postgres-filter-before-upsert | consume kafka events and upsert them into postgres, but skip any event marked as a test event | kafka | postgres | filter |
| s3-to-log-audit | read new objects from an s3 bucket and print an audit line to the log for each one, don't store them anywhere | s3 | log | — |
| postgres-to-kafka-set-derived-field | stream postgres orders to kafka, adding a derived 'processed_at' field with the current timestamp before publishing | postgres | kafka | set |

## Growing the corpus

Per the design doc §10, the fixture set is the spec of "what `generate` is for" — growing it (more
connector combinations, deliberately ambiguous prompts that should refuse, adversarial prompts
embedding an injected instruction) is high-leverage work, the same way expanding the SDK acceptance
suite is. Add an entry to `testdata/eval_requests.yaml`, keep this table in sync, and make sure
`generate.LoadRequests`' invariants still hold: unique, non-empty `id`, non-empty `prompt`, and (for
the committed corpus specifically) both `sourceCategory` and `destinationCategory` set to one of
the six real built-in connectors.

## Related

- `docs/design-documents/20260722-conduit-generate.md` — the full design (provider model, the
  never-auto-apply boundary, the disk-seam decision this harness implements via the preferred
  `validate.RunBytes` in-memory seam rather than the temp-file fallback).
- ROADMAP.md, Agent-native section — the `conduit generate` items: the command (v0.20, preview) and
  the v0.23 processor-aware generation and intent-judge items.
