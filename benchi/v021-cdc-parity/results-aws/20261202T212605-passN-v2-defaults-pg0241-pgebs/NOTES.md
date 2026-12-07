# Pass N: UNQUALIFIED

Status: **unqualified. Do not quote any rate or ratio from it.** First pass with Postgres data on EBS
(harness `a8a78314`, Postgres connector v0.24.1), but at Postgres's default checkpointing
(`max_wal_size=1GB`, `checkpoint_timeout=5min`). The loader reported `UNDERRUN` in all 36 arm rounds
(83-98% of the 175,000 ops/s target) and Postgres took WAL-triggered checkpoints in 39 rounds, so the
rounds measured the loader and full-page-write WAL, not the arms.

Kept as the evidence for the checkpoint settings in `infra/compose.yml` (#3467). Superseded by pass O,
`20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt`.

## `summarize.py` verdict

Output of `python3 -I scripts/summarize.py results-aws/20261202T212605-passN-v2-defaults-pg0241-pgebs`, unedited:

```text
| arm | n | median rate/s | min-max rate/s | spread (max-min)/median | median lag start -> end (events) | WAL MB/s | walsender CPU% | admissibility |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| conduit | 3 | 142,867 | 141,883 - 143,701 | 1.3% | 926,368 -> 4,963,371 | 216.8 | 43 | ok |
| conduit-aa | 3 | 143,096 | 142,834 - 143,252 | 0.3% | 1,116,592 -> 5,211,491 | 217.5 | 43 | ok |
| conduit-kafka | 3 | 154,487 | 153,761 - 154,660 | 0.6% | 634,133 -> 1,513,812 | 161.6 | 44 | ok |
| conduit-kafka-aa | 3 | 154,285 | 154,061 - 154,611 | 0.4% | 640,197 -> 1,523,520 | 161.3 | 44 | ok |
| conduit-pg | 3 | 12,732 | 12,616 - 12,856 | 1.9% | 1,322,891 -> 6,843,005 | 184.4 | 6 | ok |
| conduit-pg-aa | 3 | 12,742 | 12,668 - 12,764 | 0.8% | 1,370,516 -> 6,838,743 | 183.2 | 6 | ok |
| conduit-s3 | 3 | 61,051 | 60,451 - 61,187 | 1.2% | 2,516,646 -> 12,544,104 | 184.3 | 23 | ok |
| conduit-s3-aa | 3 | 61,155 | 60,783 - 61,425 | 1.0% | 2,515,688 -> 12,572,055 | 184.7 | 23 | ok |
| connect | 3 | 106,171 | 106,145 - 106,196 | 0.0% | 4,110,159 -> 8,694,424 | 193.3 | 49 | ok |
| connect-kafka | 3 | 165,274 | 164,636 - 168,145 | 2.1% | 528,835 -> 731,153 | 155.5 | 47 | ok |
| connect-pg | 3 | 9,906 | 9,767 - 10,085 | 3.2% | 1,475,357 -> 6,913,467 | 170.9 | 54 | ok |
| connect-s3 | 3 | 41,035 | 40,158 - 41,063 | 2.2% | 3,149,000 -> 13,790,000 | 175.5 | 46 | ok |
| loader-ceiling | 3 | 255,585 | 254,385 - 256,611 | 0.9% | 0 -> 0 | 266.6 | n/a | ceiling (not an arm) |

## Liveness

**UNQUALIFIED: this run is not reportable.** The questions below come before admissibility: an arm that did not run, or one the loader starved, has no number to qualify.

- the loader reported UNDERRUN in 36 round(s) (r1-conduit, r1-conduit-aa, r1-conduit-kafka, r1-conduit-kafka-aa, ...): it could not deliver the offered load, so those rounds measured the loader and not the arm.
- Postgres took a WAL- or time-triggered checkpoint in 39 round(s) (r1-conduit, r1-conduit-aa, r1-conduit-kafka, r1-conduit-kafka-aa, ...): those rounds paid for full-page writes the others did not. Raise max_wal_size or checkpoint_timeout in infra/compose.yml (README.md, "The disk limit").
- `r1-conduit`: the loader delivered 149,000/s against a target of 175,000/s (85.1%), so that round was starved.
- `r1-conduit-aa`: the loader delivered 155,200/s against a target of 175,000/s (88.7%), so that round was starved.
- `r1-conduit-kafka`: the loader delivered 168,000/s against a target of 175,000/s (96.0%), so that round was starved.
- `r1-conduit-kafka-aa`: the loader delivered 167,800/s against a target of 175,000/s (95.9%), so that round was starved.
- `r1-conduit-pg`: the loader delivered 165,600/s against a target of 175,000/s (94.6%), so that round was starved.
- `r1-conduit-pg-aa`: the loader delivered 158,800/s against a target of 175,000/s (90.7%), so that round was starved.
- `r1-conduit-s3`: the loader delivered 166,800/s against a target of 175,000/s (95.3%), so that round was starved.
- `r1-conduit-s3-aa`: the loader delivered 168,600/s against a target of 175,000/s (96.3%), so that round was starved.
- `r1-connect`: the loader delivered 167,600/s against a target of 175,000/s (95.8%), so that round was starved.
- `r1-connect-kafka`: the loader delivered 167,800/s against a target of 175,000/s (95.9%), so that round was starved.
- `r1-connect-pg`: the loader delivered 170,400/s against a target of 175,000/s (97.4%), so that round was starved.
- `r1-connect-s3`: the loader delivered 167,400/s against a target of 175,000/s (95.7%), so that round was starved.
- `r2-conduit`: the loader delivered 156,400/s against a target of 175,000/s (89.4%), so that round was starved.
- `r2-conduit-aa`: the loader delivered 145,400/s against a target of 175,000/s (83.1%), so that round was starved.
- `r2-conduit-kafka`: the loader delivered 170,600/s against a target of 175,000/s (97.5%), so that round was starved.
- `r2-conduit-kafka-aa`: the loader delivered 169,000/s against a target of 175,000/s (96.6%), so that round was starved.
- `r2-conduit-pg`: the loader delivered 166,200/s against a target of 175,000/s (95.0%), so that round was starved.
- `r2-conduit-pg-aa`: the loader delivered 160,000/s against a target of 175,000/s (91.4%), so that round was starved.
- `r2-conduit-s3`: the loader delivered 167,600/s against a target of 175,000/s (95.8%), so that round was starved.
- `r2-conduit-s3-aa`: the loader delivered 164,400/s against a target of 175,000/s (93.9%), so that round was starved.
- `r2-connect`: the loader delivered 167,600/s against a target of 175,000/s (95.8%), so that round was starved.
- `r2-connect-kafka`: the loader delivered 171,200/s against a target of 175,000/s (97.8%), so that round was starved.
- `r2-connect-pg`: the loader delivered 171,400/s against a target of 175,000/s (97.9%), so that round was starved.
- `r2-connect-s3`: the loader delivered 160,800/s against a target of 175,000/s (91.9%), so that round was starved.
- `r3-conduit`: the loader delivered 150,800/s against a target of 175,000/s (86.2%), so that round was starved.
- `r3-conduit-aa`: the loader delivered 157,800/s against a target of 175,000/s (90.2%), so that round was starved.
- `r3-conduit-kafka`: the loader delivered 166,000/s against a target of 175,000/s (94.9%), so that round was starved.
- `r3-conduit-kafka-aa`: the loader delivered 163,800/s against a target of 175,000/s (93.6%), so that round was starved.
- `r3-conduit-pg`: the loader delivered 160,000/s against a target of 175,000/s (91.4%), so that round was starved.
- `r3-conduit-pg-aa`: the loader delivered 161,800/s against a target of 175,000/s (92.5%), so that round was starved.
- `r3-conduit-s3`: the loader delivered 167,000/s against a target of 175,000/s (95.4%), so that round was starved.
- `r3-conduit-s3-aa`: the loader delivered 167,000/s against a target of 175,000/s (95.4%), so that round was starved.
- `r3-connect`: the loader delivered 166,200/s against a target of 175,000/s (95.0%), so that round was starved.
- `r3-connect-pg`: the loader delivered 166,200/s against a target of 175,000/s (95.0%), so that round was starved.
- `r3-connect-s3`: the loader delivered 166,400/s against a target of 175,000/s (95.1%), so that round was starved.

Fix the run and measure again. Do not publish any rate from this data, and do not read a missing arm as a slow one.

## Admissibility

Reported for completeness only — the liveness section above already disqualifies this run.

Measured loader ceiling (`loader-ceiling`, no CDC arm attached, flat out): **255,585 ops/s**, WAL **266.6 MB/s**. Margin 5%.

- conduit: admissible — 142,867 ops/s is 56% of the loader ceiling.
- conduit-aa: admissible — 143,096 ops/s is 56% of the loader ceiling.
- conduit-kafka: admissible — 154,487 ops/s is 60% of the loader ceiling.
- conduit-kafka-aa: admissible — 154,285 ops/s is 60% of the loader ceiling.
- conduit-pg: admissible — 12,732 ops/s is 5% of the loader ceiling.
- conduit-pg-aa: admissible — 12,742 ops/s is 5% of the loader ceiling.
- conduit-s3: admissible — 61,051 ops/s is 24% of the loader ceiling.
- conduit-s3-aa: admissible — 61,155 ops/s is 24% of the loader ceiling.
- connect: admissible — 106,171 ops/s is 42% of the loader ceiling.
- connect-kafka: admissible — 165,274 ops/s is 65% of the loader ceiling.
- connect-pg: admissible — 9,906 ops/s is 4% of the loader ceiling.
- connect-s3: admissible — 41,035 ops/s is 16% of the loader ceiling.

| pair | median ratio (conduit / connect) | per-round ratios |
| --- | --- | --- |
| conduit vs connect | 1.345 | 1.336, 1.345, 1.354 |
| conduit-aa vs connect | 1.348 | 1.348, 1.345, 1.350 |
| conduit-pg vs connect-pg | 1.285 | 1.275, 1.285, 1.292 |
| conduit-pg-aa vs connect-pg | 1.286 | 1.266, 1.286, 1.297 |
| conduit-s3 vs connect-s3 | 1.487 | 1.487, 1.473, 1.524 |
| conduit-s3-aa vs connect-s3 | 1.496 | 1.496, 1.481, 1.523 |
| conduit-kafka vs connect-kafka | 0.936 | 0.936, 0.914, 0.938 |
| conduit-kafka-aa vs connect-kafka | 0.932 | 0.932, 0.918, 0.939 |

A/A (conduit vs conduit-aa): per-round |delta| median 0.31%, max 0.85%
A/A (conduit-pg vs conduit-pg-aa): per-round |delta| median 0.41%, max 0.72%
A/A (conduit-s3 vs conduit-s3-aa): per-round |delta| median 0.55%, max 0.61%
A/A (conduit-kafka vs conduit-kafka-aa): per-round |delta| median 0.34%, max 0.39%
```
