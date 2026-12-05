# Durable state commits

Conduit releases an upstream acknowledgement (a Postgres slot advancing, a Kafka offset committing)
only after the position it covers has been committed to the state store. For that to hold across a
power loss and not only a process crash, the commit has to be on stable storage when it returns.
Design:
[`20261202-durable-state-commits.md`](../design-documents/20261202-durable-state-commits.md), issue #3470.

Durable commits are the default from v0.22.1 (backported, `conduit-commons` v0.13.2) and from v0.23
(`conduit-commons` v0.14.0). Earlier releases, including v0.22.0, open badger and SQLite non-durably and
have none of the setting, the error codes or the Postgres check below.

## Symptom

Conduit does not start. Two refusals, both raised while the store opens, before any pipeline runs,
so no position was written and nothing is lost.

**Badger (the default store) on macOS**, error code `store.durability_unsupported`, config path
`db.badger.path`:

```text
failed to create a DB instance: [BADGER_DURABILITY_UNSUPPORTED] the state store directory "<data directory>" does not support F_FULLFSYNC, so a commit cannot be made durable across a power loss: ...
```

`BADGER_DURABILITY_UNSUPPORTED` is `ErrDurabilityUnsupported` from the `conduit-commons` badger store.

**Postgres** (`db.type: postgres`), error code `store.not_durable`, config path
`db.postgres.connection-string`. The message names the setting the server reported:

```text
failed to create a DB instance: the Postgres state store server reports fsync=off, so a commit can be lost on a server crash or power loss after Conduit acknowledged the record upstream
failed to create a DB instance: the Postgres state store server reports synchronous_commit=off, so a commit can be lost on a server crash or power loss after Conduit acknowledged the record upstream
```

With `--json` both carry the code, the config path and a suggestion.

## Diagnosis

### Badger, `store.durability_unsupported`

On macOS, badger's own sync does not flush the drive's write cache. The store therefore issues
`fcntl(F_FULLFSYNC)` after every commit, and probes once at open that the data directory's volume
supports it. A volume that does not (for example a network share such as SMB, or some FUSE
mounts) fails the probe. Falling back to a plain `fsync` would not be power-loss durable on macOS,
so the store refuses to open instead.

Check where `db.badger.path` points:

```sh
df <db.badger.path>
mount | grep <filesystem from df>
```

A local APFS volume supports `F_FULLFSYNC`. The error is not raised on Linux, where badger's sync
reaches stable storage.

### Postgres, `store.not_durable`

Conduit reads `fsync` and `synchronous_commit` on a connection built from
`db.postgres.connection-string`, so a role or database default is what it sees:

```sql
SELECT current_setting('fsync'), current_setting('synchronous_commit');
SELECT setdatabase::regdatabase, setrole::regrole, setconfig FROM pg_db_role_setting;
```

`fsync=off` is refused whatever `synchronous_commit` says (the WAL is never flushed). Of
`synchronous_commit`, `on`, `local`, `remote_write` and `remote_apply` pass, because each flushes the
local WAL before the commit returns; `off` and any value Conduit does not know are refused.

## Remediation

### Badger

- Move the data directory to a local volume (APFS on the internal or an attached disk) and set
  `db.badger.path` to it. Copy the directory with Conduit stopped.
- Or set `db.allowUnsyncedCommits: true` to pass
  `AllowUnsyncedCommits()` to the store. **Know the risk:** a commit then survives a process
  crash but not a power loss, kernel panic or hypervisor reset. After one, Conduit can restart from
  a position older than the one it already acknowledged upstream, and a source that cannot replay
  below its acknowledged point (Postgres logical replication, Kafka past retention) loses the
  records in between. Conduit logs a warning at every start while the setting is on. Do not use it
  for production data.

### Postgres

Fix the server, not Conduit. There is no Conduit setting that bypasses this check, and
`db.allowUnsyncedCommits` has no effect with `db.type: postgres` (Conduit logs a warning if it is set).

- `fsync=off`: set `fsync = on` in `postgresql.conf` (or `ALTER SYSTEM SET fsync = on`) and reload.
- `synchronous_commit=off`: set it to `on`, `local`, `remote_write` or `remote_apply`, and remove any
  `ALTER ROLE ... SET` or `ALTER DATABASE ... SET` override that the query above shows.

## Storage that does not flush when asked

Conduit cannot detect a disk, hypervisor or filesystem that acknowledges a flush it has not done
(a volatile write cache without a battery or capacitor, `nobarrier` mounts, some virtual disks and
network block devices). On such storage no setting makes a commit durable. For a production state
store use storage whose flush is honoured, and for Postgres as the state store keep `fsync=on` and
`synchronous_commit` at `on`, `local`, `remote_write` or `remote_apply`; Conduit refuses to start
against a Postgres with `fsync=off` or `synchronous_commit=off`.

Conduit logs the store's effective durability on every start (`state store commits are durable
(badger: sync_writes=true)`), and, with `db.allowUnsyncedCommits` on, an `UNSAFE` warning.
