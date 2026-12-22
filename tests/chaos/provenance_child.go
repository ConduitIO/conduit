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

package chaos

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/conduitio/conduit-commons/database"
	"github.com/conduitio/conduit-commons/database/badger"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/goccy/go-json"
	"github.com/rs/zerolog"
)

// The lifecycle provenance cases (#3816, provenance_sigkill_test.go). Unlike
// the other children, this one goes through connector.Service, because the
// decision under test is made from what Service.Create writes
// (FirstStartPending) and what Service.Init reads back.
//
// Actions (envProvAction):
//
//   - "seed-old": write what an older Conduit leaves behind for a source that
//     ran without acking anything and without recording its start: a
//     connector record with no LastActiveConfig and no state, created a day
//     ago, without FirstStartPending.
//   - "start": Service.Init, create the source (and its pipeline record) if
//     it does not exist, open it, and read one batch without acking. Prints
//     markerProvReading and blocks until the parent kills it, or prints
//     markerProvRefused with the error code and exits 0.
//   - "recreate": Service.Init, delete the source and create it again under
//     the same ID (the operator's first remedy), then exit.
//   - "boot": Service.Init only, then exit.
//   - "create": Service.Init, create the source and its pipeline record
//     without starting it, then exit.
//   - "old-start": what v0.23.0 does when it opens the stored source, read
//     straight from the record v0.23.0 decodes (oldBinaryStart): it sends
//     "created" when its comparison of LastActiveConfig and Config says so,
//     reads, and is SIGKILLed before its asynchronous LastActiveConfig write
//     (v0.23.0 pkg/connector/source.go:363-385) reaches the store. It writes
//     nothing.
//   - "seed-downgraded": as "seed-old", but created now: what an older
//     version leaves when it creates and runs a source on the store after
//     this version ran (a downgrade), before the upgrade back.
//
// The plugin appends "created" to envOnCreatedLog (fsynced) on every
// "created" event it handles; with envProvUnimplemented it answers
// Unimplemented instead, as a plugin built before lifecycle events does.
const (
	envProvMode          = "CONDUIT_CHAOS_PROVENANCE_MODE"
	envProvAction        = "CONDUIT_CHAOS_PROVENANCE_ACTION"
	envProvUnimplemented = "CONDUIT_CHAOS_PROVENANCE_UNIMPLEMENTED"
	envProvConfirm       = "CONDUIT_CHAOS_PROVENANCE_CONFIRM"

	markerProvReading = "PROVENANCE_READING"
	markerProvRefused = "PROVENANCE_REFUSED"
	markerProvDone    = "PROVENANCE_DONE"
)

func runChildProvenance() {
	ctx := context.Background()
	cfg := parseChildEnv()
	logPath := os.Getenv(envOnCreatedLog)
	if logPath == "" {
		provFatal(fmt.Errorf("missing %s", envOnCreatedLog))
	}

	bdb, err := badger.New(zerolog.Nop(), cfg.dbDir)
	if err != nil {
		provFatal(fmt.Errorf("open badger db: %w", err))
	}
	var db database.DB = bdb
	logger := log.New(zerolog.Nop())

	runOlderVersionAction(ctx, logger, db, logPath)

	persister := connector.NewPersister(logger, db, effectivePersistDelay(cfg), connector.DefaultPersisterBundleCountThreshold)
	var opts []connector.ServiceOption
	if ids := os.Getenv(envProvConfirm); ids != "" {
		opts = append(opts, provConfirm(strings.Split(ids, ",")))
	}
	svc := connector.NewService(logger, db, persister, opts...)
	if err := svc.Init(ctx); err != nil {
		provFatal(fmt.Errorf("init connector service: %w", err))
	}
	if os.Getenv(envProvAction) == "boot" {
		fmt.Println(markerProvDone)
		os.Exit(exitOK)
	}

	upstream, err := openUpstreamStore(cfg.upstreamDir, cfg.prune)
	if err != nil {
		provFatal(err)
	}
	plugin := &chaosPlugin{store: upstream, total: cfg.total, holdAt: cfg.holdAt}
	if os.Getenv(envProvUnimplemented) == envValueTrue {
		plugin.onCreated = func() error { return pconnector.ErrUnimplemented }
	} else {
		plugin.onCreated = func() error { return appendSynced(logPath, "created\n") }
	}
	fetcher := staticFetcher{instancePlugin: staticDispenser{source: plugin}}

	if os.Getenv(envProvAction) == "recreate" {
		if err := svc.Delete(ctx, instanceID, fetcher); err != nil {
			provFatal(fmt.Errorf("delete: %w", err))
		}
		createProvSource(ctx, logger, db, svc)
		fmt.Println(markerProvDone)
		os.Exit(exitOK)
	}

	if os.Getenv(envProvAction) == "create" {
		createProvSource(ctx, logger, db, svc)
		fmt.Println(markerProvDone)
		os.Exit(exitOK)
	}

	inst, err := svc.Get(ctx, instanceID)
	if cerrors.Is(err, connector.ErrInstanceNotFound) {
		inst = createProvSource(ctx, logger, db, svc)
	} else if err != nil {
		provFatal(err)
	}
	c, err := inst.Connector(ctx, fetcher)
	if err != nil {
		provFatal(fmt.Errorf("build connector: %w", err))
	}
	src := c.(*connector.Source)
	if err := src.Open(ctx); err != nil {
		reason := conduiterr.ReasonOf(err)
		if reason == "" {
			provFatal(fmt.Errorf("source open failed without a code: %w", err))
		}
		fmt.Printf("%s %s\n", markerProvRefused, reason)
		os.Exit(exitOK)
	}
	recs, err := src.Read(ctx)
	if err != nil {
		provFatal(fmt.Errorf("read: %w", err))
	}
	fmt.Printf("%s %d\n", markerProvReading, len(recs))
	select {} // the parent SIGKILLs this process; nothing is acked
}

