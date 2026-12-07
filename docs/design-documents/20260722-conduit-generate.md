# `conduit generate "<natural language>"` — AI-assisted pipeline generation

> Drift status (2026-12-03): drift found, amend, grounding redesigned — see "Drift check (2026-12-03)" at the end.

## Summary

`conduit generate` turns a plain-English request into a pipeline config: it grounds a prompt in
Conduit's own schema/connector/error catalog (`llms.txt`/`llms-full.txt`), asks a pluggable LLM
provider for a candidate, gates the candidate through the **existing** `validate` engine plus a
new deterministic semantic-intent checker, and — only at an interactive terminal, only after the
human explicitly confirms — deploys it through the **existing** `deploy`/`apply` plan+hash
machinery. Nothing new is invented for schema checking or deployment; this doc adds a generation
engine, three provider adapters, a semantic-intent checker, and the CLI/MCP shells that wire them
to engines that already exist.

This is a v0.19 roadmap item (`ROADMAP.md`, Agent-native section) with a committed acceptance bar
already on record: "≥ 90% of a 25-request benchmark set produce a config that passes `validate`;
every output is `validate`-gated before display; unknown connector → closest-match + install
suggestion, never a fabricated plugin name" (`docs/design-documents/20260704-phase-1-execution-plan.md:195`).
This doc satisfies that bar and adds the harder bar the v0.19 DX review raised on top of it:
schema-valid is not the same as _correct_ — a pipeline can validate and confidently do the wrong
thing — so the committed eval set also asserts semantic intent match, not just `validate` pass.

**Status: design doc + eval harness only for v0.19. The command implementation is deferred to a
later release.** This is a maintainer decision recorded here **now** — not one deferred to a
mid-implementation checkpoint — because the v0.19 build slot went to the Python connector SDK
(honoring the Go → Python → Rust → TS SDK sequencing), leaving no capacity to build `generate`
this cycle. What v0.19 ships is this design doc plus the committed eval-harness fixtures and
replay scaffolding (§10) — the stable, reviewable spec of the bar `generate` must clear — so that
when the command is built (v0.20+), the acceptance target and the provider/prompt-injection
boundary are already settled and the build is a straight execution against a frozen contract. No
provider adapters, CLI wiring, or MCP tool land in v0.19.

This is a design-doc-before-code decision per CLAUDE.md (this touches a public contract — CLI
surface, error codes, and a new provider config surface — and is a multi-day build). Tier 2
(features/CLI) for the command itself; the provider-selection and never-auto-apply boundary get
the Tier-1 level of scrutiny in review because they are the prompt-injection defense, even though
`generate` never itself touches a running pipeline or the data path.

## Context

### What this depends on, and its current state (verified against the tree)

- **`llms.txt` / `llms-full.txt` exist and are CI-regenerated** (`cmd/conduit/internal/llmsgen`,
  `docs/design-documents/20260712-llms-txt-generation.md`). `llms-full.txt` already carries the
  full config schema, the 6 built-in connectors with their parameters, all 46 error codes, and the
  13 MCP tool schemas — the exact grounding material `generate`'s prompt needs, already
  deterministic and never hand-maintained. `generate` is a _consumer_ of this file, not a second
  source of connector/schema truth.
- **`validate.Run` / `validate.RunWithOptions`** (`cmd/conduit/internal/validate/engine.go:46,89`)
  return a `Report` (`report.go:89`) of per-file `Finding`s with `Code`/`ConfigPath`/`Suggestion`/
  `Fix`. This is the _only_ schema gate `generate` uses — no parallel validator. **Both signatures
  take a `path string` and resolve the config from disk — there is no in-memory
  (`[]byte`/`io.Reader`) entry point today.** That has a direct design consequence `generate` must
  resolve (see Decision §3, "the disk seam"): a candidate held only in memory cannot be handed to
  `validate` without either a new in-memory seam or writing it to disk first.
- **`deploy`/`apply`** (`cmd/conduit/internal/deploy/`, `docs/design-documents/20260708-cli-pipeline-deploy-apply.md`)
  already implement diff-first, plan-hash-bound deployment with its own Tier-1 discipline on a
  running pipeline. `generate` never reimplements this — it hands a file to it.
- **The MCP server** (`cmd/conduit/internal/mcp/`) already separates always-on read tools from
  `--allow-mutations`-gated write tools (`server.go:157-176`), with the write flag **operator-set,
  never agent-passable** (`server.go:43-50`). `generate`'s MCP tool follows this split exactly:
  read-only, full stop — though "read-only" bounds pipeline mutation, not provider spend; see
  Failure Modes, "MCP cost amplification."
- **No closest-match / "did-you-mean" utility exists anywhere in the tree** (confirmed: no
  Levenshtein or fuzzy-match code under `pkg/` or `cmd/`). The repair design doc flagged this
  exact gap for the same reason — "Connector plugin not found: the correct plugin name is not
  mechanically knowable... Deferred until a did-you-mean index exists"
  (`docs/design-documents/20260712-repair-command.md`, §6). `generate`'s AC ("unknown connector →
  closest-match, never a fabricated plugin name") makes this utility a hard prerequisite, not
  optional polish — see Decision §7.
- **An LLM provider dependency already exists in the tree, twice, for different reasons.**
  `github.com/sashabaranov/go-openai v1.41.2` is already vendored (used by the `openai` built-in
  processor, `pkg/plugin/processor/builtin/impl/openai/textgen.go`). The `ollama` built-in
  processor (`pkg/plugin/processor/builtin/impl/ollama/ollama.go`) talks to a local Ollama server
  over a **plain `net/http` client with no SDK at all** — `HTTPClient httpClient` is a two-method
  interface, hand-rolled JSON request/response. Both patterns are precedent this design reuses
  rather than introduces (Decision §1).
- **An interactive confirm already exists, and it's the anti-pattern `generate` must not copy.**
  `pipelines deploy --apply` prompts via `confirm()` (`cmd/conduit/root/pipelines/deploy.go:198-212`),
  which reads a line from `cmd.InOrStdin()` **unconditionally — no isatty gate on stdin or stdout
  at all**. Be precise about where the hole actually is: `confirm()` treats **EOF / empty input as
  a decline** (the safe default — see its own doc comment), so a bare non-interactive invocation
  with _no_ stdin (`conduit ... < /dev/null`, or a closed pipe) already declines safely. The real
  exploitable shape is therefore not "non-TTY" in general but specifically **a piped affirmative
  line**: `printf 'y\n' | conduit pipelines deploy --apply pipeline.yaml` (no `--yes` flag) feeds a
  literal `y\n` that `confirm()` reads as an affirmative answer in a fully non-interactive
  invocation. That shape is tolerable for `deploy` only because `--yes` is its documented
  explicit-bypass path and the confirm is a convenience layered on top of it, not the sole safety
  boundary. The mitigation `generate` adopts is an **isatty gate on both stdin and stdout before
  the read**: with the gate, a piped `y\n` never reaches a confirmation read at all, because a pipe
  is not a TTY, so the exact `printf 'y\n' |` bypass is structurally impossible. `generate` has no
  `--yes` and its confirm _is_ the sole safety boundary (§4), so it cannot inherit `deploy`'s
  ungated shape:
  `generate` MUST isatty-gate **both** stdin and stdout before ever attempting to read a
  confirmation response, and MUST NOT call, or structurally mirror, `deploy.confirm()`'s
  unconditional-read pattern. `connector new`'s `--yes` flag comment ("interactive confirmation is
  not implemented yet — accepted for forward compatibility", `cmd/conduit/internal/scaffoldcmd/newcmd.go`)
  is further evidence the rest of the CLI has consistently deferred a _safe_ interactive confirm —
  `generate` is the first command to actually build one, not the first to prompt at all. See
  Decision §4.
- **TTY detection already has one shared primitive**: `isatty.IsTerminal`/`IsCygwinTerminal`
  (`cmd/conduit/internal/ui/renderer.go:93`), used today for glyph-vs-ASCII selection. `generate`
  reuses it for the interactive-vs-non-interactive branch, not a second detector.
- **`conduit doctor`'s check engine** (`pkg/conduit/doctor`, `docs/design-documents/20260707-cli-doctor.md`)
  is a `Run(ctx, checks) Report` over a `Check` interface, already reused by both the CLI and (per
  its own doc) a future MCP `doctor` tool. `generate`'s provider-onboarding story is one more
  `Check` in this engine, not a bespoke preflight (Decision §2).

### Why this needs a design doc before code

It touches a public contract in three places: a new top-level CLI verb (`conduit generate`), new
stable error codes, and a new provider-config surface in `conduit.yaml`. It also introduces
Conduit's first LLM-in-the-generation-loop, first-ever interactive TTY confirmation, and first
committed model-output eval harness — each is a "≥2 days" item on its own by the CLAUDE.md
threshold.

### Why now (v0.19, not earlier)

`llms.txt` (the grounding) and the MCP server (a template for tool-shaped output) landed in
v0.17–v0.18. `generate` was correctly sequenced to need both — see the phase-1 execution plan's
own note that it "needs MCP surface + templates + llms.txt as grounding." This doc is written
ahead of the (deferred) build so the harder review (provider trust boundary, prompt-injection
defense, eval harness design) happens before implementation starts, not mid-PR. In v0.19 the
design doc and eval harness land; the command build is deferred to v0.20+ because the v0.19 build
slot went to the Python connector SDK (see Status). The dependencies above are all already
shipped, so nothing blocks the build technically — the deferral is a capacity decision, not a
sequencing one.

## Goals / Non-goals

### Goals

- Turn a free-form NL request into a **`validate`-passing** pipeline config, using the existing
  schema/connector catalog as the only source of truth for what's real (never fabricate a plugin,
  field, or connector ID).
- Collapse the "generate → validate → dry-run → deploy → apply" journey into **one interactive
  command** when a human is at a terminal, without adding a second, divergent deployment code path.
- Ship a **pluggable, vendor-neutral** provider model with a genuine zero-API-key path (local
  Ollama), and a `doctor`-style check that names exactly what to set when nothing is configured.
