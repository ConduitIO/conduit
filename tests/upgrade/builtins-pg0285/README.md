# Built-in postgres v0.28.5 upgrade test (2026-12-22)

The test behind the built-in Postgres connector bump from v0.28.4 to v0.28.5
([`conduit-connector-postgres#558`](https://github.com/ConduitIO/conduit-connector-postgres/pull/558): slot and
publication ownership, #557 and #511). v0.28.5 creates a source's replication slot only on the start Conduit announces
with the "created" lifecycle event, so this test checks that Conduit delivers that event to the built-in plugin, and
what happens on the paths where it does not. It runs the build before the bump, the build after it, the build after
again, the build before again (the rollback) and the build after again, on one data directory, with a real Postgres 17.
It is a manual release check, not part of CI.

## What it does

`run.sh` starts Postgres (`compose.yml`, compose project `upgpg`, port 56851) and Conduit on ports 56861 (HTTP) and
56862 (gRPC). Every pipeline reads one table with `cdcMode: logrepl` into a file sink, and is created through the HTTP
API (`pgu.py`): a pipeline provisioned from a config file cannot be deleted through the API, and deleting sources is
part of the test.

| Pipeline | Built | What it checks |
| --- | --- | --- |
| `pa` | old | resumes on v0.28.5 from a v0.28.4 position with no setting; rollback and forward again; its delete drops its slot |
| `pu` | old, no record acked | refused with `postgres.source.slot_owned_elsewhere` on v0.28.5 (its slot has no owner mark); runs after one start with `logrepl.allowSlotTakeover: true`, and after the setting is removed |
| `pn` | new | gets "created": snapshot and CDC flow, no `start_position_lost`; survives a SIGTERM restart; its delete drops its slot |
| `pd` | new, same settings as `pn` (slot and publication), started while `pn` is stopped | refused with `postgres.source.slot_owned_elsewhere` because the slot's owner mark is `pn`'s, not because the slot is busy; deleting it keeps `pn`'s slot and publication (`postgres.cleanup.slot_kept`, same reason); `pn` then resumes with the rows written meanwhile |
| `pm` | new, publication made by hand without its table | refused with `postgres.source.publication_mismatch`; after the publication is fixed, refused with `postgres.source.start_position_lost` (Conduit recorded the failed first start, so no second "created"); runs once the pipeline is recreated |
| `pz` | new, no record acked | restarts after a SIGTERM with no position on the slot its first start created, and delivers |

After each step every sink must hold exactly the expected ids: no gap and no duplicate.

## Running it

```sh
git worktree add --detach ../before <commit before the bump>
(cd ../before && go build -o ../conduit-old ./cmd/conduit)
go build -o ../conduit-new ./cmd/conduit

CONDUIT_OLD=$PWD/../conduit-old CONDUIT_NEW=$PWD/../conduit-new WORK=/tmp/upgpg tests/upgrade/builtins-pg0285/run.sh
```

`CONDUIT_OLD` can also be a v0.23.0 build (postgres v0.26.0), the release users upgrade from. `run.sh` prints
`PASS`/`FAIL` lines, writes them to `$WORK/results.txt` with one server log per phase, exits 1 if a check failed, and
removes the compose project (`docker compose -p upgpg down -v`) on exit.

Needs Docker and Python 3.
