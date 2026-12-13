# v0.23.0 upgrade and rollback test

The test behind "What was tested" in `docs/releases/v0.23.0.md`: v0.22.3, then the release candidate, then v0.22.3
again, then the candidate again, on one data directory, with real Postgres 17, Apache Kafka 4.0.0 and SeaweedFS 4.17
(as the S3 endpoint). It is a manual release check, not part of CI.

## What it does

`run.sh` starts the services (`compose.yml`, compose project `upg023`, ports 56811-56813) and Conduit on ports 56821
(HTTP) and 56822 (gRPC). Pipelines:

| Pipeline | Shape | Stored by |
| --- | --- | --- |
| `p1-gen-log` | generator, `field.set`, log | file in `pipelines/provisioned` |
| `p2-gen-file` | generator, `field.set`, file | `conduit pipelines apply` |
| `p3-pg-kafka` | Postgres CDC (snapshot of 100 rows, then inserts) to Kafka topic `pgcdc` | `apply` |
| `p4-kafka-s3` | Kafka topic `ksrc` (from the beginning) to S3, `format: json` | `apply` |
| `p5-date` | generator, `field.set` with a `date` of a missing field, file | `apply` |

Phases:

1. v0.22.3 stores every pipeline (`apply` stores it stopped, so each is started); 300 rows and 500 messages reach
   the sinks; the pipelines are stopped and the server gets SIGTERM. 100 rows and 300 messages arrive while it is down.
2. The candidate starts on the same directory; the user-stopped pipelines are started; 100 rows and 200 messages
   arrive; `p5-date` must be degraded with `field.set.time_missing` at the start of its status error. SIGTERM with
   the pipelines running; 100 rows and 100 messages arrive.
3. v0.22.3 starts again (the rollback). The statuses of `p3` are recorded for 30 s, the drift markers on `pgcdc`
   are counted and the first one is printed as it is on the topic. SIGTERM; 50 rows and 50 messages arrive.
4. The candidate starts again.
5. `ALTER TABLE orders ADD COLUMN extra` and two rows: `p3` must go `degraded` and stay there for 30 s with no
   `recovering`; after `conduit pipelines start p3-pg-kafka` the two rows must arrive once each.

After every phase `count.py` counts `pgcdc` by `payload.after.id` and the S3 prefix `p4/` by message payload, and
the phase must have no gap and no duplicate. The connector versions are read from `GET /v1/connectors/plugins` of
each binary and written to the results.

## Running it

```sh
# v0.22.3: the published binary, checked against checksums.txt
gh release download v0.22.3 -R ConduitIO/conduit -p 'conduit_0.22.3_Darwin_arm64.tar.gz' -p checksums.txt
shasum -a 256 -c --ignore-missing checksums.txt && tar xzf conduit_0.22.3_Darwin_arm64.tar.gz conduit && mv conduit conduit-v0.22.3

# the candidate: make build at the commit under test
make build && mv conduit conduit-rc

CONDUIT_OLD=$PWD/conduit-v0.22.3 CONDUIT_NEW=$PWD/conduit-rc WORK=/tmp/upg023 tests/upgrade/v0.23.0/run.sh
```

Phase 3 rolls back to `CONDUIT_ROLLBACK` (default: `CONDUIT_OLD`). By default it expects the v0.22.4 behaviour
(`ROLLBACK_EXPECT=degraded`): `p3` goes `running` -> `degraded` and nothing else for 30 s, its status error carries
`postgres.schema_drift.halt`, and no row reaches the topic until `run.sh` starts the pipeline as an operator would.
Rolling back to v0.22.3 fails those checks, because v0.22.3 restarts the halted pipeline by itself; set
`ROLLBACK_EXPECT=recovers` to check that behaviour instead.

```sh
CONDUIT_OLD=$PWD/conduit-v0.22.3 CONDUIT_ROLLBACK=$PWD/conduit-v0.22.4 CONDUIT_NEW=$PWD/conduit-rc \
  WORK=/tmp/upg023 tests/upgrade/v0.23.0/run.sh
```

`run.sh` prints `PASS`/`FAIL` lines and the counts, writes them to `$WORK/results.txt` with one server log per phase,
exits 1 if a check failed, and removes the compose project (`docker compose -p upg023 down -v`) on exit.

Needs Docker, Python 3, `curl` with `--aws-sigv4` (7.75 or later) and about 2 GB of images.
