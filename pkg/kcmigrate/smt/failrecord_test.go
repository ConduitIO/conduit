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

package smt_test

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/conduitio/conduit/pkg/lifecycle/enginefatal"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl"
	"github.com/matryer/is"
)

// A record Kafka Connect fails must halt the migrated pipeline under the
// default DLQ: the emitted error processor carries a code, the processor
// accepts the setting, raises that code, and the engine treats it as fatal.
// Without the code the record would replay in the Recovering loop forever.
func TestFailRecord_EmitsEngineFatalCode(t *testing.T) {
	is := is.New(t)
	p := smt.FailRecord(`{{ true }}`, "transform valueToKey: key field {{id}} is null")

	is.Equal(p.Plugin, "error")
	is.Equal(p.Settings["code"], impl.CodeSMTRecordRejected.Reason()) // pinned to the processor's code
	is.Equal(p.Settings["code"], smt.RecordRejectedCode)

	// The emitted settings configure the real error processor.
	proc := impl.NewErrorProcessor(log.Nop())
	ctx := context.Background()
	cfg := config.Config{}
	for k, v := range p.Settings {
		cfg[k] = v
	}
	is.NoErr(proc.Configure(ctx, cfg))
	got := proc.Process(ctx, []opencdc.Record{{}})
	err := got[0].(sdk.ErrorRecord).Error
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, impl.CodeSMTRecordRejected)
	is.True(enginefatal.IsFatalCode(err))
}
