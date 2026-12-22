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
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/goccy/go-json"
	"google.golang.org/grpc/codes"
)

// Lifecycle provenance (#3816).
//
// A source with no LastActiveConfig and no stored position gets the "created"
// lifecycle event, and connectors read "created" as "first start ever"
// (lifecycle_config.go). From this version on, every Open records the start
// durably before the plugin opens, whether or not the plugin implements the
// lifecycle events (activateConfig), so "no LastActiveConfig" means "never
// started" for a connector this version has looked after since it was
// created.
//
// It does not mean that for a connector that existed before this version
// first opened the store: an older version may have started it without
// recording anything (it predates lifecycle events, or its plugin answered
// Unimplemented). Conduit has no evidence either way, and a wrong "created"
// can skip records without bound (a Kinesis source with startFromLatest
// starts at the tip). So, per DeVaris's decision of 2026-12-21 (fail closed),
// such a connector is refused with CodeConnectorLifecycleProvenanceUnknown
// until an operator recreates it or confirms that its next start is its first
// (Conduit config connectors.lifecycle.confirm-first-start).
//
// "Existed before" is decided against an instance-level marker,
// lifecycleTrackingKey, written once, by the first boot of this version: a
// connector whose CreatedAt is not after the marker's Since is pre-tracking.
// The marker is moved forward (rebased) when Init finds evidence that a
// version without this tracking wrote to the store after the marker was
// written (a downgrade and re-upgrade), because that version may have started
// connectors created since without recording it. The evidence is the pipeline
// record: this version stamps every pipeline record it writes
// (pipeline.StartsTrackedField), and an older version drops the stamp when it
// rewrites the record, which it does whenever it creates a pipeline, adds a
// connector to one, or starts or stops one.

// CodeConnectorLifecycleProvenanceUnknown is raised when a source that may
// already have run would get the "created" lifecycle event: it has no stored
// position and no recorded start, and it was created before this Conduit
// version began recording connector starts (or before an older version was
// found to have written to the store since). Conduit cannot tell a connector
// that never started from one an older version started without recording it,
// and connectors treat "created" as their first start (a Kinesis source with
// startFromLatest starts at the tip of the stream and skips every record it
// had not acked), so the pipeline stops instead (#3816). Recreate the
// connector, or list its ID in connectors.lifecycle.confirm-first-start if
// this really is its first start.
var CodeConnectorLifecycleProvenanceUnknown = conduiterr.Register("connector.lifecycle_provenance_unknown", codes.FailedPrecondition)

// ConfirmFirstStartConfigPath is the Conduit configuration key that lists the
// connector IDs an operator confirms have never started.
const ConfirmFirstStartConfigPath = "connectors.lifecycle.confirm-first-start"

// lifecycleTrackingKey is the store key of the instance-level marker. It is
// outside storeKeyPrefix, so Store.GetAll never reads it, and a version that
// does not know it leaves it alone (tests/upgrade/storecompat,
// TestStoreCompat_UnknownKeyPrefixesIgnoredAndPreserved).
const lifecycleTrackingKey = "connector:lifecycle-tracking:v1"

// StartsTrackedField is the name of the field this version adds to every
// pipeline record it writes (pkg/pipeline encodes it). An older version drops
// it when it rewrites the record, which is how Init sees that one ran.
const StartsTrackedField = "ConnectorStartsTracked"

// pipelineStoreKeyPrefix is pkg/pipeline's store key prefix. It is repeated
// here, not imported, because pkg/pipeline does not depend on this package
// and this package does not depend on it; TestLifecycleTracking_PipelineStamp
// writes a record through pipeline.Store and reads it back through this
// prefix, so a change on either side fails that test.
const pipelineStoreKeyPrefix = "pipeline:instance:"

// Reasons recorded in the marker.
const (
	trackingReasonFirstBoot  = "first-boot"
	trackingReasonDowngrade  = "untracked-writer-detected"
	trackingReasonUnreadable = "marker-unreadable"
)

// trackingRecord is the stored form of the marker.
type trackingRecord struct {
	// Version is 1. A reader that sees a higher version still uses Since.
	Version int
	// Since is when this version began recording connector starts. A
	// connector whose CreatedAt is not after it is pre-tracking.
	Since time.Time
	// Reason says why Since has its value: the first boot, or a rebase.
	Reason string
	// WrittenAt is when the record was written.
	WrittenAt time.Time
}

// lifecycleTracking is what an Instance needs to decide its provenance. The
// Service builds it in Init and attaches it to every instance it loads or
// creates (Restore only takes back an instance one of those built). It is
// never changed after Init, so it needs no lock.
type lifecycleTracking struct {
	since     time.Time
	confirmed map[string]bool
}

