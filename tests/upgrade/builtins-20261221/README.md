# Built-in connector upgrade and rollback test (2026-12-21)

The test behind the built-in connector bump of 2026-12-21: postgres v0.26.0 to v0.28.4 (position version 6 to 7),
s3 v0.15.0 to v0.18.2 (listing mode refused without `cdc.allowLossyListing`), SDK v0.18.2 to v0.18.5, and file,
generator, kafka and log patch releases. It runs the build before the bump, the build after it, the build before
again (the rollback) and the build after again, on one data directory, with real Postgres 17, Apache Kafka 4.0.0
and SeaweedFS 4.17 as the S3 endpoint. It is a manual release check, not part of CI.

## What it does

`run.sh` starts the services (`compose.yml`, compose project `upgbi`, ports 56831-56833) and Conduit on ports 56841
(HTTP) and 56842 (gRPC). Pipelines, all stored with `conduit pipelines apply`:

| Pipeline | Shape | What it checks |
| --- | --- | --- |
| `p3-pg-kafka` | Postgres CDC (snapshot of 100 rows, then inserts) to Kafka topic `pgcdc` | position v6 read by v0.28.4, v7 read by v0.26.0 |
| `p4-kafka-s3` | Kafka topic `ksrc` (from the beginning) to S3 prefix `p4/`, `format: json` | the S3 destination across versions |
| `p6-s3-kafka` | S3 source in listing mode on a versioned bucket, prefix `s6/`, to Kafka topic `s3cdc` | the `s3.source.listing_lossy` refusal, the opt-in keeping the position, and the rollback |

Phases:

1. The old build stores and starts every pipeline; 300 rows, 500 messages and 200 objects reach the sinks. The
   pipelines are stopped and the server gets SIGTERM. 100 rows, 300 messages and 100 objects arrive while it is down.
2. The new build starts. `p6` must stop with `s3.source.listing_lossy` and deliver nothing; the operator applies
   `pipelines/p6-s3-kafka-new.yaml` (adds `cdc.allowLossyListing: true`) and starts it. 100 rows, 200 messages and 100
   objects arrive. SIGTERM with the pipelines running; then 100 rows, 100 messages and 50 objects.
3. The old build starts on the data the new one wrote. The operator re-applies `pipelines/p6-s3-kafka-old.yaml`
   (the old connector refuses the unknown setting) and starts `p6`. SIGTERM; then 50 of each.
4. The new build starts again; `p6` must refuse again (its stored config is the old one), and resumes after the
   opt-in.

After every phase `count.py` counts `pgcdc` by `payload.after.id`, the S3 prefix `p4/` by message payload and
`s3cdc` by key, and each sink must hold exactly the expected set: no gap and no duplicate. An `apply` that would
drop a stored source position is refused by Conduit (`--allow-position-reset` is never passed), so the opt-in step
fails the run if it would restart `p6` from scratch.

## Running it

```sh
git worktree add --detach ../before <commit before the bump>
(cd ../before && go build -o ../conduit-old ./cmd/conduit)
go build -o ../conduit-new ./cmd/conduit

CONDUIT_OLD=$PWD/../conduit-old CONDUIT_NEW=$PWD/../conduit-new WORK=/tmp/upgbi tests/upgrade/builtins-20261221/run.sh
```

`run.sh` prints `PASS`/`FAIL` lines and the counts, writes them to `$WORK/results.txt` with one server log per phase,
exits 1 if a check failed, and removes the compose project (`docker compose -p upgbi down -v`) on exit.

Needs Docker, Python 3 and `curl` with `--aws-sigv4` (7.75 or later).
