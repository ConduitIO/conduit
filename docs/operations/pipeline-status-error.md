# Reading a pipeline's status error

A pipeline that stops on an error keeps that error as its status error: `state.error` in `GET /v1/pipelines/{id}`, the
`Error:` line of `conduit pipelines describe` and the `state.error` field of its `--json` output.

## Format

When the error that stopped the pipeline carries a Conduit error code, the status error starts with the code and a
colon, then the full error text (#3786):

```text
field.set.time_missing: node p5-date:when stopped with error: error executing processor: failed to write message to DLQ: fatal error: the "value" template passed a missing or zero time to date
```

To get the code, take the text before the first colon followed by a space when it is a registered code (the list is in
`llms-full.txt`, section "Error codes"). An error with no code, and a connector error, have no prefix. A connector
reports its own code inside its text (for example `postgres.schema_drift.halt: ...`), and Conduit does not move it to
the front.

The `node stopped`, `pipeline stopped` and stopped-with-an-error log lines carry the same code in a `code` field.

A `recovering` pipeline's status error has a different shape, which starts with the recovery cause; see
[pipeline-recovering.md](pipeline-recovering.md).

The status carries no separate code field yet (#3788).