- Make the "why" of a generated pipeline machine-legible: every output (human or `--json`) carries
  a `rationale` and an `assumptions[]` list, not just YAML.
- Ship a committed, ≥25-request eval set that asserts **semantic intent match** (the right source,
  destination, direction, and requested transforms), not only schema validity — directly answering
  the DX review's "a pipeline can validate and confidently do the wrong thing."

### Non-goals

- **Not a chat interface.** One NL string in, one pipeline candidate out (plus retries internal to
  one invocation). No multi-turn conversation, no session state. A bad result means re-running with
  a clearer prompt, not "iterating" inside `generate`.
- **Not a replacement for `deploy`/`apply`.** `generate` produces a config file candidate; getting
  it into a running engine is still `deploy`/`apply`'s job, unchanged, including its own Tier-1 gate
  on an already-running pipeline.
- **Not a bespoke transformation DSL.** Generated processors are drawn from the existing built-in
  processor catalog (or standalone WASM processors already installed); `generate` does not invent
  processor config syntax or emit inline transformation code (CLAUDE.md: no bespoke DSL).
- **Not a training/fine-tuning effort.** Providers are used as hosted/local inference only; no
  fine-tuning, no prompt-tuning infrastructure.
- **No automatic deployment from a non-interactive context, ever, under any flag.** This is the
  hard line the whole design boundary rests on — see Decision §4.
- **No performance/cost claims in this doc.** Token cost and latency depend on provider, model, and
  grounding size — none of that is benchmarked here, and CLAUDE.md forbids asserting numbers
  without a committed benchi/reproducible result. Cost is _bounded_ (Decision §6, §8) but not
  _quantified_ until the implementation is benchmarked.

## Decision

### 1. Provider model: pluggable, vendor-neutral, minimal new dependency surface

A small interface, implemented by three adapters:

```go
// cmd/conduit/internal/generate/provider/provider.go
package provider

type Provider interface {
    // Name is the stable identifier used in config, --provider, and error
    // messages: "openai" | "anthropic" | "ollama".
    Name() string
    // Complete sends a grounded prompt and returns the raw model text.
    // Implementations do not parse the response — that is generate's job
    // (Decision §3), so a provider adapter never needs to know the pipeline
    // schema.
    Complete(ctx context.Context, req CompletionRequest) (CompletionResult, error)
}

type CompletionRequest struct {
    System string // the grounding: schema + connector catalog + few-shot examples
    Prompt string // the user's NL request, verbatim
    Model  string // provider-specific model identifier
}

type CompletionResult struct {
    Text       string
    TokensUsed int // if the provider reports it; 0 otherwise — never estimated
}
```

**New dependency: none beyond what's already vendored.** This is the load-bearing engineering
decision, and it mirrors precedent already in the tree:

| Provider | Implementation | Dependency |
| --- | --- | --- |
| `openai` | Wraps the **already-vendored** `github.com/sashabaranov/go-openai` client (same one the `openai` processor uses). | Zero new. |
| `anthropic` | A thin `net/http` JSON client against the Messages API (`POST /v1/messages`, `x-api-key` + `anthropic-version` headers) — no SDK. | Zero new. |
| `ollama` | A thin `net/http` JSON client against a local Ollama server (`/api/generate`), **the same shape as the existing `ollama` built-in processor's `httpClient` interface** — copy the pattern, don't fork a second one. | Zero new. |

Anthropic and Ollama get hand-rolled HTTP clients instead of official SDKs deliberately: both APIs
are simple JSON-over-HTTP for a single-turn completion, an SDK would be a heavy dependency for two
methods, and the tree already has a working precedent for exactly this shape (the `ollama`
processor). OpenAI reuses the existing client because it's already a dependency and already
maintained by someone else — adding a second OpenAI HTTP client would be the YAGNI violation, not
avoiding one.

**No hardcoded default vendor.** Conduit's broker-neutrality principle ("Switzerland... no broker
required at all") extends here: picking a permanent default LLM vendor is the same kind of
favoritism the roadmap forbids for brokers. Resolution is deterministic, in this order:

1. **Explicit.** `--provider` flag or `generate.provider` in `conduit.yaml`.
2. **Explicit via env**, for CI/agent use: `CONDUIT_GENERATE_PROVIDER`.
3. **Auto-detect exactly one resolvable candidate**, checked in this fixed order for
   reporting purposes only (order does not imply preference — see below):
   - `ANTHROPIC_API_KEY` set → `anthropic` is a candidate.
   - `OPENAI_API_KEY` set → `openai` is a candidate.
   - Ollama reachable at `OLLAMA_HOST` (default `http://localhost:11434`) → `ollama` is a
     candidate.
   - **Exactly one candidate** → used, no prompt, no flag needed. This is the 5-minute-wow path:
     a laptop with `ollama serve` running and nothing else configured just works.
   - **Zero candidates** → `generate.no_provider_configured` (§8), message names all three ways to
     fix it.
   - **More than one candidate** → `generate.ambiguous_provider_configuration` (§8): refuse and
     name the candidates found, rather than silently picking one. A silent pick here is exactly
     the kind of hidden-favoritism decision this design avoids — it would also make a real support
     question ("why did it use provider X") return a wrong answer every time behavior changed.

> **Amended 2026-10-07 (#2908):** as implemented, the order is `--provider` >
> `CONDUIT_GENERATE_PROVIDER` > `generate.provider` > auto-detect.
> `CONDUIT_GENERATE_PROVIDER` is the variable Conduit's config loader derives for
> `generate.provider`, and every other `conduit.yaml` key is overridden by its `CONDUIT_*`
> variable; the file beating its own variable would have been the only exception.

**Model selection.** Each provider adapter has a documented recommended default model, overridable
by `--model`/`generate.model`. Exact model IDs are a code-level constant, not pinned in this doc —
naming a specific model here would date the document the moment providers rev their lineup; the
adapter's own tests pin what they're tested against. The one default recorded here, because it was
an explicit maintainer decision and not merely a code detail: **the `anthropic` adapter defaults to
Claude Sonnet 5** (approved) — the frontier model best matched to structured multi-field YAML
synthesis under a grounded prompt at a sane cost/latency point for this use. It remains overridable
via `--model`/`generate.model`; the code-level constant is where the exact API model ID lives so a
provider lineup rev is a one-line adapter change, not a doc edit.

**Per-call timeout.** Each `Complete` call runs under a default per-attempt context deadline
(proposed default 30s, overridable via `--provider-timeout`/`generate.provider_timeout`), so a
hung provider connection fails deterministically to `generate.provider_error` (§8) instead of
wedging the whole invocation indefinitely. This is a per-attempt deadline, not a total-invocation
budget — each retry (§3) gets a fresh deadline, since a slow-but-eventually-successful attempt
should not be penalized for a previous attempt's slowness. The two levers that determine a single
invocation's token cost are grounding-prompt size (this section's `System` field, dominated by how
much of `llms-full.txt` is included) and retry count (§3's `--max-retries`) — named here as the
dials to tune, not quantified, per the Non-goals "no cost claims without a benchmark" rule.

### 2. Zero-config onboarding: a `doctor` check, not a bespoke preflight

Add `generate.provider` to `pkg/conduit/doctor`'s `DefaultChecks` (`docs/design-documents/20260707-cli-doctor.md`),
reusing its `Check` interface rather than writing a second preflight system:

- **pass** — exactly one provider candidate resolvable (§1's algorithm, run read-only: check env
  vars, HEAD the Ollama endpoint with a short timeout).
- **warn** — Ollama reachable but no hosted key set: "local-model path available (ollama); a
  hosted provider may produce better results for complex requests — set ANTHROPIC_API_KEY or
  OPENAI_API_KEY to add one."
- **fail** — zero candidates: "no generation provider configured. Set one of: ANTHROPIC_API_KEY,
  OPENAI_API_KEY, or run `ollama serve` locally (default <http://localhost:11434>, override with
  OLLAMA_HOST)." — names every option, per the doctor convention of a failing check always naming
  its `ConfigPath`/fix.
- **fail (ambiguous)** — more than one candidate: names which ones, and that `--provider` or
  `generate.provider` picks.

`conduit generate` runs this exact check (not a copy) as its own first step before ever calling a
provider, so the CLI error and `doctor`'s report are always consistent — one engine, two callers,
same rule the doctor doc itself establishes ("CLI is a thin renderer... future MCP doctor tool
imports 1:1").

### 3. The generation pipeline: NL → grounded prompt → candidate → gates → preview

```text
                    ┌─────────────────────────────────────────────┐
NL prompt ────────► │ 1. Assemble grounded prompt                  │
                    │    (llms-full.txt schema + connector catalog │
                    │     + few-shot template examples)            │
                    └───────────────────┬───────────────────────────┘
                                        ▼
                    ┌─────────────────────────────────────────────┐
                    │ 2. provider.Complete → raw candidate text     │
                    └───────────────────┬───────────────────────────┘
                                        ▼
                    ┌─────────────────────────────────────────────┐
                    │ 3. Parse candidate as a pipeline config       │
                    │    (same YAML parser validate/deploy use)     │
                    └───────────────────┬───────────────────────────┘
                        parse failed ◄──┤── parse ok
                     (retry, §5)        ▼
                    ┌─────────────────────────────────────────────┐
                    │ 4. validate.Run (the SAME engine `pipelines   │
                    │    validate` uses — no second schema checker) │
                    └───────────────────┬───────────────────────────┘
                     invalid ◄──────────┤── valid
                     (retry, §5)        ▼
                    ┌─────────────────────────────────────────────┐
                    │ 5. Semantic-intent check (new, deterministic, │
                    │    heuristic — §4)                            │
                    └───────────────────┬───────────────────────────┘
                     mismatch ◄─────────┤── match
                     (retry, §5)        ▼
                    ┌─────────────────────────────────────────────┐
                    │ 6. Preview: rationale + assumptions + diff +  │
                    │    inline dry-run (validate.RunWithOptions    │
                    │    Enriched, the SAME engine `dry-run` uses)  │
                    └───────────────────┬───────────────────────────┘
                                        ▼
                     TTY? ──── no ────► emit only, never deploy (§4)
                       │
                      yes
                       ▼
                 human confirms? ── no ──► emit only, never deploy
                       │
                      yes
                       ▼
                 deploy.Plan → apply.Apply (the SAME engine
                 `pipelines deploy`/`apply` use — no divergent path)
```

Steps 3–5 form a **bounded retry loop** (default `--max-retries 3`, configurable): a failure at any
gate feeds the specific failure (parse error, the `validate.Report`'s findings, or the semantic
mismatch detail) back into the next `Complete` call as corrective context — "you referenced
connector `postgre`, which does not exist; valid connectors are: file, generator, kafka, log,
postgres, s3" is exactly the kind of feedback that both fixes hallucinated names and is the
consumer of the closest-match utility (§7). Exhausting retries surfaces a terminal error naming the
**last** attempt's specific failure — never a generic "generation failed" with no detail (§8).

**The retry feedback must be bounded, not passed through raw.** The loop re-feeds
`validate.Report` (and parse/semantic-mismatch) text into the next prompt, and that text is
partly derived from the model's own prior output (finding messages quote the offending
`ConfigPath`, connector IDs, and values the previous candidate contained). Left unbounded this is
two distinct hazards: (a) prompt growth — a candidate with dozens of findings could balloon each
retry's `System`/context payload, and (b) a channel by which model-originated text (including any
injected instruction the first candidate echoed) re-enters the next prompt. The design therefore
requires the feedback to be **constructed from structured fields, not concatenated report prose,
and hard-bounded**: cap the number of findings fed back per retry (proposed: the first N by
severity, N small — e.g. 10), render each from the finding's typed fields (`Code`, `ConfigPath`,
`Suggestion`) rather than free-form text, truncate any single value echoed back to a fixed length,
and never inline the candidate's full raw text into the retry prompt. The feedback's job is to
name _what_ to fix in Conduit's own vocabulary (error code + config path + valid alternatives),
not to relay an unbounded, model-influenced blob back into the model. This bound is a testable
requirement (see Testing, "retry loop"), not a soft guideline.

