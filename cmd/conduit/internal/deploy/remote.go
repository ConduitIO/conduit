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

package deploy

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/conduitio/conduit/cmd/conduit/api"
	"github.com/conduitio/conduit/pkg/conduit"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/provisioning"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	apiv1 "github.com/conduitio/conduit/proto/api/v1"
	"google.golang.org/grpc/codes"
)

// probeTimeout bounds how long NewService waits to find out whether a
// Conduit server is reachable at cfg.API.GRPC.Address before falling back to
// NewLocalService. deploy/apply are one-shot CLI commands; a hung probe
// against a misconfigured/firewalled address (rather than a fast "connection
// refused") must not make them hang indefinitely.
const probeTimeout = 3 * time.Second

// RemoteService is a PlanApplier backed by a running Conduit server's
// PlanPipeline/ApplyPipeline RPCs (see
// docs/design-documents/20260708-live-server-deploy-apply.md) instead of a
// directly-opened local store (NewLocalService). Unlike the standalone path
// — which refuses outright to touch a pipeline it believes is running, see
// NewLocalService's doc on why that belief can't always be trusted anyway —
// RemoteService's ApplyPlan can apply to a genuinely RUNNING pipeline: the
// server (which owns the pipeline's actual lifecycle) drives a graceful
// stop-drain-restart via provisioning.Service.ApplyPlanLive. Whether a
// restart-class change is *authorized* against a running pipeline is a
// server-side operator decision (conduit.Config.API.AllowLiveRestartApply);
// this client has no say in it and gets back a coded
// provisioning.live_apply_unauthorized error if it isn't authorized.
type RemoteService struct {
	client *api.Client

	// verified is set once a PlanPipeline response carried
	// Diff.position_accounting, i.e. the server is new enough for this CLI's
	// connector id format and position accounting. See checkServer.
	verified bool
}

// CodeServerTooOld is raised when the Conduit server answers a plan without
// position accounting: it predates this CLI's connector id format and cannot
// say whether a plan drops a source position. FailedPrecondition: the fix is to
// upgrade the server (or use the CLI version that matches it).
var CodeServerTooOld = conduiterr.Register("provisioning.server_too_old", codes.FailedPrecondition)

// checkServer refuses a server that predates position accounting.
//
// How the server's version is detected: not from a version string. A semver
// comparison fails on nightlies and development builds, and a version number
// says nothing about the behavior this CLI depends on. Instead PlanPipeline
// responses carry Diff.position_accounting (proto field 4), which every server
// that has this CLI's connector id format and the position-drop gate sets and
// every older server leaves false (the proto3 default). GetInfo's version is
// read only to put it in the message.
//
// Why refuse rather than carry on: an older server stores connectors that
// `deploy` created under doubled ids (<pipeline>:<pipeline>:<id>), because
// this CLI used to send already-prefixed ids and the server prefixed them
// again. This CLI sends the ids as the file has them, so against such a
// pipeline the plan deletes every connector (and its position) and creates
// them under new ids; and an older server does not enforce
// allow_position_reset, so it would apply that without a word. Invariant 2.
func (s *RemoteService) checkServer(ctx context.Context, d *apiv1.Diff) error {
	if s.verified || d.GetPositionAccounting() {
		s.verified = true
		return nil
	}
	version := "unknown"
	if resp, err := apiv1.NewInformationServiceClient(s.client.Conn()).GetInfo(ctx, &apiv1.GetInfoRequest{}); err == nil && resp.GetInfo().GetVersion() != "" {
		version = resp.GetInfo().GetVersion()
	}
	ce := conduiterr.New(CodeServerTooOld, fmt.Sprintf(
		"the Conduit server (version %s) predates this CLI (%s): it does not report whether a plan deletes a stored source "+
			"position, and pipelines it deployed store connector ids that this CLI would plan to delete and recreate, "+
			"which resets their source positions", version, conduit.Version(false)))
	ce.Suggestion = "upgrade the Conduit server to the version that matches this CLI, or use the CLI version that matches the server"
	return ce
}

// NewRemoteService wraps an already-connected, already-health-checked client
// as a PlanApplier. The caller owns the client's lifecycle (Close).
func NewRemoteService(client *api.Client) *RemoteService {
	return &RemoteService{client: client}
}

