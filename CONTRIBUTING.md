# Contributing to Conduit

Thank you so much for contributing to Conduit. We appreciate your time and help!
As a contributor, here are the guidelines we would like you to follow.

## Asking questions

If you have a question or you are not sure how to do something, please
[open a discussion](https://github.com/ConduitIO/conduit/discussions).

## Filing a bug or feature

1. Before filing an issue, please check the existing
   [issues](https://github.com/ConduitIO/conduit/issues) to see if a
   similar one was already opened. If there is one already opened, feel free
   to comment on it.
2. Otherwise, please [open an issue](https://github.com/ConduitIO/conduit/issues/new)
   and let us know, and make sure to include the following:
   - If it's a bug, please include:
     - Steps to reproduce
     - Copy of the logs.
     - Your Conduit version.
   - If it's a feature request, let us know the motivation behind that feature,
      and the expected behavior of it.

## Submitting changes

We also value contributions in the form of pull requests. When opening a PR please ensure:

- You have followed the [Code Guidelines](https://github.com/ConduitIO/conduit/blob/main/docs/code_guidelines.md).
- There is no other [pull request](https://github.com/ConduitIO/conduit/pulls) for the same update/change.
- You have written unit tests.
- You have made sure that the PR is of reasonable size and can be easily reviewed.

Also, if you are submitting code, please ensure you have adequate tests for the feature,
and that all the tests still run successfully.

- Unit tests can be run via `make test`.
- Integration tests can be run via `make test-integration`, they require
  [Docker](https://www.docker.com/) to be installed and running. The tests will
  spin up required docker containers, run the integration tests and stop the
  containers afterwards.
- Before pushing, run `make check`. It is the fast, Docker-free equivalent of
  CI's `check` job: it runs `go mod tidy`, regenerates llms.txt and other
  generated files, formats Go with gofumpt/gofmt/goimports, and lints markdown —
  then fails with a `git diff` showing exactly what drifted. Catching the drift
  here beats waiting for a red merge-queue check.

We would like to ask you to use the provided Git hooks (by running `git config core.hooksPath githooks`),
which automatically run the tests and the linter when pushing code.

### Merging more than one PR that touches the same file

Two PRs can both be green and still break `main` together. Git merges text, so it reports no conflict
when one PR changes behaviour that another PR's assertions depend on — and neither PR's CI ever saw
the other's code. The failure lands on `main`, after both are merged and nobody is watching.

Before merging a batch, intersect their diffs:

```sh
for n in 3366 3369; do gh pr diff "$n" --name-only; done | sort | uniq -d
```

Any file in that output means the batch is not independent. Merge the first PR, then **update the
second branch and re-run its checks against the merged tree** before merging it — a Tier 1 PR also
needs a fresh sign-off at its new head, since the sign-off names a commit SHA.

After the batch lands, check the merged tip itself rather than trusting the individual runs:

```sh
git worktree add --detach /tmp/wt-main "$(git rev-parse origin/main)"
cd /tmp/wt-main && go build ./... && go test -race -count=1 ./pkg/<affected>/...
```

This is not hypothetical: #3366 and #3369 both touched
`pkg/orchestrator/connectors_delete_rollback_test.go`, merged cleanly, and left `main` red on a stale
gomock expectation (fixed in #3371).

### Resolving ConduitIO modules (fresh connector tags)

`go get github.com/conduitio/*@vX.Y.Z` on a freshly tagged connector fails with
"unknown revision" for 10–30 minutes while `proxy.golang.org` indexes the tag. Set
this once so ConduitIO modules resolve directly from GitHub (third-party modules
still use the proxy and the checksum DB — this is scoped, not a global
`GOPROXY=direct`):

```shell
go env -w GOPRIVATE='github.com/conduitio/*' GONOSUMDB='github.com/conduitio/*'
```

The same two variables are set in CI (`.github/workflows/`) and in the
`scripts/bump-builtin-connectors.sh` / `scripts/bump-sdk-in-connectors.sh` helpers.

## Test coverage

Engine packages (`pkg/connector`, `pipeline`, `lifecycle`, `orchestrator`, `processor`,
`provisioning`, `plugin`, `schemaregistry`, `conduit`, `inspector`) are held to a coverage
ratchet: CI fails if a package drops more than a point below its entry in
`.github/coverage-baseline.txt`, and a new engine package must reach 80%. Run the same check
locally:

```shell
make coverage
python3 .github/scripts/coverage_ratchet.py cover.out .github/coverage-baseline.txt
```

When you add tests and a package's coverage rises, raise its baseline entry in the same PR
(the CI job summary lists which ones). Do not lower an entry to make a PR pass.

## Property and fuzz tests

Serialization, positions and record transforms get property tests, written with
[rapid](https://pkg.go.dev/pgregory.net/rapid). A property is a plain `go test`
function that calls `rapid.Check`. Name it with `Property` in it (for example
`TestEncodeDecode_PropertyRoundTrip`), because the nightly job selects property tests
by that name.

- Generators for OpenCDC records live in `pkg/plugin/processor/builtin/internal/recordgen`,
  with `CheckOutput` for the record-by-record verdict, error records included.
- `go test` runs each property 100 times. Set `RAPID_CHECKS=10000` to run more locally.
- A failure prints a `-rapid.seed=...` flag that replays it, along with the shrunk case.
- `.github/workflows/property-nightly.yml` runs every test under `./pkg` whose name
  contains `Property` at 20,000 checks, and fuzzes every `Fuzz*` target for 2 minutes.

## Adding a vendored pipeline template

`conduit pipelines init --template <name>` scaffolds a runnable pipeline from a small,
permanently-maintained, embedded gallery (`cmd/conduit/root/pipelines/templates/`,
`cmd/conduit/root/pipelines/template_gallery.go`) — this is the vendoring model the project
intends to keep long-term (cargo-new / rustup-init style), not a stopgap ahead of a future
connector/template registry. Adding a template is a normal Tier-2 PR: one reviewer approval,
green CI, docs in the same PR — it is **not** the registry's signed-publish flow (there is no
`conduit templates publish`, and this contribution path has nothing to do with registry trust or
signing).

To propose a new template:

1. **Use only built-in connectors.** Every source/destination the template configures must be a
   key in `builtin.DefaultBuiltinConnectors` (`pkg/plugin/connector/builtin/registry.go`) — a
   template requiring a manual connector download reintroduces exactly the cliff this gallery
   exists to avoid, and `TestValidateGalleryCatalog_RejectsNonBuiltinConnector`-style checks will
   fail the build if it doesn't.
2. **Add a directory** under `cmd/conduit/root/pipelines/templates/<name>/` with a `pipeline.yaml`
   (the literal, fully-rendered pipeline config — this is embedded via `go:embed` and is the exact
   bytes `init` writes to disk) and a `README.md` covering: a config reference table, a
   delivery-semantics note (state only what the underlying connectors actually guarantee — see
   CLAUDE.md's Invariant 3, at-least-once is the floor), and a runnable example.
3. **Register it** in `galleryCatalogSpec()` (`template_gallery.go`) with a one-line
   `Description` and `DeliverySemantics` string (surfaced by `--template list --json`). The name
   must never be `list` — that value is reserved to mean "enumerate the catalog".
4. **Add an end-to-end test**, not just a parse check: spin up whatever infra the template needs
   (reuse `test/compose-templates.yaml`'s pattern if it needs its own containers), scaffold the
   template for real, run it against the real engine, and assert records actually land at the
   destination.
5. Reviewer checklist (Tier 2): built-in connectors only (1), README sections present and
   accurate against what the new CI job actually asserts (2), catalog entry registered (3), and a
   green end-to-end test that asserts on destination-side data (4) — "the YAML parses" alone is
   not sufficient for merge.

### Quick steps to contribute

1. Fork the project
2. Download your fork to your machine
3. Create your feature branch (`git checkout -b my-new-feature`)
4. Make changes and run tests
5. Commit your changes
6. Push to the branch
7. Create new pull request

## Adding a Kafka Connect migration case

The migration harness (`tests/migrate`, #3010) holds real Kafka Connect configurations and the
outcome `conduit migrate kafka-connect` must produce for each. A case is a sanitized upstream
config under a permissive license, a `case.yaml` recording where it came from and what is
expected, and, once the command exists, its goldens. The procedure, the scrub rules and the
license allow-list are in [`tests/migrate/README.md`](tests/migrate/README.md); run
`go test ./tests/migrate/...` before opening the PR. Connector lanes add the cases for their
connector in the PR that certifies it.

## Changing a pipeline engine

The engine is the layer that moves records from source to destination. A map of its packages, in the
order a record touches them:

- `pkg/connector` — `connector.Source` and `connector.Destination`, the wrappers both engines talk to,
  and the position persister (`persister.go`). The persist-before-ack rule (invariant 1) and the
  atomic position/state write (invariant 5) live here.
- `pkg/lifecycle` + `pkg/lifecycle/stream` — the v1 engine (default): a graph of nodes, one message per
  record, goroutines connected by channels.
- `pkg/lifecycle-poc` + `pkg/lifecycle-poc/funnel` — the v2 engine (arch-v2, behind
  `--preview.pipeline-arch-v2`): one worker per source, a bounded write-ahead of destination acks (single
  destination) or one batch at a time, up to the destination's batch size when it batches (fan-out), fan-out voted by
  `multiAckNacker`.
- `pkg/processor` — `RunnableProcessor`, the single choke point every processor is invoked through;
  condition evaluation and input cloning happen here.
- `pkg/plugin` — the plugin boundary: `plugin/connector` (builtin, standalone, external) and
  `plugin/processor` (builtin, standalone/WASM). Protocol-version and value negotiation live here.
- `pkg/schemaregistry` — the built-in schema registry and the Avro codec limits.

Where to start reading: [Life of a record](docs/architecture/life-of-a-record.md) and
[Guarantees](docs/architecture/guarantees.md) first, then the `doc.go` files in the packages above, then
[`docs/package_structure.md`](docs/package_structure.md). The guarantees page says which promises a test
enforces and which do not; a change that touches a promise updates its guarantee in the same PR.

> The tier guidance, the design-doc template and the proof steps below are **proposals**, distilled from
> `CLAUDE.md` and the existing design docs. They are not yet agreed project policy.

### Pick the tier

Every PR declares one in its description.

- **Tier 1, data path.** Record flow, ack, position or checkpoint logic, the state layer, the connector
  protocol, serialization formats. Needs a design doc or ADR (or an explicit waiver for a small fix), a
  failure-mode analysis in the PR (what could this break, which metric or alert would show it, how do we
  roll back), chaos and upgrade tests updated or justified as unaffected, and sign-off from a human who did
  not write the change. No merge on automated review alone, and none in the 48 hours before a release cut.
- **Tier 2, features.** Connectors, processors, CLI, UI, registry. One reviewer, tests green, docs in the
  same PR.
- **Tier 3, chore.** Dependencies, CI, typos, comments. One approval, green CI.

If you are unsure, it is Tier 1. Test-only and CI-only changes to the engine packages are Tier 2 or 3.

### Design-doc template

Non-trivial engine work starts with a doc in `docs/design-documents/`, named `YYYYMMDD-slug.md`. A doc that
does not enumerate failure modes is not done.

```markdown
# Title

## Summary
Two or three sentences: what changes and why.

## Context
The problem, and the constraints (compatibility, performance, invariants 1 to 7 that the change touches).

## Decision
What we will do, in enough detail to implement. State each invariant at the place it is enforced.

## Alternatives
At least two, each with why it lost.

## Consequences
What gets easier, what gets harder, what is now a public contract.

## Failure modes
For each of: crash mid-operation, network partition, duplicate delivery, out-of-order delivery, malformed
input, disk full, slow or withheld acks. What happens, and which test shows it.

## Upgrade / rollback
How state, config and protocol move between versions, and how to go back.

## Observability
Metrics, logs and error codes an operator would use to see this working or failing.

## Related
ADRs, issues, PRs.
```

A significant decision also gets an immutable ADR in `docs/architecture-decision-records/`.

### Dependency review

A data-path dependency is a module whose wrong version could drop, duplicate, reorder or corrupt a record, or
change a serialized format, such as a codec, a schema registry client or a driver. Every module in
`.github/tier1-modules.txt` is one, and a change that moves one of them is Tier 1, not Tier 3.

Adding or replacing a data-path dependency is non-trivial engine work, so it needs a design doc, and the design doc
needs a `## Dependency review` section. The PR that adds a new data-path dependency also adds it to
`.github/tier1-modules.txt`. One Conduit process runs many pipelines, and can run more than one runtime, so any
state a library keeps per process is shared by all of them. Answer:

1. Does the library keep process-global mutable state, such as default configs, caches, type registries or
   `sync.Once` singletons?
2. What are the keys for that state?
3. Are those keys unique across pipelines, schemas, connectors and runtimes?
4. Which entry points use that state, and how does Conduit avoid them?
5. Which lint rule forbids those entry points? Name it, or add one in the same change. The `forbidigo` rule from
   #3090 does this for the Avro codec's package-level API. If no lint rule can match them, say why, and name the
   test that fails when Conduit code calls them.
6. What happens when two runtimes run in one process? In #3088, package-level variables in the SDKs sent one
   runtime's built-in plugins to the other runtime's schema registry.

The Avro codec design weighed maintenance, advisories and wire compatibility, but not process-global state, and the
codec's shared encoder and schema caches mixed up named types between pipelines
([postmortem](docs/postmortems/20261015-avro-encoder-cache-collision.md)).

A design doc for a data-path dependency is not done until this section is filled in. This is in addition to the
rule for every new dependency, data path or not: the PR description says why it is needed.

### Prove the change is safe

In this order, cheapest first:

1. **Write the invariant test on both engines.** `pkg/internal/enginetest` is an in-process kit of fake
   sources and destinations you control: record count and batch size, read, write and ack latency, acks in
   chunks or through a buffered pump, SDK-style destination batching, nacks, errors, stalls and crashes.
   `pkg/internal/enginetest/engines` runs the same pipeline on v1 and v2. Nothing waits on a sleep: tests
   block on signals (`WaitAcked`, `WaitDelivered`) and gates. A `Ledger` shared by the source and
   destinations records a **violation** at any source `Ack` that arrives before the destination handed the
   engine its ack for that record; it does not fail the test by itself, so assert that `ledger.Violations()`
   is empty at the end (or wait with `Ledger.Failed()` to stop at the first one). It requires you to name the
   destinations with `Require(...)`; with none named it reports a violation rather than pass vacuously.

   ```go
   ledger := enginetest.NewLedger().Require("dst")
   src := enginetest.NewSource(enginetest.SourceConfig{ID: "src", Total: 10, Ledger: ledger})
   dst := enginetest.NewDestination(enginetest.DestinationConfig{ID: "dst", Ledger: ledger})
   dst.AckGate.Close() // the destination holds its acks back

   run, _ := eng.Start(ctx, engines.Topology{
       Sources:      []*enginetest.Source{src},
       Destinations: []*enginetest.Destination{dst},
   })
   _ = dst.WaitDelivered(ctx, 1)
   dst.AckGate.Open()
   _ = src.WaitAcked(ctx, 10)
   _ = run.Stop(ctx)
   _ = run.Wait(ctx)
   // ledger.Violations() must be empty: no source ack preceded its destination ack.
   ```

   Copy the closest case from `pkg/internal/enginetest/engines/invariants_test.go`. A bug fix ships with
   the test that fails without it. If the case only fails on one engine, say so with a skip that links the
   issue, as the existing ones do.
2. **Run the engine packages with the race detector:**
   `go test -race ./pkg/internal/... ./pkg/lifecycle/... ./pkg/lifecycle-poc/... ./pkg/connector/...`
3. **Run the chaos suite** for anything on the data path, as CI does:
   `go test -race -count=3 -shuffle=on ./tests/chaos/...`. It kills a real child process with SIGKILL and
   checks the position store. The engine tests do not replace it: they use no persister and no process
   boundary.
4. **Measure with `make bench-engine-ab`**, which compares your working tree with `origin/main` (or `BASE=<ref>`) in
   interleaved rounds and prints the A/A noise floor next to the delta. Do not compare two sequential `make
   bench-engine` runs: drift between invocations shows up as a significant delta on identical code. `make
   bench-engine` alone gives one snapshot. The benchmark runs seven reference shapes (1x1, 2x2, 4x4, source batch
   100, ack latency, buffered acks, destination batching) on both engines; one pass is about 15 s, so
   `bench-engine-ab` at the default 5 rounds takes a few minutes. On an engine PR the `bench-engine (gate)` CI
   check runs the same interleaved comparison and **fails the build when a benchmark is more than 10% slower than
   base beyond twice the A/A noise floor**, citing the floor in the step summary and a PR comment. These drive
   fakes in-process, so they show engine overhead and say nothing about connector throughput. A throughput claim
   needs a benchi run with committed configs and an environment spec.
5. **Update the docs.** The matching row in `docs/architecture/guarantees.md`, the flow in
   `docs/architecture/life-of-a-record.md` if the behaviour changed, and `llms.txt` if anything user-facing did.

## License

Apache 2.0, see [LICENSE](LICENSE.md).

## Code of Conduct

Conduit has adopted [Contributor Covenant](https://www.contributor-covenant.org/)
as its [Code of Conduct](https://github.com/ConduitIO/.github/blob/main/CODE_OF_CONDUCT.md).
We highly encourage contributors to familiarize themselves with the standards we want our
community to follow and help us enforce them.