// provenanceUnknown reports whether inst was created before tracking began,
// so that "no LastActiveConfig" is no evidence that it never started.
//
// A nil tracking means the instance was not built by a Service (unit tests,
// the chaos children that drive an Instance directly) and has no marker to
// compare with. Every production instance comes from Service.Init or Create,
// which attach it (TestService_AttachesLifecycleTracking).
func (t *lifecycleTracking) provenanceUnknown(inst *Instance) bool {
	if t == nil {
		return false
	}
	return !inst.CreatedAt.After(t.since)
}

// provenanceError is the refusal for a pre-tracking source with no position
// and no LastActiveConfig.
func provenanceError(inst *Instance, since time.Time) error {
	ce := conduiterr.New(CodeConnectorLifecycleProvenanceUnknown, fmt.Sprintf(
		"source connector %q (plugin %q, pipeline %q) has no stored position and no recorded start, and it was "+
			"created (%s) before this Conduit began recording connector starts (%s): Conduit cannot tell whether it "+
			"already ran, so it does not send the \"created\" lifecycle event, which connectors treat as their first "+
			"start, and refuses to start it",
		inst.ID, inst.Plugin, inst.PipelineID,
		inst.CreatedAt.UTC().Format(time.RFC3339Nano), since.UTC().Format(time.RFC3339Nano),
	))
	ce.ConfigPath = ConfirmFirstStartConfigPath
	ce.Suggestion = fmt.Sprintf("either recreate the connector (delete it and create it again; its first start is then "+
		"a genuine first start), or, if you know it has never started, add %q to %s in Conduit's configuration and "+
		"restart Conduit; remove it after the pipeline is running. See docs/operations/connector-lifecycle-provenance-unknown.md",
		inst.ID, ConfirmFirstStartConfigPath)
	// Fatal: a restart by the error recovery would only refuse again. The
	// pipeline degrades and waits for the operator.
	return cerrors.FatalError(ce)
}

// isProvenanceCandidate reports whether inst is a source that a start would
// send "created" with nothing stored to show it never ran: settings present
// (an event is due), no LastActiveConfig, no stored position. Stored state of
// an unknown type is not a candidate; Open refuses it on its own
// (CodeConnectorLifecycleStateUnknown).
func isProvenanceCandidate(inst *Instance) bool {
	if inst.Type != TypeSource || inst.ProvisionedBy == ProvisionTypeDLQ {
		return false
	}
	if inst.Config.Settings == nil || inst.LastActiveConfig.Settings != nil {
		return false
	}
	progress, err := sourceHasStoredProgress(inst)
	return err == nil && !progress
}

// loadLifecycleTracking reads the marker, writes it on the first boot, and
// rebases it when the store shows that a version without tracking wrote to it
// since. It is called by Service.Init before any connector starts. Any store
// error fails Init: the marker decides whether a start may send "created".
func loadLifecycleTracking(
	ctx context.Context,
	logger log.CtxLogger,
	db database.DB,
	connectors map[string]*Instance,
	now time.Time,
) (time.Time, error) {
	raw, err := db.Get(ctx, lifecycleTrackingKey)
	switch {
	case cerrors.Is(err, database.ErrKeyNotExist):
		since := trackingSince(now, connectors)
		if werr := writeTrackingRecord(ctx, db, since, trackingReasonFirstBoot, now); werr != nil {
			return time.Time{}, werr
		}
		logger.Info(ctx).
			Time("since", since).
			Msg("began recording connector starts; sources created before this time that have no stored position " +
				"and no recorded start refuse to start until recreated or confirmed " +
				"(connector.lifecycle_provenance_unknown)")
		return since, nil
	case err != nil:
		return time.Time{}, cerrors.Errorf("could not read the connector lifecycle tracking marker: %w", err)
	}

	var rec trackingRecord
	// Invariant 3 (#3816): a marker that cannot be read cannot say which
	// connectors are tracked. Treat every existing connector as
	// pre-tracking: it can only refuse more starts, never send "created" to
	// one that may have run.
	// guard: connector-lifecycle-tracking-unreadable-rebases tests=^TestLifecycleTracking_UnreadableMarkerRebases$
	if derr := json.Unmarshal(raw, &rec); derr != nil || rec.Since.IsZero() {
		since := trackingSince(now, connectors)
		logger.Error(ctx).
			Bytes("marker", raw).
			Time("since", since).
			Msg("the connector lifecycle tracking marker is unreadable; treating every existing connector as created " +
				"before tracking began")
		if werr := writeTrackingRecord(ctx, db, since, trackingReasonUnreadable, now); werr != nil {
			return time.Time{}, werr
		}
		return since, nil
	}

	untracked, err := untrackedWriterEvidence(ctx, db, connectors, rec.Since)
	if err != nil {
		return time.Time{}, err
	}
	// Invariant 3 (#3816): a version without tracking wrote to the store
	// after the marker (a downgrade, then this upgrade again). It may have
	// started any connector created since without recording it, so tracking
	// starts again from now: those connectors become pre-tracking and are
	// refused like any other until recreated or confirmed.
	// guard: connector-lifecycle-tracking-rebase-on-untracked-writer tests=^TestLifecycleTracking_DowngradeRebases$
	if len(untracked) > 0 {
		since := trackingSince(now, connectors)
		logger.Warn(ctx).
			Strs("connectors", untracked).
			Time("previous_since", rec.Since).
			Time("since", since).
			Msg("a Conduit version that does not record connector starts wrote to this store after this version " +
				"began recording them (a downgrade?); sources without a stored position and without a recorded start " +
				"refuse to start until recreated or confirmed (connector.lifecycle_provenance_unknown)")
		if werr := writeTrackingRecord(ctx, db, since, trackingReasonDowngrade, now); werr != nil {
			return time.Time{}, werr
		}
		return since, nil
	}
	return rec.Since, nil
}