// Plan implements PlanApplier by calling the PlanPipeline RPC — read-only,
// identical semantics to provisioning.Service.Plan (see PipelineAPIv1.PlanPipeline
// server-side), just reached over the wire instead of a local store.
func (s *RemoteService) Plan(ctx context.Context, desired config.Pipeline) (provisioning.Diff, error) {
	resp, err := s.client.PipelineServiceClient.PlanPipeline(ctx, &apiv1.PlanPipelineRequest{
		Config: pipelineDocument(desired),
	})
	if err != nil {
		return provisioning.Diff{}, cerrors.Errorf("failed to plan pipeline against the live server: %w", err)
	}
	if err := s.checkServer(ctx, resp.GetDiff()); err != nil {
		return provisioning.Diff{}, err
	}
	return diffFromProto(resp.GetDiff()), nil
}

// ApplyPlan implements PlanApplier by calling the ApplyPipeline RPC. Against
// a running pipeline with a restart-class change, this can succeed where the
// standalone ApplyPlan always refuses — see RemoteService's doc — or fail
// with provisioning.live_apply_unauthorized if the server wasn't started
// with the operator authorization flag; either way the coded error surfaces
// as-is (wrapped, not swallowed) for cecdysis's exit-code mapping.
func (s *RemoteService) ApplyPlan(ctx context.Context, desired config.Pipeline, hash string, opts ...provisioning.ApplyOption) (provisioning.Diff, error) {
	// `conduit pipelines apply --plan-hash` reaches here without a Plan call.
	// An older server would ignore allow_position_reset and apply anything, so
	// check it before sending the apply.
	if !s.verified {
		if _, err := s.Plan(ctx, desired); err != nil {
			return provisioning.Diff{}, err
		}
	}
	resp, err := s.client.PipelineServiceClient.ApplyPipeline(ctx, &apiv1.ApplyPipelineRequest{
		Config:             pipelineDocument(desired),
		Hash:               hash,
		AllowPositionReset: provisioning.AllowsPositionReset(opts...),
	})
	if err != nil {
		return provisioning.Diff{}, cerrors.Errorf("failed to apply pipeline against the live server: %w", err)
	}
	return diffFromProto(resp.GetDiff()), nil
}

// pipelineDocument converts a config.Pipeline (the parsed/enriched/validated
// desired state deploy.ParseSinglePipeline produces) to its wire shape.
//
// The wire document is the file's shape, not the enriched one: the server's
// enrichAndValidate runs config.Enrich over it, and Enrich is not idempotent,
// it prefixes every connector id with "<pipeline id>:" and every processor id
// with its parent's id and ":". Sending the enriched ids made the server
// prefix them again, so a file whose connector was "pg" was planned as
// "dbz-rb:dbz-rb:pg" against a stored "dbz-rb:pg": an unchanged file planned
// to delete and recreate every connector, and apply would have done it.
// Invariant 2: a connector's identity is the key its position is stored
// under; the plan must never rename it. So the prefixes Enrich added are
// taken off here, exactly inverting it, and
// TestPipelineDocument_RoundTripsThroughServerEnrich holds the pair together.
func pipelineDocument(in config.Pipeline) *apiv1.PipelineDocument {
	connectors := make([]*apiv1.PipelineDocument_Connector, len(in.Connectors))
	for i, c := range in.Connectors {
		processors := make([]*apiv1.PipelineDocument_Processor, len(c.Processors))
		for j, p := range c.Processors {
			processors[j] = pipelineDocumentProcessor(p, c.ID)
		}
		connectors[i] = &apiv1.PipelineDocument_Connector{
			Id:         unprefixID(c.ID, in.ID),
			Type:       c.Type,
			Plugin:     c.Plugin,
			Name:       c.Name,
			Settings:   c.Settings,
			Processors: processors,
		}
	}

	processors := make([]*apiv1.PipelineDocument_Processor, len(in.Processors))
	for i, p := range in.Processors {
		processors[i] = pipelineDocumentProcessor(p, in.ID)
	}

	var dlq *apiv1.PipelineDocument_DLQ
	if in.DLQ.WindowSize != nil || in.DLQ.WindowNackThreshold != nil || in.DLQ.Plugin != "" || len(in.DLQ.Settings) > 0 {
		dlq = &apiv1.PipelineDocument_DLQ{
			Plugin:   in.DLQ.Plugin,
			Settings: in.DLQ.Settings,
		}
		if in.DLQ.WindowSize != nil {
			dlq.WindowSize = uint64(*in.DLQ.WindowSize) //nolint:gosec // no risk of overflow, already-validated config
		}
		if in.DLQ.WindowNackThreshold != nil {
			dlq.WindowNackThreshold = uint64(*in.DLQ.WindowNackThreshold) //nolint:gosec // no risk of overflow, already-validated config
		}
	}

	return &apiv1.PipelineDocument{
		Id:          in.ID,
		Status:      in.Status,
		Name:        in.Name,
		Description: in.Description,
		Connectors:  connectors,
		Processors:  processors,
		Dlq:         dlq,
	}
}

