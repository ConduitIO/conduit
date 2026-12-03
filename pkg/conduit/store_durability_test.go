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
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/database/badger"
	"github.com/conduitio/conduit-commons/database/sqlite"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

// Tests for #3470 (docs/design-documents/20261202-durable-state-commits.md).

// recordStoreOptions replaces the store constructors with ones that record how
// many options the runtime passed, and restores them when the test ends.
func recordStoreOptions(t *testing.T) (badgerOpts, sqliteOpts *int) {
	t.Helper()
	badgerOpts, sqliteOpts = new(int), new(int)
	oldB, oldS := newBadgerStore, newSQLiteStore
	t.Cleanup(func() { newBadgerStore, newSQLiteStore = oldB, oldS })
	*badgerOpts, *sqliteOpts = -1, -1
	newBadgerStore = func(_ zerolog.Logger, _ string, opts ...badger.Option) (*badger.DB, error) {
		*badgerOpts = len(opts)
		return nil, nil
	}
	newSQLiteStore = func(_ context.Context, _ zerolog.Logger, _, _ string, opts ...sqlite.Option) (*sqlite.DB, error) {
		*sqliteOpts = len(opts)
		return nil, nil
	}
	return badgerOpts, sqliteOpts
}

// TestRuntime_StoreOpensDurable: the stores the runtime opens commit durably
// unless db.allowUnsyncedCommits is set, and that key is the only way to get
// the other behavior. Durable is the conduit-commons default, so the runtime
// passes no option; the opt-out passes exactly AllowUnsyncedCommits.
func TestRuntime_StoreOpensDurable(t *testing.T) {
	for _, dbType := range []string{DBTypeBadger, DBTypeSQLite} {
		for _, allow := range []bool{false, true} {
			t.Run(dbType+"/allow="+boolName(allow), func(t *testing.T) {
				is := is.New(t)
				badgerOpts, sqliteOpts := recordStoreOptions(t)

				cfg := DefaultConfigWithBasePath(t.TempDir())
				cfg.DB.Type = dbType
				cfg.DB.AllowUnsyncedCommits = allow
				_, err := OpenStore(context.Background(), cfg, log.Nop())
				is.NoErr(err)

				want := 0
				if allow {
					want = 1
				}
				if dbType == DBTypeBadger {
					is.Equal(*badgerOpts, want)
					is.Equal(*sqliteOpts, -1)
				} else {
					is.Equal(*sqliteOpts, want)
					is.Equal(*badgerOpts, -1)
				}
			})
		}
	}
}

func boolName(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// TestOpenStore_RealStoresOpenWithAndWithoutOptOut opens the real badger and
// SQLite stores both ways, so a commons option the runtime passes is accepted.
func TestOpenStore_RealStoresOpenWithAndWithoutOptOut(t *testing.T) {
	for _, dbType := range []string{DBTypeBadger, DBTypeSQLite} {
		for _, allow := range []bool{false, true} {
			t.Run(dbType+"/allow="+boolName(allow), func(t *testing.T) {
				is := is.New(t)
				cfg := DefaultConfigWithBasePath(t.TempDir())
				cfg.DB.Type = dbType
				cfg.DB.Badger.Path = filepath.Join(t.TempDir(), "badger")
				cfg.DB.SQLite.Path = filepath.Join(t.TempDir(), "conduit.sqlite")
				cfg.DB.AllowUnsyncedCommits = allow
				db, err := OpenStore(context.Background(), cfg, log.Nop())
				is.NoErr(err)
				is.NoErr(db.Set(context.Background(), "k", []byte("v")))
				is.NoErr(db.Close())
			})
		}
	}
}

// TestStartup_LogsDurabilityAndLoudOptOutWarning: the default start says the
// commits are durable; the opt-out is logged at warn, every start.
func TestStartup_LogsDurabilityAndLoudOptOutWarning(t *testing.T) {
	for _, dbType := range []string{DBTypeBadger, DBTypeSQLite} {
		t.Run(dbType, func(t *testing.T) {
			is := is.New(t)
			recordStoreOptions(t)

			var buf bytes.Buffer
			logger := log.New(zerolog.New(&buf))
			cfg := DefaultConfigWithBasePath(t.TempDir())
			cfg.DB.Type = dbType

			_, err := OpenStore(context.Background(), cfg, logger)
			is.NoErr(err)
			is.True(strings.Contains(buf.String(), "state store commits are durable"))
			is.True(!strings.Contains(buf.String(), "UNSAFE"))

			buf.Reset()
			cfg.DB.AllowUnsyncedCommits = true
			_, err = OpenStore(context.Background(), cfg, logger)
			is.NoErr(err)
			is.True(strings.Contains(buf.String(), `"level":"warn"`))
			is.True(strings.Contains(buf.String(), "UNSAFE"))
			is.True(strings.Contains(buf.String(), AllowUnsyncedCommitsKey))
			is.True(!strings.Contains(buf.String(), "state store commits are durable"))
		})
	}
}

// TestOpenStore_BadgerDurabilityUnsupported: the commons refusal reaches the
// operator as a coded error with the config path and the fix.
func TestOpenStore_BadgerDurabilityUnsupported(t *testing.T) {
	is := is.New(t)
	old := newBadgerStore
	t.Cleanup(func() { newBadgerStore = old })
	newBadgerStore = func(zerolog.Logger, string, ...badger.Option) (*badger.DB, error) {
		return nil, cerrors.Errorf("/Volumes/share/conduit.db does not support F_FULLFSYNC: %w", badger.ErrDurabilityUnsupported)
	}

	cfg := DefaultConfigWithBasePath(t.TempDir())
	cfg.DB.Type = DBTypeBadger
	cfg.DB.Badger.Path = "/Volumes/share/conduit.db"
	_, err := OpenStore(context.Background(), cfg, log.Nop())
	is.True(err != nil)

	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, conduiterr.CodeStoreDurabilityUnsupported)
	is.Equal(ce.ConfigPath, "db.badger.path")
	is.True(strings.Contains(err.Error(), "BADGER_DURABILITY_UNSUPPORTED"))
	is.True(strings.Contains(err.Error(), "/Volumes/share/conduit.db"))
	is.True(strings.Contains(ce.Suggestion, "local volume"))
	is.True(strings.Contains(ce.Suggestion, "db.allowUnsyncedCommits"))
	is.True(cerrors.Is(err, badger.ErrDurabilityUnsupported)) // the commons error stays reachable
}

