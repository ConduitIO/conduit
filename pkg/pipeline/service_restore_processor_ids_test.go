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

package pipeline

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/google/uuid"
	"github.com/matryer/is"
)

func newRestoreTestPipelineWithProcessors(t *testing.T, s *Service) (*Instance, []string) {
	t.Helper()
	is := is.New(t)
	pl, err := s.Create(context.Background(), uuid.NewString(), Config{Name: "p-" + uuid.NewString()}, ProvisionTypeAPI)
	is.NoErr(err)
	ids := []string{uuid.NewString(), uuid.NewString()}
	for _, id := range ids {
		_, err = s.AddProcessor(context.Background(), pl.ID, id)
		is.NoErr(err)
	}
	return pl, ids
}

// TestService_RestoreProcessorIDs_InTransactionDoesNotWrite is the processor
// counterpart of TestService_RestoreConnectorIDs_InTransactionDoesNotWrite
// (#3643): inside a transaction the restore leaves the store to txn.Discard.
func TestService_RestoreProcessorIDs_InTransactionDoesNotWrite(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db)
	pl, ids := newRestoreTestPipelineWithProcessors(t, s)
	updatedAt := pl.UpdatedAt

	txn, tctx, err := db.NewTransaction(ctx, true)
	is.NoErr(err)
	_, err = s.RemoveProcessor(tctx, pl.ID, ids[0])
	is.NoErr(err)
	is.NoErr(s.RestoreProcessorIDs(tctx, pl.ID, ids, updatedAt))
	// Nothing was written in txn after the removal: committing it now would
	// apply the removal alone.
	is.NoErr(txn.Commit())
	stored, err := NewStore(db).Get(ctx, pl.ID)
	is.NoErr(err)
	is.Equal(stored.ProcessorIDs, []string{ids[1]})

	// Memory is restored regardless, order and timestamp included.
	got, err := s.Get(ctx, pl.ID)
	is.NoErr(err)
	is.Equal(got.ProcessorIDs, ids)
	is.True(got.UpdatedAt.Equal(updatedAt))
}

// TestService_RestoreProcessorIDs_OutsideTransactionWrites checks the other
// branch: without a transaction the mutation reached the store, so the restore
// writes the old list back.
func TestService_RestoreProcessorIDs_OutsideTransactionWrites(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	db := &inmemory.DB{}
	s := NewService(log.Nop(), db)
	pl, ids := newRestoreTestPipelineWithProcessors(t, s)
	updatedAt := pl.UpdatedAt

	_, err := s.RemoveProcessor(ctx, pl.ID, ids[0])
	is.NoErr(err)
	is.NoErr(s.RestoreProcessorIDs(ctx, pl.ID, ids, updatedAt))

	stored, err := NewStore(db).Get(ctx, pl.ID)
	is.NoErr(err)
	is.Equal(stored.ProcessorIDs, ids)
}
