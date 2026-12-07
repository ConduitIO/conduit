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

// Store keys that record who created a pipeline. Do not change them: a record
// written by one version must be readable by the next.
const (
	fileOriginKeyPrefix   = "provisioning:file-origin:"
	deployOriginKeyPrefix = "provisioning:deploy-origin:"
)

type fileOriginCtxKey struct{}

// WithFileOrigin marks an apply as made on behalf of a file in the pipelines
// directory, so the pipeline is recorded as file-owned and not deploy-owned.
// The `conduit run --dev` watcher applies pipelines from that directory through
// ApplyPlanLive; without this mark they would be recorded as deployed, and a
// restart after the file is removed would resume them silently where a
// file-provisioned pipeline is deleted (postmortem 20261204, dev-watcher gap).
// Only code in this process can set it: the API cannot.
func WithFileOrigin(ctx context.Context) context.Context {
	return context.WithValue(ctx, fileOriginCtxKey{}, true)
}

// IsFileOrigin reports whether ctx carries the WithFileOrigin mark.
func IsFileOrigin(ctx context.Context) bool {
	v, _ := ctx.Value(fileOriginCtxKey{}).(bool)
	return v
}

// origin says what the store can prove about who owns a pipeline.
type origin int

const (
	// originUnknown: no proof either way (a pipeline created by a version that
	// did not record it, an unreadable or stale record, or a crash between the
	// import commit and the record).
	originUnknown origin = iota
	// originFile: Init created or adopted the pipeline from the pipelines
	// directory. Removing its file removes the pipeline.
	originFile
	// originDeploy: `conduit pipelines deploy` / `apply` / the MCP deploy tool
	// created or last changed the pipeline. It has no file in the directory and
	// is never removed because of that.
	originDeploy
)

// Pipeline provenance.
//
// pipeline.ProvisionTypeConfig does not say where a pipeline came from. Two
// writers use it: Init (pipelines created from files in the pipelines
// directory) and transactionalImport (pipelines created by `conduit pipelines
// deploy` / `apply` / the MCP deploy tool, and the `--dev` watcher, which
// marks its applies with WithFileOrigin so they are recorded as file-owned).
// Only the first may be removed when
// the pipeline is no longer in the directory; the second never had a file
// there. Before these records existed, deleteOldPipelines treated every
// ProvisionTypeConfig pipeline that was not in the directory as removed, so
// every server restart deleted every deployed pipeline together with its
// connectors and stored positions (postmortem 20261204).
//
// Each record is a separate key rather than a new ProvisionType value so the
// pipeline's stored format does not change: an older binary ignores the keys
// and a newer binary reads old stores. A record holds the pipeline's CreatedAt,
// so a record left behind for an earlier pipeline with the same ID proves
// nothing about a later one. The last writer owns: a deploy clears the file
// record, and Init adopting a pipeline from a file clears the deploy record.
//
// Invariant 3 / fail closed. Init acts on a pipeline that is not in the
// directory as follows (see reconcileOrphan):
//
//	file proof    -> delete it (its file was removed)
//	deploy proof  -> keep it and let it resume
//	no proof      -> keep it and its positions, do NOT resume it: mark it
//	                 stopped with CodePipelineOriginUnknown. Resuming would keep
//	                 data flowing that an operator may have removed the file to
//	                 stop; deleting would drop positions that may belong to a
//	                 deployed pipeline.
func originKey(prefix, id string) string { return prefix + id }

func originValue(pl *pipeline.Instance) []byte {
	return []byte(pl.CreatedAt.UTC().Format(time.RFC3339Nano))
}

func (s *Service) setOrigin(ctx context.Context, set, drop, id string, pl *pipeline.Instance) error {
	if err := s.db.Set(ctx, originKey(set, id), originValue(pl)); err != nil {
		return cerrors.Errorf("could not record the origin of pipeline %q: %w", id, err)
	}
	if err := s.db.Set(ctx, originKey(drop, id), nil); err != nil {
		return cerrors.Errorf("could not clear the previous origin of pipeline %q: %w", id, err)
	}
	return nil
}

// markFileProvisioned records that Init created or adopted pl from the
// pipelines directory.
func (s *Service) markFileProvisioned(ctx context.Context, id string, pl *pipeline.Instance) error {
	return s.setOrigin(ctx, fileOriginKeyPrefix, deployOriginKeyPrefix, id, pl)
}

// markDeployed records that a deploy created or last changed pl.
func (s *Service) markDeployed(ctx context.Context, id string, pl *pipeline.Instance) error {
	return s.setOrigin(ctx, deployOriginKeyPrefix, fileOriginKeyPrefix, id, pl)
}

// clearOrigin removes both records of a pipeline that was deleted.
func (s *Service) clearOrigin(ctx context.Context, id string) error {
	for _, prefix := range []string{fileOriginKeyPrefix, deployOriginKeyPrefix} {
		if err := s.db.Set(ctx, originKey(prefix, id), nil); err != nil {
			return cerrors.Errorf("could not clear the origin of pipeline %q: %w", id, err)
		}
	}
	return nil
}

// originOf reports what the store proves about pl. Any read problem is
// originUnknown (the error is returned for the log).
func (s *Service) originOf(ctx context.Context, pl *pipeline.Instance) (origin, error) {
	has := func(prefix string) (bool, error) {
		raw, err := s.db.Get(ctx, originKey(prefix, pl.ID))
		if err != nil {
			if cerrors.Is(err, database.ErrKeyNotExist) {
				return false, nil
			}
			return false, err
		}
		return len(raw) > 0 && string(raw) == string(originValue(pl)), nil
	}
	file, ferr := has(fileOriginKeyPrefix)
	deploy, derr := has(deployOriginKeyPrefix)
	if err := cerrors.Join(ferr, derr); err != nil {
		return originUnknown, cerrors.Errorf("could not read the origin of pipeline %q: %w", pl.ID, err)
	}
	switch {
	case file && deploy:
		return originUnknown, nil // both claim it: nobody can say who owns it
	case file:
		return originFile, nil
	case deploy:
		return originDeploy, nil
	}
	return originUnknown, nil
}
