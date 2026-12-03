# Diagnostic D: DIAGNOSTIC (not a result)

Status: **diagnostic**. Run with `HARNESS_MISMATCH_OK=1` from harness `db7b4269` with `infra/compose.yml`
edited (`harness_dirty_files 1`), 2 rounds, arms `loader-ceiling conduit connect conduit-kafka
connect-kafka`. `summarize.py` finds its liveness clean, but the harness matched no commit, so its rates
are not results.

Postgres settings it ran with (the `command:` of the `postgres` service; nothing else in the compose
file changed):

```text
wal_level=logical
max_replication_slots=10
max_wal_senders=10
wal_init_zero=off
max_wal_size=16GB
```

`checkpoint_timeout` was at the default (5min). Identical to diagnostic C except `max_wal_size=16GB`: the
loader underran in 0 of 8 arm rounds, the arms' WAL fell from 147-197 to 34 MB/s, and the loader ceiling
rose from 238k to 362k ops/s. D's Conduit file rounds wrote 7.8-8.0 GB against a WAL-triggered
checkpoint at about 8.4 GiB, too close, so the committed setting (#3467, used by pass O) is
`max_wal_size=32GB` with `checkpoint_timeout=30min`.

## `summarize.py` verdict

Output of `python3 -I scripts/summarize.py results-aws/20261202T235425-diagD-walcfg`, unedited:

```text
| arm | n | median rate/s | min-max rate/s | spread (max-min)/median | median lag start -> end (events) | WAL MB/s | walsender CPU% | admissibility |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| conduit | 2 | 144,074 | 143,469 - 144,679 | 0.8% | 1,221,605 -> 7,002,658 | 34.2 | 36 | ok |
| conduit-kafka | 2 | 150,420 | 148,884 - 151,956 | 2.0% | 688,759 -> 2,208,860 | 34.3 | 40 | ok |
| connect | 2 | 88,885 | 86,217 - 91,554 | 6.0% | 4,250,324 -> 10,832,537 | 34.2 | 39 | ok |
| connect-kafka | 2 | 158,085 | 157,967 - 158,202 | 0.1% | 719,044 -> 1,769,382 | 34.2 | 40 | ok |
| loader-ceiling | 2 | 362,473 | 361,778 - 363,169 | 0.4% | 0 -> 0 | 70.3 | n/a | ceiling (not an arm) |

## Liveness

All arms delivered rows in every measured round, and the loader met its target in all 10 round(s) it reported on. See ../README.md, "The ceiling rule", for what this check is and is not.

## Admissibility

Measured loader ceiling (`loader-ceiling`, no CDC arm attached, flat out): **362,473 ops/s**, WAL **70.3 MB/s**. Margin 5%.

- conduit: admissible — 144,074 ops/s is 40% of the loader ceiling.
- conduit-kafka: admissible — 150,420 ops/s is 41% of the loader ceiling.
- connect: admissible — 88,885 ops/s is 25% of the loader ceiling.
- connect-kafka: admissible — 158,085 ops/s is 44% of the loader ceiling.

| pair | median ratio (conduit / connect) | per-round ratios |
| --- | --- | --- |
| conduit vs connect | 1.622 | 1.664, 1.580 |
| conduit-kafka vs connect-kafka | 0.952 | 0.962, 0.941 |

```