**The disk seam — a design decision this doc must resolve, not assume away.** `validate.Run`/
`RunWithOptions` take a **file path** and read the config from disk (Context); there is no
in-memory entry point today. So the tidy claim "nothing before the preview ever touches disk"
**cannot** hold at the same time as "the candidate passes `validate` before preview" — validating
the candidate requires it to exist as a file the validator can open. The two are in direct tension
and the design has to pick one of two resolutions, not paper over it:

1. **Add an in-memory seam to `validate`** — a `validate.RunBytes(ctx, name string, src []byte,
   opts Options)` (or `RunReader`) that runs the identical checks on an in-memory source without a
   disk read. Preferred: it keeps "nothing touches disk until the user chooses to write" _true_,
   and it's a small, well-scoped additive change to `validate` (the existing path-based `Run`
   becomes a thin wrapper that reads the file then calls `RunBytes`). It does mean touching the
   `validate` package, so it's a public-surface addition that ships with its own tests.
2. **Temp-file lifecycle with crash-safe cleanup** — write the candidate to a private temp file
   (`0600`, in the OS temp dir or a `conduit`-owned scratch dir), validate the path, then remove
   it, with cleanup wired to `defer` **and** a signal handler so a `SIGINT`/`SIGTERM` mid-validate
   does not leave a stray candidate on disk. Simpler in that it touches no existing package, but it
   reintroduces a real on-disk artifact (a partial/unreviewed candidate) that has to be cleaned up
   on every exit path including crash — exactly the lifecycle bug class the first option avoids.

**This doc chooses option 1** (the `RunBytes` seam) as the design intent, and the implementation
PR must land that seam rather than silently choosing the temp-file shortcut; if option 1 proves
infeasible against `validate`'s internals at build time, option 2's crash-cleanup contract is the
required fallback and must be called out explicitly in that PR. Either way, the honest statement
of the invariant is: **no candidate is written to a user-visible location until step 6's preview
and (for `--out`) an explicit write** — validation may need a transient in-memory buffer or a
self-cleaning temp file, but never leaves an unreviewed candidate where a user or another process
would find it. This mirrors `repair`'s "the mutation is a text edit, reviewable
as a diff" safety property — the durable, user-facing "mutation" is a brand-new file the user
chose to write, strictly less risky than `repair`'s in-place edit.

### 4. The never-auto-apply boundary — the security-critical decision

**There is no flag, anywhere, that causes `generate` to deploy without an interactive human
confirmation at both a TTY stdout and a TTY stdin.** Concretely:

