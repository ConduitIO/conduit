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

package mcp

import (
	"context"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	json "github.com/goccy/go-json"
	"github.com/matryer/is"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
)

// structuredError decodes res.StructuredContent as the raw JSON an agent
// receives, so the assertion does not depend on the Go envelope type.
func structuredError(t *testing.T, res *sdkmcp.CallToolResult) *ErrorDetail {
	t.Helper()
	is := is.New(t)
	is.True(res.IsError)
	is.True(res.StructuredContent != nil) // go-sdk >= 1.9.0 never fills it on errors

	raw, err := json.Marshal(res.StructuredContent)
	is.NoErr(err)
	var env struct {
		OK    bool         `json:"ok"`
		Error *ErrorDetail `json:"error"`
	}
	is.NoErr(json.Unmarshal(raw, &env))
	is.True(!env.OK)
	is.True(env.Error != nil)
	return env.Error
}

// testStructuredErrorCode is registered once per process: conduiterr.Register
// panics on a duplicate, so registering inside the test fails under -count>1.
var testStructuredErrorCode = conduiterr.Register("mcp_test.structured_error", codes.InvalidArgument)

// TestToolErr_StructuredContentCarriesCodeSuggestionAndFix pins the MCP error
// contract: every error result carries the envelope's ErrorDetail (code,
// suggestion, config path, fix) on StructuredContent itself. go-sdk v1.9.0
// (modelcontextprotocol/go-sdk#1397) stopped filling it on IsError results.
func TestToolErr_StructuredContentCarriesCodeSuggestionAndFix(t *testing.T) {
	ce := conduiterr.New(testStructuredErrorCode, "bad value")
	ce.Suggestion = "set it to 1"
	ce.ConfigPath = "/a/b"
	ce.Fix = &conduiterr.Fix{ConfigPath: "/a/b", Op: "set", Value: "1"}

	check := func(t *testing.T, res *sdkmcp.CallToolResult) {
		t.Helper()
		is := is.New(t)
		d := structuredError(t, res)
		is.Equal(d.Code, testStructuredErrorCode.Reason())
		is.Equal(d.Suggestion, "set it to 1")
		is.Equal(d.ConfigPath, "/a/b")
		is.True(d.Fix != nil)
		is.Equal(*d.Fix, conduiterr.Fix{ConfigPath: "/a/b", Op: "set", Value: "1"})
	}

	t.Run("toolErr", func(t *testing.T) {
		res, _, err := toolErr[struct{}](ce)
		is.New(t).NoErr(err)
		check(t, res)
	})
	t.Run("kcMigrateToolErr", func(t *testing.T) {
		res, _, err := kcMigrateToolErr(ce)
		is.New(t).NoErr(err)
		check(t, res)
	})
}

// TestToolErr_OverTransport_CarriesCodeAndSuggestion asserts the same through
// a real client session, i.e. what the SDK actually sends to an agent.
func TestToolErr_OverTransport_CarriesCodeAndSuggestion(t *testing.T) {
	is := is.New(t)

	cs := connectTestClient(t, NewServer(Config{AllowMutations: true}))
	res, err := cs.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      ToolRepairApply,
		Arguments: map[string]any{"config": repairablePipelineYAML},
	})
	is.NoErr(err)

	d := structuredError(t, res)
	is.True(d.Code != "")
	is.True(d.Suggestion != "")
}