// TestOpenStore_PostgresDurability_RefusesBeforeCreatingStore: a server that
// reports non-durable settings stops startup with a coded error, and nothing
// is created on it (postgres.New would create the table). Postgres has no
// opt-out: db.allowUnsyncedCommits does not bypass the check.
func TestOpenStore_PostgresDurability_RefusesBeforeCreatingStore(t *testing.T) {
	is := is.New(t)
	old := checkPostgres
	t.Cleanup(func() { checkPostgres = old })
	checkPostgres = func(context.Context, string) (postgresSettings, error) {
		return postgresSettings{}, postgresDurabilityError("off", "on")
	}

	for _, allow := range []bool{false, true} {
		cfg := DefaultConfigWithBasePath(t.TempDir())
		cfg.DB.Type = DBTypePostgres
		// Not reachable: if the refusal did not stop startup the error would be
		// a connection failure, not the coded one.
		cfg.DB.Postgres.ConnectionString = "postgres://nobody@127.0.0.1:1/none"
		cfg.DB.AllowUnsyncedCommits = allow

		_, err := OpenStore(context.Background(), cfg, log.Nop())
		is.True(err != nil)
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, conduiterr.CodeStoreNotDurable)
		is.Equal(ce.ConfigPath, "db.postgres.connection-string")
		is.True(strings.Contains(err.Error(), "fsync=off"))
		is.True(strings.Contains(ce.Suggestion, "fsync = on"))
	}
}

func TestPostgresDurabilityError(t *testing.T) {
	tests := []struct {
		fsync, syncCommit string
		wantRefused       string // text the error names, "" for accepted
	}{
		{"on", "on", ""},
		{"on", "local", ""},
		{"on", syncCommitRemoteWrite, ""},
		{"on", "remote_apply", ""},
		{"ON", " On ", ""},
		{"off", "on", "fsync=off"},
		{"off", "off", "fsync=off"},
		{"on", "off", "synchronous_commit=off"},
		{"on", "", "synchronous_commit="},
		{"on", "something_new", "synchronous_commit=something_new"},
		{"", "on", "fsync="},
	}
	for _, tc := range tests {
		t.Run(tc.fsync+"/"+tc.syncCommit, func(t *testing.T) {
			is := is.New(t)
			err := postgresDurabilityError(tc.fsync, tc.syncCommit)
			if tc.wantRefused == "" {
				is.NoErr(err)
				return
			}
			is.True(err != nil)
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, conduiterr.CodeStoreNotDurable)
			is.True(strings.Contains(err.Error(), tc.wantRefused))
			is.True(ce.Suggestion != "")
		})
	}
}

// TestPostgresStartup_LogsEffectiveDurability: a server the check accepts is
// reported in the startup log, as the design's Observability section lists.
func TestPostgresStartup_LogsEffectiveDurability(t *testing.T) {
	is := is.New(t)
	var buf bytes.Buffer
	logPostgresDurability(postgresSettings{Fsync: "on", SynchronousCommit: syncCommitRemoteWrite}, log.New(zerolog.New(&buf)))
	is.True(strings.Contains(buf.String(), "postgres: synchronous_commit=remote_write, fsync=on"))
	is.True(strings.Contains(buf.String(), `"level":"info"`))
}