// pipelineDocumentProcessor converts an enriched processor; parentID is the
// enriched id of its parent (the pipeline's or the connector's).
func pipelineDocumentProcessor(in config.Processor, parentID string) *apiv1.PipelineDocument_Processor {
	return &apiv1.PipelineDocument_Processor{
		Id:        unprefixID(in.ID, parentID),
		Plugin:    in.Plugin,
		Settings:  in.Settings,
		Workers:   int32(in.Workers), //nolint:gosec // no risk of overflow, already-validated config
		Condition: in.Condition,
	}
}

// unprefixID inverts the id prefixing in config.Enrich: it removes
// "<parentID>:" from id. An empty id (Enrich leaves it empty so validation can
// report it) and an id without the prefix are returned as they are.
func unprefixID(id, parentID string) string {
	return strings.TrimPrefix(id, parentID+":")
}

// diffFromProto converts an *apiv1.Diff back to provisioning.Diff — the
// exact inverse of pkg/http/api/toproto.Diff — so RemoteService returns the
// same type deploy/apply's rendering (deploy.Render/Summarize) already knows
// how to display, regardless of which PlanApplier produced it.
func diffFromProto(in *apiv1.Diff) provisioning.Diff {
	if in == nil {
		return provisioning.Diff{}
	}
	changes := make([]provisioning.Change, len(in.Changes))
	for i, c := range in.Changes {
		changes[i] = provisioning.Change{
			Resource:    provisioning.Resource(c.Resource),
			ID:          c.Id,
			Action:      provisioning.ChangeAction(c.Action),
			Effect:      provisioning.Effect(c.Effect),
			ConfigPaths: c.ConfigPaths,
			Code:        c.Code,

			DropsPosition: c.DropsPosition,
		}
	}
	return provisioning.Diff{
		PipelineID: in.PipelineId,
		Changes:    changes,
		Hash:       in.Hash,
	}
}

// NewService is deploy/apply's PlanApplier factory: it prefers a live
// Conduit server (reachable at cfg.API.GRPC.Address) so apply can reach a
// running pipeline via ApplyPlanLive, and falls back to NewLocalService
// (Badger, stopped-only) when no server answers — see
// docs/design-documents/20260708-live-server-deploy-apply.md §3. Both
// branches satisfy the same PlanApplier interface with the same Diff/error
// shape, so the caller (DeployCommand/ApplyCommand) doesn't need to know
// which transport served the request; only the underlying behavior differs
// (RemoteService can apply to a running pipeline, NewLocalService never can).
//
// The probe is a bounded-timeout api.NewClient call (which itself performs a
// health check) rather than a bare TCP dial: a process listening on the port
// but not actually serving the Conduit gRPC API (or serving an incompatible
// version) must fall back to standalone, not hand back a client that then
// fails confusingly on the first real RPC.
func NewService(ctx context.Context, cfg conduit.Config) (PlanApplier, func() error, error) {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	client, err := api.NewClient(probeCtx, cfg.API.GRPC.Address, api.WithTokenSource(cfg.API.Token, cfg.API.TokenFile))
	cancel()
	if err == nil {
		return NewRemoteService(client), client.Close, nil
	}

	// No live server reachable at cfg.API.GRPC.Address (connection refused,
	// timed out, or answered but unhealthy) — fall back to the standalone
	// path exactly as before this function existed.
	return NewLocalService(ctx, cfg)
}
