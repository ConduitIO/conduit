# The classic pipeline engine is deprecated (`conduit.classic_engine_deprecated`)

Conduit has two pipeline engines. The classic engine is the default today. arch-v2, enabled with
`--preview.pipeline-arch-v2`, is the engine Conduit is moving to. The schedule was decided on #3499; the plan is
[20261203-archv2-default-flip-plan](../design-documents/20261203-archv2-default-flip-plan.md).

| Release | What changes |
| --- | --- |
| v0.23 | Nothing changes in how pipelines run. Conduit logs a warning at startup when the classic engine runs, and `conduit doctor` reports it |
| v0.24 | arch-v2 becomes the default. A hidden fallback to the classic engine stays for this release only. `--preview.pipeline-arch-v2` is accepted, ignored, and logs a warning |
| v0.25 | The classic engine and the fallback are removed |
| v0.26 | `--preview.pipeline-arch-v2` is removed. Starting Conduit with it fails |

Until the flip, the classic engine runs exactly as before. The warning never changes an exit code, a status or which
engine runs, and arch-v2 never logs it.

This page is the migration note the warning links to. It does not say that persisted positions or pipeline configs
carry over between engines: both engines are designed to write the same position format, but resuming a pipeline on
the other engine is not yet tested in CI. Test your own pipelines, as below, before the default changes.

## The classic engine is selected

### Symptom

At startup, once per runtime start, the log shows a warning:

```text
the classic pipeline engine is deprecated: arch-v2 becomes the default in v0.24 and the classic engine is removed in v0.25 (...)
```

with the fields `code=conduit.classic_engine_deprecated`, `engine=classic`, `source`, `flip_version=v0.24`,
`removal_version=v0.25`, `flag_removal_version=v0.26`, `config_path=preview.pipeline-arch-v2`, `suggestion` and
`migration_doc`.

`source` says why classic runs:

| `source` | Meaning | Next step |
| --- | --- | --- |
| `default` | Nothing selects an engine, so classic runs because it is the default | Test on arch-v2 (below). Nothing to remove |
| `explicit` | `preview.pipeline-arch-v2` is set in `conduit.yaml`, in `CONDUIT_PREVIEW_PIPELINE_ARCH_V2`, or on the command line | Test on arch-v2, then remove the setting or set it to `true` |

Conduit reads the choice from the command line, the environment and the config file. A library user who builds
`conduit.Config` in code and leaves the field `false` is reported as `default`.

### Diagnosis

Run `conduit doctor` to confirm the engine in effect (or
`conduit doctor --check engine.classic_deprecated --json`). The check
`engine.classic_deprecated` is a warning with the same code, `configPath` `preview.pipeline-arch-v2`, and the same
message. It is a warning, so it never fails doctor or changes its exit code. It does not yet list per-pipeline
differences; those are tracked separately.

### Remediation

Run your pipelines with `--preview.pipeline-arch-v2` in a test environment, with the same pipeline files and
connectors. These settings behave differently on arch-v2:

- **Processor `workers`.** It is ignored; a processor runs one instance. A pipeline that relies on
  `workers > 1` for throughput will not get it.
- **Dead-letter queue batching.** A dead-letter queue with `sdk.batch.size` above 1 or `sdk.batch.delay` above 0 is
  refused at start with `pipeline.archv2_destination_batching_unsupported`. Remove the setting.
- **Non-literal `sdk.batch.*`.** A destination or dead-letter-queue `sdk.batch.*` value given as an environment
  reference is refused at start with `pipeline.archv2_destination_batching_not_literal`. Use a literal value.
- **Changing a processor on a running pipeline.** arch-v2 cannot swap a processor in place; applying the change
  restarts the pipeline.
- **Record fan-out.** A processor that splits one record into several (`ai.chunk`, `split`, `clone`) needs arch-v2;
  classic stops with `pipeline.fanout_requires_arch_v2`.

If a difference above is fixed before v0.24, the v0.24 release notes say so. Run
`conduit pipelines validate --preview.pipeline-arch-v2 <path>` (also accepted by `lint` and `dry-run`), or
`conduit doctor --preview.pipeline-arch-v2`, which adds the `pipeline.archv2_batching` check, to find the
batching settings arch-v2 refuses before you deploy. They do not report `workers`, processor reconfigure or fan-out
differences.

If a pipeline cannot move, say so on the tracking issue, #3499, before v0.24. The classic fallback exists for
v0.24 only.

## Related

- Plan: `docs/design-documents/20261203-archv2-default-flip-plan.md`, work item W1.
- Flag usage text: `conduit run --help`, `--preview.pipeline-arch-v2`.
- Destination batching on arch-v2: [archv2-destination-batching.md](archv2-destination-batching.md).
