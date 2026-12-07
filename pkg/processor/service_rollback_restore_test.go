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

package processor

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
// RestoreConfig and Forget. Inside a transaction they change memory only,
// because the caller discards the transaction, and a write issued once Commit
// has run (even a failed one) is rejected.

func TestService_RestoreConfig_InTransactionDoesNotWrite(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, newTestProcessorRegistry(t, "test-processor", 1))
	proc := newRestoreTestProcessor(t, s)
	oldPlugin, oldCfg, oldUpdatedAt := proc.Plugin, proc.Config, proc.UpdatedAt

	txn, tctx, err := db.NewTransaction(ctx, true)
	is.NoErr(err)
	newCfg := Config{Settings: map[string]string{"field": "other"}, Workers: 3}
	_, err = s.Update(tctx, proc.ID, "test-processor", newCfg)
	is.NoErr(err)
	is.NoErr(s.RestoreConfig(tctx, proc.ID, oldPlugin, oldCfg, oldUpdatedAt))
	// Nothing was written in txn after the update: committing it now applies
	// the update alone.
	is.NoErr(txn.Commit())
	all, err := NewStore(db).GetAll(ctx)
	is.NoErr(err)
	is.Equal(all[proc.ID].Config, newCfg)

	got, err := s.Get(ctx, proc.ID)
	is.NoErr(err)
	is.Equal(got.Plugin, oldPlugin)
	is.Equal(got.Config, oldCfg)
	is.True(got.UpdatedAt.Equal(oldUpdatedAt))
}

func TestService_RestoreConfig_OutsideTransactionWrites(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, newTestProcessorRegistry(t, "test-processor", 1))
	proc := newRestoreTestProcessor(t, s)
	oldPlugin, oldCfg, oldUpdatedAt := proc.Plugin, proc.Config, proc.UpdatedAt

	_, err := s.Update(ctx, proc.ID, "test-processor", Config{Settings: map[string]string{"field": "other"}, Workers: 3})
	is.NoErr(err)
	is.NoErr(s.RestoreConfig(ctx, proc.ID, oldPlugin, oldCfg, oldUpdatedAt))

	all, err := NewStore(db).GetAll(ctx)
	is.NoErr(err)
	is.Equal(all[proc.ID].Config, oldCfg)
}

func TestService_RestoreConfig_UnknownProcessor(t *testing.T) {
	s := NewService(log.Nop(), &inmemory.DB{}, newTestProcessorRegistry(t, "test-processor", 0))
	if err := s.RestoreConfig(context.Background(), uuid.NewString(), "p", Config{}, time.Now()); err == nil {
		t.Fatal("want an error for a processor that does not exist")
	}
}

func TestService_Forget_InTransactionDoesNotWrite(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, newTestProcessorRegistry(t, "test-processor", 1))
	proc := newRestoreTestProcessor(t, s)

	txn, tctx, err := db.NewTransaction(ctx, true)
	is.NoErr(err)
	is.NoErr(s.Forget(tctx, proc.ID))
	// Forget staged nothing in txn: committing it leaves the record alone.
	is.NoErr(txn.Commit())
	all, err := NewStore(db).GetAll(ctx)
	is.NoErr(err)
	_, stored := all[proc.ID]
	is.True(stored)

	_, err = s.Get(ctx, proc.ID)
	is.True(err != nil) // gone from memory
}

func TestService_Forget_OutsideTransactionDeletes(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db, newTestProcessorRegistry(t, "test-processor", 1))
	proc := newRestoreTestProcessor(t, s)

	is.NoErr(s.Forget(ctx, proc.ID))
	all, err := NewStore(db).GetAll(ctx)
	is.NoErr(err)
	_, stored := all[proc.ID]
	is.True(!stored)
	is.True(s.Forget(ctx, proc.ID) != nil) // already gone
}
