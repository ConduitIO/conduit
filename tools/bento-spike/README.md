# bento-spike

Feasibility spike for PR 1 of `docs/design-documents/20261203-bento-redpanda-connect-adapter.md`.
Throwaway: its own Go module, imported by nothing, not part of any release. Remove it when the
real repository exists.

Pinned: `github.com/warpstreamlabs/bento v1.23.0` (commit `680288a8c44be4d24abc018ad38adaec40b994ae`),
MIT (the `LICENSE` file is the MIT permission and warranty text, "Copyright (c) 2024-present Bento
contributors"). Bento's `go.mod` says `go 1.27.4`, so this module does too; the Go toolchain
downloads it automatically (Conduit itself is on 1.26.11).

Run: `./run.sh` (needs Go and Docker). Unit tests run without Docker; the JetStream and `kill -9`
tests start `nats:2.10.22-alpine` in a compose project named `bento-spike-<pid>-<time>` on
127.0.0.1:56190 and remove only that project on exit.

## Bento APIs used (v1.23.0)

| API | File:line |
| --- | --- |
| `NewConfigSpec`, `ConfigSpec.ParseYAML(yaml, nil)` | `public/service/config.go:333`, `:309` |
| `NewInputField` / `ParsedConfig.FieldInput` | `public/service/config_input.go:27` / `:36` |
| `NewOutputField` / `ParsedConfig.FieldOutput` | `public/service/config_output.go:14` / `:23` |
| `OwnedInput.ReadBatch` (returns batch and the ack closure) | `public/service/input.go:229-251` |
| `OwnedInput.Close` (`TriggerStopConsuming` then `WaitForClose`) | `public/service/input.go:253-256` |
| `AsyncReader` waits for every handed-out ack on shutdown | `internal/component/input/async_reader.go:108-112, 211-232` |
| `AsyncReader.WaitForClose` (returns only on stop or ctx) | `internal/component/input/async_reader.go:268-275` |
| `OwnedOutput.Write`, `WriteBatch`, `Prime`, `Close` | `public/service/output.go:241, 266, 200, 328` |
| `nats_jetstream` input: `ManualAck`, ack closure calls `m.Ack()` or `m.Nak()` | `internal/impl/nats/input_jetstream.go:255, 382-386` |
| `generate` input and `AutoRetryNacksToggled` | `internal/impl/pure/input_generate.go:52, 96`; `public/service/input_auto_retry.go:13-33` |

No `Stream`, `StreamBuilder` or consumer function is used anywhere (design section 1a).
