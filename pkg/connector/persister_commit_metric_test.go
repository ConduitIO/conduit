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
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics"
	condprom "github.com/conduitio/conduit/pkg/foundation/metrics/prometheus"
	"github.com/matryer/is"
	promclient "github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// commitHistogram returns the conduit_persister_commit_seconds histogram of
// store from reg, or nil.
func commitHistogram(t *testing.T, reg *promclient.Registry, store string) *dto.Histogram {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "conduit_persister_commit_seconds" {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "store" && l.GetValue() == store {
					return m.GetHistogram()
				}
			}
		}
	}
	return nil
}

// Addresses #3488: every store commit of the persister is observed in
// conduit_persister_commit_seconds, labelled by store type, so an fsync stall
// the durable defaults add (#3470) is visible. The observation covers Commit
// only: the test holds the commit for 50 ms and expects the sample to be at
// least that long, and a persister built without a store type reports under
// "other".
func TestPersister_CommitDurationMetric(t *testing.T) {
	// The metric's label values are bound when the persister is built, so the
	// backend is registered first (as the runtime does).
	reg := condprom.NewRegistry(nil)
	metrics.Register(reg)
	promReg := promclient.NewRegistry()
	if err := promReg.Register(reg); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name    string
		storeIn string // "" builds the persister without the option
		store   string // expected label; "" means the same as storeIn
	}{
		{"named store badger", "badger", ""},
		{"named store postgres", "postgres", ""},
		{"unknown type is other", "made-up", "other"},
		{"no option is other", "", "other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var opts []PersisterOption
			if tt.storeIn != "" {
				opts = append(opts, WithPersisterStoreType(tt.storeIn))
			}
			if tt.store == "" {
				tt.store = tt.storeIn
			}
			is := is.New(t)
			ctx := context.Background()
			db := newCrashDB()
			db.commitGate = make(chan struct{})
			p := NewPersister(log.Nop(), db, time.Hour, 1000, opts...)

			before, beforeSum := uint64(0), 0.0
			if h := commitHistogram(t, promReg, tt.store); h != nil {
				before, beforeSum = h.GetSampleCount(), h.GetSampleSum()
			}
			done := make(chan struct{})
			is.NoErr(p.Persist(ctx, durableTestConn("src", 1), 1, func(error) { close(done) }))
			p.Flush(ctx)
			select {
			case <-db.commitEntered:
			case <-time.After(5 * time.Second):
				t.Fatal("the persister never committed")
			}
			time.Sleep(50 * time.Millisecond)
			close(db.commitGate)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the persister never acked")
			}

			h := commitHistogram(t, promReg, tt.store)
			is.True(h != nil)
			is.Equal(h.GetSampleCount()-before, uint64(1))
			is.True(h.GetSampleSum()-beforeSum >= 0.05) // the held commit is in the sample
		})
	}
}
