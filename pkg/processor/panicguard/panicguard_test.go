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

package panicguard

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
	"github.com/rs/zerolog"
)

func TestCall_NoPanicReturnsNil(t *testing.T) {
	is := is.New(t)
	ran := false
	is.NoErr(Call(context.Background(), log.Nop(), "p", PhaseProcess, func() { ran = true }))
	is.True(ran)
}

func TestCall_PanicBecomesCodedError(t *testing.T) {
	for name, v := range map[string]any{
		"string": "boom",
		"error":  cerrors.New("boom"),
		"nil":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			var buf bytes.Buffer
			logger := log.New(zerolog.New(&buf).Level(zerolog.DebugLevel))

			err := Call(context.Background(), logger, "proc-7", PhaseProcess, func() { panic(v) })

			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code.Reason(), CodeProcessorPanic.Reason())
			is.True(strings.Contains(ce.Message, `"proc-7"`))
			is.True(strings.Contains(ce.Message, PhaseProcess))
			is.True(ce.Suggestion != "")

			// Never silent: error log names the processor, stack is at debug.
			logs := buf.String()
			is.True(strings.Contains(logs, `"level":"error"`))
			is.True(strings.Contains(logs, "proc-7"))
			is.True(strings.Contains(logs, `"level":"debug"`))
			is.True(strings.Contains(logs, "stack"))
		})
	}
}

func TestCall_ZeroLoggerDoesNotPanic(t *testing.T) {
	is := is.New(t)
	err := Call(context.Background(), log.CtxLogger{}, "p", PhaseOpen, func() { panic("x") })
	is.True(err != nil)
}
