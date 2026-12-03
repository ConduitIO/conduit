# Pass M file rerun on 200 GiB: UNQUALIFIED

Status: **unqualified. Do not quote any rate or ratio from it.** Harness `3ed67752`, Postgres connector
v0.24.0, file arms only, on a 200 GiB gp3 volume (1192 MiB/s / 40000 IOPS), to test whether pass M's
50 GiB volume caused its failure. It failed the same way: Postgres was still on **tmpfs**, the tmpfs
filled (`No space left on device`, PANIC), and the loader underran in 6 rounds. One `conduit` round
reads 329,844/s; it is not a rate, since that round's window contains the outage. This run showed
the limit was the tmpfs, not the EBS volume (README, "The disk limit").

Superseded by pass O, `20261203T010311-passO-v2-defaults-pg0241-pgebs-ckpt`.

## `summarize.py` verdict

Output of `python3 -I scripts/summarize.py results-aws/20261202T195532-passM-file-200g-pg0240`, unedited:

```text
| arm | n | median rate/s | min-max rate/s | spread (max-min)/median | median lag start -> end (events) | WAL MB/s | walsender CPU% | admissibility |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| conduit | 3 | 128,633 | 128,255 - 329,844 | 156.7% | 1,081,402 -> -23,289,608 | 265.4 | 91 | ok |
| conduit-aa | 3 | 133,327 | 126,348 - 143,783 | 13.1% | 1,145,582 -> -24,514,751 | 270.6 | 54 | ok |
| connect | 3 | 109,098 | 104,178 - 110,332 | 5.6% | 4,103,171 -> 9,275,475 | 234.8 | 50 | ok |
| loader-ceiling | 3 | 539,651 | 538,500 - 541,391 | 0.5% | 0 -> 262,000 | 895.7 | n/a | ceiling (not an arm) |

## Liveness

**UNQUALIFIED: this run is not reportable.** The questions below come before admissibility: an arm that did not run, or one the loader starved, has no number to qualify.

- the loader reported UNDERRUN in 6 round(s) (r1-conduit, r1-conduit-aa, r2-conduit, r2-conduit-aa, ...): it could not deliver the offered load, so those rounds measured the loader and not the arm.
- the disk filled (`No space left on device`) in 6 round(s) (r1-conduit, r1-conduit-aa, r2-conduit, r2-conduit-aa, ...): Postgres or a sink failed mid-window, so those counts include an outage. Find what filled (EBS volume, a tmpfs, /dev/shm) before measuring again.
- Postgres took a WAL- or time-triggered checkpoint in 12 round(s) (r1-conduit, r1-conduit-aa, r1-connect, r1-loader-ceiling, ...): those rounds paid for full-page writes the others did not. Raise max_wal_size or checkpoint_timeout in infra/compose.yml (README.md, "The disk limit").
- `r3-conduit`: the loader delivered 0/s against a target of 175,000/s (0.0%), so that round was starved.

Fix the run and measure again. Do not publish any rate from this data, and do not read a missing arm as a slow one.

## Admissibility

Reported for completeness only — the liveness section above already disqualifies this run.

Measured loader ceiling (`loader-ceiling`, no CDC arm attached, flat out): **539,651 ops/s**, WAL **895.7 MB/s**. Margin 5%.

- conduit: admissible — 128,633 ops/s is 24% of the loader ceiling.
- conduit-aa: admissible — 133,327 ops/s is 25% of the loader ceiling.
- connect: admissible — 109,098 ops/s is 20% of the loader ceiling.

| pair | median ratio (conduit / connect) | per-round ratios |
| --- | --- | --- |
| conduit vs connect | 1.231 | 1.231, 1.166, 3.023 |
| conduit-aa vs connect | 1.208 | 1.380, 1.208, 1.158 |

A/A (conduit vs conduit-aa): per-round |delta| median 10.80%, max 161.06%
```