// runOlderVersionAction runs the actions that stand for an older Conduit
// (they never return) and returns for the ones this version runs.
func runOlderVersionAction(ctx context.Context, logger log.CtxLogger, db database.DB, logPath string) {
	switch action := os.Getenv(envProvAction); action {
	case "seed-old":
		seedOldConnector(ctx, logger, db, time.Now().UTC().Add(-24*time.Hour))
		fmt.Println(markerProvDone)
		os.Exit(exitOK)
	case "seed-downgraded":
		seedOldConnector(ctx, logger, db, time.Now().UTC())
		fmt.Println(markerProvDone)
		os.Exit(exitOK)
	case "old-start":
		oldBinaryStart(ctx, db, logPath)
	case "start", "recreate", "boot", "create":
	default:
		provFatal(fmt.Errorf("unknown %s %q", envProvAction, action))
	}
}

// createProvSource creates the source through the Service and writes its
// pipeline record through pipeline.Store, as the orchestrator does.
func createProvSource(ctx context.Context, logger log.CtxLogger, db database.DB, svc *connector.Service) *connector.Instance {
	inst, err := svc.Create(ctx, instanceID, connector.TypeSource, instancePlugin, instancePipe,
		connector.Config{Name: instanceID, Settings: map[string]string{"k": "v"}}, connector.ProvisionTypeAPI)
	if err != nil {
		provFatal(fmt.Errorf("create: %w", err))
	}
	writePipelineRecord(ctx, logger, db)
	return inst
}

func writePipelineRecord(ctx context.Context, _ log.CtxLogger, db database.DB) {
	pl := &pipeline.Instance{ID: instancePipe, ConnectorIDs: []string{instanceID}, CreatedAt: time.Now().UTC()}
	if err := pipeline.NewStore(db).Set(ctx, instancePipe, pl); err != nil {
		provFatal(fmt.Errorf("write pipeline record: %w", err))
	}
}

// seedOldConnector writes the records an older Conduit leaves for a source
// that it started without recording the start (it predated lifecycle events,
// or its plugin answered Unimplemented) and that never had a record acked.
func seedOldConnector(ctx context.Context, logger log.CtxLogger, db database.DB, created time.Time) {
	inst := &connector.Instance{
		ID: instanceID, Type: connector.TypeSource, PipelineID: instancePipe, Plugin: instancePlugin,
		Config:        connector.Config{Name: instanceID, Settings: map[string]string{"k": "v"}},
		ProvisionedBy: connector.ProvisionTypeAPI,
		CreatedAt:     created, UpdatedAt: created,
	}
	if err := connector.NewStore(db, logger).Set(ctx, instanceID, inst); err != nil {
		provFatal(fmt.Errorf("seed connector: %w", err))
	}
	// The pipeline record as an older version encodes it.
	raw := fmt.Sprintf(`{"ID":%q,"Config":{"Name":%q},"CreatedAt":%q,"ConnectorIDs":[%q],"Status":2}`,
		instancePipe, instancePipe, created.Format(time.RFC3339Nano), instanceID)
	if err := db.Set(ctx, "pipeline:instance:"+instancePipe, []byte(raw)); err != nil {
		provFatal(fmt.Errorf("seed pipeline: %w", err))
	}
}

// oldBinaryStart decides the lifecycle event the way v0.23.0 does at a
// source start (Source.Open: triggerLifecycleEvent(LastActiveConfig.Settings,
// Config.Settings), with isEqual at pkg/connector/source.go:1475), from the
// stored record decoded as v0.23.0's Store.decode does (go-json, unknown
// fields ignored). A previous config it cannot resolve refuses the start
// (markerProvRefused with the code) before any event. On "created" the plugin
// records it; then the source reads and waits to be killed, having written
// nothing.
func oldBinaryStart(ctx context.Context, db database.DB, logPath string) {
	raw, err := db.Get(ctx, "connector:instance:"+instanceID)
	if err != nil {
		provFatal(fmt.Errorf("read connector record: %w", err))
	}
	var rec struct {
		Config           struct{ Settings map[string]string }
		LastActiveConfig struct{ Settings map[string]string }
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		provFatal(fmt.Errorf("decode connector record: %w", err))
	}
	last, current := rec.LastActiveConfig.Settings, rec.Config.Settings
	if !v023IsEqual(last, current) && last != nil {
		// pluginSettings(oldConfig, useEvent) at v0.23.0 source.go:1364:
		// an unresolvable previous config fails the start before any event.
		if _, err := env.ResolveSettings(nil, last); err != nil {
			fmt.Printf("%s %s\n", markerProvRefused, conduiterr.ReasonOf(err))
			os.Exit(exitOK)
		}
	}
	if !v023IsEqual(last, current) && last == nil && current != nil {
		if err := appendSynced(logPath, "created\n"); err != nil {
			provFatal(err)
		}
	}
	fmt.Printf("%s 0\n", markerProvReading)
	select {} // the parent SIGKILLs this process before any write
}

// v023IsEqual is v0.23.0's Source.isEqual.
func v023IsEqual(cfg1, cfg2 map[string]string) bool {
	if len(cfg1) != len(cfg2) {
		return false
	}
	for k, v := range cfg1 {
		if w, ok := cfg2[k]; !ok || v != w {
			return false
		}
	}
	return (cfg1 != nil) == (cfg2 != nil)
}

func provFatal(err error) {
	fmt.Fprintf(os.Stderr, "%s: %v\n", markerFatal, err)
	os.Exit(exitBadArgs)
}
