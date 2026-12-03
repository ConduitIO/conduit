# Deprecated connector protocol (`connector.protocol_deprecated`)

Conduit talks to a standalone connector plugin over the connector protocol. It offers protocol v1, v2 and v3 and
uses the newest one both sides support. A plugin built with `conduit-connector-sdk` v0.16 or earlier supports at
most v2. Protocol v3 carries structured values exactly (int64, uint64, bytes, decimal); on v2 a value that would
be rounded is refused (see the v0.21 release notes).

Protocol v2 is deprecated under the announce, warn, remove policy:

| Step | Protocol v2 | Protocol v1 |
| --- | --- | --- |
| Announced | v0.21 (`docs/releases/v0.21.0.md`) | v0.23 (this warning) |
| Warns when a plugin negotiates it | v0.23 | v0.23 |
| Removed, no earlier than | **v0.24** | **v0.25** (two minor releases after its announcement) |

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

The fix depends on what the plugin is built with.

**Go connector (`conduit-connector-sdk`).** Protocol v3 arrives with SDK v0.17.0.

1. Bump the SDK: `go get github.com/conduitio/conduit-connector-sdk@latest` (v0.18 or later also changes the default
   batching, see the v0.22 notes), then `go mod tidy`.
2. Rebuild the binary and replace it in the `connectors.path` directory.
3. Run the SDK acceptance tests. They exercise the connector over the negotiated protocol.
4. Restart Conduit and check that the warning is gone and the metric reads `0`.

For a third-party Go connector, upgrade to a release built on SDK v0.17.0 or later, or ask its maintainer for one.

**Python connector (`conduit-connector-sdk` on PyPI).** There is no migration path yet. The Python SDK
(`0.1.0.dev1` and `main`) offers only protocol 2 (`SUPPORTED_APP_PROTOCOL_VERSIONS = (2,)`, with gRPC stubs only for
`connector/v2`), so every Python connector warns and nothing you can change on your side clears it. Protocol v3
support in the Python SDK is tracked in [#3512](https://github.com/ConduitIO/conduit/issues/3512). Protocol v2 is not
removed before that lands: see "Protocol v2 removed" in `ROADMAP.md`.

**Kafka Connect wrapper (`conduit-kafka-connect-wrapper`).** There is no migration path yet. The latest release,
`v0.4.3`, speaks protocol **v1** (handshake `1|1|...`, `package connector.v1`), so it warns with the v1 removal
release, v0.25. No release speaks v2 or v3. Tracked in
[#3512](https://github.com/ConduitIO/conduit/issues/3512). Until it moves, keep running it as it is: it works.

**Other plugins.** A plugin in another language negotiates what its SDK implements. Published connectors still on
SDK v0.15.0 or earlier include pgvector `v0.1.1` and the nine community connectors in the registry index, and the
connector template is on SDK v0.14.2. A plugin you cannot upgrade can be replaced by a built-in or registry
equivalent.

No pipeline needs a config change, and a pipeline's positions and state are not touched by a rebuild.

### Alert

```yaml
- alert: ConduitPluginProtocolDeprecated
  expr: conduit_plugin_protocol_deprecated == 1
  for: 10m
  labels: {severity: ticket}
  annotations:
    summary: "{{ $labels.plugin }} {{ $labels.plugin_version }} negotiates deprecated protocol v{{ $labels.protocol_version }}; move it to a connector SDK that speaks protocol v3 (Go: conduit-connector-sdk v0.17.0 or later); see the runbook"
```

## After the removal release

From v0.24 at the earliest (v0.25 for protocol v1) a plugin that negotiates a removed protocol is refused at load
rather than warned about. The removal release will say so in its notes; this page is updated in that release.