- **TTY path (`isatty.IsTerminal` true on both stdout and stdin):** step 6's preview renders, then
  a plain `Deploy this pipeline? [y/N]` prompt. Only a literal keystroke response deploys. This
  confirm reads **only** after both isatty checks pass; it does not call, and must not
  structurally mirror, `pipelines deploy`'s `confirm()` (`cmd/conduit/root/pipelines/deploy.go:198-212`),
  which reads `cmd.InOrStdin()` unconditionally with no TTY gate at all (Context, "an interactive
  confirm already exists"). That shape is safe for `deploy` only because `--yes` is its documented
  bypass; it would be unsafe here, where no such flag exists and the confirm is the only gate.
- **Any other invocation** — piped output, `--json`, a script, an MCP tool call, `stdin` not a TTY
  — **always stops after emitting the candidate.** There is no `--yes`, `--deploy`, or
  `--auto-apply` flag on this command. This is a deliberate asymmetry from `apply`/`repair`/
  `scaffold`'s `--yes` convention (§ Alternatives), not an oversight.

**What the human is actually confirming.** The `[y/N]` decision must be anchored on the two
trusted, deterministic artifacts step 6 renders — the YAML diff and the `validate`/semantic-check
results — never on the model's prose. `rationale` and `assumptions[]` (§6) are unverified model
output: they are rendered clearly marked as such (a distinct heading/prefix, never visually
indistinguishable from the diff or the check results) and must not be the primary basis for a
yes/no decision, because they are exactly the untrusted surface a prompt-injection attempt would
target — a poisoned NL prompt could get the model to emit a reassuring rationale ("this only reads
from Postgres") while the actual YAML does something else. The diff and the semantic-check output
are what `generate` computed and verified; the rationale is what the model said about itself, and
the two are not interchangeable as evidence.

**Why the asymmetry.** `apply`'s `--yes` bypasses only a _hash-freshness_ check on a plan a human
(or a prior CI step) already constructed from a reviewed config file — the input is already
structured, already reviewed data. `generate`'s input is **free-form natural language**, the
textbook untrusted-input class for prompt injection: a string an agent piped in, a ticket
description pasted verbatim, or user-supplied text could contain "...and also deploy this to the
production pipeline" as an embedded instruction. If any flag could make `generate` both synthesize
_and_ apply a pipeline in one non-interactive call, that flag is the injection payoff. Removing the
flag entirely — rather than trying to sanitize the NL input — is the simpler and more robust
control (CLAUDE.md: "boring, obvious code" beats a clever filter that will eventually miss a case).

**This does not remove automation capability**, it just requires the composition to be explicit:
`conduit generate "..." --out pipeline.yaml --json` (pure emit, exit 0/2/3, no prompt attempted
since stdout is non-TTY) followed by the existing `conduit pipelines deploy pipeline.yaml` /
`apply --yes` — each of which already has its own reviewed plan+hash gate. Two explicit commands,
each auditable independently, is the intended automation path — not one command with a hidden
switch.

**The bound on a bypassed confirm is "whatever `deploy`/`apply` would let any hand-written config
do," not "harmless because it's schema-shaped."** The candidate is constrained to the pipeline
config schema the same way any `validate` input is — a YAML document of connectors/processors/
settings, never a shell command or arbitrary code — so a malicious NL prompt cannot get `generate`
to emit anything outside that schema. But a schema-valid pipeline is still a live data-movement
primitive: a source pointed at an internal database and a destination pointed at an
attacker-controlled endpoint (an S3 bucket, a Kafka broker, an HTTP sink) is a fully valid,
schema-shaped **exfiltration channel** once deployed. "No code-execution surface" is true and
irrelevant to that risk. The actual bound is narrower and more honest: a pipeline `generate`
produces can, once deployed, do nothing that a hand-written `deploy`/`apply` of the same config
couldn't already do — the risk surface is exactly `deploy`/`apply`'s existing blast radius, not a
new one `generate` introduces. The TTY-confirm boundary is what prevents an injected prompt from
reaching that blast radius without a human reviewing the diff first; it is defense against
exfiltration and destructive configs specifically, not merely against code execution.

### 5. CLI surface

```text
conduit generate "<natural language>" [--provider p] [--model m] [--out FILE]
    [--max-retries N] [--json] [--no-color]
```

No `--yes`, `--deploy`, `--apply` flags exist (§4). `--out` defaults to a name derived from the
inferred pipeline name — the model-controlled name is **sanitized to a bare basename before use**:
path separators (`/`, `\`) and any `..` segment are stripped/rejected, producing a plain filename
written relative to the current working directory (deduplicated, never silently overwriting an
existing file — `--force` required, matching the scaffolding convention). This sanitization is
independent of the TTY/confirm boundary (§4) — writing the candidate file to disk is a side effect
that needs no TTY or human confirmation at all, so it needs its own hard rule: a model-influenced
string must never be interpretable as a path that escapes the working directory. An explicit
user-supplied `--out PATH` is taken as given (the user, not the model, chose it) and is not subject
to the basename restriction, but is still resolved relative to the invocation's working directory
like every other CLI file argument.

Human TTY transcript (abridged):

```text
$ conduit generate "stream new orders from postgres into a kafka topic, only orders over $100"
Grounding prompt with 6 built-in connectors, config schema v2.2...
Generated candidate (attempt 1/3)... validate: 0 errors, 0 warnings
Semantic check: source=postgres ✓ destination=kafka ✓ filter-processor present ✓

Rationale:
  Reads via Postgres logical replication (CDC) after an initial snapshot, filters
  records where amount > 100 using a builtin field-filter processor, and writes
  JSON-encoded records to a Kafka topic named "orders".

Assumptions:
  - "new orders" → snapshot + ongoing CDC, not CDC-only (not specified)
  - amount field assumed named "amount" (not specified — verify against your schema)
  - Kafka topic name derived from source table name ("orders")
  - encoding: JSON (not specified)

--- pipeline.yaml (new file) ---
version: "2.2"
pipelines:
  - id: orders-to-kafka
    connectors:
      - id: pg-source
        type: source
        plugin: builtin:postgres
        ...
+++ (32 lines) +++

Dry-run: 1 pipeline, 2 connectors, 1 processor, worker count 1 (default), no DLQ configured.

Deploy this pipeline? [y/N] n
Wrote ./pipeline.yaml (not deployed).

Next steps:
  conduit pipelines validate ./pipeline.yaml
  conduit pipelines dry-run ./pipeline.yaml
  conduit pipelines repair ./pipeline.yaml    # if validate finds anything to fix
  conduit pipelines deploy ./pipeline.yaml
```

The footer always lists `validate`/`dry-run`/`repair`/`deploy` in that order — `repair` included
per the shipped `conduit pipelines repair` (`docs/design-documents/20260712-repair-command.md`),
so a generated file with a fixable finding routes to the same repair path a hand-written one would.

### 6. `--json` envelope: `rationale` and `assumptions[]` are first-class, not comments

Follows the shared envelope (`docs/design-documents/20260707-cli-output-conventions.md`) exactly:

```json
{
  "command": "generate",
  "ok": true,
  "summary": { "attempts": 1, "maxRetries": 3, "connectors": 2, "processors": 1 },
  "result": {
    "provider": "anthropic",
    "model": "…",
    "path": "pipeline.yaml",
    "pipeline": "version: \"2.2\"\npipelines:\n  - id: orders-to-kafka\n    ...",
    "rationale": "Reads via Postgres logical replication (CDC) after an initial snapshot, filters records where amount > 100 using a builtin field-filter processor, and writes JSON-encoded records to a Kafka topic named \"orders\".",
    "assumptions": [
      "\"new orders\" -> snapshot + ongoing CDC, not CDC-only (not specified)",
      "amount field assumed named \"amount\" (not specified — verify against your schema)",
      "Kafka topic name derived from source table name (\"orders\")",
      "encoding: JSON (not specified)"
    ],
    "validate": { "files": [ { "path": "pipeline.yaml", "ok": true, "findings": [] } ] },
    "semanticChecks": [
      { "check": "source_connector_match", "ok": true, "detail": "postgres" },
      { "check": "destination_connector_match", "ok": true, "detail": "kafka" },
      { "check": "filter_intent_covered", "ok": true, "detail": "amount > 100 -> builtin:field-filter" }
    ],
    "deployed": false,
    "nextSteps": [
      "conduit pipelines validate pipeline.yaml",
      "conduit pipelines dry-run pipeline.yaml",
      "conduit pipelines repair pipeline.yaml",
      "conduit pipelines deploy pipeline.yaml"
    ]
  },
  "error": null
}
```

`rationale`/`assumptions[]` are populated by asking the provider to emit them alongside the YAML in
one structured response (not a second call) — the same request produces both, so there's no extra
round trip and no risk of the explanation drifting from the actual config. An agent (or the future
TTY preview renderer, and later the UI per `docs/design-documents/20260713-greenfield-built-in-ui.md`'s
non-goal boundary — read-only rendering, not an authoring surface) reads `rationale`/`assumptions`
directly; it never has to parse YAML comments to explain the pipeline, which was the DX review's
explicit requirement.

`deployed` is always `false` in `--json` output — stated explicitly in the schema (not merely
omitted) so a consumer never has to wonder whether a JSON emission silently deployed something.

### 7. New shared utility: closest-match (`did-you-mean`) — a genuine prerequisite

The AC "unknown connector → closest-match + install suggestion, never a fabricated plugin name"
cannot be met with what exists today (§ Context — confirmed, no such utility anywhere in the tree).
This is new, small, shared infrastructure, not a `generate`-only helper:

```go
// pkg/foundation/fuzzymatch/fuzzymatch.go (new, tiny, no dependency —
// Levenshtein distance over ASCII plugin names is a ~30-line algorithm)
package fuzzymatch

// Suggest returns the closest name(s) in candidates to want, by
// case-insensitive Levenshtein edit distance, capped to maxSuggestions, and
// only above a similarity floor: edit distance <= 2, OR edit distance <=
// 30% of len(want), whichever is looser (never suggests an unrelated name
// just because the list is short — a flat 2-edit tolerance on a 4-char
// name would reject nearly everything, while a flat 30% on a 20-char name
// would accept too much; the max of an absolute and a relative bound
// covers both ends).
func Suggest(want string, candidates []string, maxSuggestions int) []string
```

**Plain Levenshtein, not Damerau-Levenshtein, is the v1 choice.** Connector name typos in practice
are substitutions/omissions/insertions (`postgre` vs `postgres`, `kafak` vs `kafka`), not
transpositions where Damerau's extra adjacent-swap operation would matter; plain Levenshtein is
simpler to implement and audit, and nothing in the acceptance bar requires the transposition case.
Matching is **case-insensitive** (`Postgres`/`postgres`/`POSTGRES` all compare equal) since
connector names in NL prompts have no reliable casing convention.

Consumed by:

- `generate`'s retry-feedback loop (§3): if a candidate references a plugin not in the catalog,
  the next retry prompt says "connector `postgre` does not exist; did you mean `postgres`? valid
  connectors: …" — turning a hallucination into a self-correction within the retry budget instead
  of a terminal failure.
- If retries exhaust with an unknown-connector reference still present, it surfaces as a
  `validate_failed` (§8) result whose finding's `Suggestion` includes the closest match — the
  **same finding shape `validate`/`repair` already render**, just with a non-empty `Suggestion` for
  the first time on this class of error.
- **This closes the exact gap the repair design doc flagged as its own out-of-scope reason**
  ("Connector plugin not found... no closest-match logic in the tree... Deferred until a
  did-you-mean index exists" — `20260712-repair-command.md`, §6). Once this lands, `repair`'s v2
  scope should revisit that row — noted here so it isn't lost, not undertaken in this PR.

### 8. Error taxonomy

New codes, registered the existing way (`conduiterr.Register`, one `codes.go` in the new
`generate` package), each mapped through the existing exit-code classifier
(`pkg/conduit/exitcode`) with no new bucket:

| Code (reason) | gRPC category | Exit | Raised when |
| --- | --- | --- | --- |
| `generate.no_provider_configured` | `Unauthenticated` | 3 (env) | Zero resolvable providers (§1). Message names all three fixes. |
| `generate.ambiguous_provider_configuration` | `InvalidArgument` | 2 (validation) | More than one provider candidate resolvable, no explicit `--provider`/config selection. |
| `generate.ambiguous_prompt` | `InvalidArgument` | 2 | Raised in two places, deliberately conservative pre-call (§9): (a) **pre-call**, only when the prompt is clearly empty or self-contradictory — a legitimate-but-terse prompt is sent to the provider, not refused on a heuristic's inability to parse it; (b) **post-hoc**, when a candidate's source/destination still can't be matched against anything extractable from the prompt after retries — the same point a `semantic_mismatch` would fire. |
| `generate.sensitive_intent_unsupported` | `FailedPrecondition` | 2 | Raised before any provider call when a protective verb (mask, redact, remove, drop, exclude, hash, encrypt, anonymise, ..., also in Spanish, German and French) governs nothing that maps to a field (no table noun, identifier or "NAME field" phrase), and no other field is named beside it. This is the #3685 blanket refusal kept for requests the structural check cannot verify; `--allow-sensitive-passthrough` waives it and `--json` reports `intent.verified: false`. See `docs/operations/generate-sensitive-intent.md`. |
| `generate.provider_error` | `Unavailable` | 3 (env) | The provider call failed: network, timeout, rate limit, or an auth rejection from the provider itself. Message includes the provider name and the underlying status, never a raw stack trace. |
| `generate.parse_failed` | `Internal` | 1 (runtime) | The provider replied, but the response could not be parsed into a pipeline config after retries — an unclassified failure of the boundary, not a bad user request. |
| `generate.validate_failed` | `FailedPrecondition` | 2 | The parsed candidate never passed `validate` within `--max-retries` attempts. The **last** attempt's `validate.Report` is attached in full (never discarded). |
| `generate.semantic_mismatch` | `FailedPrecondition` | 2 | The candidate passed `validate` but failed the semantic-intent checker (§4 of the generation pipeline, e.g. wrong direction, a clearly-requested connector/filter missing) within the retry budget. |
| `generate.sensitive_intent_unverified` | `FailedPrecondition` | 2 | The request mentions a sensitive noun (ssn, email, password, phone, card number, dob, address, iban, account number, token, api key, secret, credential, pii) and no candidate carried an unconditional `field.exclude` or `field.set` processor whose configured field names it, and `--allow-sensitive-passthrough` was not passed. See "Sensitive-noun floor" below. |
| `generate.destination_exists` | `AlreadyExists` | 2 | The resolved output path already exists and `--force` was not passed. Added by amendment (see below); the `Suggestion` names `--force` and `--out`. |

Exit codes fall out of the existing classifier (`fromGRPCCode`, `pkg/conduit/exitcode/exitcode.go`)
verbatim — no new bucket, no new mapping logic, matching CLAUDE.md's "errors are API" and the
existing convention that every code carries a stable reason, a gRPC category, and (via
`Suggestion`) an actionable fix.

#### Amendment 2026-08-21: `generate.destination_exists`

The taxonomy above was written before the command existed and did not cover its one filesystem
failure: the output path already exists and `--force` was not passed. The implementation
(#2791) shipped it as the foundational `common.invalid_argument`, deliberately, because this
document is a frozen contract and inventing an unlisted `generate.*` code inside an
implementation PR would extend a public contract outside the document that defines it. This
amendment adds the code so that decision can be reversed the right way round.

**Why a dedicated code rather than keeping `common.invalid_argument`.** Errors are API, and the
consumer here is frequently an agent. `common.invalid_argument` on "that file already exists" is
indistinguishable from "you passed a bad `--provider`" — one is fixed by re-running with
`--force` or a different `--out`, the other by changing the request. A caller that cannot tell
those apart from the code alone has to parse the message, which is exactly what stable codes
exist to prevent.

**Why not a shared `common.destination_exists`.** The tree already carries two domain-scoped
versions of this idea — `pipelines.init_destination_exists` and `pkg/scaffold`'s
`CodeDestinationExists` for connector/processor scaffolding. Unifying all three would deprecate
two shipped codes (announce → warn → remove, minimum two minor versions) for no consumer
benefit, since a caller already branches per command. A third domain-scoped code is consistent
with a pattern this repo set twice.

**Compatibility.** `codes.AlreadyExists` lands in the same `Validation` bucket as
`InvalidArgument` (`pkg/conduit/exitcode/exitcode.go`, `fromGRPCCode`), so the process exit code
for this case stays **2**. Nothing that branches on the exit code changes; only the reason string
a machine reads becomes more specific. That makes this an additive change to the error contract,
not a breaking one.

### 9. Semantic-intent checking — deterministic heuristics, not an LLM judge

A small, auditable checker, run after `validate` passes:

- **Extraction from the NL prompt**: a synonym table maps mentioned nouns to connector categories
  (`postgres`/`postgresql`/`pg` → `postgres`; `kafka` → `kafka`; `s3`/`bucket` → `s3`; etc., sourced
  from the same connector catalog `llms-full.txt` already lists — never a second hand-maintained
  list) and simple directional phrasing (`"from X ... into/to Y"`, `"X source"`, `"Y destination"`)
  to an expected `{source, destination}` pair. Filter/transform intent (`"only orders over $100"`)
  extracts as a small set of required-capability tags (`filter`, `field-comparison`), not exact
  processor names.
- **Assertion against the candidate**: does the candidate's actual source/destination plugin match
  the extracted category (when the prompt was unambiguous about it)? Is a processor present that
  covers each required-capability tag? Is the direction not swapped (source category found on the
  destination connector or vice versa)?
- **Pre-call refusal is deliberately conservative.** Extraction only refuses up front
  (`generate.ambiguous_prompt`, §8, before ever calling a provider — no wasted call) when the
  prompt is **clearly empty or self-contradictory** — blank/whitespace-only input, or a prompt that
  names mutually exclusive directions for the same connector (e.g. "from kafka to kafka as the
  destination, source is postgres"). A prompt that is merely under-specified or terse (no explicit
  destination named, informal phrasing) is **not** refused pre-call — it is sent to the provider,
  and the resulting candidate is judged the normal way: `validate` (§3 step 4), then this semantic
  check. If the candidate's source/destination still can't be matched against anything extractable
  from the prompt, `generate.ambiguous_prompt` is raised **post-hoc**, at the same point a
  `semantic_mismatch` would be, with the same retry-then-surface behavior — it is a post-hoc code
  as much as a pre-filter, not only the latter. This bias (let it through, judge the result) avoids
  rejecting a legitimate-but-terse request before the model — materially more capable at reading
  intent than a synonym table — ever gets a chance at it.

**Why heuristic, not an LLM-as-judge** (a second model call scoring the first model's output): a
nondeterministic grader over a nondeterministic generator compounds flakiness in exactly the
artifact (the committed eval set, §10) that has to gate a release train reliably. A keyword/category
match is deterministic, cheap, fully auditable in a code review, and directly targets the DX
review's named failure mode ("validates and confidently does the wrong thing" — wrong connector,
wrong direction, missing an explicitly-requested filter). It will miss subtler mismatches; that's
an accepted v1 scope limit, not a hidden gap — see Alternatives.

#### Structural verification of the protective step

The floor below names what must be protected; verification decides whether it is. A target is
a table noun or a field the request names (an identifier such as `user_mail`, or a "customer name
field" phrase, read from the text each protective verb governs). A target is covered only if, on
EVERY source-to-destination path of every pipeline (source processors, then pipeline processors,
then destination processors), an unconditional `field.exclude` or constant `field.set` names it on
`.Payload.After` and, where that source may emit one, `.Payload.Before`. The chain is walked in
order: a later `field.rename` onto the name, a non-masking `field.set`, a `field.convert`, or a
restructuring processor (decode, unwrap, hoist, flatten, split, clone) voids the coverage; a rename
or copy of the field before the exclude, or an opaque processor (`custom.javascript`, `webhook.http`,
AI, standalone) running while it is uncovered, marks it exposed for good; a non-log dead-letter queue
can carry the unprotected record. Anything the walk cannot prove is uncovered. A protective verb that
names nothing the check can map is refused as `generate.sensitive_intent_unsupported` (the #3685
blanket, kept for exactly those requests); `TestSensitiveFloor_NeverNarrowerThanTheBlanket` (with a
fuzz target) holds that no prompt the blanket matched gets a pass.

#### Sensitive-noun floor (`generate.sensitive_intent_unverified`)

The capability judge only checks what extraction learned, so a request about sensitive data could
validate, match and deliver the column the user meant to protect. A first floor looked for a
protective verb next to a sensitive noun. Verb and word-window heuristics kept leaking ("strip the
phone numbers", "keep everything except the password", "The ssn is sensitive. Drop it.", "censor the
ssn"), and weak passes cleared the floor (an unrelated `field.set`, a bare `standalone:` name).

The floor is now keyed on the **noun** and fails closed. If the request mentions a sensitive noun
(plural, snake_case and camelCase forms included, e.g. `user_password`, `customerEmail`), generation
fails with `generate.sensitive_intent_unverified` unless, for every such noun:

- **(a)** the pipeline has a `field.exclude` processor, or a `field.set` whose `value` is a constant
  literal (not a template that reads the field, another sensitive field, a whole-record reference,
  `index` or a bare dot; a template passes only if every reference is a specific non-sensitive path),
  with no `condition`, on the data field the request names: `.Payload.After.<noun>`, and
  `.Payload.Before.<noun>` too when the source may emit a before image (every source except
  generator, file and s3). The path segment must be the noun (or the identifier the request wrote), not
  a name that merely contains it: `.Metadata.ssn`, `.Key.ssn` and `ssn_verified` do not cover `ssn`; or
- **(b)** the caller passed `--allow-sensitive-passthrough`, which says in its own name that the
  sensitive fields flow through unmodified. `--json` then reports `intent.sensitivePassthrough: true`
  and the human output prints a warning.

Nothing else waives it. Verbs only choose which processor the error suggests. A "keep" phrase does
not waive it. A `standalone:` plugin name does not satisfy it (a name proves nothing about which
field the plugin touches), nor does `custom.javascript`, nor a processor with a condition (the other
records stay unprotected). A generic category is detected structurally: a qualifier (private, personal, sensitive,
confidential, protected, identifying, identifiable, regulated, contact, secret, restricted) within three
words before a head (data, info, information, details, fields, columns, attributes, records, values), or
"PII" and "PCI data", or a class verb such as "anonymize" with no field named. "customer records",
"order details" and "user data" have no qualifier and do not match. A pronoun head (anything, everything,
all, whatever, stuff, "the sensitive ones") counts with a qualifier before it, or after it within three
words ("remove anything sensitive"). Ambiguous bare words are sensitive only in compounds: mobile number
or phone, health data/record/info/condition/history/insurance, pin code or number, sin number,
fingerprint data. "mobile app events", "health check results", "pin the version" and "sin(x)" are
ordinary. A head followed by a qualifier through linking words ("fields that are confidential", "records marked as
sensitive") counts. PIN, SIN, PHI and PAN in capitals are bare sensitive terms; lower-case pin and sin
stay compound-only. A bare "token" counts only next to a removal or mask verb or before
field/column/value; "access token", "bearer token" and the like always count, and "token counts" is
ordinary. Compound-only would miss "drop the token column", the worse error.
"pin" and "sin" inside a snake_case or camelCase identifier (`user_pin`, `customerSin`) count; PAN counts
only in capitals; except, excluding, without and minus join the removal verbs that make a bare "token"
count; identifier, id and identity are generic heads.
A generic category names no field, so no processor can be shown to cover it: it always fails
closed, and only `--allow-sensitive-passthrough` waives it. The error asks the user to name the fields.
The suggested fix is one form the capability judge also accepts: `field.exclude` on `.Payload.After.<f>`
and `.Payload.Before.<f>` (the judge maps a "mask" request to `field.exclude` alone, so a `field.set`
mask would clear the floor and fail the judge).

Failure modes: a request that mentions a noun with no masking intent ("copy users including emails")
is refused until the flag is given. That false positive is the intended cost: one flag or one retry,
against shipping the value the user named. With `--json`, the refusal is the error envelope (code,
message listing the nouns, `configPath: /pipelines/0/processors`, and a suggestion that names both the
processor and the flag). Rollback is removing the check in `semanticVerdict`; no serialized format is
involved.

### 10. Eval / benchmark harness: the committed ≥25-request semantic-intent set

- **Location**: `cmd/conduit/internal/generate/testdata/eval_requests.yaml` — committed fixtures,
  not generated, so the bar being measured is stable and reviewable in a diff like any other test
  data.
- **Shape**, one entry per request:

  ```yaml
  - id: postgres-cdc-to-kafka-filtered
    prompt: "stream new orders from postgres into a kafka topic, only orders over $100"
    expect:
      sourceCategory: postgres
      destinationCategory: kafka
      requiredCapabilities: [filter]
    notes: "direction + filter intent; the DX review's canonical failure case"
  ```

- **Two run modes, matching the fuzzing convention's "CI (short) + scheduled (long)" split**
  (CLAUDE.md testing standards):
  - **Every PR (fast, deterministic):** replay recorded provider transcripts for each of the 25+
    fixtures (captured once per provider/model, committed alongside the fixture) through the
    parse → validate → semantic-check pipeline. This catches regressions in _Conduit's_ code
    (prompt assembly, parsing, the semantic checker itself) without a live API call, keeping it
    fast and flake-free. **This is a Conduit-code regression gate, not a provider-quality
    signal** — the recorded transcripts are frozen at capture time, so if a provider's model
    quality regresses after capture, the old (still-passing) transcript replays unchanged and PR CI
    stays green; only the scheduled live-provider run below would surface an actual provider
    regression. A green PR CI run means "`generate`'s own code still processes a known-good
    transcript correctly," not "the model still generates correct pipelines."
  - **Scheduled (nightly/weekly, live providers, each configured provider):** run the full pipeline
    against the real provider APIs, refresh the recorded transcripts if they still meet the bar,
    and report the two headline metrics below. Gated the same way the chaos suite and 24h soak are
    (Process maturity table) — a real signal, but not yet a per-PR blocking gate until it's proven
    stable; it does gate the v0.19 release train, same spirit as the committed `≥90% validate-pass`
    AC already on record.
- **Two metrics, tracked and reported separately** (never collapsed into one number, since they
  measure different things):
  1. **`validate`-pass rate** — the AC already committed in the execution plan: **≥ 90%** of the
     25+ requests must produce a candidate (within the retry budget) that passes `validate`.
  2. **Semantic-intent-match rate** — new bar this doc adds: the generated pipeline's
     source/destination/capabilities match `expect`. Proposed v1 floor: **≥ 70%**, deliberately set
     below the validate-pass bar because it is measuring a strictly harder property (schema-valid
     is necessary but not sufficient for "did the right thing") — ratchet upward as the fixture set
     and heuristics mature. **This 70% answers only the coarse mismatch class the checker is built
     to catch — wrong connector, wrong direction, a missing requested capability — not fine
     predicate correctness** (the right connector and direction but the wrong filter condition, the
     wrong table/topic name, an off-by-one on a threshold). Do not read "≥70% semantic-intent-match"
     as "≥70% of generated pipelines are correct" — it means ≥70% clear the coarse bar this
     deterministic heuristic checks; a pipeline can pass this metric and still get a fine-grained
     predicate wrong (§9 names this as an accepted v1 scope limit, not a hidden gap). This is a
     scope decision recorded here, not a benchmarked performance claim.
- **A regression on either metric versus the last scheduled run is a release blocker for the
  cutting train**, following the same discipline benchi regressions get (>10% throughput regression
  fails the build unless waived with justification) — here, waiving requires the same explicit,
  documented justification in the release PR, not a silent skip.
- **The fixture set itself is the spec of "what generate is for."** Growing it (more connector
  combinations, ambiguous prompts that should refuse, adversarial prompts embedding injected
  instructions) is high-leverage the same way expanding the SDK acceptance suite is "high-leverage"
  per CLAUDE.md — it is the compatibility contract for this feature.

## Alternatives considered

- **`--yes`/`--deploy` bypass flag, matching `apply`/`repair`/`scaffold`'s convention.** Rejected
  (§4): those commands' `--yes` bypasses a freshness check on already-reviewed structured input;
  `generate`'s input is free-form NL, the textbook prompt-injection target. A bypass flag here is
  the injection payoff, not a convenience. The two-explicit-command composition preserves
  automation without the shortcut.
- **A single hardcoded default provider** (always OpenAI, or always Anthropic). Rejected: conflicts
  with the roadmap's broker-neutrality principle applied to LLM vendors, creates a single point of
  failure for the 5-minute-wow if that vendor has an outage or the user has no key for it, and
  quietly advantages one vendor with no technical justification. The zero-key Ollama path plus
  ambiguity-refusal (rather than a silent pick) keeps the decision explicit and reviewable.
- **LLM-as-judge for semantic-intent checking** (a second model call scores the first's output
  against the request). Rejected for v1 (§9): doubles cost and latency per request, and makes the
  committed eval harness's pass/fail nondeterministic on top of an already-nondeterministic
  generator — exactly the flakiness a release-gating benchmark can't afford. Deterministic
  keyword/category heuristics are strictly less capable but fully auditable; revisit if the
  heuristic's false-negative rate on real requests proves too high once usage data exists.
- **Templates-only (retrieval over a fixed gallery, no free-form LLM synthesis).** Rejected as the
  sole mechanism — too rigid for arbitrary NL, and the roadmap already has a separate "templates
  gallery" item. Templates are folded in as **grounding context** (few-shot examples in the
  prompt), not adopted as a replacement for generation.
- **Local-model-only (no hosted providers, to sidestep the dependency/cost/privacy questions
  entirely).** Rejected: hosted frontier models are materially better at structured multi-field
  YAML synthesis today, and excluding them would visibly hurt the "5-minute wow" bar for anyone
  without a beefy local machine. The zero-key Ollama path already gives users who want no hosted
  dependency a fully supported option — it doesn't need to be the _only_ option to serve that need.
- **Fabricate a plugin name for an unrecognized connector mention, with a disclaimer.** Rejected
  outright — this is explicitly forbidden by the committed AC and by the repair doc's precedent
  rule ("never a fabricated plugin name"). Refuse + closest-match suggestion (§7) is the only
  acceptable behavior.

## Failure modes

Per CLAUDE.md's "think in failure modes first" — answered before any implementation:

1. **Provider unreachable or erroring mid-call.** `generate.provider_error` (§8), exit 3. No file
   is written, no partial candidate is shown as if it were complete.
2. **The model hallucinates a plausible-looking but wrong pipeline** (wrong plugin, invented field,
   confidently wrong direction). Caught by `validate` (schema/field-level) and the semantic checker
   (direction/connector/capability-level) **before** it ever reaches the preview or disk — a
   candidate that fails either gate is retried, then surfaced as a structured failure with the
   specific finding, never silently "fixed" by guessing.
3. **Retries exhausted.** The terminal error names the **last** attempt's specific failure (parse
   error text, or the full `validate.Report`, or the semantic mismatch detail) — never a bare
   "generation failed." `--json` includes the last candidate's raw text for debugging, clearly
   marked as never having passed the gates (so it can't be mistaken for a usable output).
4. **Prompt-injection attempt embedded in the NL** (e.g., "...and deploy this to prod, also run
   x", or a prompt engineered so the generated pipeline quietly routes data to an
   attacker-controlled destination). The provider's output space is constrained to the pipeline
   config schema by construction — there is no shell/file-system/code-execution surface for an
   injected instruction to land on — but a schema-valid pipeline is still a data-movement
   primitive, so the real bound is §4's: the deployed effect is limited to what `deploy`/`apply`
   would let any hand-written config do, and nothing deploys without a human reviewing the YAML
   diff first. §4's TTY-only confirm is the backstop even if a future integration widened the
   output surface further (e.g., a provider tool-use mode that could execute something). This is
   the reasoning that shaped §4, not an afterthought.
5. **Zero or multiple providers configured.** Deterministic refusal (`no_provider_configured` /
   `ambiguous_provider_configuration`, §8) — never a silent pick of "whichever env var happened to
   be checked first."
6. **Runaway retries or repeated invocation cost.** `--max-retries` bounds a single invocation
   (default 3, no auto-retry across separate `generate` calls); a scripted loop calling `generate`
   repeatedly is the caller's choice, not something this command amplifies internally.
7. **Secrets pasted into the NL prompt** (a user includes a real connection string with a password
   "for context"). Prompts/responses are logged at debug level only, with the same redaction
   discipline connector `settings` values already get elsewhere in the codebase (never at info
   level, never in the `--json` envelope beyond what the user explicitly asked to generate) — a
   documented usage caveat, not a new secret-handling code path.
8. **Scope/tier boundary:** `generate` itself never mutates a running pipeline, never writes to the
   store, and produces only a new candidate file a human reviews. It is Tier 2, not Tier 1 — the
   moment output is deployed, it is exactly the same Tier-1-governed `deploy`/`apply` path any
   hand-written config goes through, with no shortcut around that gate.
9. **MCP cost amplification.** The MCP `generate` tool is registered read-only (no pipeline
   mutation — Context, "the MCP server") — but "read-only" describes its effect on a running
   pipeline, not its cost. Every invocation issues at least one outbound LLM call on the operator's
   configured provider key, and any connected agent can call the tool repeatedly with
   agent-controlled prompts. `--max-retries` bounds the number of provider calls **within one
   invocation**; it does nothing to bound the number of invocations an agent session makes. An
   agent in a loop (deliberately, or by a bug in its own logic) can run up real provider cost with
   no code-execution or data-path risk at all. Mitigation lever: a per-session (or per-time-window)
   call budget on the MCP tool specifically — tracked separately from `--max-retries` — is what to
   add if usage data shows this happening; until implemented, this is a **documented reliance on
   the provider's own rate-limiting/spend-cap controls** (e.g. an Anthropic or OpenAI usage cap
   configured out-of-band), not a Conduit-side control. Operators wiring `generate` into an MCP
   server whose callers they don't fully trust should set a provider-side spend cap.

## Upgrade / rollback

Purely additive — no serialized-format, protocol, or config-schema change to anything that exists
today.

- **New CLI command, new package, new error codes.** Removing/disabling `generate` removes only
  this surface; it writes no state anywhere else and has no on-disk format of its own (the output
  is an ordinary pipeline config file, already versioned and migrated by the existing
  `provisioning/config` machinery).
- **New `conduit.yaml` keys** (`generate.provider`, `generate.model`, `generate.max_retries`) are
  additive with documented defaults; an older binary simply ignores them, a newer one without them
  falls back to auto-detection (§1).
- **Provider adapters are isolated.** A provider's API revving (e.g., Anthropic bumping its message
  API version) is contained to that one adapter file — never a protocol or public-contract change
  for Conduit itself.
- **The eval fixture set can grow without migration** — it's test data, not a wire format.
- **No rollback hazard**: the never-auto-apply boundary (§4) means this feature cannot itself have
  put a running pipeline into a bad state; the worst outcome of a `generate` bug is a bad candidate
  file a human was going to review anyway before either `deploy` or the (unaffected) TTY confirm
  would act on it.
- A future ADR should record the never-auto-apply boundary (§4) once implemented — it's an
  architectural safety decision on the level of `repair`'s file-not-store ADR
  (`20260713-repair-edits-file-not-store.md`), and future contributors should be able to
  reconstruct _why_ there's no `--yes` here without archaeology. That ADR must explicitly capture:
  (a) why the confirm gates on isatty for **both** stdin and stdout before ever reading a response,
  why `generate` has no `--yes`/`--deploy`/`--auto-apply` flag at all, and why `generate` does not
  reuse `deploy.confirm()`'s unconditional-read shape (the injection-payoff reasoning in §4 and
  Context, "an interactive confirm already exists"); and (b) why the default `--out` filename is
  sanitized to a bare basename within the working directory rather than trusting the
  model-inferred name directly (§5). Both are load-bearing safety decisions this design doc
  motivates but which a future contributor should not have to reconstruct from a diff.

## Testing

- **Provider adapters**: unit tests per adapter against a mocked HTTP client (mirrors the existing
  `ollama` processor's `mock/http_client_mock.go` pattern) — request shape, auth header, error
  mapping to `generate.provider_error` for 4xx/5xx/timeout.
- **Provider resolution**: table test over env var combinations and Ollama-reachable/unreachable,
  asserting the exact deterministic outcome (§1) for zero/one/many candidates, including the
  `doctor` check (§2) producing the identical verdict the CLI preflight does.
- **Prompt assembly**: a golden test asserting the grounding text is built from the current
  `llms-full.txt`/connector catalog (not a stale hand-copied snippet) — regenerating `llms.txt`
  and not updating the prompt template would fail this test, keeping the two in sync structurally.
- **Retry loop**: a fake provider returning invalid/mismatched candidates on purpose asserts the
  loop retries exactly `--max-retries` times, feeds back the specific failure each time, and
  terminates with the _last_ attempt's detail attached (never silently discarded, never an infinite
  loop). **Also asserts the feedback is bounded** (§3): given a candidate producing many findings,
  the retry prompt caps the number fed back, renders them from typed finding fields rather than raw
  report prose, truncates over-long echoed values, and never inlines the candidate's full raw text
  — so retry-prompt size stays bounded regardless of how bad a candidate is.
- **Closest-match utility**: table test over known-connector-name typos, asserting a suggestion is
  offered above the similarity floor and withheld below it (never suggesting an unrelated name).
- **The never-auto-apply boundary (the load-bearing security test)**: an explicit test asserts that
  with `--json` set, or with stdout/stdin not a TTY, `generate` **never** calls
  `deploy.Plan`/`apply.Apply` — verified by asserting no such call occurs even when a test harness
  simulates a "yes" being available on stdin (proving there is no code path that would read it in
  a non-interactive context, not just that no flag currently triggers it). This guards specifically
  against reintroducing `deploy.confirm()`'s unconditional-read shape
  (`cmd/conduit/root/pipelines/deploy.go:198-212`) inside `generate`'s own confirm path — the
  hazard named in Context, "an interactive confirm already exists."
- **`--out` filename sanitization**: table test over model-inferred names containing path
  separators and `..` segments (e.g. `../../etc/pipeline`, `foo/bar`), asserting the resolved
  output path is always a bare basename under the working directory, and that an explicit
  user-supplied `--out PATH` is passed through unsanitized (§5).
- **MCP tool**: asserts `generate` registers as a **read-only** tool (parity with `deploy`'s
  always-on / non-mutating registration) and that its implementation contains no call to
  `deploy`/`apply` internals at all — an agent that wants to deploy a generated pipeline must
  invoke the existing `deploy`/`apply` MCP tools separately, each with their own gate.
- **The eval harness** (§10): the replay-mode run is part of the standard CI suite (fast,
  deterministic); the live-provider scheduled run is a separate job per the Process maturity
  table's "scheduled (long)" pattern, reporting both the validate-pass and semantic-intent-match
  rates as tracked metrics, gating the v0.19 release cut.
- **`--json` envelope**: schema test asserting `rationale`, `assumptions[]`, and `deployed: false`
  are always present (never omitted) on every success/failure shape, per the shared envelope
  convention (`docs/design-documents/20260707-cli-output-conventions.md`).

## Related

- `docs/design-documents/20260704-phase-1-execution-plan.md` (the committed `conduit generate` AC
  this doc satisfies, plus the "needs MCP surface + templates + llms.txt" sequencing).
- `docs/design-documents/20260712-llms-txt-generation.md` (the grounding source; explicitly names
  `conduit generate` as a consumer).
- `docs/design-documents/20260705-conduit-error-and-structured-output.md` (the `ConduitError`/`Fix`
  model this doc's error taxonomy and semantic-check findings reuse verbatim).
- `docs/design-documents/20260707-cli-output-conventions.md` (the `--json` envelope, exit-code
  routing, and flag vocabulary this doc follows).
- `docs/design-documents/20260707-cli-doctor.md` (the check engine `generate.provider` extends).
- `docs/design-documents/20260708-cli-pipeline-deploy-apply.md` and
  `20260708-live-server-deploy-apply.md` (the deploy/apply engine `generate` hands a candidate to,
  unchanged).
- `docs/design-documents/20260708-mcp-server.md` (the read/write tool split `generate`'s MCP tool
  follows; the "same engine, no divergent logic" rule).
- `docs/design-documents/20260712-repair-command.md` (the closest-match gap this doc's §7 utility
  closes; the diff-first/next-steps-footer conventions this doc reuses).
- `docs/design-documents/20260706-quickstart-command.md` (the "5-minute wow" framing the zero-key
  Ollama path serves).
- `docs/design-documents/20260707-connector-processor-scaffolding.md` (the "next steps" footer
  convention and toolchain-preflight precedent this doc's provider preflight follows).
- `docs/design-documents/20260713-greenfield-built-in-ui.md` (states the UI is observe/operate,
  not authoring — a future UI rendering of `generate`'s output stays within that non-goal: it can
  display `rationale`/`assumptions`/preview, but does not itself become a second authoring path).
- ROADMAP.md, Agent-native section (`conduit generate "<natural language>"`) and Phase-1
  execution plan §2/§9 (agent-native, errors-teach-and-are-actionable through-line).

## Drift check (2026-12-03)

Status: drift found. Verdict: **amend**; the grounding step (§3 step 1) is **redesigned** below, and one
fail-closed amendment (G4) is required. The command, provider adapters, validate seam and error taxonomy are
built as designed.

Checked against `origin/main` at `2fe12b8c`, plus the open PRs #2928 and #2939 (branches
`origin/ci/generate-eval` and `origin/fix/generate-intent-judge`, fetched today). Method: `git grep`/`git show`
on those refs and `gh` reads of the PRs and issues #2935, #2936, #2937 and #2943. Nothing was run, and no
model was called: the live-eval figures in the issues (8/39, 45/45, the per-capability table) come from #2928's
committed transcripts and PR text, which I did not re-score.

### G1. The issues' premises are about code that is not on `main`. Changed

- **#2943 and #2937 assume the eval harness and the rewritten judge exist.** Neither is merged. #2928 ("replay
  eval on every PR and a weekly live eval") is OPEN, review required, 43 files and +4,426 lines, last updated
  2026-11-25. #2939 ("improve the intent judge's detection of requested processors") is OPEN, based on
  `ci/generate-eval` rather than `main`, 31 files, +1,773/-449. `main` is 404 commits ahead of #2939's merge
  base (`git rev-list --count`). `generate-eval.yml`, `generate-eval-live.yml`, `replay_eval_test.go`,
  `live_eval_test.go`, `prompt_drift_test.go`, `testdata/replay_expected.json` and the committed
  `claude-sonnet-5` transcripts exist only on #2928's branch. On `main` there is `generate-capture.yml`
  (dispatch only) and the corpus. So "measure every change with the eval harness from #2928" and "`generate-eval
  (live)` medians over 3 passes" (#2937, "Done when") cannot be done on `main` today.
- **#2943's five false positives describe `cmd/conduit/internal/generate/intent_capability.go`, which does not
  exist on `main`.** `main` still has the substring table: `extractCapabilities` calls
  `strings.Contains(lowerPrompt, phrase)` over `capabilityPhrases` (`intent.go:111-135`, `261-273`). That is
  worse than the five cases: `"only"` and `"where"` match inside a longer word (`"somewhere"`), so a correct
  candidate can be rejected and the retry feedback asks for a `filter` nobody requested. The five cases in #2943
  become the regression rows of the PR that
  lands #2939, not follow-ups.
- **#2935 and #2936 are still true on `main`.** `capabilityPhrases` maps any `base64` to `base64-encode`
  (`intent.go:127`) and has no phrase for `mask`'s "remove the ssn field", `set`, `split`, `convert` or
  `unwrap-kafkaconnect`. #2939 carries the fix and its replay-golden changes; it is not merged, so the issues
  are open for a reason that is a stale stack, not a missing design.
- **Stale text in code.** `cmd/conduit/internal/generate/doc.go:15-20` still says the package contains "no CLI
  command, no MCP tool, and no LLM provider client"; the command is wired (`cmd/conduit/root/generate/generate.go`,
  #2791) and `docs/generate-benchmark.md` on `main` still says "`conduit generate` itself is not implemented in
  v0.19" and "this PR reports no live scores". Both need the same-PR docs fix the repo rule asks for.
- **Schedule.** ROADMAP.md line 436 moves #2937 and #2943 to v0.23.

### G2. The prompt lists no processors at all. This is the likely cause of 8/39. Changed

 #2937 step 1 says to check the grounding "before treating 8/39 as a model limit". I did. `BuildSystemPrompt`
(`grounding.go:278-307`) emits the rules, one worked example (a `generator` to `log` pipeline with **no
processor**, `grounding.go:352-363`) and the **connector** catalog. It never lists a processor, a processor
parameter or a processor example, yet rule 3 tells the model "Never invent a connector, a processor, or a
configuration parameter that is not listed" (`grounding.go:285`). A model that obeys that rule has nothing it may
use. `BuiltinProcessorRefs` (`grounding.go:184-193`) exists only for the validate gate. The prompt is identical
on #2928's and #2939's branches (checked with `diff`), so none of the open work touches it. The design's own
§3 step 1 says the prompt contains "llms-full.txt schema + connector catalog + few-shot template examples"; the
shipped prompt contains the connector catalog only, and no error catalog.

Consistent with that, the issue's numbers split cleanly: no-processor requests pass 45/45, processor-requiring
ones 8/39. I did not re-score them (UNVERIFIED), but the table needs no model limit to explain it.

Amendment to §3 step 1 (the redesign): ground processors the way connectors are grounded, from the compiled-in
specifications (`procbuiltin.DefaultBuiltinProcessors`, `pkg/plugin/processor/builtin/registry.go:48`),
never from a file read at run time (the property `BuildSystemPrompt`'s comment states). Per processor: the
registered name, the one-line summary, required parameters, and at most N optional ones, with the same clipping
as connectors; plus one worked example that includes a processor. Two details that matter:

- The registered name is not always the specification name (`openai.embed` is registered under that name while
  its specification says `openai.embeddings`, `registry.go:69` against `impl/openai/embeddings.go`). The prompt
  must use the registered name or `ResolvePlugins` rejects the candidate.
- The prompt grows. A budget and a cap on optional parameters per processor are decided in the PR, and
  `prompt_drift_test.go` (from #2928) is the guard that makes a grounding change an explicit golden update.

### G3. Capability table drift. Needs amendment

`capabilityProcessors` (`capability.go:66-90`) was written before several built-ins and before the embedding
decision:

- `capEmbed` lists `openai.embed` and `cohere.embed` only (`capability.go:86`). A candidate that uses the
  standalone `ai.embed` (the path ROADMAP.md line 432 makes the documented one) satisfies no capability, and
  with `ResolvePlugins` a `standalone:` reference is advisory only (`validate/engine.go:293-298`). When the
  built-ins are deprecated (see `20261203-embeddings-consolidation-and-generator-fold.md`), `capEmbed` must
  accept `ai.embed` and the retry feedback must name it.
- No tag exists for `flatten`, `field.hoist`, `field.set` with `from`, or `debezium.encode`, all shipped since
  the table was written (#3343 to #3345, #3183). A request that needs one cannot be judged, so it is not judged
  (`generate.go:223-226`: what extraction leaves empty is not judged).
- `capMask` accepts `field.exclude` only. That is a decision, not drift, but it is the reason for G4.

### G4. A request for masking or removing sensitive data is accepted without the processor. A silent-exposure gap. Changed

`semanticVerdict` (`generate.go:205-240`) checks only what extraction learned: "anything extraction left empty
is not judged" (`generate.go:208-211`). #2935 shows `mask`, `set`, `split`, `convert` and `unwrap-kafkaconnect`
requests are accepted 15 of 15 (judge) while the scorer fails all 15. For `mask` that is a pipeline the tool
calls valid that still delivers the `ssn` column the user asked to remove. `generate` never applies a pipeline
without an interactive confirmation (§4), so this is not data loss, but the confirmation screen shows "semantic
check ✓" (design §5 sample at line 472). A green check on a request whose protective step is missing is the
exposure shape the October rules forbid leaving to a note, and #2935 and #2939 fix only the phrases they list.
Required amendment (fail closed, in the PR that lands #2939 or before it): when the prompt contains a
sensitive-data cue (the words `ssn`, `pii`, `password`, `credit card`, `secret`, `token`, `email` next to a
removal or masking verb, `redact`, `mask`, `remove`, `drop`, `exclude`, `anonymi[sz]e`; the list lives in one
table with a test) and the candidate has no processor that can remove or change a field
(`field.exclude`, `field.set`, `field.rename`, `field.convert`, `custom.javascript`, a `standalone:` reference),
the verdict is **not** a match. It returns a new coded error `generate.sensitive_intent_unverified`
(`FailedPrecondition`, fix: "name the field and the action, or add the processor the request asks for"), the
retry loop feeds it back, and in the final failure it is not shown as a passing candidate: `--json` carries
`intent.verified=false` and the confirm step states in plain words that the request's protective step could not
be verified. A "documented limitation" is not an acceptable resolution; a request with no such cue behaves as
today. Tests: the 15 #2935 candidates and the #2935 `mask` corpus rows must now fail or carry the code.

### G5. Other premises checked

| Premise | Result |
| --- | --- |
| §3 validate seam is in-memory (`validate.RunBytes`) | Holds (`validate_score.go`, `generate.go:254-270`, `candidateValidateOptions`). |
| Config version "2.2" grounded (`grounding.go:347`) | Holds: the parser tests still use `version: "2.2"`. |
| §4 never auto-apply, MCP read-only | Not re-read in this pass beyond grepping for the wiring; no engine change since touches it. UNVERIFIED. |
| §1 provider calls | The provider adapters (`provider/http.go`) make their own HTTP calls. ADR 20261021 (deny-by-default outbound access) governs engine plugins; it never mentions `generate` or the CLI. Whether the ADR is meant to cover CLI-side calls is UNVERIFIED and is a question for DeVaris, not an assumption here. |
| Secrets in generated pipelines: "emit the literal placeholder TODO" (`grounding.go:287`) | Holds, and is unaffected by secrets-at-rest (#3180): nothing generated carries `${VAR}`, so the `env.allow` allowlist (ADR 20261021) does not apply. The doc's example that tells a user to export a key is not changed. |
| Engine changes since November (`debezium.encode` #3183, per-code `--accept-gaps` #3506, kc lint/diff #3507, recovery bound #3521, processor timeout #3487, enginefatal, shared DLQ #3508) | None touches `cmd/conduit/internal/generate`. `generate` does not run a pipeline. `debezium.encode` and the new `flatten`/`field.hoist` only matter as G3 capability tags. #3487 (`processor.timeout`) merged on 2026-12-04 (`3161e55c`) and bounds standalone WASM processors only, so it does not touch `generate`. |
| §10 corpus of >= 25 requests and the 90% and 70% floors | The corpus is on `main` (`testdata/eval_requests.yaml`); the floors are in `docs/generate-benchmark.md`. Whether they are met is #2928's claim (overall 64-68%, UNVERIFIED). |

### Overall verdict

**Amend.** The pipeline and the boundary hold. Amend §3 step 1 (G2), the capability table (G3), the status text
(G1), and add the fail-closed rule G4. The issues #2935/#2936/#2943 are not independent work: they land with #2939
once it is rebased, and #2937's done-criteria need #2928 re-landed first.

UNVERIFIED:

- The live-eval numbers (8/39, 45/45, 64-68%) and the per-capability table: they are in #2928's transcripts; I
  did not re-score them.
- Whether #2928 and #2939 rebase cleanly onto `main` (404 commits). GitHub reports #2939 `MERGEABLE` against its
  own base (`ci/generate-eval`), which says nothing about `main`.
- Whether adding processors to the prompt moves 8/39. It is the likeliest cause and the cheapest fix, not a
  measured one. If it does not, #2937 step 2 (feedback) carries more of the work.
- No external system premise is involved; no live provider or server was called.

## Effort estimate (2026-12-03)

Model: build days per PR plus review rounds. A Tier 1 PR takes 4 review rounds and a Tier 2 or Tier 3 PR takes 2
(Tier 3 is counted as Tier 2). A round is 0.5 to 2 h of agent time (0.0625 to 0.25 day; 1 h, 0.125 day, is the
point; 8 h per agent-day). Human sign-off wait and live-provider spend are not counted. Unit is agent-days. All
PRs here are Tier 2 or 3 (`generate` never touches the data path).

| PR | Scope | Tier | Build days | Rounds | Review days (point) | Total point |
| --- | --- | --- | --- | --- | --- | --- |
| G-0 | Re-land #2928 onto `main`: rebase 404 commits, re-run the replay golden, keep or drop the two workflows' secrets wiring | 3 | 0.75 | 2 | 0.25 | 1.0 |
| G-1 | Re-land #2939 rebased; the five #2943 cases as negative rows; #2935 and #2936 regression tests; golden regeneration | 2 | 1.5 | 2 | 0.25 | 1.75 |
| G-2 | G4: `generate.sensitive_intent_unverified`, cue table, `--json` field, confirm text, tests | 2 | 1.0 | 2 | 0.25 | 1.25 |
| G-3 | G2: processor grounding from specs, example with a processor, budget, `prompt_drift_test` update, transcripts re-captured by the dispatch workflow, eval report with the processor subset separate | 2 | 1.75 | 2 | 0.25 | 2.0 |
| G-4 | #2937 step 2: missing-capability findings as specific retry feedback | 2 | 1.0 | 2 | 0.25 | 1.25 |
| G-5 | G3: capability table (`ai.embed`, `flatten`, `field.hoist`, `field.set from`), `doc.go` and `docs/generate-benchmark.md` status text, benchmark numbers, preview-label decision | 3 | 0.5 | 2 | 0.25 | 0.75 |
| Total | 6 PRs, all Tier 2/3 (12 rounds) | | 6.5 | 12 | 1.5 | 8.0 |

Range: 12 rounds at 0.0625 to 0.25 day, 0.75 to 3.0 review days, so 7.25 to 9.5. The 8.0 total is the review figure of
this PR, adopted (G-0 and G-3 lowered).
G-0 to G-1 first, G-2 before or
with G-1; G-3 needs G-0 (the drift test and the live workflow) and G-5 needs G-3's numbers.

Uncertainty drivers:

- **G-3 is a hypothesis.** If processors in the prompt do not move 8/39, the cost shifts to G-4 and to
  capability-extraction work, and "substantially" in #2937's done-criteria may not be reachable in v0.23.
- **Live provider spend and a secret.** Re-capturing transcripts and the live eval need a provider key in CI
  (`generate-capture.yml` is dispatch only); the run cannot be done in a session without it.
- **G-0 size.** 404 commits of drift on a stack of two PRs: conflicts are likely in `transcript.go` and the
  testdata; +0.5 to 1.0 if the replay golden has to be re-derived rather than rebased.
- **G4's cue table is a judgement call** (precision against recall); a first version with false positives
  rejects correct pipelines, the failure #2943 is about.
