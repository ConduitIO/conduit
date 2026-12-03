# Diagnostic C: DIAGNOSTIC (not a result)

Status: **diagnostic**. Run with `HARNESS_MISMATCH_OK=1` from harness `db7b4269` with `infra/compose.yml`
edited (`harness_dirty_files 1`), 2 rounds, arms `loader-ceiling conduit connect conduit-kafka
connect-kafka`. Its rates are not results. It exists to isolate why pass N's loader underran.

Postgres settings it ran with (the `command:` of the `postgres` service; nothing else in the compose
file changed):

```text
wal_level=logical
max_replication_slots=10
max_wal_senders=10
wal_init_zero=off
```

`max_wal_size` and `checkpoint_timeout` were at the Postgres 17 defaults (1GB, 5min). The loader still
underran in 8 of 8 arm rounds while the disk never passed 701 MB/s of 1250, so the disk was not the
limit, and `wal_init_zero=off` alone does not fix the underrun.

## `summarize.py` verdict

Output of `python3 -I scripts/summarize.py results-aws/20261202T235423-diagC-walcfg`, unedited:

```text
| arm | n | median rate/s | min-max rate/s | spread (max-min)/median | median lag start -> end (events) | WAL MB/s | walsender CPU% | admissibility |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| conduit | 2 | 139,861 | 139,525 - 140,197 | 0.5% | 1,086,097 -> 3,070,469 | 196.8 | 41 | ok |
| conduit-kafka | 2 | 153,651 | 153,315 - 153,986 | 0.4% | 660,232 -> 1,294,238 | 148.0 | 44 | ok |
| connect | 2 | 88,274 | 87,462 - 89,087 | 1.8% | 4,188,094 -> 9,152,896 | 170.8 | 43 | ok |
| connect-kafka | 2 | 156,965 | 156,888 - 157,043 | 0.1% | 625,295 -> 901,422 | 146.8 | 44 | ok |
| loader-ceiling | 2 | 237,870 | 237,672 - 238,067 | 0.2% | 173,000 -> 0 | 266.7 | n/a | ceiling (not an arm) |

## Liveness

**UNQUALIFIED: this run is not reportable.** The questions below come before admissibility: an arm that did not run, or one the loader starved, has no number to qualify.

- the loader reported UNDERRUN in 8 round(s) (r1-conduit, r1-conduit-kafka, r1-connect, r1-connect-kafka, ...): it could not deliver the offered load, so those rounds measured the loader and not the arm.
- Postgres took a WAL- or time-triggered checkpoint in 10 round(s) (r1-conduit, r1-conduit-kafka, r1-connect, r1-connect-kafka, ...): those rounds paid for full-page writes the others did not. Raise max_wal_size or checkpoint_timeout in infra/compose.yml (README.md, "The disk limit").
- `r1-conduit`: the loader delivered 144,600/s against a target of 175,000/s (82.6%), so that round was starved.
- `r1-conduit-kafka`: the loader delivered 140,800/s against a target of 175,000/s (80.5%), so that round was starved.
- `r1-connect`: the loader delivered 161,800/s against a target of 175,000/s (92.5%), so that round was starved.
- `r1-connect-kafka`: the loader delivered 161,800/s against a target of 175,000/s (92.5%), so that round was starved.
- `r2-conduit`: the loader delivered 156,200/s against a target of 175,000/s (89.3%), so that round was starved.
- `r2-conduit-kafka`: the loader delivered 158,400/s against a target of 175,000/s (90.5%), so that round was starved.
- `r2-connect`: the loader delivered 150,400/s against a target of 175,000/s (85.9%), so that round was starved.
- `r2-connect-kafka`: the loader delivered 163,400/s against a target of 175,000/s (93.4%), so that round was starved.

Fix the run and measure again. Do not publish any rate from this data, and do not read a missing arm as a slow one.

## Admissibility

Reported for completeness only — the liveness section above already disqualifies this run.

Measured loader ceiling (`loader-ceiling`, no CDC arm attached, flat out): **237,870 ops/s**, WAL **266.7 MB/s**. Margin 5%.

- conduit: admissible — 139,861 ops/s is 59% of the loader ceiling.
- conduit-kafka: admissible — 153,651 ops/s is 65% of the loader ceiling.
- connect: admissible — 88,274 ops/s is 37% of the loader ceiling.
- connect-kafka: admissible — 156,965 ops/s is 66% of the loader ceiling.

| pair | median ratio (conduit / connect) | per-round ratios |
| --- | --- | --- |
| conduit vs connect | 1.585 | 1.566, 1.603 |
| conduit-kafka vs connect-kafka | 0.979 | 0.977, 0.981 |

```