// trackingSince is the marker time for a (re)base at now: now, or the latest
// CreatedAt of an existing connector if that is later (a clock that ran ahead
// when the connector was created), so that every connector existing at this
// point is pre-tracking whatever the clock did.
func trackingSince(now time.Time, connectors map[string]*Instance) time.Time {
	since := now.UTC()
	for _, c := range connectors {
		if c.CreatedAt.After(since) {
			since = c.CreatedAt.UTC()
		}
	}
	return since
}

// untrackedWriterEvidence returns the IDs of the post-marker candidate
// sources (see isProvenanceCandidate) whose pipeline record does not carry
// StartsTrackedField. This version writes a pipeline record whenever it
// creates the pipeline or adds a connector to it, so the record of a
// candidate created by this version carries the stamp unless a version
// without tracking rewrote it afterwards (and so may have started the
// pipeline). A missing record counts as evidence too.
func untrackedWriterEvidence(ctx context.Context, db database.DB, connectors map[string]*Instance, since time.Time) ([]string, error) {
	var ids []string
	stamped := make(map[string]bool)
	for id, c := range connectors {
		if !c.CreatedAt.After(since) || !isProvenanceCandidate(c) {
			continue
		}
		ok, seen := stamped[c.PipelineID]
		if !seen {
			var err error
			ok, err = pipelineRecordStamped(ctx, db, c.PipelineID)
			if err != nil {
				return nil, err
			}
			stamped[c.PipelineID] = ok
		}
		if !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// pipelineRecordStamped reports whether the stored record of pipelineID
// carries StartsTrackedField set to true. A missing record is reported as
// not stamped.
func pipelineRecordStamped(ctx context.Context, db database.DB, pipelineID string) (bool, error) {
	raw, err := db.Get(ctx, pipelineStoreKeyPrefix+pipelineID)
	if cerrors.Is(err, database.ErrKeyNotExist) {
		return false, nil
	}
	if err != nil {
		return false, cerrors.Errorf("could not read pipeline %q to check how its connectors were started: %w", pipelineID, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false, nil //nolint:nilerr // an unreadable record is no evidence of tracking: not stamped
	}
	v, ok := fields[StartsTrackedField]
	return ok && string(v) == "true", nil
}

func writeTrackingRecord(ctx context.Context, db database.DB, since time.Time, reason string, now time.Time) error {
	raw, err := json.Marshal(trackingRecord{Version: 1, Since: since.UTC(), Reason: reason, WrittenAt: now.UTC()})
	if err != nil {
		return cerrors.Errorf("could not encode the connector lifecycle tracking marker: %w", err)
	}
	if err := db.Set(ctx, lifecycleTrackingKey, raw); err != nil {
		return cerrors.Errorf("could not write the connector lifecycle tracking marker: %w", err)
	}
	return nil
}

// reportConfirmations logs, once at Init, what each confirmed ID does: a
// connector that will get "created" on its next start because of it, or an
// entry that has no effect and should be removed.
func reportConfirmations(ctx context.Context, logger log.CtxLogger, t *lifecycleTracking, connectors map[string]*Instance) {
	ids := make([]string, 0, len(t.confirmed))
	for id := range t.confirmed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		c, ok := connectors[id]
		switch {
		case !ok:
			logger.Warn(ctx).Str(log.ConnectorIDField, id).
				Msgf("%s lists a connector that does not exist; remove the entry", ConfirmFirstStartConfigPath)
		case isProvenanceCandidate(c) && t.provenanceUnknown(c):
			logger.Warn(ctx).Str(log.ConnectorIDField, id).
				Msgf("%s confirms that this source has never started: its next start sends the \"created\" lifecycle "+
					"event; remove the entry once the pipeline runs", ConfirmFirstStartConfigPath)
		default:
			logger.Warn(ctx).Str(log.ConnectorIDField, id).
				Msgf("%s lists a connector whose start does not need it (it has a recorded start or position, or was "+
					"created after tracking began); the entry has no effect, remove it", ConfirmFirstStartConfigPath)
		}
	}
}
