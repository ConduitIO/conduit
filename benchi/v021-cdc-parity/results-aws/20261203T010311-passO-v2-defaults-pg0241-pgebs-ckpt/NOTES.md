# Pass O: QUALIFIED

Status: **qualified**. Harness `936a472c` (clean tree, `harness_matches_conduit_ref yes`), arch-v2
(`CONDUIT_ENGINE=v2`) at shipped defaults, Postgres connector v0.24.1, c6i.8xlarge, gp3 1192 MiB/s /
40000 IOPS, Postgres data on EBS with `max_wal_size=32GB checkpoint_timeout=30min wal_init_zero=off`,
`LOADER_WRITERS=8`, `LOADER_RATE=175000`, 3 rounds. The loader met its target in all 39 rounds, no round
took a WAL- or time-triggered checkpoint, and no disk filled.

Read it with the caveats in `../../results-arch-v2-capacity.md`, "Pass O":

- The Postgres-destination ratio (1.391) is **not for publication** until Connect's drop from 17.7-18.8k
  net rows/s (tmpfs passes K, L, M) to 11.0k here is explained.
- The loader ceiling (360,924 ops/s) is 2.3x the fastest arm, under the README's 3x target. Every arm is
  still admissible under the 5% rule.
- Connect's file arm spread is 6.8%.

## `summarize.py` verdict

Output of `python3 -I scripts/summarize.py results-aws/20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt`, unedited:

```text
| arm | n | median rate/s | min-max rate/s | spread (max-min)/median | median lag start -> end (events) | WAL MB/s | walsender CPU% | admissibility |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| conduit | 3 | 143,437 | 142,796 - 143,566 | 0.5% | 1,175,033 -> 7,007,500 | 34.2 | 37 | ok |
| conduit-aa | 3 | 142,747 | 139,855 - 142,827 | 2.1% | 1,474,382 -> 7,361,025 | 34.2 | 37 | ok |
| conduit-kafka | 3 | 148,067 | 147,801 - 152,070 | 2.9% | 726,556 -> 2,360,040 | 34.3 | 39 | ok |
| conduit-kafka-aa | 3 | 151,625 | 148,143 - 151,992 | 2.5% | 691,083 -> 2,114,614 | 34.3 | 40 | ok |
| conduit-pg | 3 | 15,285 | 15,273 - 15,358 | 0.6% | 1,328,189 -> 6,799,346 | 40.2 | 8 | ok |
| conduit-pg-aa | 3 | 15,534 | 15,140 - 15,539 | 2.6% | 1,327,310 -> 6,784,149 | 40.3 | 8 | ok |
| conduit-s3 | 3 | 60,295 | 59,469 - 60,588 | 1.9% | 2,532,166 -> 13,265,684 | 34.2 | 21 | ok |
| conduit-s3-aa | 3 | 59,872 | 59,727 - 60,553 | 1.4% | 2,532,716 -> 13,239,463 | 34.2 | 21 | ok |
| connect | 3 | 86,425 | 84,989 - 90,879 | 6.8% | 4,205,075 -> 11,044,072 | 34.2 | 39 | ok |
| connect-kafka | 3 | 155,287 | 151,646 - 158,301 | 4.3% | 744,393 -> 1,945,294 | 34.2 | 41 | ok |
| connect-pg | 3 | 11,013 | 10,866 - 11,042 | 1.6% | 1,441,418 -> 7,159,347 | 38.6 | 47 | ok |
| connect-s3 | 3 | 35,724 | 35,162 - 36,119 | 2.7% | 3,067,000 -> 14,533,000 | 34.1 | 37 | ok |
| loader-ceiling | 3 | 360,924 | 360,897 - 362,294 | 0.4% | 0 -> 44,000 | 70.1 | n/a | ceiling (not an arm) |

## Liveness

All arms delivered rows in every measured round, and the loader met its target in all 39 round(s) it reported on. See ../README.md, "The ceiling rule", for what this check is and is not.

## Admissibility

Measured loader ceiling (`loader-ceiling`, no CDC arm attached, flat out): **360,924 ops/s**, WAL **70.1 MB/s**. Margin 5%.

- conduit: admissible — 143,437 ops/s is 40% of the loader ceiling.
- conduit-aa: admissible — 142,747 ops/s is 40% of the loader ceiling.
- conduit-kafka: admissible — 148,067 ops/s is 41% of the loader ceiling.
- conduit-kafka-aa: admissible — 151,625 ops/s is 42% of the loader ceiling.
- conduit-pg: admissible — 15,285 ops/s is 4% of the loader ceiling.
- conduit-pg-aa: admissible — 15,534 ops/s is 4% of the loader ceiling.
- conduit-s3: admissible — 60,295 ops/s is 17% of the loader ceiling.
- conduit-s3-aa: admissible — 59,872 ops/s is 17% of the loader ceiling.
- connect: admissible — 86,425 ops/s is 24% of the loader ceiling.
- connect-kafka: admissible — 155,287 ops/s is 43% of the loader ceiling.
- connect-pg: admissible — 11,013 ops/s is 3% of the loader ceiling.
- connect-s3: admissible — 35,724 ops/s is 10% of the loader ceiling.

| pair | median ratio (conduit / connect) | per-round ratios |
| --- | --- | --- |
| conduit vs connect | 1.661 | 1.571, 1.688, 1.661 |
| conduit-aa vs connect | 1.652 | 1.539, 1.681, 1.652 |
| conduit-pg vs connect-pg | 1.391 | 1.406, 1.388, 1.391 |
| conduit-pg-aa vs connect-pg | 1.407 | 1.393, 1.411, 1.407 |
| conduit-s3 vs connect-s3 | 1.677 | 1.677, 1.665, 1.715 |
| conduit-s3-aa vs connect-s3 | 1.672 | 1.658, 1.672, 1.722 |
| conduit-kafka vs connect-kafka | 0.975 | 0.979, 0.935, 0.975 |
| conduit-kafka-aa vs connect-kafka | 0.979 | 0.979, 0.936, 1.000 |

A/A (conduit vs conduit-aa): per-round |delta| median 0.57%, max 2.10%
A/A (conduit-pg vs conduit-pg-aa): per-round |delta| median 1.13%, max 1.64%
A/A (conduit-s3 vs conduit-s3-aa): per-round |delta| median 0.43%, max 1.20%
A/A (conduit-kafka vs conduit-kafka-aa): per-round |delta| median 0.05%, max 2.52%
```
