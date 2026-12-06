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

package kcrest

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/provisioning"
	"github.com/matryer/is"
)

// A Kafka Connect config must not be able to set a setting the engine owns
// (connector.ReservedSettingPrefix). Whatever the translation does with such a
// key, no created or updated pipeline may carry it, and the answer is a 4xx
// with a code, never a created connector.
func TestReservedSettingsNeverReachThePipeline(t *testing.T) {
	for _, put := range []bool{false, true} {
		name := "post"
		if put {
			name = "put"
		}
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			h := newHarness(t, nil, nil)
			cfg := okConfig()
			if put {
				is.Equal(h.post("c1", cfg).Code, http.StatusCreated)
			}
			cfg[connector.RecoveryBoundSetting] = "1000000"
			cfg["conduit.anything"] = "x"
			w := h.post("c1", cfg)
			if put {
				w = h.send("PUT", "/connectors/c1/config", cfg)
			}
			t.Logf("%d %s", w.Code, w.Body)
			is.True(w.Code >= 400 && w.Code < 500)
			p, err := h.eng.Get(t.Context(), "kc-c1")
			if err == nil {
				is.True(!strings.Contains(p.Config.Description, "conduit."))
			}
		})
	}
}

// An update the engine refuses because it would delete a stored source
// position is a 409 carrying the engine's code and suggestion, not a 500, and
// the stored record goes back to the config the pipeline still runs, so a GET
// of the config does not show one that never ran.
func TestUpdateRefusedForAPositionDropIsCodedAndLeavesTheRecord(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("c", okConfig(), "STOPPED").Code, http.StatusCreated)
	cfg := okConfig()
	cfg["topics"] = "x"

	ce := conduiterr.New(provisioning.CodePositionResetRefused, "plan deletes the stored source position")
	ce.Suggestion = "keep the connector id unchanged to keep its position"
	h.eng.importErr = ce
	w := h.send("PUT", "/connectors/c/config", cfg)
	is.Equal(w.Code, http.StatusConflict)
	body := decode[errorBody](t, w)
	is.Equal(body.ConduitCode, provisioning.CodePositionResetRefused.Reason())
	is.True(strings.Contains(body.Suggestion, "keep the connector id"))

	rec, err := NewStore(h.db).Get(context.Background(), "c")
	is.NoErr(err)
	is.Equal(rec.Config["topics"], "orders,payments")
	is.Equal(rec.Generation, int64(1))
}

// An update refused after the pipeline was stopped for it, which could not
// be restarted, is a 503 in the Kafka Connect error envelope with the engine's
// code, not a 500. The record is not restored on this path: it stays one
// generation ahead of a pipeline that is stopped on its old config, which the
// runbook tells the operator to resume.
func TestUpdateRefusedAndNotRestartedIs503(t *testing.T) {
	is := is.New(t)
	h := newHarness(t, nil, nil)
	is.Equal(h.post("c", okConfig(), "STOPPED").Code, http.StatusCreated)
	cfg := okConfig()
	cfg["topics"] = "x"

	ce := conduiterr.New(provisioning.CodeRefusedPipelineNotRestarted, "the change was refused and restarting failed")
	ce.Suggestion = "nothing was changed and the stored position is intact: start the pipeline again"
	h.eng.importErr = ce
	w := h.send("PUT", "/connectors/c/config", cfg)
	is.Equal(w.Code, http.StatusServiceUnavailable)
	body := decode[errorBody](t, w)
	is.Equal(body.ErrorCode, http.StatusServiceUnavailable)
	is.Equal(body.ConduitCode, provisioning.CodeRefusedPipelineNotRestarted.Reason())
	is.True(strings.Contains(body.Suggestion, "start the pipeline again"))

	rec, err := NewStore(h.db).Get(context.Background(), "c")
	is.NoErr(err)
	is.Equal(rec.Generation, int64(2)) // one ahead of the pipeline
}
