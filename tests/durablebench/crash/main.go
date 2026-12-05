// Command crash is the writer and verifier for the power-loss reproduction in
// crash.sh (design document 20261202-durable-state-commits.md, issue #3470).
//
// "write" commits an increasing position to a store, and only after the commit
// returned appends the same position to an ack log on a different, healthy
// filesystem and syncs it. That is the persister's order: the source's upstream
// ack is released after the state commit (pkg/connector/persister.go
// flushNow, pkg/connector/source.go onPersistFlushed), and the ack log stands
// for the upstream system, which keeps the ack across our crash.
//
// "verify" reopens the store after the simulated power loss and prints the
// restored position and the last acked one. restored < acked is a lost
// record range: the upstream already discarded it and Conduit would resume
// below it.
package main

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/conduitio/conduit-commons/database"
	cbadger "github.com/conduitio/conduit-commons/database/badger"
	csqlite "github.com/conduitio/conduit-commons/database/sqlite"
	"github.com/dgraph-io/badger/v4"
	"github.com/rs/zerolog"
	_ "modernc.org/sqlite"
)

func main() {
	var (
		cmd   = flag.String("cmd", "write", "write or verify")
		store = flag.String("store", "badger", "badger or sqlite")
		mode  = flag.String("mode", "default", "badger: default|syncwrites|sync ; sqlite: normal|full ; either: commons (conduit-commons store with its default options, i.e. what Conduit opens)")
		dir   = flag.String("dir", "", "store directory")
		ack   = flag.String("ack", "", "ack log path (on a healthy filesystem)")
		big   = flag.Bool("big", false, "badger: small memtable and vlog files plus filler writes, so memtables flush to new .sst files and vlog files rotate; sqlite: bigger rows and a forced WAL checkpoint every 200 commits")
	)
	flag.Parse()
	var err error
	switch *cmd {
	case "write":
		err = write(*store, *mode, *dir, *ack, *big)
	case "verify":
		err = verify(*store, *mode, *dir, *ack)
	default:
		err = fmt.Errorf("unknown cmd %q", *cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

const key = "conn:pipeline-1"

func state(pos uint64) []byte {
	v := make([]byte, 512)
	binary.BigEndian.PutUint64(v, pos)
	return v
}

func write(store, mode, dir, ackPath string, big bool) error {
	af, err := os.OpenFile(ackPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer af.Close()
	var commit func(pos uint64) error
	checkpoints := 0
	switch {
	case mode == "commons":
		// The store as Conduit opens it: conduit-commons with no options. If a
		// commons or badger/sqlite bump stops making a commit durable, this
		// mode loses acked positions in the power cut and the run fails.
		db, err := openCommons(store, dir)
		if err != nil {
			return err
		}
		commit = func(pos uint64) error {
			ctx := context.Background()
			tx, txCtx, err := db.NewTransaction(ctx, true)
			if err != nil {
				return err
			}
			defer tx.Discard()
			if err := db.Set(txCtx, key, state(pos)); err != nil {
				return err
			}
			if big {
				n := 8 << 10
				if pos%10 == 0 {
					n = 100 << 10
				}
				if err := db.Set(txCtx, fmt.Sprintf("filler:%d", pos%64), make([]byte, n)); err != nil {
					return err
				}
			}
			return tx.Commit()
		}
	case store == "badger":
		opt := badger.DefaultOptions(dir).WithLogger(nil).WithSyncWrites(mode == "syncwrites")
		if big {
			opt = opt.WithMemTableSize(256 << 10).WithValueThreshold(32 << 10).WithValueLogFileSize(1 << 20)
		}
		db, err := badger.Open(opt)
		if err != nil {
			return err
		}
		commit = func(pos uint64) error {
			txn := db.NewTransaction(true)
			defer txn.Discard()
			if err := txn.Set([]byte(key), state(pos)); err != nil {
				return err
			}
			if big {
				// Filler: 8 KB values land in the LSM and fill memtables
				// (new .sst files); every 10th is 100 KB, above the 32 KB
				// value threshold, and goes to the value log (rotation).
				n := 8 << 10
				if pos%10 == 0 {
					n = 100 << 10
				}
				if err := txn.Set([]byte(fmt.Sprintf("filler:%d", pos%64)), make([]byte, n)); err != nil {
					return err
				}
			}
			if err := txn.Commit(); err != nil {
				return err
			}
			if mode == "sync" {
				return db.Sync()
			}
			return nil
		}
	case store == "sqlite":
		db, err := openSQLite(dir, strings.ToUpper(mode))
		if err != nil {
			return err
		}
		commit = func(pos uint64) error {
			if _, err := db.Exec(`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, state(pos)); err != nil {
				return err
			}
			if big {
				filler := make([]byte, 16<<10)
				binary.BigEndian.PutUint64(filler, pos)
				if _, err := db.Exec(`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, fmt.Sprintf("filler:%d", pos%64), filler); err != nil {
					return err
				}
				if pos%200 == 0 {
					if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
						return err
					}
					checkpoints++
					if err := os.WriteFile(ackPath+".ckpt", []byte(strconv.Itoa(checkpoints)), 0o600); err != nil {
						return err
					}
				}
			}
			return nil
		}
	default:
		return fmt.Errorf("unknown store %q", store)
	}
	fmt.Println("ready")
	for pos := uint64(1); ; pos++ {
		if err := commit(pos); err != nil {
			return err
		}
		// Upstream ack, only after the commit returned.
		if _, err := af.WriteString(strconv.FormatUint(pos, 10) + "\n"); err != nil {
			return err
		}
		if err := af.Sync(); err != nil {
			return err
		}
	}
}

func openCommons(store, dir string) (database.DB, error) {
	switch store {
	case "badger":
		return cbadger.New(zerolog.Nop(), dir)
	case "sqlite":
		return csqlite.New(context.Background(), zerolog.Nop(), filepath.Join(dir, "db.sqlite"), "kv")
	}
	return nil, fmt.Errorf("unknown store %q", store)
}

func verify(store, mode, dir, ackPath string) error {
	var restored uint64
	switch {
	case mode == "commons":
		db, err := openCommons(store, dir)
		if err != nil {
			return err
		}
		defer db.Close()
		v, err := db.Get(context.Background(), key)
		if err != nil && !errors.Is(err, database.ErrKeyNotExist) {
			return err
		}
		if len(v) >= 8 {
			restored = binary.BigEndian.Uint64(v)
		}
	case store == "badger":
		db, err := badger.Open(badger.DefaultOptions(dir).WithLogger(nil))
		if err != nil {
			return err
		}
		defer db.Close()
		err = db.View(func(txn *badger.Txn) error {
			it, err := txn.Get([]byte(key))
			if err != nil {
				return err
			}
			return it.Value(func(v []byte) error { restored = binary.BigEndian.Uint64(v); return nil })
		})
		if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
			return err
		}
	case store == "sqlite":
		db, err := openSQLite(dir, "NORMAL")
		if err != nil {
			return err
		}
		defer db.Close()
		var v []byte
		if err := db.QueryRow(`SELECT value FROM kv WHERE key=?`, key).Scan(&v); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if len(v) >= 8 {
			restored = binary.BigEndian.Uint64(v)
		}
	}
	raw, err := os.ReadFile(ackPath)
	if err != nil {
		return err
	}
	lines := strings.Fields(string(raw))
	var acked uint64
	if len(lines) > 0 {
		acked, _ = strconv.ParseUint(lines[len(lines)-1], 10, 64)
	}
	files := ""
	if store == "badger" {
		cnt := map[string]int{}
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			cnt[filepath.Ext(e.Name())]++
		}
		files = fmt.Sprintf(" sst=%d vlog=%d", cnt[".sst"], cnt[".vlog"])
	} else if b, err := os.ReadFile(ackPath + ".ckpt"); err == nil {
		files = " checkpoints=" + string(b)
	}
	verdict := "OK"
	if restored < acked {
		verdict = "LOST"
	}
	fmt.Printf("%s restored=%d acked=%d gap=%d%s\n", verdict, restored, acked, int64(acked)-int64(restored), files)
	return nil
}

func openSQLite(dir, synchronous string) (*sql.DB, error) {
	v := url.Values{}
	v.Add("_pragma", "journal_mode(WAL)")
	v.Add("_pragma", "synchronous("+synchronous+")")
	v.Add("_pragma", "busy_timeout(10000)")
	v.Add("_txlock", "immediate")
	u := url.URL{Scheme: "file", Path: filepath.Join(dir, "db.sqlite"), RawQuery: v.Encode()}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS kv(key TEXT PRIMARY KEY, value BLOB)`)
	return db, err
}
