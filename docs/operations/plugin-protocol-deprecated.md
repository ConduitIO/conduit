# Deprecated connector protocol (`connector.protocol_deprecated`)

Conduit talks to a standalone connector plugin over the connector protocol. It offers protocol v1, v2 and v3 and
uses the newest one both sides support. A plugin built with `conduit-connector-sdk` v0.16 or earlier supports at
most v2. Protocol v3 carries structured values exactly (int64, uint64, bytes, decimal); on v2 a value that would
be rounded is refused (see the v0.21 release notes).

Protocol v2 is deprecated under the announce, warn, remove policy:

| Step | Release |
| --- | --- |
| Announced | v0.21 (`docs/releases/v0.21.0.md`) |
| Warns when a plugin negotiates it | v0.23 |
| Removed, no earlier than | **v0.24** |

Until the removal release a v2 plugin works exactly as before. Built-in connectors do not negotiate a protocol
and are never affected.

## A plugin negotiated a deprecated protocol

### Symptom

At startup, once per plugin and version per process, the log shows a warning:

```text
connector plugin negotiated deprecated protocol v2; it still works and will stop loading no earlier than v0.24: ...
```

with the fields `code=connector.protocol_deprecated`, `plugin_name`, `plugin_version`, `plugin_path`,
`protocol_version`, `current_protocol_version`, `removal_release` and `migration_doc`. The metric
`conduit_plugin_protocol_deprecated{plugin,plugin_version,protocol_version}` is `1` for that plugin. It is `0`
for a plugin on the current protocol, so a plugin that is missing from the metric was not loaded.

### Diagnosis

List every plugin that still negotiates a deprecated protocol:

```promql
conduit_plugin_protocol_deprecated == 1
```

The plugin was built with a connector SDK that does not offer protocol v3. Check its `go.mod`: protocol v3
arrives with `conduit-connector-sdk` v0.17.0, which requires `conduit-connector-protocol` v0.11.0 or later. A
plugin in another language (for example the Python SDK or a Java wrapper) negotiates what its SDK implements.

### Remediation

For a connector you author or build:

1. Bump the SDK: `go get github.com/conduitio/conduit-connector-sdk@latest` (v0.17.0 or later; v0.18 or later
   also changes the default batching, see the v0.22 notes), then `go mod tidy`.
2. Rebuild the binary and replace it in the `connectors.path` directory.
3. Run the SDK acceptance tests. They exercise the connector over the negotiated protocol.
4. Restart Conduit and check that the warning is gone and the metric reads `0`.

For a third-party connector, upgrade to a release built on SDK v0.17.0 or later, or ask its maintainer for one.
If none exists before the removal release, move to the built-in or registry equivalent.

No pipeline needs a config change, and a pipeline's positions and state are not touched by the rebuild.

### Alert

```yaml
- alert: ConduitPluginProtocolDeprecated
  expr: conduit_plugin_protocol_deprecated == 1
  for: 10m
  labels: {severity: ticket}
  annotations:
    summary: "{{ $labels.plugin }} {{ $labels.plugin_version }} negotiates deprecated protocol v{{ $labels.protocol_version }}; rebuild it on conduit-connector-sdk v0.17.0 or later before v0.24"
```

## After the removal release

From v0.24 at the earliest a plugin that negotiates a deprecated protocol is refused at load rather than
warned about. The removal release will say so in its notes; this page is updated in that release.
