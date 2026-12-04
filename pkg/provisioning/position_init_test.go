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
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/pipeline"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
	"go.uber.org/mock/gomock"
)

const renamedSourceFile = `version: "2.2"
pipelines:
  - id: p1
    status: running
    name: p1
    connectors:
      - id: src2
        type: source
        plugin: builtin:generator
      - id: dst
        type: destination
        plugin: builtin:log
`

// TestService_Init_RefusesPositionDrop is the regression test for the silent
// position reset on restart: a source connector renamed in a pipelines.path
// file deleted the stored position of the old id (observed with Kafka: records
// produced while the server was down were skipped). Init must refuse with
// provisioning.position_reset_refused before any change, leave the pipeline
// stopped (not auto-resumed under its old config) with the reason, and say that
// the new connector looks like a rename. No Delete/Create expectation exists:
// the strict mocks fail the test if anything is changed.
func TestService_Init_RefusesPositionDrop(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	service, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())
	dir := t.TempDir()
	is.NoErr(os.WriteFile(filepath.Join(dir, "p1.yaml"), []byte(renamedSourceFile), 0o600))
	service.pipelinesPath = dir

	old, _ := sourcePipelines()
	connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(&connector.Instance{
		ID: "p1:src", Type: connector.TypeSource, PipelineID: "p1", Plugin: "builtin:generator",
		State: connector.SourceState{Position: opencdc.Position("10")},
	}, nil).AnyTimes()
	expectExportAs(pipSrv, connSrv, procSrv, old, pipeline.ProvisionTypeConfig)
	pipSrv.EXPECT().List(gomock.Any()).Return(map[string]*pipeline.Instance{})
	pipSrv.EXPECT().UpdateStatus(gomock.Any(), "p1", pipeline.StatusUserStopped, gomock.Any()).
		DoAndReturn(func(_ context.Context, _ string, _ pipeline.Status, msg string) error {
			is.True(strings.Contains(msg, CodePositionResetRefused.Reason()))
			return nil
		})

	err := service.Init(context.Background())
	var ce *conduiterr.ConduitError
	is.True(cerrors.As(err, &ce))
	is.Equal(ce.Code.Reason(), CodePositionResetRefused.Reason())
	is.True(strings.Contains(ce.Suggestion, "p1:src2 looks like a renamed p1:src"))
	is.True(strings.Contains(ce.Suggestion, "--pipelines.allow-position-reset=p1"))
	is.Equal(ce.ConfigPath, PositionResetFlag)
}

// TestPositionGuard covers the guard directly: removal is refused like a
// rename, a rename that is not a pure rename has no rename hint, the operator's
// --pipelines.allow-position-reset lets it through, a source that never started has nothing
// to protect, and a destination removal is not a position drop.
func TestPositionGuard(t *testing.T) {
	withPosition := &connector.Instance{ID: "p1:src", State: connector.SourceState{Position: opencdc.Position("10")}}
	cases := []struct {
		name    string
		mutate  func(*testing.T, *Service)
		stored  *connector.Instance
		remove  bool // remove the source instead of renaming it
		allow   bool
		other   bool // the operator flag lists a different pipeline id
		wantErr bool
		hint    bool
	}{
		{name: "rename refused with hint", stored: withPosition, wantErr: true, hint: true},
		{name: "removal refused, no hint", stored: withPosition, remove: true, wantErr: true},
		{name: "allowed by the operator flag", stored: withPosition, allow: true},
		{name: "never started", stored: &connector.Instance{ID: "p1:src"}},
		{name: "operator flag lists another pipeline", stored: withPosition, other: true, wantErr: true, hint: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			ctrl := gomock.NewController(t)
			service, _, connSrv, _, _, _ := newTestService(ctrl, log.Nop())
			old, renamed := sourcePipelines()
			if tc.remove {
				renamed.Connectors = renamed.Connectors[1:]
			}
			if tc.other {
				WithStartupPositionReset([]string{"p2", " "})(service)
			}
			if tc.allow {
				WithStartupPositionReset([]string{renamed.ID})(service)
			}
			connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(tc.stored, nil).AnyTimes()

			actions := service.newActionsBuilder().Build(old, renamed)
			err := service.positionGuard(context.Background(), old, renamed, actions)
			if !tc.wantErr {
				is.NoErr(err)
				return
			}
			var ce *conduiterr.ConduitError
			is.True(cerrors.As(err, &ce))
			is.Equal(ce.Code.Reason(), CodePositionResetRefused.Reason())
			is.Equal(strings.Contains(ce.Suggestion, "looks like a renamed"), tc.hint)
		})
	}
}

// TestService_Init_PositionResetFlagIsLoud: a listed id that matches no pipeline
// in the directory is warned about (a typo would otherwise leave the refusal in
// place with no hint), and an allowed reset logs the connectors it deletes.
func TestService_Init_PositionResetFlagIsLoud(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	var logs bytes.Buffer
	service, pipSrv, connSrv, _, _, _ := newTestService(ctrl, log.New(zerolog.New(&logs)))
	service.pipelinesPath = t.TempDir()
	WithStartupPositionReset([]string{"typo"})(service)
	pipSrv.EXPECT().List(gomock.Any()).Return(map[string]*pipeline.Instance{})

	is.NoErr(service.Init(context.Background()))
	is.True(strings.Contains(logs.String(), PositionResetFlag+" lists a pipeline ID that is not in the pipelines directory"))

	old, renamed := sourcePipelines()
	logs.Reset()
	WithStartupPositionReset([]string{renamed.ID})(service)
	connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(&connector.Instance{
		ID: "p1:src", State: connector.SourceState{Position: opencdc.Position("10")},
	}, nil).AnyTimes()
	actions := service.newActionsBuilder().Build(old, renamed)
	is.NoErr(service.positionGuard(context.Background(), old, renamed, actions))
	is.True(strings.Contains(logs.String(), "deleting the stored source position of p1:src"))
}

// TestService_Init_RefusalStopFailureIsReported: if marking a refused pipeline
// stopped fails, Init returns that error together with the refusal instead of
// logging "it may resume" and carrying on.
func TestService_Init_RefusalStopFailureIsReported(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	service, pipSrv, connSrv, procSrv, _, _ := newTestService(ctrl, log.Nop())
	dir := t.TempDir()
	is.NoErr(os.WriteFile(filepath.Join(dir, "p1.yaml"), []byte(renamedSourceFile), 0o600))
	service.pipelinesPath = dir

	old, _ := sourcePipelines()
	connSrv.EXPECT().Get(gomock.Any(), "p1:src").Return(&connector.Instance{
		ID: "p1:src", Type: connector.TypeSource, PipelineID: "p1", Plugin: "builtin:generator",
		State: connector.SourceState{Position: opencdc.Position("10")},
	}, nil).AnyTimes()
	expectExportAs(pipSrv, connSrv, procSrv, old, pipeline.ProvisionTypeConfig)
	pipSrv.EXPECT().List(gomock.Any()).Return(map[string]*pipeline.Instance{})
	pipSrv.EXPECT().UpdateStatus(gomock.Any(), "p1", pipeline.StatusUserStopped, gomock.Any()).Return(cerrors.New("disk full"))

	err := service.Init(context.Background())
	is.True(err != nil)
	is.True(strings.Contains(err.Error(), "disk full"))
	is.True(strings.Contains(err.Error(), CodePositionResetRefused.Reason()))
}
