# Durable state commits

Conduit releases an upstream acknowledgement (a Postgres slot advancing, a Kafka offset committing)
only after the position it covers has been committed to the state store. For that to hold across a
power loss and not only a process crash, the commit has to be on stable storage when it returns.
Design:
[`20261202-durable-state-commits.md`](../design-documents/20261202-durable-state-commits.md), issue #3470.

**This entry takes effect when the Conduit bump to the `conduit-commons` release carrying
`conduit-commons` PR 372 lands.** Until then the badger and SQLite stores commit without waiting for
stable storage, and neither the error code nor the setting below exists in a shipped release.

## Symptom

Conduit does not start, with `db.type` set to badger (the default) on macOS, and the error carries
the code `BADGER_DURABILITY_UNSUPPORTED`:

```text
badger: [BADGER_DURABILITY_UNSUPPORTED] ...: <data directory> does not support F_FULLFSYNC ...
```

The error is `ErrDurabilityUnsupported` from the `conduit-commons` badger store. It is raised when
the store opens, before any pipeline runs, so no position was written and nothing is lost.

## Diagnosis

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

## Remediation

- Move the data directory to a local volume (APFS on the internal or an attached disk) and set
  `db.badger.path` to it. Copy the directory with Conduit stopped.
- Or set `db.allowUnsyncedCommits: true` to pass
  `AllowUnsyncedCommits()` to the store. **Know the risk:** a commit then survives a process
  crash but not a power loss, kernel panic or hypervisor reset. After one, Conduit can restart from
  a position older than the one it already acknowledged upstream, and a source that cannot replay
  below its acknowledged point (Postgres logical replication, Kafka past retention) loses the
  records in between. Conduit logs a warning at every start while the setting is on. Do not use it
  for production data.

## Storage that does not flush when asked

Conduit cannot detect a disk, hypervisor or filesystem that acknowledges a flush it has not done
(a volatile write cache without a battery or capacitor, `nobarrier` mounts, some virtual disks and
network block devices). On such storage no setting makes a commit durable. For a production state
store use storage whose flush is honoured, and for Postgres as the state store keep `fsync=on` and
`synchronous_commit` at `on`, `local`, `remote_write` or `remote_apply`; Conduit refuses to start
against a Postgres with `fsync=off` or `synchronous_commit=off`.
