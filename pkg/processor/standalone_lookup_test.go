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

package processor

import (
	"context"
	"testing"

	"github.com/conduitio/conduit-commons/database/inmemory"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/processor/egress"
	"github.com/matryer/is"

	sdk "github.com/conduitio/conduit-processor-sdk"
)

type plainRegistry struct{}

func (plainRegistry) NewProcessor(context.Context, string, string, egress.Policy) (sdk.Processor, error) {
	return nil, nil
}

type kindRegistry struct {
	plainRegistry
	standalone, ok bool
}

func (k kindRegistry) IsStandalone(string) (bool, bool) { return k.standalone, k.ok }

// TestService_IsStandalonePlugin: the lookup answers from a registry that can
// say, and reports "cannot say" (ok false) for one that cannot, so a caller that
// needs the answer fails closed.
func TestService_IsStandalonePlugin(t *testing.T) {
	is := is.New(t)
	s := NewService(log.Nop(), &inmemory.DB{}, plainRegistry{})
	standalone, ok := s.IsStandalonePlugin("x")
	is.True(!standalone && !ok)

	s = NewService(log.Nop(), &inmemory.DB{}, kindRegistry{standalone: true, ok: true})
	standalone, ok = s.IsStandalonePlugin("x")
	is.True(standalone && ok)
}
