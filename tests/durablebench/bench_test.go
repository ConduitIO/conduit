package durablebench

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/conduitio/conduit-commons/database"
	cbadger "github.com/conduitio/conduit-commons/database/badger"
	csqlite "github.com/conduitio/conduit-commons/database/sqlite"
	"github.com/dgraph-io/badger/v4"
	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"
)

// stateSize approximates one serialized connector instance (config plus
// position) as the persister writes it.
const stateSize = 512

// keyCounts are the connectors written per flush: one pipeline, and a busy
// instance.
var keyCounts = []int{1, 16}

// payload returns a state that differs on every call. It must: SQLite skips the
// page write when an upsert stores the bytes already in the row, so a constant
// payload would measure commits that write nothing (and so never sync).
func payload(i int) []byte {
	v := make([]byte, stateSize)
	binary.BigEndian.PutUint64(v, uint64(i)+1)
	return v
}

// BenchmarkBadger measures one persister flush (one transaction, n Sets) on
// badger v4.9.6 under the three candidate durability settings.
func BenchmarkBadger(b *testing.B) {
	for _, mode := range []string{"default(SyncWrites=false)", "SyncWrites=true", "default+db.Sync()"} {
		for _, n := range keyCounts {
			b.Run(fmt.Sprintf("%s/keys=%d", mode, n), func(b *testing.B) {
				opt := badger.DefaultOptions(b.TempDir()).WithLogger(nil)
				if mode == "SyncWrites=true" {
					opt = opt.WithSyncWrites(true)
				}
				db, err := badger.Open(opt)
				if err != nil {
					b.Fatal(err)
				}
				defer db.Close()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					txn := db.NewTransaction(true)
					for k := 0; k < n; k++ {
						if err := txn.Set([]byte(fmt.Sprintf("conn:%d", k)), payload(i)); err != nil {
							b.Fatal(err)
						}
					}
					if err := txn.Commit(); err != nil {
						b.Fatal(err)
					}
					if mode == "default+db.Sync()" {
						if err := db.Sync(); err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

// BenchmarkSQLite measures one flush on SQLite in WAL mode. NORMAL is what
// conduit-commons v0.13.1 sets (measured through the real store); FULL is the
// candidate.
func BenchmarkSQLite(b *testing.B) {
	for _, mode := range []string{"NORMAL", "FULL"} {
		for _, n := range keyCounts {
			b.Run(fmt.Sprintf("synchronous=%s/keys=%d", mode, n), func(b *testing.B) {
				ctx := context.Background()
				if mode == "NORMAL" {
					db, err := csqlite.New(ctx, zerolog.Nop(), b.TempDir(), "conduit_kv_store")
					if err != nil {
						b.Fatal(err)
					}
					defer db.Close()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						commitCommons(b, db, n, payload(i))
					}
					return
				}
				raw := openRawSQLite(b, mode)
				defer raw.Close()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					tx, err := raw.BeginTx(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					for k := 0; k < n; k++ {
						if _, err := tx.ExecContext(ctx,
							`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
							fmt.Sprintf("conn:%d", k), payload(i)); err != nil {
							b.Fatal(err)
						}
					}
					if err := tx.Commit(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkCommonsBadger is the shipped badger store (no fsync), for comparison
// with the raw default above: the wrapper's own overhead must not be the story.
func BenchmarkCommonsBadger(b *testing.B) {
	for _, n := range keyCounts {
		b.Run(fmt.Sprintf("keys=%d", n), func(b *testing.B) {
			db, err := cbadger.New(zerolog.Nop(), b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				commitCommons(b, db, n, payload(i))
			}
		})
	}
}

func commitCommons(b *testing.B, db database.DB, n int, v []byte) {
	b.Helper()
	tx, txCtx, err := db.NewTransaction(context.Background(), true)
	if err != nil {
		b.Fatal(err)
	}
	defer tx.Discard()
	for k := 0; k < n; k++ {
		if err := db.Set(txCtx, fmt.Sprintf("conn:%d", k), v); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
}

// openRawSQLite mirrors conduit-commons' sqlite DSN (WAL, immediate txlock)
// with a different synchronous setting.
func openRawSQLite(b *testing.B, synchronous string) *sql.DB {
	b.Helper()
	v := url.Values{}
	v.Add("_pragma", "journal_mode(WAL)")
	v.Add("_pragma", "synchronous("+synchronous+")")
	v.Add("_pragma", "temp_store(MEMORY)")
	v.Add("_pragma", "busy_timeout(10000)")
	v.Add("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: filepath.Join(b.TempDir(), "db.sqlite"), RawQuery: v.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		b.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE kv(key TEXT PRIMARY KEY, value BLOB)`); err != nil {
		b.Fatal(err)
	}
	// Fail rather than benchmark a setting that was not applied.
	var got string
	if err := db.QueryRow(`PRAGMA synchronous`).Scan(&got); err != nil {
		b.Fatal(err)
	}
	want := map[string]string{"NORMAL": "1", "FULL": "2"}[synchronous]
	if got != want {
		b.Fatalf("PRAGMA synchronous = %s, want %s (%s)", got, want, synchronous)
	}
	return db
}
