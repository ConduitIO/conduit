# Pass M: UNQUALIFIED

Status: **unqualified. Do not quote any rate or ratio from it.** Harness `ee670bf9`, Postgres connector
v0.24.0, gp3 at 1000 MB/s / 16000 IOPS on a 50 GiB volume, Postgres data on **tmpfs**. Conduit's file
rounds filled the tmpfs: Postgres logged `No space left on device`, PANICked and restarted mid-window,
and the loader underran in those 6 rounds. Postgres also took WAL-triggered checkpoints in 39 rounds and
paid no fsync cost on tmpfs, so even the arms that ran cleanly are not comparable with pass O.

Superseded by pass O, `20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt`.

## `summarize.py` verdict

Output of `python3 -I scripts/summarize.py results-aws/20261202T173317-passM-v2-defaults-pg0240-disk1000`, unedited:

```text
| arm | n | median rate/s | min-max rate/s | spread (max-min)/median | median lag start -> end (events) | WAL MB/s | walsender CPU% | admissibility |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| conduit | 3 | 127,610 | 127,128 - 132,460 | 4.2% | 1,113,996 -> -23,290,125 | 266.0 | 91 | ok |
| conduit-aa | 3 | 143,693 | 127,723 - 143,713 | 11.1% | 1,238,239 -> -25,729,282 | 272.2 | 54 | ok |
| conduit-kafka | 3 | 147,020 | 146,761 - 147,542 | 0.5% | 729,766 -> 2,392,403 | 181.1 | 43 | ok |
| conduit-kafka-aa | 3 | 147,106 | 147,001 - 148,186 | 0.8% | 782,920 -> 2,431,852 | 183.3 | 43 | ok |
| conduit-pg | 3 | 17,031 | 16,955 - 17,098 | 0.8% | 1,405,671 -> 6,731,549 | 223.9 | 8 | ok |
| conduit-pg-aa | 3 | 17,012 | 16,951 - 17,100 | 0.9% | 1,385,509 -> 6,742,976 | 223.6 | 8 | ok |
| conduit-s3 | 3 | 60,087 | 59,738 - 60,340 | 1.0% | 2,525,939 -> 13,230,351 | 217.6 | 22 | ok |
| conduit-s3-aa | 3 | 60,163 | 60,150 - 60,291 | 0.2% | 2,527,821 -> 13,217,521 | 217.9 | 22 | ok |
| connect | 3 | 107,703 | 105,835 - 107,920 | 1.9% | 4,009,944 -> 9,361,467 | 234.8 | 50 | ok |
| connect-kafka | 3 | 171,366 | 169,140 - 175,797 | 3.9% | 522,174 -> 715,160 | 176.4 | 49 | ok |
| connect-pg | 3 | 18,774 | 18,767 - 19,166 | 2.1% | 1,322,210 -> 6,558,665 | 230.4 | 60 | ok |
| connect-s3 | 3 | 40,685 | 39,774 - 40,949 | 2.9% | 2,860,000 -> 14,280,000 | 206.5 | 48 | ok |
| loader-ceiling | 3 | 535,025 | 530,483 - 540,023 | 1.8% | 73,000 -> 0 | 887.2 | n/a | ceiling (not an arm) |

## Liveness

**UNQUALIFIED: this run is not reportable.** The questions below come before admissibility: an arm that did not run, or one the loader starved, has no number to qualify.

- the loader reported UNDERRUN in 6 round(s) (r1-conduit, r1-conduit-aa, r2-conduit, r2-conduit-aa, ...): it could not deliver the offered load, so those rounds measured the loader and not the arm.
- the disk filled (`No space left on device`) in 6 round(s) (r1-conduit, r1-conduit-aa, r2-conduit, r2-conduit-aa, ...): Postgres or a sink failed mid-window, so those counts include an outage. Find what filled (EBS volume, a tmpfs, /dev/shm) before measuring again.
- Postgres took a WAL- or time-triggered checkpoint in 39 round(s) (r1-conduit, r1-conduit-aa, r1-conduit-kafka, r1-conduit-kafka-aa, ...): those rounds paid for full-page writes the others did not. Raise max_wal_size or checkpoint_timeout in infra/compose.yml (README.md, "The disk limit").

Fix the run and measure again. Do not publish any rate from this data, and do not read a missing arm as a slow one.

## Admissibility

Reported for completeness only — the liveness section above already disqualifies this run.

Measured loader ceiling (`loader-ceiling`, no CDC arm attached, flat out): **535,025 ops/s**, WAL **887.2 MB/s**. Margin 5%.

- conduit: admissible — 127,610 ops/s is 24% of the loader ceiling.
- conduit-aa: admissible — 143,693 ops/s is 27% of the loader ceiling.
- conduit-kafka: admissible — 147,020 ops/s is 27% of the loader ceiling.
- conduit-kafka-aa: admissible — 147,106 ops/s is 27% of the loader ceiling.
- conduit-pg: admissible — 17,031 ops/s is 3% of the loader ceiling.
- conduit-pg-aa: admissible — 17,012 ops/s is 3% of the loader ceiling.
- conduit-s3: admissible — 60,087 ops/s is 11% of the loader ceiling.
- conduit-s3-aa: admissible — 60,163 ops/s is 11% of the loader ceiling.
- connect: admissible — 107,703 ops/s is 20% of the loader ceiling.
- connect-kafka: admissible — 171,366 ops/s is 32% of the loader ceiling.
- connect-pg: admissible — 18,774 ops/s is 4% of the loader ceiling.
- connect-s3: admissible — 40,685 ops/s is 8% of the loader ceiling.

| pair | median ratio (conduit / connect) | per-round ratios |
| --- | --- | --- |
| conduit vs connect | 1.206 | 1.206, 1.230, 1.178 |
| conduit-aa vs connect | 1.334 | 1.358, 1.334, 1.184 |
| conduit-pg vs connect-pg | 0.903 | 0.907, 0.892, 0.903 |
| conduit-pg-aa vs connect-pg | 0.903 | 0.906, 0.892, 0.903 |
| conduit-s3 vs connect-s3 | 1.474 | 1.468, 1.511, 1.474 |
| conduit-s3-aa vs connect-s3 | 1.482 | 1.482, 1.512, 1.469 |
| conduit-kafka vs connect-kafka | 0.861 | 0.861, 0.869, 0.835 |
| conduit-kafka-aa vs connect-kafka | 0.858 | 0.858, 0.876, 0.836 |

A/A (conduit vs conduit-aa): per-round |delta| median 7.83%, max 11.19%
A/A (conduit-pg vs conduit-pg-aa): per-round |delta| median 0.02%, max 0.11%
A/A (conduit-s3 vs conduit-s3-aa): per-round |delta| median 0.30%, max 0.92%
A/A (conduit-kafka vs conduit-kafka-aa): per-round |delta| median 0.30%, max 0.79%
```
