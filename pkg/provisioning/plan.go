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

// Package provisioning's plan.go implements the preview/diff engine behind
// `conduit pipelines deploy|apply` (see
// docs/design-documents/20260708-cli-pipeline-deploy-apply.md). It adds no
// new reconcile logic: Plan runs the exact same Export -> actionsBuilder.Build
// the existing importPipeline path runs (see import.go), and simply
// *describes* the resulting actions instead of executing them. ApplyPlan
// re-runs Plan to recompute a fresh Diff, gates on the caller presenting the
// hash of the plan it actually reviewed, and only then reuses importPipeline
// verbatim — so the plan a human/agent approved and the plan that executes
// are, by construction, the same action list (no drift between preview and
// apply).
//
// Invariant 7 (graceful shutdown / no silent mutation of live work): ApplyPlan
// refuses to run against a pipeline that is currently running rather than
// attempting an in-process stop-drain-restart (see the design doc's Failure
// modes, option (a)) — the safe Wave-2 default for the standalone (no live
// lifecycle) case. Callers that want to apply a restart-class change to a
// running pipeline via ApplyPlan must stop it first.
//
// ApplyPlanLive (added for issue #2588, see
// docs/design-documents/20260708-live-server-deploy-apply.md) is the
// live-server counterpart used only where a running lifecycle.Service is
// available: instead of refusing, it drives lifecycleService.StopAndWait to
// gracefully drain and durably checkpoint the pipeline before reusing the
// same importPipeline path, then restarts it. ApplyPlan itself is unchanged
// and keeps refusing running pipelines — it has no lifecycle to drive.
package provisioning

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/lifecycle"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	json "github.com/goccy/go-json"
	"github.com/google/go-cmp/cmp"
)

// Resource identifies the kind of entity a Change describes.
type Resource string

const (
	ResourcePipeline  Resource = "pipeline"
	ResourceConnector Resource = "connector"
	ResourceProcessor Resource = "processor"
)

// ChangeAction identifies what applying a Change would do to Resource/ID.
type ChangeAction string

const (
	ChangeActionCreate ChangeAction = "create"
	ChangeActionUpdate ChangeAction = "update"
	ChangeActionDelete ChangeAction = "delete"
)

// Effect classifies whether a Change can be applied without disrupting a
// running pipeline (EffectInPlace) or requires stopping/recreating it
// (EffectRestart). See action.Describe's doc on import_actions.go for the
// per-action classification rules, and Plan's doc for the brand-new-pipeline
// override.
type Effect string

const (
	EffectInPlace Effect = "in_place"
	EffectRestart Effect = "restart"
)

// Change is a stable, human- and --json-renderable description of one action
// Plan computed and ApplyPlan would execute. It intentionally carries no
// From/To value pairs: ConfigPaths names *which* fields changed (e.g.
// "settings.table") without embedding the values themselves, since connector
// Settings routinely contain credentials — a plan/diff surface is not the
// place to echo them back, in output or in the hash.
type Change struct {
	Resource    Resource     `json:"resource"`
	ID          string       `json:"id"`
	Action      ChangeAction `json:"action"`
	Effect      Effect       `json:"effect"`
	ConfigPaths []string     `json:"configPaths,omitempty"`
	// LiveSwappable reports whether this change can be applied to a *running*
	// pipeline in place — without a stop/restart — because it touches no source
	// position, ack/durability, or connection state. It is a strict subset of
	// EffectInPlace: only a processor config update and a pipeline
	// Name/Description-only update qualify (see liveSwappable). Additive field;
	// consumers that predate it default to the safe interpretation (false =
	// treat as restart-class). The apply path keys on Diff.LiveEligible, not on
	// this field per-change, but it is surfaced so CLI/MCP/UI can show "this
	// change applies live" vs "this change restarts the pipeline".
	LiveSwappable bool `json:"liveSwappable"`
	// Code is a stable, dotted identifier for this kind of change (e.g.
	// "provisioning.connector.update"), namespaced the same way
	// conduiterr.Code reasons are, for consistent agent/UI consumption.
	Code string `json:"code"`
	// DropsPosition reports that applying this change deletes the stored
	// position of a source connector: a delete of a source connector that has
	// one, whether the connector is removed, renamed (the old id is deleted
	// and a new one created) or recreated because an immutable field changed.
	// The new connector starts with no position, so it re-reads (duplicates)
	// or, for a source that starts at the end without one, skips records
	// (invariants 2 and 3). Plan sets it and changes Code to
	// CodeConnectorDropsPosition; ApplyPlan and ApplyPlanLive refuse the plan
	// unless the caller passes WithPositionReset. Additive field: a consumer
	// that predates it cannot tell, which is why the API carries
	// Diff.position_accounting.
	DropsPosition bool `json:"dropsPosition"`
}

// liveSwappable reports whether this Change can be applied to a running pipeline
// in place (via a ProcessorNode live swap, or an in-memory pipeline metadata
// update) without restarting it. Only two kinds qualify, both free of source
// position, ack/durability, and connection state:
//
//   - a processor config update (updateProcessorAction — including a plugin
//     change, since ProcessorNode.Reconfigure rebuilds the processor), and
//   - a pipeline update touching only Name and/or Description.
//
// Everything else forces a restart-class apply: connector create/update/delete
// (position + open connection), the DLQ (a live destination with ack
// semantics — the "dlq" config path disqualifies a pipeline update), processor
// create/delete and pipeline membership changes (topology), and pipeline
// delete. See the design doc's "Data-safety" and classification sections.
func (c Change) liveSwappable() bool {
	switch c.Resource {
	case ResourceProcessor:
		if c.Action != ChangeActionUpdate {
			return false
		}
		// A Workers change alters the node topology (a single-worker
		// ProcessorNode vs a parallel ParallelNode) — an in-place processor swap
		// cannot make that change (ReconfigureProcessor only swaps the processor
		// inside an existing node), so it must restart. Every other processor
		// field (plugin, condition, settings) is a live swap.
		for _, p := range c.ConfigPaths {
			if p == configPathWorkers {
				return false
			}
		}
		return true
	case ResourcePipeline:
		if c.Action != ChangeActionUpdate {
			return false
		}
		for _, p := range c.ConfigPaths {
			if p != configPathName && p != configPathDescription {
				return false
			}
		}
		return true
	case ResourceConnector:
		// Connectors own source position, ack/durability, and an open plugin
		// connection — never live-swappable (see the method doc).
		return false
	default:
		return false
	}
}

