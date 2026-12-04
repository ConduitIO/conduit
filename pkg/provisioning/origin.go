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

package provisioning

import (
	"context"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/pipeline"
)

// fileOriginKeyPrefix prefixes the store keys that record which pipelines the
// config-file provisioner (Init) created from the pipelines directory. Do not
// change it: a stored marker written by one version must be readable by the
// next.
const fileOriginKeyPrefix = "provisioning:file-origin:"

// Pipeline provenance.
//
// pipeline.ProvisionTypeConfig does not say where a pipeline came from. Two
// writers use it: Init (pipelines created from files in the pipelines
// directory) and transactionalImport (pipelines created by `conduit pipelines
// deploy` / `apply` / the MCP deploy tool). Only the first may be removed when
// the pipeline is no longer in the directory; the second never had a file
// there. Before this record existed, deleteOldPipelines treated every
// ProvisionTypeConfig pipeline that was not in the directory as removed, so
// every server restart deleted every deployed pipeline together with its
// connectors and stored positions (postmortem 20261204).
//
// The record is a separate key rather than a new ProvisionType value so the
// pipeline's stored format does not change: an older binary ignores the key
// and a newer binary reads old stores (which have no keys, so every existing
// ProvisionTypeConfig pipeline is "origin unknown" and is kept).
//
// Invariant 3: the only evidence that lets Init delete a pipeline is this
// marker, bound to the pipeline's CreatedAt so a marker left behind for an
// earlier pipeline with the same ID cannot authorize deleting a later one.
// Anything else (no marker, unreadable marker, marker for another incarnation)
// keeps the pipeline and logs CodePipelineOriginUnknown.
func fileOriginKey(id string) string { return fileOriginKeyPrefix + id }

func originValue(pl *pipeline.Instance) []byte {
	return []byte(pl.CreatedAt.UTC().Format(time.RFC3339Nano))
}

// markFileProvisioned records that Init created or adopted pl from the
// pipelines directory.
func (s *Service) markFileProvisioned(ctx context.Context, id string, pl *pipeline.Instance) error {
	err := s.db.Set(ctx, fileOriginKey(id), originValue(pl))
	if err != nil {
		return cerrors.Errorf("could not record the file origin of pipeline %q: %w", id, err)
	}
	return nil
}

// clearFileProvisioned removes the marker of a pipeline that was deleted.
func (s *Service) clearFileProvisioned(ctx context.Context, id string) error {
	err := s.db.Set(ctx, fileOriginKey(id), nil)
	if err != nil {
		return cerrors.Errorf("could not clear the file origin of pipeline %q: %w", id, err)
	}
	return nil
}

// isFileProvisioned reports whether the store proves that pl was provisioned
// from the pipelines directory. A false result with a nil error means "no
// proof", not "proved it was not": callers must keep the pipeline.
func (s *Service) isFileProvisioned(ctx context.Context, pl *pipeline.Instance) (bool, error) {
	raw, err := s.db.Get(ctx, fileOriginKey(pl.ID))
	if err != nil {
		if cerrors.Is(err, database.ErrKeyNotExist) {
			return false, nil
		}
		return false, cerrors.Errorf("could not read the file origin of pipeline %q: %w", pl.ID, err)
	}
	return len(raw) > 0 && string(raw) == string(originValue(pl)), nil
}
