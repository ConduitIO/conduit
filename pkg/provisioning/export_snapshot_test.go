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

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/conduitio/conduit/pkg/processor"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// TestExport_ReadsSnapshots is the regression test for #3651 on the export
// path. Export takes no write lock, so a config write may change the live
// instances while it reads them. It must read copies: the exported settings
// are a different map from the live instance's, and a later write to the live
// one does not show in what was exported. Deterministic, nothing runs
// concurrently: aliasing is what the race is made of.
func TestExport_ReadsSnapshots(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	service, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())

	liveConn := &connector.Instance{
		ID: "c", Type: connector.TypeSource, Plugin: "p", PipelineID: "pl",
		Config:       connector.Config{Name: "c", Settings: map[string]string{"k": "v"}},
		ProcessorIDs: []string{"cp"},
	}
	liveConnProc := &processor.Instance{ID: "cp", Plugin: "noop", Config: processor.Config{Settings: map[string]string{"k": "v"}}}
	livePipeProc := &processor.Instance{ID: "pp", Plugin: "noop", Config: processor.Config{Settings: map[string]string{"k": "v"}}}
	livePipe := &pipeline.Instance{
		ID: "pl", ConnectorIDs: []string{"c"}, ProcessorIDs: []string{"pp"},
		DLQ: pipeline.DLQ{Plugin: "builtin:log", Settings: map[string]string{"k": "v"}},
	}
	pipSrv.EXPECT().Get(gomock.Any(), "pl").Return(livePipe, nil)
	connSrv.EXPECT().Get(gomock.Any(), "c").Return(liveConn, nil)
	procSrv.EXPECT().Get(gomock.Any(), "cp").Return(liveConnProc, nil)
	procSrv.EXPECT().Get(gomock.Any(), "pp").Return(livePipeProc, nil)

	got, err := service.Export(context.Background(), "pl")
	is.NoErr(err)

	// the live instances change after the export was read
	liveConn.Config.Settings["k"] = "changed"
	liveConnProc.Config.Settings["k"] = "changed"
	livePipeProc.Config.Settings["k"] = "changed"
	livePipe.DLQ.Settings["k"] = "changed" // #3666

	is.Equal(got.DLQ.Settings["k"], "v")
	is.Equal(got.Connectors[0].Settings["k"], "v")
	is.Equal(got.Connectors[0].Processors[0].Settings["k"], "v")
	is.Equal(got.Processors[0].Settings["k"], "v")
}
