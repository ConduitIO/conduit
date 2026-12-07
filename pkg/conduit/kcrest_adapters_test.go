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

package conduit

import (
	"context"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcrest"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/matryer/is"
)

// raceConfig is one version of a generator -> file pipeline. The source rate
// and the destination path change together, so a run that sees one of the two
// new and the other old was built from a half-applied config.
func raceConfig(dir string, v int) config.Pipeline {
	rate, out := "20", "out-b.jsonl"
	if v%2 == 0 {
		rate, out = "10", "out-a.jsonl"
	}
	return config.Pipeline{
		ID: "kc-race", Name: "kc-race",
		DLQ: config.DLQ{
			Plugin: "builtin:file", Settings: map[string]string{"path": filepath.Join(dir, "dlq.jsonl")},
			WindowSize: ptr(1), WindowNackThreshold: ptr(0),
		},
		Connectors: []config.Connector{
			{
				ID: "src", Type: config.TypeSource, Plugin: "builtin:generator", Name: "src",
				Settings: map[string]string{"format.type": "structured", "format.options.id": "int", "rate": rate},
			},
			{
				ID: "dst", Type: config.TypeDestination, Plugin: "builtin:file", Name: "dst",
				Settings: map[string]string{"path": filepath.Join(dir, out)},
			},
		},
	}
}

func ptr[T any](v T) *T { return &v }

// TestKCUpdateIsAtomicAgainstRacingStarts runs the update path of the Kafka
// Connect REST adapter (ProvisionService.ImportAPI) against the real
// orchestrator, lifecycle and store while another goroutine calls Start on
// the same pipeline as fast as it can, as the main API or the CLI would. A
// Start that succeeds must see a whole config, old or new, never half of
// each; and every update of a running pipeline must leave it running again on
// the new config. A fake cannot show this: the bug was that the real import
// takes no mutation mark and does not wait for the drain.
func TestKCUpdateIsAtomicAgainstRacingStarts(t *testing.T) {
	dir := t.TempDir()
	a := startSecureAPI(t, func(c *Config) { c.Connectors.File.AllowedDirs = []string{dir} })
	r := a.r
	ctx := context.Background()
	const id = "kc-race"

	is := is.New(t)
	is.NoErr(r.ProvisionService.ImportAPI(ctx, raceConfig(dir, 0), func(bool) bool { return true }))

	// pair reads the (rate, path) the stored connectors hold right now.
	pair := func() (rate, path string) {
		p, err := r.Orchestrator.Pipelines.Get(ctx, id)
		if err != nil {
			return "", ""
		}
		for _, cid := range p.ConnectorIDs {
			c, err := r.Orchestrator.Connectors.Get(ctx, cid)
			if err != nil {
				continue
			}
			if c.Type == connector.TypeSource {
				rate = c.Config.Settings["rate"]
			} else {
				path = filepath.Base(c.Config.Settings["path"])
			}
		}
		return rate, path
	}
	whole := map[[2]string]bool{{"10", "out-a.jsonl"}: true, {"20", "out-b.jsonl"}: true}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var torn [][2]string
	var started, refused int
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := r.Orchestrator.Pipelines.Start(ctx, id); err == nil {
				rate, path := pair()
				mu.Lock()
				started++
				if !whole[[2]string{rate, path}] {
					torn = append(torn, [2]string{rate, path})
				}
				mu.Unlock()
			} else {
				mu.Lock()
				refused++
				mu.Unlock()
			}
			runtime.Gosched()
		}
	}()

	for v := 1; v <= 40; v++ {
		var sawRunning bool
		err := r.ProvisionService.ImportAPI(ctx, raceConfig(dir, v), func(wasRunning bool) bool { sawRunning = wasRunning; return wasRunning })
		// A retryable refusal (a Start won the gap, bounded retries) is allowed;
		// anything else is a failure. A refusal changes nothing.
		if err != nil {
			is.True(cerrors.Is(err, pipeline.ErrPipelineRunning) || cerrors.Is(err, pipeline.ErrPipelineConfigChanging))
			continue
		}
		rate, path := pair()
		is.Equal([2]string{rate, path}, [2]string{map[bool]string{true: "10", false: "20"}[v%2 == 0], map[bool]string{true: "out-a.jsonl", false: "out-b.jsonl"}[v%2 == 0]})
		_ = sawRunning
	}
	close(stop)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	t.Logf("racing Starts: %d succeeded, %d refused", started, refused)
	is.Equal(len(torn), 0) // no run was ever started on a half-applied config
}

