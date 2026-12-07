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

package connector

import (
	"context"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/google/uuid"
	"github.com/matryer/is"
)

// The tests below cover the rollback counterparts added for #3643:
// RestoreConfig, RestoreProcessorIDs and Forget. Inside a transaction they
// change memory only, because the caller discards the transaction, and a write
// issued once Commit has run (even a failed one) is rejected.

func TestService_RestoreConfig_InTransactionDoesNotWrite(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, nil)
	conn := newRestoreTestConnector(t, s)
	oldPlugin, oldCfg, oldUpdatedAt := conn.Plugin, conn.Config, conn.UpdatedAt

	txn, tctx, err := db.NewTransaction(ctx, true)
	is.NoErr(err)
	newCfg := Config{Name: "src", Settings: map[string]string{"table": "other"}}
	_, err = s.Update(tctx, conn.ID, "other-plugin", newCfg)
	is.NoErr(err)
	is.NoErr(s.RestoreConfig(tctx, conn.ID, oldPlugin, oldCfg, oldUpdatedAt))
	// Nothing was written in txn after the update: committing it now applies
	// the update alone.
	is.NoErr(txn.Commit())
	all, err := NewStore(db, log.Nop()).GetAll(ctx)
	is.NoErr(err)
	is.Equal(all[conn.ID].Config, newCfg)

	// Memory is restored regardless.
	got, err := s.Get(ctx, conn.ID)
	is.NoErr(err)
	is.Equal(got.Plugin, oldPlugin)
	is.Equal(got.Config, oldCfg)
	is.True(got.UpdatedAt.Equal(oldUpdatedAt))
}

func TestService_RestoreConfig_OutsideTransactionWrites(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, nil)
	conn := newRestoreTestConnector(t, s)
	oldPlugin, oldCfg, oldUpdatedAt := conn.Plugin, conn.Config, conn.UpdatedAt

	_, err := s.Update(ctx, conn.ID, "other-plugin", Config{Name: "src"})
	is.NoErr(err)
	is.NoErr(s.RestoreConfig(ctx, conn.ID, oldPlugin, oldCfg, oldUpdatedAt))

	all, err := NewStore(db, log.Nop()).GetAll(ctx)
	is.NoErr(err)
	is.Equal(all[conn.ID].Config, oldCfg)
	is.Equal(all[conn.ID].Plugin, oldPlugin)
}

func TestService_RestoreConfig_UnknownConnector(t *testing.T) {
	s := NewService(log.Nop(), &inmemory.DB{}, nil)
	if err := s.RestoreConfig(context.Background(), uuid.NewString(), "p", Config{}, time.Now()); err == nil {
		t.Fatal("want an error for a connector that does not exist")
	}
}

func TestService_RestoreProcessorIDs_InTransactionDoesNotWrite(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, nil)
	conn := newRestoreTestConnector(t, s)
	ids := []string{uuid.NewString(), uuid.NewString()}
	for _, id := range ids {
		_, err := s.AddProcessor(ctx, conn.ID, id)
		is.NoErr(err)
	}
	updatedAt := conn.UpdatedAt

	txn, tctx, err := db.NewTransaction(ctx, true)
	is.NoErr(err)
	_, err = s.RemoveProcessor(tctx, conn.ID, ids[0])
	is.NoErr(err)
	is.NoErr(s.RestoreProcessorIDs(tctx, conn.ID, ids, updatedAt))
	is.NoErr(txn.Commit())
	all, err := NewStore(db, log.Nop()).GetAll(ctx)
	is.NoErr(err)
	is.Equal(all[conn.ID].ProcessorIDs, []string{ids[1]})

	got, err := s.Get(ctx, conn.ID)
	is.NoErr(err)
	is.Equal(got.ProcessorIDs, ids)
	is.True(got.UpdatedAt.Equal(updatedAt))
}

func TestService_RestoreProcessorIDs_OutsideTransactionWrites(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, nil)
	conn := newRestoreTestConnector(t, s)
	ids := []string{uuid.NewString(), uuid.NewString()}
	for _, id := range ids {
		_, err := s.AddProcessor(ctx, conn.ID, id)
		is.NoErr(err)
	}
	updatedAt := conn.UpdatedAt
	_, err := s.RemoveProcessor(ctx, conn.ID, ids[0])
	is.NoErr(err)
	is.NoErr(s.RestoreProcessorIDs(ctx, conn.ID, ids, updatedAt))

	all, err := NewStore(db, log.Nop()).GetAll(ctx)
	is.NoErr(err)
	is.Equal(all[conn.ID].ProcessorIDs, ids)
}

func TestService_Forget_InTransactionDoesNotWrite(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, nil)
	conn := newRestoreTestConnector(t, s)

	txn, tctx, err := db.NewTransaction(ctx, true)
	is.NoErr(err)
	is.NoErr(s.Forget(tctx, conn.ID))
	// Forget staged nothing in txn: committing it leaves the record alone.
	is.NoErr(txn.Commit())
	all, err := NewStore(db, log.Nop()).GetAll(ctx)
	is.NoErr(err)
	_, stored := all[conn.ID]
	is.True(stored)

	_, err = s.Get(ctx, conn.ID)
	is.True(err != nil) // gone from memory
}

func TestService_Forget_OutsideTransactionDeletes(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, nil)
	conn := newRestoreTestConnector(t, s)

	is.NoErr(s.Forget(ctx, conn.ID))
	all, err := NewStore(db, log.Nop()).GetAll(ctx)
	is.NoErr(err)
	_, stored := all[conn.ID]
	is.True(!stored)
	is.True(s.Forget(ctx, conn.ID) != nil) // already gone
}