// ApplyMode reports how ApplyPlanLive actually applied a diff — the ground
// truth of the path taken, as distinct from the pre-apply expectation a caller
// can compute from Diff.LiveEligible() (which can be wrong: a live-eligible diff
// falls back to a restart when a processor cannot be swapped live, e.g. it runs
// parallel). Consumers that report the mode to a user (the `--dev` hot-reload
// watcher) must use this, not the plan-derived guess, or they will mislabel a
// fallback restart as an in-place swap.
type ApplyMode string

const (
	// ApplyModeUnknown is the zero value: ApplyPlanLive did not run a mutating
	// apply (an error/refusal return, or an idempotent empty diff), so no mode
	// was determined. Callers fall back to their own labeling.
	ApplyModeUnknown ApplyMode = ""
	// ApplyModeProvisioned: the pipeline was not running, so the new config was
	// imported without disrupting anything (no live pipeline to swap or restart).
	ApplyModeProvisioned ApplyMode = "provisioned"
	// ApplyModeInPlace: every change was swapped into the running pipeline's live
	// node graph — no stop, no restart, no availability blip.
	ApplyModeInPlace ApplyMode = "in_place"
	// ApplyModeRestart: the change required a graceful drain-and-restart of the
	// running pipeline — either a non-live-eligible diff, or a live-eligible one
	// that fell back because a processor could not be swapped in place.
	ApplyModeRestart ApplyMode = "restart"
)

// Diff is Plan's result: every Change needed to reconcile the pipeline
// currently stored with the desired config, plus a Hash binding this exact
// Diff — ApplyPlan refuses to run unless the caller presents this Hash.
type Diff struct {
	PipelineID string   `json:"pipelineID"`
	Changes    []Change `json:"changes"`
	Hash       string   `json:"hash"`

	// AppliedMode is the ground-truth path ApplyPlanLive took, set only on its
	// successful mutating returns (ApplyModeUnknown otherwise). It is a runtime
	// outcome, not part of the planned/persisted/transmitted diff, so it is
	// deliberately excluded from JSON (and thus from the hash's hashable view,
	// which lists its own fields, and from the wire proto). Plan never sets it.
	AppliedMode ApplyMode `json:"-"`
}

// Empty reports whether the Diff has no changes, i.e. the desired config
// already matches the current state (an idempotent re-apply).
func (d Diff) Empty() bool { return len(d.Changes) == 0 }

// PositionDrops returns the changes that delete a stored source position, in
// plan order. Empty means the plan keeps every position.
func (d Diff) PositionDrops() []Change {
	var out []Change
	for _, c := range d.Changes {
		if c.DropsPosition {
			out = append(out, c)
		}
	}
	return out
}

// LiveEligible reports whether this whole diff can be applied to a running
// pipeline in place — without a stop/restart — because it is non-empty and
// *every* change in it is LiveSwappable. It is all-or-nothing on purpose: a diff
// that mixes a processor tweak with a source change needs a restart for the
// source anyway, so the whole apply takes the restart path. An empty diff is not
// live-eligible because there is nothing to apply (it is handled as an idempotent
// no-op upstream). See ApplyPlanLiveInPlace for how the apply path uses this.
func (d Diff) LiveEligible() bool {
	if d.Empty() {
		return false
	}
	for _, c := range d.Changes {
		if !c.LiveSwappable {
			return false
		}
	}
	return true
}