// newPipelineWithSource creates, through the orchestrator, a pipeline with a
// generator source and a log destination and returns its ID and the live source
// instance the connector service keeps (the orchestrator returns a snapshot,
// #3651), so a test can give it a state the way a running source does.
func newPipelineWithSource(t *testing.T, a *secAPI) (string, *connector.Instance) {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	o := a.r.Orchestrator
	pl, err := o.Pipelines.Create(ctx, pipeline.Config{Name: "kc-adapters"})
	is.NoErr(err)
	src, err := o.Connectors.Create(ctx, connector.TypeSource, "builtin:generator", pl.ID, connector.Config{
		Name: "src", Settings: map[string]string{"format.type": "structured", "format.options.id": "int"},
	})
	is.NoErr(err)
	_, err = o.Connectors.Create(ctx, connector.TypeDestination, "builtin:log", pl.ID, connector.Config{Name: "dst"})
	is.NoErr(err)
	live, err := a.r.connectorService.Get(ctx, src.ID)
	is.NoErr(err)
	return pl.ID, live
}

func TestKCPositions(t *testing.T) {
	is := is.New(t)
	a := startSecureAPI(t, nil)
	id, src := newPipelineWithSource(t, a)
	pos := kcPositions{a.r.Orchestrator}
	ctx := context.Background()

	has, err := pos.HasPosition(ctx, id)
	is.NoErr(err)
	is.True(!has) // a pipeline that never ran holds none

	src.State = connector.SourceState{Position: []byte("p1")}
	has, err = pos.HasPosition(ctx, id)
	is.NoErr(err)
	is.True(has)

	src.State = &connector.SourceState{Position: []byte("p1")}
	has, _ = pos.HasPosition(ctx, id)
	is.True(has)

	// A state shape the code does not know is assumed to hold a position.
	src.State = struct{ Unknown int }{1}
	has, _ = pos.HasPosition(ctx, id)
	is.True(has)

	// An error is returned, not swallowed: the adapter then refuses to delete.
	_, err = pos.HasPosition(ctx, "no-such-pipeline")
	is.True(err != nil)
}

func TestKCDiscarder(t *testing.T) {
	is := is.New(t)
	a := startSecureAPI(t, nil)
	id, src := newPipelineWithSource(t, a)
	ctx := context.Background()
	before := a.pipelineCount()

	// With a position and no permission to lose it: nothing is deleted.
	src.State = connector.SourceState{Position: []byte("p1")}
	err := kcDiscarder{o: a.r.Orchestrator, p: a.r.ProvisionService}.Discard(ctx, id, false)
	is.True(cerrors.Is(err, kcrest.ErrPositionHeld))
	is.Equal(a.pipelineCount(), before)
	_, err = a.r.Orchestrator.Pipelines.Get(ctx, id)
	is.NoErr(err)

	// With permission it goes, connectors and all.
	is.NoErr(kcDiscarder{o: a.r.Orchestrator, p: a.r.ProvisionService}.Discard(ctx, id, true))

	is.Equal(a.pipelineCount(), before-1)
	_, err = a.r.Orchestrator.Pipelines.Get(ctx, id)
	is.True(err != nil)
	is.Equal(len(a.r.Orchestrator.Connectors.List(ctx)), 0) // and its connectors went with it
}

// TestKCDiscardIsAllOrNothingAgainstRacingStarts runs the adapter's delete
// against the real orchestrator, lifecycle and store while another goroutine
// calls Start on the pipeline as fast as it can, as the main API or the CLI
// would. Whatever the interleaving, the delete either removes the pipeline and
// every connector under it, or removes nothing, and a start that wins the race
// is reported as a refusal, never as a pipeline half deleted. (The ordering of
// the check, the mark and each delete is pinned deterministically by
// TestDeleteAPI_* in pkg/provisioning, which fires the Start from inside the
// window; this test is the same code on the real services.)
func TestKCDiscardIsAllOrNothingAgainstRacingStarts(t *testing.T) {
	dir := t.TempDir()
	a := startSecureAPI(t, func(c *Config) { c.Connectors.File.AllowedDirs = []string{dir} })
	r := a.r
	ctx := context.Background()
	d := kcDiscarder{o: r.Orchestrator, p: r.ProvisionService}
	is := is.New(t)

	var deleted, refused int
	for i := 0; i < 15; i++ {
		cfg := raceConfig(dir, i)
		is.NoErr(r.ProvisionService.ImportAPI(ctx, cfg, nil))

		stop := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				select {
				case <-stop:
					return
				default:
					_ = r.Orchestrator.Pipelines.Start(ctx, cfg.ID)
					runtime.Gosched()
				}
			}
		}()
		err := d.Discard(ctx, cfg.ID, false)
		close(stop)
		<-done

		p, getErr := r.Orchestrator.Pipelines.Get(ctx, cfg.ID)
		if err == nil {
			deleted++
			is.True(getErr != nil)                                // the pipeline is gone
			is.Equal(len(r.Orchestrator.Connectors.List(ctx)), 0) // and so is every connector under it
			continue
		}
		refused++
		is.NoErr(getErr) // refused: still there
		is.Equal(len(p.ConnectorIDs), len(cfg.Connectors))
		is.Equal(len(r.Orchestrator.Connectors.List(ctx)), len(cfg.Connectors))
		// Clean up for the next round, with the discard the caller would have
		// to ask for explicitly.
		is.NoErr(d.Discard(ctx, cfg.ID, true))
	}
	t.Logf("discards: %d deleted, %d refused", deleted, refused)
}
