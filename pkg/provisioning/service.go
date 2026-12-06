// Copyright © 2022 Meroxa, Inc.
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
	"fmt"
	"os"
	"slices"
	"sort"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/ctxutil"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/writelock"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/conduitio/conduit/pkg/provisioning/config/yaml"
)

type Service struct {
	db                     database.DB
	logger                 log.CtxLogger
	parser                 config.Parser
	pipelineService        PipelineService
	connectorService       ConnectorService
	processorService       ProcessorService
	connectorPluginService ConnectorPluginService
	lifecycleService       LifecycleService
	pipelinesPath          string

	// pipelineLocks serializes ApplyPlan/ApplyPlanLive calls per pipeline ID
	// — see lock.go's doc.
	pipelineLocks *pipelineLocks

	// writes is the per-pipeline write lock the orchestrator's config writes
	// also take (#2992). ImportAPI and DeleteAPI write API-provisioned
	// pipelines, connectors and processors, which the orchestrator writes too,
	// so they must exclude each other. See WithWriteLocks.
	writes *writelock.Locks

	// allowPositionReset is the operator's list of pipeline IDs whose startup
	// provisioning may delete a source's stored position (PositionResetFlag).
	allowPositionReset map[string]bool

	// afterPreflight is a test seam: ImportAPI calls it between the position
	// preflight and the stop, to place a write in that window. Nil in
	// production.
	afterPreflight func()
}

