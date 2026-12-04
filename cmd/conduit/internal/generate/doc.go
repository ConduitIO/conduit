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

// Package generate is the engine behind `conduit generate`
// (docs/design-documents/20260722-conduit-generate.md): the grounded
// generation loop, the intent judge and the eval harness the command is
// measured against. The CLI shell is cmd/conduit/root/generate; the providers
// are in the provider subpackage. There is no MCP tool for generation yet;
// when one is added it must call Generate, so the CLI and MCP share one code
// path.
//
// # The generation loop
//
// Generate builds a system prompt (BuildSystemPrompt), asks the provider for a
// candidate, and gates it: validate.RunBytes with the options in
// candidateValidateOptions, then the intent judge (semanticVerdict). A
// candidate that fails either gate is fed back as bounded, structured
// feedback (RetryFeedback) inside the attempt budget. Generate never writes a
// file, never deploys, and never returns a candidate that skipped a gate.
//
//   - Grounding (grounding.go, grounding_processors.go): the prompt lists every
//     built-in connector and every built-in processor, from the compiled-in
//     specifications and never from a file read at run time. Processors are
//     listed under their registered names, which are the names validate
//     resolves. Any change to the prompt requires re-capturing the committed
//     transcripts (testdata/transcripts/README.md).
//   - The intent judge (intent.go, intent_capability.go, capability.go): reads
//     the request into connectors and processor capabilities with fixed
//     tables and a linear scan, with no model in the loop, and scores the
//     candidate against them. Extraction is conservative: a capability it
//     misses is not judged, so the judge alone cannot prove a requested
//     processor is present.
//   - The sensitive-intent floor (sensitive.go): a request to remove or mask
//     sensitive data is never matched by a pipeline with no processor that can
//     change a field. It fails closed with generate.sensitive_intent_unverified
//     (codes.go), whatever extraction learned.
//   - Retry feedback (feedback.go, feedback_capability.go): a missing
//     capability is fed back as the processor to add, by registered name.
//
// # The eval harness
//
// The corpus, scorer and replay and live eval jobs measure the loop; see
// docs/generate-benchmark.md for the numbers and what they do and do not show.
//
//   - The corpus: testdata/eval_requests.yaml, >= 25 canonical natural-
//     language pipeline requests, each grounded in one of Conduit's real
//     built-in connectors (file, generator, kafka, log, postgres, s3) and
//     carrying its expected semantic intent (source/destination category,
//     required processor capabilities) — see Request/Expect in fixture.go.
//     docs/generate-benchmark.md is the human-readable rendering of this
//     same file; the YAML is the source of truth.
//
//   - The scorer: given a Request->candidate-pipeline-YAML mapping (however
//     produced: a live provider call, a committed transcript, or a fixture
//     in this package's own tests), ScoreRun/ScoreMedian report TWO separate
//     numbers, never collapsed into one:
//
//     1. Validate-pass rate — does the candidate pass validate.RunBytes with
//     the SAME Options `conduit generate` itself gates a candidate through
//     (ResolvePlugins on, the builtin connector/processor sets —
//     candidateValidateOptions in generate.go), entirely in memory
//     (validateCandidate in validate_score.go). This is the in-memory seam
//     the design doc's Decision §3 names as preferred over a temp-file
//     shim; the package touches no disk anywhere.
//
//     2. Semantic-intent-match rate — does the candidate's actual source/
//     destination connector category and processor set match the
//     Request's Expect, even when it validates cleanly. A pipeline can be
//     schema-valid and still point at the wrong connector or drop a
//     requested filter; this is the DX-review failure mode the design doc
//     names as the reason a validate-pass rate alone isn't a sufficient
//     bar (semantic_score.go).
//
// # Invariants this package holds
//
//   - A Request.ID with no entry in the candidates map counts as a FAIL on
//     BOTH metrics (Result.Missing), never silently excluded from the
//     denominator — a shrunk denominator would hide the worst failure (no
//     candidate produced at all) behind a better-looking rate.
//   - Medians, never best-of, across repeated runs (ScoreMedian) — the same
//     discipline CLAUDE.md requires of benchi results, applied here because
//     an eval harness that could be gamed by cherry-picking its best run is
//     not a release gate, it's theater.
//   - The scorer never calls an LLM provider and never makes a network
//     call — it is pure, deterministic (given a fixed candidates map), and
//     proven correct with fixture-only tests (fixture_test.go): known-good
//     candidates score true on both axes, known-bad ones score false on the
//     specific axis they're wrong on, with no live model in the loop.
package generate
