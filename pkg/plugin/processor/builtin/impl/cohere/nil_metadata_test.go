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

package cohere

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// TestEmbedProcessor_NilMetadata is the regression test for #3468: a valid
// record with nil Metadata must get the model metadata, not panic.
func TestEmbedProcessor_NilMetadata(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()

	p := NewEmbedProcessor(log.Nop())
	is.NoErr(p.Configure(ctx, config.Config{
		embedProcConfigApiKey:      "api-key",
		embedProcConfigOutputField: ".Payload.After",
	}))
	is.NoErr(p.Open(ctx))
	p.client = mockEmbedClient{}

	got := p.Process(ctx, []opencdc.Record{{
		Payload: opencdc.Change{After: opencdc.RawData("test input")},
	}})

	is.Equal(len(got), 1)
	rec, ok := got[0].(sdk.SingleRecord)
	is.True(ok) // expected a single record, got an error record
	is.Equal(rec.Metadata[EmbedModelMetadata], "embed-english-v2.0")
}
