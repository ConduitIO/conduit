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

package cutover

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// maxDisplay bounds a displayed value, in runes.
const maxDisplay = 64

// display formats text that came from somewhere the operator does not control
// (pg_stat_activity: any client sets its application_name, and a role name or a
// prepared transaction's gid can hold any character) for an error message: cut
// to maxDisplay runes and quoted with strconv.Quote, which escapes control
// characters, newlines, bidirectional overrides and line separators. A value
// that is quoted cannot start a line of its own, clear the screen or close a
// JSON string in the operator's output.
func display(s string) string {
	r := []rune(s)
	cut := ""
	if len(r) > maxDisplay {
		r, cut = r[:maxDisplay], "…"
	}
	return strconv.Quote(string(r)) + cut
}

// lockPrefix starts the name of every lock slot.
const lockPrefix = "conduit_migrate_lock_"

// LockName is the name of the temporary physical slot that locks the
// protected slot. It is the first 32 hex characters of the SHA-256 of the
// protected slot's name (53 bytes in all), because Postgres silently
// truncates names over 63 bytes and long slot names would collide.
func LockName(protectedSlot string) string {
	sum := sha256.Sum256([]byte(protectedSlot))
	return lockPrefix + hex.EncodeToString(sum[:])[:32]
}

// keepaliveOptions are the startup options of the lock connection: a
// partitioned CLI's session, and with it the lock, goes within about 20 s
// instead of about two hours.
const keepaliveOptions = "-c tcp_keepalives_idle=5 -c tcp_keepalives_interval=2 -c tcp_keepalives_count=2 -c tcp_user_timeout=10000"

// Session is one replication connection (replication=database). It holds the
// lock slots and, later on, creates Conduit's logical slot, so the locks are
// still held while the slot is created. Postgres drops a temporary slot when
// its session ends, so a killed CLI leaves nothing behind.
//
// A Session is safe for use by one goroutine at a time apart from the
// keepalive, which takes the same mutex.
type Session struct {
	conn *pgx.Conn
	// PID is the backend pid of the session's walsender.
	PID uint32

	mu     sync.Mutex
	locks  []string
	cancel context.CancelFunc
	done   chan struct{}
}

// OpenSession connects with replication=database, the application name
// conduit-migrate:<pipeline> and the keepalive options. Any failure is
// lock_unavailable: without a session there is no lock.
func OpenSession(ctx context.Context, cfg *pgx.ConnConfig, pipeline string) (*Session, error) {
	c := cfg.Copy()
	if c.RuntimeParams == nil {
		c.RuntimeParams = map[string]string{}
	}
	c.RuntimeParams["replication"] = "database"
	c.RuntimeParams["application_name"] = "conduit-migrate:" + pipeline
	c.RuntimeParams["options"] = strings.TrimSpace(c.RuntimeParams["options"] + " " + keepaliveOptions)
	conn, err := pgx.ConnectConfig(ctx, c)
	if err != nil {
		return nil, lockUnavailable("cannot open a replication connection: "+redactErr(err),
			"the role needs the REPLICATION attribute (or rds_replication), and the server needs a free walsender; "+
				"through pgbouncer, replication connections need 1.23 or later in session mode")
	}
	return &Session{conn: conn, PID: conn.PgConn().PID()}, nil
}

func redactErr(err error) string {
	var pe *pgconn.PgError
	if cerrors.As(err, &pe) {
		return fmt.Sprintf("%s (SQLSTATE %s)", pe.Message, pe.Code)
	}
	return err.Error()
}

func lockUnavailable(msg, fix string) error {
	ce := conduiterr.New(kcmigrate.CodeLockUnavailable, msg)
	ce.Suggestion = fix
	return ce
}

// exec runs a simple-protocol statement on the replication connection and
// returns its rows (all text).
func (s *Session) exec(ctx context.Context, sql string) ([][][]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.conn.PgConn().Exec(ctx, sql).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(res) == 0 {
		return nil, nil
	}
	return res[0].Rows, nil
}

// IdentifySystem returns the server's system identifier, timeline and the
// database of the connection. No extra privilege is needed for it.
func (s *Session) IdentifySystem(ctx context.Context) (pglogrepl.IdentifySystemResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return pglogrepl.IdentifySystem(ctx, s.conn.PgConn())
}

