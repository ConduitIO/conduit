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
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// legacyStored is what a v0.17 to v0.22 deploy of file ids src, dst and
// processors proc (on src) and pproc (pipeline level) stored.
func legacyStored() config.Pipeline {
	return config.Pipeline{
		ID:  "p1",
		DLQ: dlqFixture(),
		Connectors: []config.Connector{
			{
				ID: "p1:p1:src", Type: config.TypeSource, Plugin: "builtin:generator",
				Processors: []config.Processor{{ID: "p1:p1:src:p1:src:proc", Plugin: "builtin:base64.encode"}},
			},
			{ID: "p1:p1:dst", Type: config.TypeDestination, Plugin: "builtin:log"},
		},
		Processors: []config.Processor{{ID: "p1:p1:pproc", Plugin: "builtin:base64.encode"}},
	}
}

// legacyDesired is the same file as the current server enriches it.
func legacyDesired() config.Pipeline {
	return config.Pipeline{
		ID:  "p1",
		DLQ: dlqFixture(),
		Connectors: []config.Connector{
			{
				ID: "p1:src", Type: config.TypeSource, Plugin: "builtin:generator",
				Processors: []config.Processor{{ID: "p1:src:proc", Plugin: "builtin:base64.encode"}},
			},
			{ID: "p1:dst", Type: config.TypeDestination, Plugin: "builtin:log"},
		},
		Processors: []config.Processor{{ID: "p1:pproc", Plugin: "builtin:base64.encode"}},
	}
}

func TestAlignLegacyIDs(t *testing.T) {
	t.Run("legacy doubled ids map onto the stored ones", func(t *testing.T) {
		is := is.New(t)
		got := alignLegacyIDs(legacyStored(), legacyDesired())
		is.Equal(got.Connectors[0].ID, "p1:p1:src")
		is.Equal(got.Connectors[1].ID, "p1:p1:dst")
		is.Equal(got.Connectors[0].Processors[0].ID, "p1:p1:src:p1:src:proc")
		is.Equal(got.Processors[0].ID, "p1:p1:pproc")
	})
	t.Run("the caller's config is not modified", func(t *testing.T) {
		is := is.New(t)
		d := legacyDesired()
		_ = alignLegacyIDs(legacyStored(), d)
		is.Equal(d.Connectors[0].ID, "p1:src")
		is.Equal(d.Connectors[0].Processors[0].ID, "p1:src:proc")
	})
	t.Run("a directly stored id is never aliased", func(t *testing.T) {
		is := is.New(t)
		old := legacyStored()
		old.Connectors = append(old.Connectors, config.Connector{ID: "p1:src", Type: config.TypeSource, Plugin: "builtin:generator"})
		got := alignLegacyIDs(old, legacyDesired())
		is.Equal(got.Connectors[0].ID, "p1:src")
	})
	t.Run("an id another desired connector claims is not aliased", func(t *testing.T) {
		is := is.New(t)
		d := legacyDesired()
		d.Connectors = append(d.Connectors, config.Connector{ID: "p1:p1:src", Type: config.TypeSource, Plugin: "builtin:generator"})
		got := alignLegacyIDs(legacyStored(), d)
		is.Equal(got.Connectors[0].ID, "p1:src")
	})
	t.Run("a different type or plugin is not aliased", func(t *testing.T) {
		is := is.New(t)
		d := legacyDesired()
		d.Connectors[0].Plugin = "builtin:kafka"
		d.Connectors[1].Type = config.TypeSource
		got := alignLegacyIDs(legacyStored(), d)
		is.Equal(got.Connectors[0].ID, "p1:src")
		is.Equal(got.Connectors[1].ID, "p1:dst")
	})
	t.Run("other shapes are not aliased", func(t *testing.T) {
		is := is.New(t)
		old := legacyStored()
		old.Connectors[0].ID = "p1:other:src" // not the doubled prefix
		old.Connectors[1].ID = "x:p1:dst"
		got := alignLegacyIDs(old, legacyDesired())
		is.Equal(got.Connectors[0].ID, "p1:src")
		is.Equal(got.Connectors[1].ID, "p1:dst")
	})
	t.Run("a pipeline that is not stored is left alone", func(t *testing.T) {
		is := is.New(t)
		got := alignLegacyIDs(config.Pipeline{}, legacyDesired())
		is.Equal(got.Connectors[0].ID, "p1:src")
	})
}

// An unchanged file against a pipeline an older client deployed plans nothing:
// no delete of the stored source, hence no dropped position.
func TestPlan_LegacyDoubledIDs_UnchangedFilePlansNothing(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())
	expectExport(pipSrv, connSrv, procSrv, legacyStored())

	diff, err := srv.Plan(context.Background(), legacyDesired())
	is.NoErr(err)
	is.Equal(diff.Changes, []Change{})
	is.Equal(len(diff.PositionDrops()), 0)
}

// A real change keeps the stored id: the update targets p1:p1:src.
func TestPlan_LegacyDoubledIDs_ChangeKeepsStoredID(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	srv, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())
	expectExport(pipSrv, connSrv, procSrv, legacyStored())

	d := legacyDesired()
	d.Connectors[0].Settings = map[string]string{"recordCount": "7"}
	diff, err := srv.Plan(context.Background(), d)
	is.NoErr(err)
	is.Equal(len(diff.Changes), 1)
	is.Equal(diff.Changes[0].ID, "p1:p1:src")
	is.Equal(diff.Changes[0].Action, ChangeActionUpdate)
	is.Equal(len(diff.PositionDrops()), 0)
}
