// Copyright © 2026 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package conduit

import (
	"context"
	"fmt"
	"strings"

	"github.com/conduitio/conduit-commons/database/badger"
	"github.com/conduitio/conduit-commons/database/sqlite"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// State store durability (issue #3470, docs/design-documents/
// 20261202-durable-state-commits.md, docs/operations/durable-state-commits.md).
//
// The persister releases an upstream ack after a store commit returns, so a
// commit that returns must be on stable storage. The conduit-commons badger and
// SQLite stores do that by default (v0.13.2 on the v0.13 line, v0.14.0 and
// later) and db.allowUnsyncedCommits is the one named opt-out. Postgres is
// durable unless the server is configured otherwise, which is checked at startup.

const (
	// AllowUnsyncedCommitsKey is the config path of the opt-out.
	AllowUnsyncedCommitsKey = "db.allowUnsyncedCommits"

	badgerPathKey      = "db.badger.path"
	postgresConnStrKey = "db.postgres.connection-string"
	durabilityDocsPath = "docs/operations/durable-state-commits.md"

	// badgerDurabilityCode is the code conduit-commons puts in
	// badger.ErrDurabilityUnsupported's text.
	badgerDurabilityCode = "BADGER_DURABILITY_UNSUPPORTED"

	syncCommitRemoteWrite = "remote_write"
)

// Seams for the store constructors, so a test can observe the options the
// runtime passes without a power cut.
var (
	newBadgerStore = badger.New
	newSQLiteStore = sqlite.New

	// checkPostgres is checkPostgresDurable; a test replaces it to model a server
	// without running one.
	checkPostgres = checkPostgresDurable
)

// badgerStoreOptions returns the options for the badger store. With none, the
// store commits durably (conduit-commons v0.13.2 on this release line). The
// only way to get another behavior is db.allowUnsyncedCommits.
func badgerStoreOptions(cfg Config) []badger.Option {
	// Invariants 1, 2 and 3: durable commits are the default; the opt-out is
	// explicit and named.
	// guard: runtime-store-durable-by-default tests=^TestRuntime_StoreOpensDurable$
	if cfg.DB.AllowUnsyncedCommits {
		return []badger.Option{badger.AllowUnsyncedCommits()}
	}
	return nil
}

// sqliteStoreOptions is badgerStoreOptions for SQLite.
func sqliteStoreOptions(cfg Config) []sqlite.Option {
	// Invariants 1, 2 and 3: see badgerStoreOptions.
	// guard: runtime-sqlite-durable-by-default tests=^TestRuntime_StoreOpensDurable$
	if cfg.DB.AllowUnsyncedCommits {
		return []sqlite.Option{sqlite.AllowUnsyncedCommits()}
	}
	return nil
}

// logStoreDurability logs the store's effective durability at startup, and a
// loud warning when the operator opted out of durable commits.
func logStoreDurability(cfg Config, logger log.CtxLogger) {
	ctx := context.Background()
	switch cfg.DB.Type {
	case DBTypeBadger, DBTypeSQLite:
		if cfg.DB.AllowUnsyncedCommits {
			logger.Warn(ctx).
				Str("setting", AllowUnsyncedCommitsKey).
				Str("db_type", cfg.DB.Type).
				Msg("UNSAFE: " + AllowUnsyncedCommitsKey + " is set. State commits survive a process crash but NOT a power loss, " +
					"kernel panic or hypervisor reset. After one, Conduit can restart from a position older than the one it already " +
					"acknowledged upstream, and a source that cannot replay below its acknowledged point loses the records in between. " +
					"Do not use it for production data (see " + durabilityDocsPath + ")")
			return
		}
		logger.Info(ctx).
			Str("db_type", cfg.DB.Type).
			Msg("state store commits are durable (" + durabilityLabel(cfg.DB.Type) + ")")
	case DBTypePostgres:
		if cfg.DB.AllowUnsyncedCommits {
			logger.Warn(ctx).
				Str("setting", AllowUnsyncedCommitsKey).
				Msg(AllowUnsyncedCommitsKey + " has no effect with db.type=postgres; durability follows the server's fsync and synchronous_commit settings, which Conduit checks at startup")
		}
	}
}

func durabilityLabel(dbType string) string {
	if dbType == DBTypeSQLite {
		return "sqlite: synchronous=FULL"
	}
	return "badger: sync_writes=true"
}

// storeDurabilityError turns a badger durability refusal into a coded,
// actionable startup error. Any other error is returned unchanged.
func storeDurabilityError(cfg Config, err error) error {
	if !cerrors.Is(err, badger.ErrDurabilityUnsupported) {
		return err
	}
	ce := conduiterr.Wrap(conduiterr.CodeStoreDurabilityUnsupported,
		fmt.Sprintf("[%s] the state store directory %q does not support F_FULLFSYNC, so a commit cannot be made durable across a power loss: %v",
			badgerDurabilityCode, cfg.DB.Badger.Path, err), err)
	ce.ConfigPath = badgerPathKey
	ce.Suggestion = "set " + badgerPathKey + " to a directory on a local volume (APFS on macOS), or set " + AllowUnsyncedCommitsKey +
		"=true to accept losing recent commits on a power loss (unsafe; see " + durabilityDocsPath + ")"
	return ce
}

// postgresDurabilityError returns a coded error when the Postgres server's
// settings let a commit return before its WAL is flushed to local stable
// storage, and nil when they do not. fsync=off breaks the contract regardless
// of synchronous_commit; of synchronous_commit, on, local, remote_write and
// remote_apply all flush the local WAL before the commit returns. Anything
// else, including a value this function does not know, is refused: it cannot
// be shown to be safe.
func postgresDurabilityError(fsync, synchronousCommit string) error {
	fsync = strings.ToLower(strings.TrimSpace(fsync))
	synchronousCommit = strings.ToLower(strings.TrimSpace(synchronousCommit))

	var setting, fix string
	switch {
	case fsync != "on":
		setting = "fsync=" + fsync
		fix = "set fsync = on in postgresql.conf (or ALTER SYSTEM SET fsync = on) and reload the server"
	case !isLocalFlushCommit(synchronousCommit):
		setting = "synchronous_commit=" + synchronousCommit
		fix = "set synchronous_commit to on, local, remote_write or remote_apply, and remove any ALTER ROLE or ALTER DATABASE override of it"
	default:
		return nil
	}
	ce := conduiterr.New(conduiterr.CodeStoreNotDurable,
		fmt.Sprintf("the Postgres state store server reports %s, so a commit can be lost on a server crash or power loss after Conduit acknowledged the record upstream", setting))
	ce.ConfigPath = postgresConnStrKey
	ce.Suggestion = fix + " (see " + durabilityDocsPath + ")"
	return ce
}

func isLocalFlushCommit(v string) bool {
	switch v {
	case "on", "local", syncCommitRemoteWrite, "remote_apply":
		return true
	}
	return false
}

// checkPostgresDurable reads fsync and synchronous_commit from the server
// connString points at, on a connection configured exactly like the store's
// pool (so a role or database default of synchronous_commit is what is read),
// and refuses when they are not durable. A per-session SET made later by other
// code is not visible; Conduit issues none.
//
// It runs before the store is created so a refusal leaves no table behind.
//
// On success it returns the settings it read, for the startup log line.
func checkPostgresDurable(ctx context.Context, connString string) (postgresSettings, error) {
	cfg, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return postgresSettings{}, cerrors.Errorf("could not parse connection string: %w", err)
	}
	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig)
	if err != nil {
		return postgresSettings{}, cerrors.Errorf("could not connect to postgres: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	var fsync, syncCommit string
	err = conn.QueryRow(ctx, "SELECT current_setting('fsync'), current_setting('synchronous_commit')").Scan(&fsync, &syncCommit)
	if err != nil {
		return postgresSettings{}, cerrors.Errorf("could not read postgres durability settings: %w", err)
	}
	st := postgresSettings{Fsync: strings.ToLower(strings.TrimSpace(fsync)), SynchronousCommit: strings.ToLower(strings.TrimSpace(syncCommit))}
	return st, postgresDurabilityError(fsync, syncCommit)
}

// postgresSettings are the durability settings read from the Postgres server.
type postgresSettings struct {
	Fsync, SynchronousCommit string
}

// logPostgresDurability logs the server's effective durability at startup
// (design, Observability), after the check accepted it.
func logPostgresDurability(st postgresSettings, logger log.CtxLogger) {
	logger.Info(context.Background()).
		Str("db_type", DBTypePostgres).
		Str("fsync", st.Fsync).
		Str("synchronous_commit", st.SynchronousCommit).
		Msg("state store commits are durable (postgres: synchronous_commit=" + st.SynchronousCommit + ", fsync=" + st.Fsync + ")")
}
