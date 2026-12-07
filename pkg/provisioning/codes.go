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
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// CodePipelineIDDuplicate is raised when two pipeline documents — in the same
// file or across files — declare the same pipeline ID.
//
// It is distinct from config.CodeIDDuplicate, which config.Validate raises
// for a connector/processor ID collision *within* a single pipeline
// document: that check has the whole document in hand. A pipeline-ID
// collision spans documents (and files), which config.Validate never sees
// (it validates one config.Pipeline at a time) — detecting it is the job of
// whatever collects pipelines across a directory: today that's
// Service.findDuplicateIDs (a bare sentinel, ErrDuplicatedPipelineID, since
// it only needs to skip the offending pipelines during provisioning) and the
// offline `conduit pipelines validate` engine (cmd/conduit/internal/validate,
// which needs a real code + configPath per finding for its report).
var CodePipelineIDDuplicate = conduiterr.Register("provisioning.pipeline_id_duplicate", codes.InvalidArgument)

// CodePlanStale is raised by ApplyPlan when the caller-presented plan hash
// does not match the hash of the freshly recomputed Plan — the config file
// or the live pipeline state changed since the plan was shown and approved.
// See docs/design-documents/20260708-cli-pipeline-deploy-apply.md §2 ("Token
// replay / TOCTOU"): this is the safety gate that makes the plan-hash token
// real rather than theater.
var CodePlanStale = conduiterr.Register("provisioning.plan_stale", codes.FailedPrecondition)

// CodePipelineRunning is raised by ApplyPlan when it refuses to mutate a
// pipeline that is currently running (Invariant 7 — see plan.go's
// isRunningStatus and the design doc's AC-13). The fix is on the caller's
// side (stop the pipeline first), matching FailedPrecondition's exit-code-2
// classification (pkg/conduit/exitcode), not an environment failure.
var CodePipelineRunning = conduiterr.Register("provisioning.pipeline_running", codes.FailedPrecondition)

// CodeLiveApplyUnauthorized is raised by ApplyPlanLive when it refuses to
// apply a restart-class (EffectRestart) change to a currently-running
// pipeline because the caller did not authorize it — see ApplyPlanLive's
// allowRestartOnRunning parameter and
// docs/design-documents/20260708-live-server-deploy-apply.md, "Item 6
// (reworked conservative): the data-path gate". The authorization is a
// process-level operator flag (conduit.Config.API.AllowLiveRestartApply),
// never a value the RPC caller/agent can set directly — see
// pkg/http/api/pipeline_v1.go's ApplyPipeline handler, the only caller that
// can set allowRestartOnRunning to true.
var CodeLiveApplyUnauthorized = conduiterr.Register("provisioning.live_apply_unauthorized", codes.FailedPrecondition)

// CodePipelineOriginUnknown is reported (logged at error level with the pipeline
// id, and set as the pipeline's error) when Init finds a ProvisionTypeConfig
// pipeline that is not in the pipelines directory and cannot prove who created
// it. Init keeps the pipeline with its connectors and stored positions and
// marks it stopped (StatusUserStopped): it is neither deleted nor resumed, since
// deleting could drop a deployed pipeline's positions and resuming could keep
// data flowing that someone removed the file to stop. `conduit pipelines apply
// <file> --yes` records the pipeline as deployed, after which it can be started.
// See origin.go.
var CodePipelineOriginUnknown = conduiterr.Register("provisioning.pipeline_origin_unknown", codes.FailedPrecondition)

// CodeRefusedPipelineNotRestarted is raised when an API change was refused
// after the pipeline had been stopped for it (a position appeared since the
// preflight), and restarting the pipeline on its old config failed. Nothing
// was changed and the position is intact, but the pipeline is stopped.
var CodeRefusedPipelineNotRestarted = conduiterr.Register("provisioning.refused_pipeline_not_restarted", codes.Unavailable)

// CodePipelineStopFailed is raised by ImportAPI when the running pipeline
// could not be stopped for a change, typically because its source had just
// failed (#3733). Nothing was changed; a pipeline that was running is started
// again on its old config, or the answer is CodeRefusedPipelineNotRestarted.
var CodePipelineStopFailed = conduiterr.Register("provisioning.pipeline_stop_failed", codes.FailedPrecondition)

// CodeConfigNotEnriched is raised by ImportAPI when it is handed a pipeline
// config that never went through config.Enrich: the DLQ window size or window
// nack threshold is unset, so the import cannot tell what to store. Every
// source of a config (YAML provisioning, the pipeline API, a deploy, the Kafka
// Connect REST adapter) must enrich and validate before importing; this code
// is the fail-closed answer when one does not, instead of a nil dereference
// halfway through an import.
var CodeConfigNotEnriched = conduiterr.Register("provisioning.config_not_enriched", codes.InvalidArgument)