// computeHash returns a deterministic digest of PipelineID, Changes (in the
// order actionsBuilder.Build produced them — the same order ApplyPlan would
// execute them in, not re-sorted, since the hash must be over exactly what
// would run) and the full desired config.
//
// desired is included even though Change/ConfigPaths deliberately omit field
// values (see Change's doc, on secrets): without it, two different desired
// configs that happen to produce the same *shape* of diff against the
// current state — e.g. the same connector's "settings.table" changing from
// "a"->"b" in one file and "a"->"c" in another — would hash identically.
// That would both violate "changing the file changes the hash" and, worse,
// weaken the anti-replay guarantee ApplyPlan's hash check exists for: a
// caller could present a hash computed for one desired config and apply a
// different one that happens to collide. Hash is a one-way SHA-256 digest —
// never rendered or decodable — so folding desired's raw values (which may
// include connector credentials) into it does not leak them the way
// including them in Change/ConfigPaths would.
func (d Diff) computeHash(desired config.Pipeline) string {
	type hashable struct {
		PipelineID string          `json:"pipelineID"`
		Changes    []Change        `json:"changes"`
		Desired    config.Pipeline `json:"desired"`
	}
	b, err := json.Marshal(hashable{PipelineID: d.PipelineID, Changes: d.Changes, Desired: desired})
	if err != nil {
		// Change/Diff/config.Pipeline are plain structs of strings, ints,
		// and maps/slices thereof; Marshal cannot fail for them. A failure
		// here would be a bug in this package, not a runtime condition a
		// caller could recover from — fail loudly rather than silently
		// return an empty/wrong hash that ApplyPlan would then treat as a
		// valid token.
		panic(fmt.Sprintf("provisioning: could not marshal diff for hashing: %v", err))
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Plan computes the Diff needed to reconcile the currently stored pipeline
// (via Export) with desired, without executing anything — Plan never calls
// action.Do, so it has no side effects and is safe to call at any time,
// including against a running pipeline.
//
// It runs the exact same actionsBuilder.Build(old, new) the apply path runs
// (see importPipeline), then maps each resulting action to a Change via
// action.Describe — so the preview and the apply are the same action list by
// construction; there is no separate "describe" code path that could drift
// from what ApplyPlan actually executes.
func (s *Service) Plan(ctx context.Context, desired config.Pipeline) (Diff, error) {
	oldConfig, err := s.Export(ctx, desired.ID)
	if err != nil && !cerrors.Is(err, pipeline.ErrInstanceNotFound) {
		return Diff{}, cerrors.Errorf("could not export current state of pipeline %v, this could mean the Conduit state is corrupted: %w", desired.ID, err)
	}

	// A pipeline deployed by v0.17 to v0.22 stores doubled ids; plan against
	// the stored ids so an unchanged file does not delete the connector and
	// its position. The hash below covers the aligned config.
	desired = alignLegacyIDs(oldConfig, desired)

	actions := s.newActionsBuilder().Build(oldConfig, desired)

	changes := make([]Change, 0, len(actions))
	for _, a := range actions {
		changes = append(changes, a.Describe())
	}

	if oldConfig.ID == "" {
		// Invariant: a pipeline that does not exist yet has nothing running
		// to disrupt. Individual actions' Describe() classify create/delete
		// of a connector or processor as EffectRestart because *in general*
		// (an existing, possibly-running pipeline) adding/removing a
		// resource changes a live topology — see import_actions.go. That
		// general-case classification does not apply to a first-time
		// deploy, so Plan overrides every Change's Effect here, using
		// information (oldConfig) that individual actions don't otherwise
		// need to carry.
		for i := range changes {
			changes[i].Effect = EffectInPlace
		}
	}

	// Classify each change for live in-place applicability. Derived from
	// Resource/Action/ConfigPaths, so it is stable for a given desired config
	// and folds into the hash consistently. Computed after the brand-new
	// override above (which only touches Effect, not the fields liveSwappable
	// reads).
	for i := range changes {
		changes[i].LiveSwappable = changes[i].liveSwappable()
	}

	s.markPositionDrops(ctx, oldConfig, changes)

	d := Diff{PipelineID: desired.ID, Changes: changes}
	d.Hash = d.computeHash(desired)
	return d, nil
}

// planForApply recomputes the plan for desired and refuses it, returning the
// fresh plan with the error in both cases, when the presented hash does not
// match it (CodePlanStale) or when it deletes a stored source position and opts
// do not allow that (CodePositionResetRefused). ApplyPlan and ApplyPlanLive
// share it so the two apply paths cannot drift on either refusal.
func (s *Service) planForApply(ctx context.Context, desired config.Pipeline, hash string, opts []ApplyOption) (Diff, error) {
	fresh, err := s.Plan(ctx, desired)
	if err != nil {
		return Diff{}, err
	}

	if fresh.Hash != hash {
		ce := conduiterr.New(CodePlanStale, fmt.Sprintf(
			"plan for pipeline %q is stale: the presented hash %q does not match the current plan hash %q; "+
				"the config file or the live pipeline state changed since the plan was computed", desired.ID, hash, fresh.Hash,
		))
		ce.Suggestion = "re-run 'conduit pipelines deploy' to compute a fresh plan, review it, then apply its hash"
		return fresh, ce
	}

	// Invariant 2: a plan that deletes a stored source position is refused
	// unless the caller said it is intended. The hash binds the caller to this
	// exact plan, so what is allowed is what was shown.
	// guard: position-reset-refused tests=TestApplyPlan_RefusesPositionDrop|TestApplyPlanLive_RefusesPositionDrop
	if err := fresh.CheckPositionReset(opts...); err != nil {
		return fresh, err
	}
	return fresh, nil
}

// ApplyPlan recomputes Plan(ctx, desired) and refuses to run unless hash
// matches the freshly computed plan's hash exactly — the token binding an
// approved plan to its execution (design doc §2). A mismatch means the
// config file or the live pipeline state changed since the plan was shown,
// and is reported as a *conduiterr.ConduitError coded CodePlanStale.
//
// It returns the freshly computed Diff in every case (even on a stale-hash
// or running-pipeline refusal) so a caller can render "here's what actually
// changed" without a second Plan call.
//
// Invariant 7 / Tier-1 safety (see the design doc's AC-13 and "Failure
// modes"): before executing anything, ApplyPlan checks whether the target
// pipeline is currently running and refuses with CodePipelineRunning if so,
// rather than silently mutating or attempting an in-process stop-drain
// -restart. This is the Wave-2 safe default (design doc, recommendation
// (a)); an operator must stop the pipeline first. The check is skipped when
// there is nothing to do (Diff.Empty()) so a no-op re-apply against a
// running pipeline stays idempotent instead of being needlessly refused.
func (s *Service) ApplyPlan(ctx context.Context, desired config.Pipeline, hash string, opts ...ApplyOption) (Diff, error) {
	// Tier-1 hard gate: serialize every ApplyPlan/ApplyPlanLive call for this
	// pipeline ID — see lock.go's doc and pipelineLocks.
	unlock := s.pipelineLocks.Lock(desired.ID)
	defer unlock()

	// Use the stored ids for a pipeline an older client deployed (legacy_ids.go).
	desired = s.alignedToStored(ctx, desired)

	fresh, err := s.planForApply(ctx, desired, hash, opts)
	if err != nil {
		return fresh, err
	}

	if fresh.Empty() {
		// Idempotent: desired already matches current state. No actions to
		// run, so the running-pipeline guard below is also skipped — there
		// is nothing that could mutate a live pipeline here. Applying a plan
		// is how an operator claims a pipeline whose origin Init could not
		// prove (CodePipelineOriginUnknown), so record it.
		s.recordApplyOrigin(ctx, desired.ID)
		return fresh, nil
	}

	running, err := s.isRunning(ctx, desired.ID)
	if err != nil {
		return fresh, err
	}
	if running {
		ce := conduiterr.New(CodePipelineRunning, fmt.Sprintf(
			"pipeline %q is running; apply refuses to mutate a live pipeline", desired.ID,
		))
		ce.Suggestion = fmt.Sprintf("stop the pipeline first (conduit pipelines stop %s), then re-run apply", desired.ID)
		return fresh, ce
	}

	if err := s.transactionalImport(ctx, desired); err != nil {
		return fresh, err
	}
	return fresh, nil
}

// startConfigPreflighter is implemented by lifecycle services that refuse some
// configs at Start (pkg/lifecycle-poc). ApplyPlanLive consults it before it
// stops a running pipeline.
type startConfigPreflighter interface {
	PreflightPipelineConfig(cfg config.Pipeline) error
}

// transactionalImport wraps importPipeline in a single DB transaction, exactly
// as provisionPipeline does (service.go). Without it, importPipeline's actions
// each commit their own writes (and a single action can write more than once,
// e.g. createPipelineAction does Create then UpdateDLQ), so a crash — or an
// error whose in-process reverse rollback itself fails — could leave the store
// partially mutated with no recovery on restart. The transaction makes the
// import all-or-nothing: on any error this returns before Commit and the
// deferred Discard drops every write. Invariant 5: state writes are atomic.
//
// Shared by ApplyPlan and ApplyPlanLive so the two apply paths can't drift on
// crash-safety — see docs/design-documents/20260708-live-server-deploy-apply.md,
// "Review outcome & required rework", blocker 2 (landed as #2595).
func (s *Service) transactionalImport(ctx context.Context, desired config.Pipeline) error {
	return s.transactionalImportAs(ctx, desired, pipeline.ProvisionTypeConfig)
}

// transactionalImportAs is transactionalImport tagging a newly created
// pipeline with provisionedBy.
func (s *Service) transactionalImportAs(ctx context.Context, desired config.Pipeline, provisionedBy pipeline.ProvisionType, opts ...importOption) error {
	txn, importCtx, err := s.db.NewTransaction(ctx, true)
	if err != nil {
		return cerrors.Errorf("could not create db transaction: %w", err)
	}
	defer txn.Discard()

	if err := s.importPipeline(importCtx, desired, provisionedBy, opts...); err != nil {
		return err
	}

	// Record in the same transaction that a deploy owns this pipeline, so Init
	// never mistakes it for a pipeline whose file was removed (origin.go).
	// Best effort: without the record the pipeline is kept but not resumed
	// after a restart (fail closed), which is safe and says how to fix it.
	s.recordApplyOrigin(importCtx, desired.ID)

	if err := txn.Commit(); err != nil {
		return cerrors.Errorf("could not commit db transaction: %w", err)
	}
	return nil
}

// recordApplyOrigin records, if the pipeline exists, who owns it after an
// apply: a deploy (the default), or the pipelines directory when the apply was
// made on behalf of a file there (WithFileOrigin, the `--dev` watcher).
func (s *Service) recordApplyOrigin(ctx context.Context, id string) {
	pl, err := s.pipelineService.Get(ctx, id)
	if err == nil {
		if IsFileOrigin(ctx) {
			err = s.markFileProvisioned(ctx, id, pl)
		} else {
			err = s.markDeployed(ctx, id, pl)
		}
	}
	if err != nil && !cerrors.Is(err, pipeline.ErrInstanceNotFound) {
		s.logger.Warn(ctx).Err(err).Str(log.PipelineIDField, id).
			Msg("could not record who created the pipeline; after a restart it is kept but not started until it is applied again")
	}
}

// ApplyPlanLive is ApplyPlan's Tier-1 live-server counterpart (design doc §2,
// as reworked): it recomputes and hash-verifies the plan exactly like
// ApplyPlan, but where ApplyPlan refuses a running pipeline outright,
// ApplyPlanLive drives the pipeline's own lifecycle to apply the change
// safely:
//
//  1. If the pipeline is not currently running (or does not exist yet), this
//     is identical to ApplyPlan's tail: transactionalImport and return. There
//     is nothing live to disrupt.
//  2. If the pipeline is running, ApplyPlanLive calls
//     lifecycleService.StopAndWait (never Stop — see that method's doc for
//     why: only StopAndWait proves the pipeline has fully drained AND its
//     positions are durably persisted before anything mutates it).
//  3. Once StopAndWait returns, transactionalImport runs exactly as in step 1
//     — the pipeline is now stopped and quiescent, so this is safe.
//  4. Only if the import commits does ApplyPlanLive call
//     lifecycleService.Start to resume the pipeline under the new config,
//     which resumes from the checkpointed position each connector's Open
//     reads on startup (invariant 2: at-least-once).
//
// allowRestartOnRunning is the enforced data-path gate (design doc's Item 6
// rework): if the target pipeline is running AND fresh is a non-empty change,
// ApplyPlanLive refuses with CodeLiveApplyUnauthorized unless
// allowRestartOnRunning is true — see CodeLiveApplyUnauthorized's doc. The gate
// keys on "any non-empty change to a running pipeline" (not just EffectRestart
// changes) because every such apply currently restarts the pipeline via
// StopAndWait->import->Start (there is no true in-place live hot-swap yet —
// §4 hot-reload), so the authorized set exactly matches the restarted set. This
// parameter must only ever be sourced
// from a process-level operator flag (conduit.Config.API.AllowLiveRestartApply,
// read once at server startup) — never from the RPC request itself — so an
// agent driving ApplyPipeline over the API can never set it; see
// pkg/http/api/pipeline_v1.go's ApplyPipeline handler, this method's only
// caller in this codebase (PR2 of #2588 — PR1 had no external caller at all).
// The gate is intentionally conservative and coarse: it does not attempt to
// classify *which* EffectRestart changes are actually ack/position/checkpoint
// -adjacent (see the design doc's Item 6 rework for why a finer classifier is
// out of scope) — every restart-class change against a running pipeline needs
// the flag, full stop.
//
// Failure handling (design doc "Failure modes" + AC-5/AC-6): on any error
// after StopAndWait — whether the import fails (importPipeline's own reverse
// rollback already ran, see import.go) or Start itself fails — ApplyPlanLive
// returns the error and does NOT attempt to (re)start the pipeline. It is
// left stopped rather than auto-started into a half-applied or just-rolled-
// back state; an operator/agent can inspect the error and retry Start
// explicitly once they've confirmed the pipeline's state. This is the
// property that makes a crash between StopAndWait and Start (or mid-import)
// recoverable: the transaction (step 3) makes the store consistent
// (all-or-nothing), the pipeline is left stopped either way, and a subsequent
// Start — whenever it happens — resumes from the last durable checkpoint.
//
// Scope decision (design doc §2, left open there — "may still stop-restart
// for safety"): ApplyPlanLive does NOT branch on individual Changes' Effect
// (EffectInPlace vs EffectRestart) for the stop-drain-restart decision itself
// — every non-empty Diff against a running pipeline goes through the full
// stop-drain-restart, even a diff that is EffectInPlace-only (e.g. a
// connector settings change). (Effect IS consulted for the authorization gate
// above — that's a distinct decision: whether to proceed at all, not how.) A
// finer-grained "no stop needed for in-place-only changes" optimization is
// explicitly deferred to true in-place hot-reload (§4 of the design doc, out
// of scope for #2588): inventing a narrower classifier here, ahead of that
// design work, risks silently under-draining a change that looks in-place but
// isn't (see the design doc's Item 6 rework, which made the same conservative
// call for the operator-authorization gate).
func (s *Service) ApplyPlanLive(ctx context.Context, desired config.Pipeline, hash string, allowRestartOnRunning bool, opts ...ApplyOption) (Diff, error) {
	// Tier-1 hard gate: serialize every ApplyPlan/ApplyPlanLive call for this
	// pipeline ID for the method's *entire* body — see lock.go's doc. Holding
	// this lock across the running-check(s), the authorization gate, and the
	// stop/import/start sequence below is what makes the TOCTOU close after
	// this comment actually close something: without it, two concurrent
	// ApplyPlanLive calls for the same ID could each pass their own running
	// check before either starts mutating.
	unlock := s.pipelineLocks.Lock(desired.ID)
	defer unlock()

	// Use the stored ids for a pipeline an older client deployed (legacy_ids.go).
	desired = s.alignedToStored(ctx, desired)

	fresh, err := s.planForApply(ctx, desired, hash, opts)
	if err != nil {
		return fresh, err
	}

	if fresh.Empty() {
		// Idempotent: desired already matches current state. Nothing to apply,
		// so there is nothing that could disrupt a live pipeline here either.
		// Applying is how an operator claims a pipeline whose origin Init
		// could not prove (CodePipelineOriginUnknown), so record it.
		s.recordApplyOrigin(ctx, desired.ID)
		return fresh, nil
	}

	running, err := s.isRunning(ctx, desired.ID)
	if err != nil {
		return fresh, err
	}

	if !running {
		// TOCTOU close (design doc's "Concurrent applies / apply-during-
		// manual-stop" + this method's former KNOWN GAP): the pipeline lock
		// above only serializes concurrent ApplyPlan/ApplyPlanLive calls for
		// this ID — it does NOT stop an external Start (e.g. the Start RPC,
		// called directly against the lifecycle/pipeline service outside
		// provisioning) from racing in between the check above and here. Plan
		// (above) and the hash comparison are not free, so re-Get and
		// re-branch immediately before the mutating write rather than trust
		// the earlier snapshot: if the pipeline became running in that
		// window, fall through to the running branch below (StopAndWait) —
		// never let the !running path's plain transactionalImport run against
		// a pipeline that is, right now, actually running.
		running, err = s.isRunning(ctx, desired.ID)
		if err != nil {
			return fresh, err
		}
	}

	// #2961: the isRunning checks above read the pipeline's status, which
	// lags the run, and an external Start can still land between them and the
	// import. For a pipeline with no run, mark it as being mutated, which
	// refuses a Start until the import has committed. A refusal means a run
	// exists after all, so fall through to the running branch. Held for the
	// import only: never across StopAndWait or the final Start.
	if !running {
		if unlockMark, ok := s.lifecycleService.TryLockForMutation(desired.ID); ok {
			defer unlockMark()
			if err := s.transactionalImport(ctx, desired); err != nil {
				return fresh, err
			}
			fresh.AppliedMode = ApplyModeProvisioned
			return fresh, nil
		}
		running = true
	}

	// Gate every non-empty apply to a running pipeline behind operator
	// authorization — not just EffectRestart changes. In Wave-of-#2588,
	// applying ANY change to a running pipeline goes through the full
	// StopAndWait -> import -> Start below (there is no true in-place live
	// hot-swap yet — that is §4 hot-reload), so every such apply restarts the
	// pipeline (a graceful, no-loss drain, but a real availability blip). The
	// authorization boundary therefore keys on "a non-empty change to a
	// running pipeline", so the set of applies that require the flag exactly
	// matches the set that actually restart the pipeline. (fresh is non-empty
	// here — the idempotent-empty case already returned above.)
	if running && !allowRestartOnRunning {
		ce := conduiterr.New(CodeLiveApplyUnauthorized, fmt.Sprintf(
			"pipeline %q is running; applying any change to it restarts it (a graceful, no-loss drain-and-restart), "+
				"which requires operator authorization", desired.ID,
		))
		ce.Suggestion = "have an operator restart the Conduit server with --api.allow-live-restart-apply (or the " +
			"equivalent config/env setting) to authorize live applies, or stop the pipeline first and apply while " +
			"it's stopped"
		return fresh, ce
	}

	// Refuse a desired config the lifecycle service would refuse at Start, while
	// the pipeline is still running and nothing is committed. Without this, the
	// StopAndWait -> import -> Start sequence below would stop a healthy
	// pipeline, commit the config, and only then be refused at Start, leaving the
	// pipeline stopped (#2979: arch-v2 and destination sdk.batch.size). Optional
	// interface: only the arch-v2 service has start-time config restrictions.
	if err := s.preflightStart(desired); err != nil {
		return fresh, err
	}

	// Live-eligible diff on a running pipeline: apply in place (swap the changed
	// processor nodes + update name/description metadata) without a stop/restart.
	// This is the payoff of the LiveSwappable classification — a processor tweak
	// takes effect with no availability blip, no position replay, no record loss.
	// applyInPlace returns swappedAll=false (err=nil) when a processor cannot be
	// swapped live (e.g. it is parallelized): the config is already committed, so
	// we fall through to the restart path below, which rebuilds every node from
	// it, applying the whole diff uniformly.
	configCommitted := false // the in-place step saved the new config
	if fresh.LiveEligible() {
		swappedAll, err := s.tryApplyInPlace(ctx, desired, fresh)
		if err != nil {
			return fresh, err
		}
		if swappedAll {
			fresh.AppliedMode = ApplyModeInPlace
			return fresh, nil
		}
		configCommitted = true
		// Fall through to the restart path: the config is committed, so
		// StopAndWait -> (idempotent) import -> Start rebuilds from it. The
		// reported mode is restart, not in_place — this is exactly the fallback
		// AppliedMode exists to report honestly.
	}

	// Invariant 7 / Tier-1 safety: StopAndWait — not Stop — is the only
	// primitive that proves the pipeline is fully drained and its positions
	// are durably persisted before importPipeline runs against it. See
	// lifecycle.Service.StopAndWait's doc and the design doc's blocker 1.
	//
	// The KNOWN GAP flagged here in PR1 (a concurrent external Start racing
	// between StopAndWait and Start below) is closed by pipelineLocks above:
	// this method now holds the pipeline's lock for its entire body, so a
	// second ApplyPlanLive/ApplyPlan call for the same ID cannot interleave.
	// A raw lifecycleService.Start call from outside provisioning entirely
	// (bypassing this package) is not excluded by this lock; the mutation
	// mark taken below, around the import, is what refuses it (#2961).
	if err := s.lifecycleService.StopAndWait(ctx, desired.ID); err != nil {
		return fresh, cerrors.Errorf("could not stop pipeline %q to apply live changes: %w", desired.ID, err)
	}

	// #2961: StopAndWait returned, but an external Start may have run since.
	// Mark the pipeline so none can until the import has committed. A refusal
	// means a run was admitted in that gap. This step changed nothing, but on
	// the live-eligible fallback the in-place step already saved the new
	// config, so the message must not say nothing was changed.
	unlockMark, ok := s.lifecycleService.TryLockForMutation(desired.ID)
	if !ok {
		return fresh, runAdmittedErr(desired.ID, configCommitted)
	}
	defer unlockMark() // idempotent; also released explicitly below, before Start

	if err := s.transactionalImport(ctx, desired); err != nil {
		// The pipeline is already stopped (StopAndWait above) and the
		// transaction guarantees the store wasn't left partially mutated
		// (invariant 5). Leave it stopped — do not attempt to restart into a
		// half-applied or rolled-back state — and surface the error as-is.
		return fresh, err
	}

	// Release before Start: Start is refused while the mark is held.
	unlockMark()
	err = s.startAfterApply(ctx, desired.ID)
	if err != nil {
		// The new config is already durably committed; only the restart
		// failed. Leave the pipeline stopped with the valid new config and
		// surface the error so an operator/agent can retry Start once the
		// underlying issue (e.g. a bad plugin path) is resolved.
		return fresh, cerrors.Errorf("pipeline %q was updated but failed to restart, it remains stopped with the new config: %w", desired.ID, err)
	}

	fresh.AppliedMode = ApplyModeRestart
	return fresh, nil
}

// applyInPlace applies a live-eligible diff to a running pipeline without a
// stop/restart. It commits the new config to the store (invariant 5), then swaps
// each changed processor into the live node graph via the lifecycle service;
// name/description changes take effect through the committed store instance and
// need no node swap.
//
// It returns swappedAll=true when every change was applied in place. It returns
// (false, nil) when a processor cannot be swapped live (e.g. it is parallelized):
// the config is already committed, so the caller falls back to a restart that
// rebuilds every node from it. On a genuine swap failure (the new processor fails
// to open), it rolls back — restoring the old config and re-swapping any
// already-swapped processors back — so the store and the live pipeline agree on
// the old config and the pipeline keeps running unchanged, and returns the error.
func (s *Service) applyInPlace(ctx context.Context, desired, oldConfig config.Pipeline, diff Diff) (bool, error) {
	// Once we commit to an in-place apply it mutates live node state that must
	// reach a consistent end, so detach from the caller's cancellation (keeping
	// values). Otherwise a caller context cancelled mid-swap would abandon
	// ProcessorNode.Reconfigure's wait while the Run goroutine still completes the
	// swap — reporting a failure the apply actually landed — and would make the
	// rollback's transactional import fail, skipping it. The work here is bounded
	// (a config commit plus a few processor Opens). The apply is already
	// authorized and lock-held (see ApplyPlanLive); the caller learns the outcome
	// from the return value, not by cancelling.
	ctx = context.WithoutCancel(ctx)

	if err := s.transactionalImport(ctx, desired); err != nil {
		return false, err
	}

	var swapped []string
	for _, c := range diff.Changes {
		if c.Resource != ResourceProcessor || c.Action != ChangeActionUpdate {
			// The only other live-swappable change is a pipeline
			// name/description update, applied by the store import above. Caveat:
			// that updates the stored instance; a running pipeline's
			// metric-label name (baked in at node-build time) reflects it only on
			// the next restart. Cosmetic — not a data-path concern.
			continue
		}
		err := s.lifecycleService.ReconfigureProcessor(ctx, desired.ID, c.ID)
		switch {
		case cerrors.Is(err, lifecycle.ErrProcessorNotLiveReconfigurable):
			// Not swappable live. Signal a restart fallback; no rollback needed —
			// the restart tears down and rebuilds every node from the committed
			// config anyway.
			return false, nil
		case err != nil:
			// The new processor failed to open; the old one is still running
			// (open-before-teardown). Roll back so store and live agree on the
			// old config, then surface the error.
			s.rollbackInPlace(ctx, desired.ID, oldConfig, swapped)
			return false, cerrors.Errorf("could not apply processor %q to running pipeline %q in place: %w", c.ID, desired.ID, err)
		}
		swapped = append(swapped, c.ID)
	}
	return true, nil
}

// rollbackInPlace best-effort undoes a partial in-place apply after a mid-diff
// swap failure: it restores oldConfig to the store and re-swaps the
// already-swapped processors back to it. Errors are logged, not returned — the
// caller is already returning the original failure, and the pipeline is still
// running its old processors (open-before-teardown), so the worst case is a
// store/live mismatch that a restart reconciles.
func (s *Service) rollbackInPlace(ctx context.Context, pipelineID string, oldConfig config.Pipeline, swapped []string) {
	if err := s.transactionalImport(ctx, oldConfig); err != nil {
		s.logger.Err(ctx, err).Str("pipeline_id", pipelineID).
			Msg("could not restore previous config during in-place apply rollback")
		return
	}
	for _, procID := range swapped {
		if err := s.lifecycleService.ReconfigureProcessor(ctx, pipelineID, procID); err != nil {
			s.logger.Err(ctx, err).Str("pipeline_id", pipelineID).Str("processor_id", procID).
				Msg("could not re-swap processor to previous config during in-place apply rollback")
		}
	}
}

// startAfterApply is the Start that ends ApplyPlanLive's restart path. Start
// is refused with pipeline.config_changing while an orchestrator write holds
// the pipeline's mutation mark (#2961). The orchestrator refuses to change a
// pipeline provisioned by config before it takes the mark, so a write that
// can hold it against this pipeline is unexpected; the config is already
// committed, so retrying briefly is cheaper and safer than leaving the
// pipeline stopped. Any other error, and a mark that outlasts the retries, is
// returned as before.
func (s *Service) startAfterApply(ctx context.Context, id string) error {
	var err error
	for attempt := 0; attempt < startAfterApplyAttempts; attempt++ {
		err = s.lifecycleService.Start(ctx, id)
		if cerrors.Is(err, pipeline.ErrPipelineRunning) {
			// An external Start landed between the release of the mark and
			// this Start. The mark refused every Start until the import
			// committed, so that run was built from the new config: success.
			s.logger.Info(ctx).Str("pipeline_id", id).
				Msg("pipeline was started by another caller after the apply committed; it runs on the new config")
			return nil
		}
		if !cerrors.Is(err, pipeline.ErrPipelineConfigChanging) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(startAfterApplyDelay):
		}
	}
	return err
}

// preflightStart refuses a desired config the lifecycle service would refuse
// at Start, if it has such restrictions (see startConfigPreflighter).
func (s *Service) preflightStart(desired config.Pipeline) error {
	if pf, ok := s.lifecycleService.(startConfigPreflighter); ok {
		return pf.PreflightPipelineConfig(desired)
	}
	return nil
}

// tryApplyInPlace exports the current config and applies the diff to the
// running pipeline in place. swappedAll is false, with a nil error, when a
// processor cannot be swapped live: the config is then already committed.
func (s *Service) tryApplyInPlace(ctx context.Context, desired config.Pipeline, fresh Diff) (swappedAll bool, err error) {
	oldConfig, err := s.Export(ctx, desired.ID)
	if err != nil {
		return false, cerrors.Errorf("could not export current config of pipeline %q for in-place apply: %w", desired.ID, err)
	}
	return s.applyInPlace(ctx, desired, oldConfig, fresh)
}

// runAdmittedErr is returned when a run was admitted between StopAndWait and
// the mutation mark. committed is true on the live-eligible fallback, where
// the in-place step had already saved the new config.
func runAdmittedErr(id string, committed bool) error {
	state := "nothing was changed"
	if committed {
		state = "the new config was already saved by the in-place step and no further changes were made; " +
			"the pipeline is running with the new config saved but its nodes not rebuilt from it"
	}
	ce := conduiterr.Wrap(pipeline.CodePipelineRunning, fmt.Sprintf(
		"pipeline %q was started again while its apply was draining it; %s", id, state,
	), pipeline.ErrPipelineRunning)
	ce.Suggestion = "retry the apply; it will stop the pipeline again and rebuild it from the saved config"
	return ce
}

const (
	startAfterApplyAttempts = 5
	startAfterApplyDelay    = 100 * time.Millisecond
)

// isRunning reports whether the pipeline identified by id currently has
// live, in-process work per isRunningStatus. A not-yet-existing pipeline
// (pipeline.ErrInstanceNotFound) is reported as not running: there is
// nothing running to disrupt, matching Plan/ApplyPlan's existing tolerance
// of a not-found pipeline elsewhere in this file.
func (s *Service) isRunning(ctx context.Context, id string) (bool, error) {
	current, err := s.pipelineService.Get(ctx, id)
	if err != nil {
		if cerrors.Is(err, pipeline.ErrInstanceNotFound) {
			return false, nil
		}
		return false, cerrors.Errorf("could not check whether pipeline %v is running: %w", id, err)
	}
	return isRunningStatus(current.GetStatus()), nil
}

// isRunningStatus reports whether status represents a pipeline with live,
// in-process work that apply must not silently disrupt. StatusRecovering and
// StatusDegraded are included alongside StatusRunning: both mean at least
// one connector/processor goroutine may still be active (recovering from,
// or having partially failed into, an error), so the same invariant-7
// concern applies — only a pipeline a human/system has actually stopped
// (StatusUserStopped, StatusSystemStopped) is safe to mutate.
//
// KNOWN GAP (pre-existing, not introduced by ApplyPlanLive, flagged during
// its review): a pipeline that reached StatusDegraded via a fatal error (or
// exhausted error-recovery retries) has, by the time that status is visible
// here, already removed itself from lifecycle.Service's runningPipelines —
// see Service.runPipeline's cleanup goroutine in pkg/lifecycle/service.go,
// which calls UpdateStatus(StatusDegraded, ...) and runningPipelines.Delete
// in the same terminal step. So isRunningStatus correctly reports "true"
// (there was live work, and the pipeline needs an explicit decision before
// being mutated) but StopAndWait/Stop then fails with
// pipeline.ErrPipelineNotRunning against that same pipeline, since it is no
// longer registered as running. ApplyPlan has the identical dead end today
// (refuses with CodePipelineRunning, but the suggested fix — "stop the
// pipeline first" — also fails for the same reason). Fixing this requires
// either excluding StatusDegraded here or making Stop/StopAndWait tolerant of
// an already-self-stopped Degraded pipeline; out of scope for this change,
// surfaced for an explicit decision rather than silently left as a
// non-obvious dead end.
func isRunningStatus(status pipeline.Status) bool {
	switch status {
	case pipeline.StatusRunning, pipeline.StatusRecovering, pipeline.StatusDegraded:
		return true
	case pipeline.StatusSystemStopped, pipeline.StatusUserStopped:
		return false
	default:
		return false
	}
}

// -----------------------------------------------------------------------
// -- Describe() helpers shared by the action implementations below --
// -----------------------------------------------------------------------

// diffPipelineFields returns the sorted, deterministic list of
// config.PipelineMutableFields (lower-cased JSON-path style names) that
// differ between oldCfg and newCfg. It deliberately mirrors
// actionsBuilder.preparePipelineActions's own cmp.Equal check (same ignored
// field: Status) so a Change's ConfigPaths can never claim a field changed
// that the builder itself considered equal.
// Pipeline-level Change.ConfigPaths names. Shared by diffPipelineFields (which
// emits them) and Change.liveSwappable (which reads them to decide that only
// name/description changes are live-swappable), so the producer and consumer
// can never disagree on a spelling.
const (
	configPathName        = "name"
	configPathDescription = "description"
	configPathConnectors  = "connectors"
	configPathProcessors  = "processors"
	configPathDLQ         = "dlq"
	// configPathWorkers is a processor-level path (see diffProcessorFields); a
	// change to it is a node-topology change, not a live swap.
	configPathWorkers = "workers"
)

func diffPipelineFields(oldCfg, newCfg config.Pipeline) []string {
	var paths []string
	if oldCfg.Name != newCfg.Name {
		paths = append(paths, configPathName)
	}
	if oldCfg.Description != newCfg.Description {
		paths = append(paths, configPathDescription)
	}
	if !equalConnectorIDs(oldCfg.Connectors, newCfg.Connectors) {
		paths = append(paths, configPathConnectors)
	}
	if !equalProcessorIDs(oldCfg.Processors, newCfg.Processors) {
		paths = append(paths, configPathProcessors)
	}
	if !cmp.Equal(oldCfg.DLQ, newCfg.DLQ, equateEmpty) {
		paths = append(paths, configPathDLQ)
	}
	return paths
}

// diffConnectorFields returns the sorted list of changed field names for a
// connector update, expanding a changed Settings map into one
// "settings.<key>" entry per differing key (added, removed, or changed
// value) rather than a single opaque "settings" entry, matching the design
// doc's UX example ("settings.table: users -> orders_v2" — see the doc for
// why the value pair itself is intentionally not carried here).
func diffConnectorFields(oldCfg, newCfg config.Connector) []string {
	var paths []string
	if oldCfg.Name != newCfg.Name {
		paths = append(paths, "name")
	}
	if oldCfg.Plugin != newCfg.Plugin {
		paths = append(paths, "plugin")
	}
	if !equalProcessorIDs(oldCfg.Processors, newCfg.Processors) {
		paths = append(paths, "processors")
	}
	paths = append(paths, settingsDiffPaths(oldCfg.Settings, newCfg.Settings)...)
	return paths
}

// diffProcessorFields returns the sorted list of changed field names for a
// processor update. Processors have no immutable-field classification (see
// prepareProcessorActions: "all parts of a processor are updateable"), so
// every field, including Plugin, is diffed here as an ordinary update.
func diffProcessorFields(oldCfg, newCfg config.Processor) []string {
	var paths []string
	if oldCfg.Plugin != newCfg.Plugin {
		paths = append(paths, "plugin")
	}
	if oldCfg.Workers != newCfg.Workers {
		paths = append(paths, configPathWorkers)
	}
	if oldCfg.Condition != newCfg.Condition {
		paths = append(paths, "condition")
	}
	paths = append(paths, settingsDiffPaths(oldCfg.Settings, newCfg.Settings)...)
	return paths
}

// settingsDiffPaths returns "settings.<key>" for every key whose value
// differs (or that exists on only one side) between oldCfg and newCfg, sorted for
// deterministic output/hashing.
func settingsDiffPaths(oldCfg, newCfg map[string]string) []string {
	changed := make(map[string]struct{})
	for k, v := range oldCfg {
		if nv, ok := newCfg[k]; !ok || nv != v {
			changed[k] = struct{}{}
		}
	}
	for k, v := range newCfg {
		if ov, ok := oldCfg[k]; !ok || ov != v {
			changed[k] = struct{}{}
		}
	}
	if len(changed) == 0 {
		return nil
	}
	keys := make([]string, 0, len(changed))
	for k := range changed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	paths := make([]string, len(keys))
	for i, k := range keys {
		paths[i] = "settings." + k
	}
	return paths
}

func equalConnectorIDs(a, b []config.Connector) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

func equalProcessorIDs(a, b []config.Processor) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}