// Lock takes one lock per protected slot, in a fixed order (by lock name), so
// two commands that need the same pair cannot each hold one and wait for the
// other. Each lock is a temporary physical slot without RESERVE_WAL: it
// retains no WAL and no xmin and creating it waits for no transaction.
//
// A lock that exists is operation_in_progress, with the holder's pid,
// application name, client address and start time. Every other error is
// lock_unavailable.
func (s *Session) Lock(ctx context.Context, q Querier, protected ...string) error {
	names := make([]string, 0, len(protected))
	for _, p := range protected {
		n := LockName(p)
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range names {
		_, err := s.exec(ctx, "CREATE_REPLICATION_SLOT "+pgx.Identifier{n}.Sanitize()+" TEMPORARY PHYSICAL")
		if err != nil {
			var pe *pgconn.PgError
			if cerrors.As(err, &pe) && pe.Code == "42710" { // duplicate_object
				return heldError(ctx, q, n, protected)
			}
			return lockUnavailable(fmt.Sprintf("cannot take the lock %s: %s", n, redactErr(err)),
				"the server may be out of replication slots or walsenders (max_replication_slots, max_wal_senders), the role may lack REPLICATION, "+
					"or the platform may reject CREATE_REPLICATION_SLOT ... TEMPORARY PHYSICAL")
		}
		s.locks = append(s.locks, n)
	}
	return nil
}

func heldError(ctx context.Context, q Querier, lock string, protected []string) error {
	var pid *int32
	var app, addr, start *string
	_ = q.QueryRow(ctx, `SELECT s.active_pid, a.application_name, a.client_addr::text, a.backend_start::text
		FROM pg_replication_slots s LEFT JOIN pg_stat_activity a ON a.pid = s.active_pid WHERE s.slot_name = $1`, lock).
		Scan(&pid, &app, &addr, &start)
	holder := "holder unknown"
	if pid != nil {
		holder = fmt.Sprintf("held by pid %d", *pid)
		if app != nil {
			holder += ", application_name " + display(*app)
		}
		if addr != nil {
			holder += ", client_addr " + display(*addr)
		}
		if start != nil {
			holder += ", backend_start " + display(*start)
		}
	}
	ce := conduiterr.New(kcmigrate.CodeOperationInProgress, fmt.Sprintf("another operation holds the lock for %s (%s)", strings.Join(protected, ", "), holder))
	ce.Suggestion = "wait for it to finish. If its CLI is gone, end its session with SELECT pg_terminate_backend(<pid>), which drops the temporary lock slot with it, then re-run"
	return ce
}

// Verify checks that every lock is still held by this session: each lock slot
// exists with active_pid equal to this session's walsender. It runs before
// every mutating step; a lock that is gone (the session was cut) is
// lock_unavailable, and a re-run resumes from the journal.
func (s *Session) Verify(ctx context.Context, q Querier) error {
	for _, n := range s.locks {
		var pid *int32
		err := q.QueryRow(ctx, "SELECT active_pid FROM pg_replication_slots WHERE slot_name = $1", n).Scan(&pid)
		switch {
		case cerrors.Is(err, pgx.ErrNoRows):
			return lockUnavailable("the lock "+n+" is gone: the session that held it was cut", "re-run; the journal resumes the cutover")
		case err != nil:
			return lockUnavailable("cannot check the lock "+n+": "+redactErr(err), "re-run")
		case pid == nil || uint32(*pid) != s.PID: //nolint:gosec // a pid is positive
			return lockUnavailable("the lock "+n+" is not held by this session's walsender", "re-run; the journal resumes the cutover")
		}
	}
	return nil
}

// KeepAlive sends SELECT 1 every interval so the idle replication connection
// is not closed by a middlebox. It stops with Close.
func (s *Session) KeepAlive(interval time.Duration) {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel, s.done = cancel, make(chan struct{})
	go func() {
		defer close(s.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				kctx, kcancel := context.WithTimeout(ctx, interval)
				_, _ = s.exec(kctx, "SELECT 1")
				kcancel()
			}
		}
	}()
}

// Close ends the session, which drops the locks.
func (s *Session) Close(ctx context.Context) {
	if s.cancel != nil {
		s.cancel()
		<-s.done
	}
	_ = s.conn.Close(ctx)
}

// Querier is the part of pgx the cutover reads with. *pgx.Conn satisfies it;
// it must be a regular (not a replication) connection.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}