func NewService(
	db database.DB,
	logger log.CtxLogger,
	plService PipelineService,
	connService ConnectorService,
	procService ProcessorService,
	connPluginService ConnectorPluginService,
	lifecycleService LifecycleService,
	pipelinesDir string,
	opts ...ServiceOption,
) *Service {
	s := &Service{
		db:                     db,
		logger:                 logger.WithComponent("provisioning.Service"),
		parser:                 yaml.NewParser(logger),
		pipelineService:        plService,
		connectorService:       connService,
		processorService:       procService,
		connectorPluginService: connPluginService,
		lifecycleService:       lifecycleService,
		pipelinesPath:          pipelinesDir,
		pipelineLocks:          newPipelineLocks(),
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.writes == nil {
		s.writes = writelock.New()
	}
	return s
}

// WithWriteLocks sets the per-pipeline write locks ImportAPI and DeleteAPI take
// (#2992). It must be the set the orchestrator was built with
// (orchestrator.WithWriteLocks): two writers of one pipeline exclude each other
// only through one shared set. Without it the service has a private set, which
// is right only when nothing else writes API-provisioned pipelines.
func WithWriteLocks(l *writelock.Locks) ServiceOption {
	return func(s *Service) { s.writes = l }
}

// WriteLocks returns the per-pipeline write locks the service takes, so a test
// can check that the orchestrator shares them.
func (s *Service) WriteLocks() *writelock.Locks { return s.writes }

// Init provision pipelines defined in pipelinePath directory. should initialize pipeline service
// before calling this function, and all pipelines should be stopped.
func (s *Service) Init(ctx context.Context) error {
	s.logger.Debug(ctx).
		Str("pipelines_path", s.pipelinesPath).
		Msg("initializing the provisioning service")

	files, err := s.getPipelineConfigFiles(ctx, s.pipelinesPath)
	if err != nil {
		return cerrors.Errorf("failed to read pipelines folder %q: %w", s.pipelinesPath, err)
	}

	// contains all the errors occurred while provisioning configuration files.
	var errs []error

	// parse pipeline config files
	configs := make([]config.Pipeline, 0, len(files))
	for _, file := range files {
		cfg, err := s.parsePipelineConfigFile(ctx, file)
		if err != nil {
			errs = append(errs, err)
			// keep the pipelines that did parse; only the bad documents in the
			// file are skipped (#2255), so fall through to append cfg.
		}
		configs = append(configs, cfg...)
	}

	// contains pipelineIDs of all the pipelines in all the configuration files, either successfully provisioned or not.
	var allPls []string

	// delete duplicate pipelines (if any)
	for duplicateID, duplicateIndexes := range s.findDuplicateIDs(configs) {
		errs = append(errs, cerrors.Errorf("%d pipelines with ID %q will be skipped: %w", len(duplicateIndexes), duplicateID, ErrDuplicatedPipelineID))
		configs = s.deleteIndexes(configs, duplicateIndexes)

		// duplicated IDs should still count towards all encountered pipeline IDs
		allPls = append(allPls, duplicateID)
	}

	// remove pipelines with duplicate IDs from API pipelines
	var apiProvisioned []int
	for i, pl := range configs {
		pipelineInstance, err := s.pipelineService.Get(ctx, pl.ID)
		if err != nil {
			if !cerrors.Is(err, pipeline.ErrInstanceNotFound) {
				errs = append(errs, cerrors.Errorf("error getting pipeline instance with ID %q: %w", pl.ID, err))
			}
			continue
		}
		if pipelineInstance.ProvisionedBy != pipeline.ProvisionTypeConfig {
			errs = append(errs, cerrors.Errorf("pipelines with ID %q will be skipped: %w", pl.ID, ErrNotProvisionedByConfig))
			apiProvisioned = append(apiProvisioned, i)
		}
	}
	configs = s.deleteIndexes(configs, apiProvisioned)

	// contains pipelineIDs of successfully provisioned pipelines.
	var successPls []string
	for _, cfg := range configs {
		allPls = append(allPls, cfg.ID)

		err = s.provisionPipeline(ctx, cfg)
		if err != nil {
			errs = append(errs, cerrors.Errorf("pipeline %q, error while provisioning: %w", cfg.ID, err))
			continue
		}
		successPls = append(successPls, cfg.ID)
	}

	s.warnUnmatchedPositionReset(ctx, allPls)

	// pipelines that were provisioned by config but are not in the config files anymore
	deletedPls, orphanErrs := s.deleteOldPipelines(ctx, allPls)
	errs = append(errs, orphanErrs...)
	s.logger.Info(ctx).
		Strs("created", successPls).
		Strs("deleted", deletedPls).
		Str("pipelines_path", s.pipelinesPath).
		Msg("pipeline configs provisioned")

	return cerrors.Join(errs...)
}

// Delete exposes a way to delete pipelines provisioned using the provisioning
// service.
func (s *Service) Delete(ctx context.Context, id string) error {
	pl, err := s.pipelineService.Get(ctx, id)
	if err != nil {
		return cerrors.Errorf("could not get pipeline %q: %w", id, err)
	}
	if pl.ProvisionedBy != pipeline.ProvisionTypeConfig {
		return ErrNotProvisionedByConfig
	}
	oldConfig, err := s.Export(ctx, id)
	if err != nil {
		return cerrors.Errorf("failed to export pipeline: %w", err)
	}
	actions := s.newActionsBuilder().Build(oldConfig, config.Pipeline{})
	_, err = s.executeActions(ctx, actions)
	if err != nil {
		return cerrors.Errorf("failed to delete pipeline: %w", err)
	}
	return nil
}

// getPipelineConfigFiles collects individual configuration files from the given path.
// If the given path is a path to a file, then Conduit will attempt to load a pipeline
// configuration file from that path (regardless of the file type). This is because
// we assume that the user is intentionally using this file.
// If the given path is a directory, then this method returns all entries in the directory
// that are not directories themselves, and that have their names end in yml or yaml.
//
// The resolution logic itself lives in config.ResolveFiles, shared with the
// offline `conduit pipelines validate|lint|dry-run` commands
// (cmd/conduit/internal/validate) so the two surfaces can't drift on what "a
// pipeline config path" means; this method only adds the service's own
// logging and error-wrapping conventions.
func (s *Service) getPipelineConfigFiles(ctx context.Context, path string) ([]string, error) {
	s.logger.Debug(ctx).
		Str("pipelines_path", path).
		Msg("loading pipeline configuration files")

	files, err := config.ResolveFiles(path)
	if err != nil {
		s.logger.Warn(ctx).
			Err(err).
			Msg("could not resolve pipeline config files")
		return nil, cerrors.Errorf("failed to read pipelines folder %q: %w", path, err)
	}
	return files, nil
}

func (s *Service) parsePipelineConfigFile(ctx context.Context, path string) ([]config.Pipeline, error) {
	ctx = ctxutil.ContextWithFilepath(ctx, path) // attach path to context for logs

	file, err := os.Open(path)
	if err != nil {
		return nil, cerrors.Errorf("could not open file %q: %w", path, err)
	}
	defer file.Close()

	configs, err := s.parser.Parse(ctx, file)
	if err != nil {
		// return the pipelines that parsed successfully alongside the error; a
		// single bad document must not drop the valid pipelines in the file (#2255)
		return configs, cerrors.Errorf("could not parse file %q: %w", path, err)
	}
	return configs, nil
}

func (s *Service) findDuplicateIDs(configs []config.Pipeline) map[string][]int {
	// build a map that contains a list of all indexes for each pipeline ID
	pipelineIndexesByID := make(map[string][]int)
	for i, cfg := range configs {
		indexes := pipelineIndexesByID[cfg.ID]
		pipelineIndexesByID[cfg.ID] = append(indexes, i)
	}
	// remove entries that have only one index
	for id, indexes := range pipelineIndexesByID {
		if len(indexes) == 1 {
			delete(pipelineIndexesByID, id)
		}
	}
	return pipelineIndexesByID
}

func (s *Service) deleteIndexes(configs []config.Pipeline, indexes []int) []config.Pipeline {
	// sort indexes in reverse so we can safely remove them
	sort.Sort(sort.Reverse(sort.IntSlice(indexes)))
	for _, i := range indexes {
		// slice trick: delete element at i and preserve order
		configs = configs[:i+copy(configs[i:], configs[i+1:])]
	}
	return configs
}

// provisionPipeline provisions a single pipeline and returns an error if
// any failure happened during provisioning.
func (s *Service) provisionPipeline(ctx context.Context, cfg config.Pipeline) error {
	// enrich and validate config
	cfg = config.Enrich(cfg)
	err := config.Validate(cfg)
	if err != nil {
		return cerrors.Errorf("invalid pipeline config: %w", err)
	}

	txn, importCtx, err := s.db.NewTransaction(ctx, true)
	if err != nil {
		return cerrors.Errorf("could not create db transaction: %w", err)
	}
	defer txn.Discard()

	// config-file provisioning tags pipelines as ProvisionTypeConfig so they are
	// reconciled (and removed if they disappear from the config files) on restart.
	err = s.importPipeline(importCtx, cfg, pipeline.ProvisionTypeConfig, s.positionGuard)
	if err != nil {
		if isPositionResetRefused(err) {
			// Nothing was changed. The pipeline was running before the
			// restart, so it is StatusSystemStopped and the lifecycle service
			// would resume it under its old config; keep it stopped, with the
			// reason, until the file is fixed (invariant 2).
			txn.Discard()
			if serr := s.stopRefused(ctx, cfg.ID, err); serr != nil {
				return cerrors.Errorf("could not import pipeline: %w", cerrors.Join(err, serr))
			}
		}
		return cerrors.Errorf("could not import pipeline: %w", err)
	}

	// commit db transaction
	err = txn.Commit()
	if err != nil {
		return cerrors.Errorf("could not commit db transaction: %w", err)
	}

	// Record the origin after the commit. A crash between the two leaves the
	// pipeline unmarked, which keeps it (fail closed) until the next Init
	// stamps it again; the reverse order could mark a pipeline that does not
	// exist yet.
	// A failure here must not stop the pipeline from starting: the unmarked
	// pipeline is simply kept at the next restart.
	if pl, err := s.pipelineService.Get(ctx, cfg.ID); err != nil {
		s.logger.Warn(ctx).Err(err).Str(log.PipelineIDField, cfg.ID).
			Msg("could not record that the pipeline was provisioned from a config file; it is kept if its file is removed")
	} else if err := s.markFileProvisioned(ctx, cfg.ID, pl); err != nil {
		s.logger.Warn(ctx).Err(err).Str(log.PipelineIDField, cfg.ID).
			Msg("could not record that the pipeline was provisioned from a config file; it is kept if its file is removed")
	}

	// check if pipeline should be running
	switch cfg.Status {
	case config.StatusRunning:
		err := s.lifecycleService.Start(ctx, cfg.ID)
		if err != nil {
			return cerrors.Errorf("could not start the pipeline %q: %w", cfg.ID, err)
		}
	case config.StatusStopped:
		// The config says this pipeline should be stopped. If it was running
		// before the restart it is now marked StatusSystemStopped (the marker the
		// lifecycle service uses to auto-resume pipelines on startup). Convert it
		// to StatusUserStopped so it is NOT resumed, honoring the config. See #2061.
		pl, err := s.pipelineService.Get(ctx, cfg.ID)
		if err != nil {
			return cerrors.Errorf("could not get pipeline %q: %w", cfg.ID, err)
		}
		if pl.GetStatus() == pipeline.StatusSystemStopped {
			err = s.pipelineService.UpdateStatus(ctx, cfg.ID, pipeline.StatusUserStopped, "")
			if err != nil {
				return cerrors.Errorf("could not mark pipeline %q as stopped: %w", cfg.ID, err)
			}
		}
	}

	return nil
}

func (s *Service) deleteOldPipelines(ctx context.Context, keepIDs []string) (deletedIDs []string, errs []error) {
	pipelines := s.pipelineService.List(ctx)
	for id, pl := range pipelines {
		if slices.Contains(keepIDs, id) || pl.ProvisionedBy != pipeline.ProvisionTypeConfig {
			continue
		}
		// Invariant 3 / fail closed: ProvisionTypeConfig is also what
		// `conduit pipelines deploy` writes, and a deployed pipeline was never
		// in the pipelines directory. Delete only on proof that this one came
		// from there; deleting drops its connectors and stored positions.
		o, err := s.originOf(ctx, pl)
		// guard: orphan-origin-checked tests=TestService_Init_KeepsDeployedPipeline|TestService_Init_StopsPipelineWithoutOriginProof|TestService_Init_DeletesFileProvisionedPipelineWhenFileRemoved
		if o != originFile {
			if o == originDeploy {
				s.logger.Debug(ctx).Str(log.PipelineIDField, id).
					Msg("keeping a pipeline created by 'conduit pipelines deploy'")
				continue
			}
			// originUnknown: no proof either way
			if serr := s.stopOrphan(ctx, pl, err); serr != nil {
				errs = append(errs, serr)
			}
			continue
		}
		// originFile: proven, its file was removed, delete it below
		err = s.Delete(ctx, id)
		if err != nil {
			s.logger.Warn(ctx).
				Err(err).
				Str(log.PipelineIDField, id).
				Msg("failed to delete a pipeline provisioned by a config file, the pipeline is probably in a broken state, Conduit will try to remove it again next time it runs")
			continue
		}
		if err := s.clearOrigin(ctx, id); err != nil {
			s.logger.Warn(ctx).Err(err).Str(log.PipelineIDField, id).
				Msg("pipeline deleted, its stale origin record stays and is ignored")
		}
		deletedIDs = append(deletedIDs, id)
	}
	return deletedIDs, errs
}

// stopOrphan keeps a pipeline that is not in the pipelines directory and has no
// proof of who owns it, with its connectors and positions, and stops it from
// being resumed: the lifecycle service resumes StatusSystemStopped pipelines
// after provisioning, and this one becomes StatusUserStopped with a coded
// error. readErr is the error from reading the origin, if there was one.
//
// If the status cannot be persisted, UpdateStatus has still changed the
// in-memory instance (which the lifecycle service reads), so the pipeline is
// not resumed in this process; the error is returned so Init reports it, and
// the next start decides again from the same proof.
func (s *Service) stopOrphan(ctx context.Context, pl *pipeline.Instance, readErr error) error {
	msg := originUnknownMessage(pl.ID)
	ev := s.logger.Error(ctx).
		Str("code", CodePipelineOriginUnknown.Reason()).
		Str(log.PipelineIDField, pl.ID)
	if readErr != nil {
		ev = ev.Err(readErr)
	}
	if err := s.pipelineService.UpdateStatus(ctx, pl.ID, pipeline.StatusUserStopped, msg); err != nil {
		return cerrors.Errorf("%s: pipeline %q has no proof of its origin and could not be marked stopped: %w",
			CodePipelineOriginUnknown.Reason(), pl.ID, err)
	}
	ev.Msg("pipeline kept and NOT started. " + msg)
	return nil
}

func originUnknownMessage(id string) string {
	return fmt.Sprintf("%s: pipeline %q is not in the pipelines directory and Conduit cannot tell whether it was created by "+
		"'conduit pipelines deploy' or from a file that was since removed, so it keeps the pipeline and its stored positions "+
		"and does not run it. To resume it, run 'conduit pipelines apply <file> --yes' with its config (this records it as "+
		"deployed; 'apply', not 'deploy --apply', which records nothing for an unchanged file; a pipeline deployed by "+
		"v0.17.0 to v0.22.1 plans no changes and keeps its position), or put its file back in the pipelines directory and restart. To delete it, put its file back, restart "+
		"once, remove the file and restart again",
		CodePipelineOriginUnknown.Reason(), id)
}

// stopRefused marks a pipeline whose file change was refused as stopped, with
// the refusal as its error, so it is not auto-resumed. If the status cannot be
// persisted it returns the error: UpdateStatus has still changed the in-memory
// instance that the lifecycle service reads, so the pipeline is not resumed in
// this process, and the next start refuses again from the same state.
func (s *Service) stopRefused(ctx context.Context, id string, refusal error) error {
	if err := s.pipelineService.UpdateStatus(ctx, id, pipeline.StatusUserStopped,
		CodePositionResetRefused.Reason()+": "+refusal.Error()); err != nil {
		return cerrors.Errorf("%s: pipeline %q: a file change that drops a source position was refused, "+
			"but marking the pipeline stopped failed: %w", CodePositionResetRefused.Reason(), id, err)
	}
	return nil
}
