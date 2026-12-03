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

//go:build integration

package conduit

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/jackc/pgx/v5"
	"github.com/matryer/is"
)

// The Postgres durability check against a real server (issue #3470).
//
// CONDUIT_TEST_POSTGRES_URL is the server (default: the one in
// test/compose-postgres.yaml). The fsync=off case needs a server started with
// `-c fsync=off`, because fsync cannot be set per database or role; it runs
// only when CONDUIT_TEST_POSTGRES_FSYNC_OFF_URL names one.

var dbSeq atomic.Int64

func integrationPostgresURL() string {
	if u := os.Getenv("CONDUIT_TEST_POSTGRES_URL"); u != "" {
		return u
	}
	return "postgres://meroxauser:meroxapass@localhost:5432/meroxadb?sslmode=disable"
}

// withDatabase creates a throwaway database on the server, applies setSQL to
// it (a role or database default, as an operator would), and returns a
// connection string for it.
func withDatabase(t *testing.T, serverURL, setting string) string {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()

	admin, err := pgx.Connect(ctx, serverURL)
	is.NoErr(err)
	defer admin.Close(ctx)

	base := strings.ToLower(strings.NewReplacer("/", "_", " ", "_", "=", "_").Replace(t.Name()))
	if len(base) > 40 {
		base = base[:40]
	}
	name := fmt.Sprintf("durability_%s_%d", base, dbSeq.Add(1))
	_, err = admin.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %q", name))
	is.NoErr(err)
	_, err = admin.Exec(ctx, fmt.Sprintf("CREATE DATABASE %q", name))
	is.NoErr(err)
	t.Cleanup(func() {
		c, err := pgx.Connect(ctx, serverURL)
		if err == nil {
			_, _ = c.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %q", name))
			c.Close(ctx)
		}
	})
	if setting != "" {
		_, err = admin.Exec(ctx, fmt.Sprintf("ALTER DATABASE %q SET %s", name, setting))
		is.NoErr(err)
	}

	u, err := url.Parse(serverURL)
	is.NoErr(err)
	u.Path = "/" + name
	return u.String()
}

func TestCheckPostgresDurable_RealServer(t *testing.T) {
	server := integrationPostgresURL()

	t.Run("server defaults pass", func(t *testing.T) {
		is := is.New(t)
		st, err := checkPostgresDurable(context.Background(), withDatabase(t, server, ""))
		is.NoErr(err)
		is.Equal(st.Fsync, "on")
		is.Equal(st.SynchronousCommit, "on")
	})
	for _, v := range []string{"on", "local", syncCommitRemoteWrite, "remote_apply"} {
		t.Run("synchronous_commit="+v+" passes", func(t *testing.T) {
			is := is.New(t)
			st, err := checkPostgresDurable(context.Background(), withDatabase(t, server, "synchronous_commit = "+v))
			is.NoErr(err)
			is.Equal(st.SynchronousCommit, v)
		})
	}
	t.Run("database default synchronous_commit=off is refused", func(t *testing.T) {
		is := is.New(t)
		_, err := checkPostgresDurable(context.Background(), withDatabase(t, server, "synchronous_commit = off"))
		is.True(err != nil)
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, conduiterr.CodeStoreNotDurable)
		is.True(strings.Contains(err.Error(), "synchronous_commit=off"))
	})
	t.Run("fsync=off is refused", func(t *testing.T) {
		off := os.Getenv("CONDUIT_TEST_POSTGRES_FSYNC_OFF_URL")
		if off == "" {
			t.Skip("CONDUIT_TEST_POSTGRES_FSYNC_OFF_URL not set (needs a server started with -c fsync=off)")
		}
		is := is.New(t)
		_, err := checkPostgresDurable(context.Background(), off)
		is.True(err != nil)
		ce, ok := conduiterr.Get(err)
		is.True(ok)
		is.Equal(ce.Code, conduiterr.CodeStoreNotDurable)
		is.True(strings.Contains(err.Error(), "fsync=off"))
	})
}

// TestOpenStore_PostgresDurability_RealServerCreatesNothingWhenRefused runs
// OpenStore against a server whose database default is synchronous_commit=off:
// startup is refused and the store's table is not created.
func TestOpenStore_PostgresDurability_RealServerCreatesNothingWhenRefused(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	connStr := withDatabase(t, integrationPostgresURL(), "synchronous_commit = off")

	cfg := DefaultConfigWithBasePath(t.TempDir())
	cfg.DB.Type = DBTypePostgres
	cfg.DB.Postgres.ConnectionString = connStr

	_, err := OpenStore(ctx, cfg, log.Nop())
	is.True(err != nil)
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, conduiterr.CodeStoreNotDurable)

	conn, err := pgx.Connect(ctx, connStr)
	is.NoErr(err)
	defer conn.Close(ctx)
	var exists bool
	is.NoErr(conn.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", cfg.DB.Postgres.Table).Scan(&exists))
	is.True(!exists)

	// And a durable database opens.
	cfg.DB.Postgres.ConnectionString = withDatabase(t, integrationPostgresURL(), "")
	db, err := OpenStore(ctx, cfg, log.Nop())
	is.NoErr(err)
	is.NoErr(db.Close())
}
