// Copyright © 2022 Meroxa, Inc.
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
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit-connector-protocol/pconnector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// v2RefusingStream stands in for the protocol v2 client's Send, which refuses
// a record the v1 wire cannot carry exactly (ValidateProto shares its walker
// with ToProto) before anything leaves the process.
type v2RefusingStream struct{ sent int }

func (s *v2RefusingStream) Send(req pconnector.DestinationRunRequest) error {
	for _, r := range req.Records {
		if err := r.ValidateProto(); err != nil {
			return err //nolint:wrapcheck // mirrors the client, which returns the commons error as is
		}
	}
	s.sent += len(req.Records)
	return nil
}

func (s *v2RefusingStream) Recv() (pconnector.DestinationRunResponse, error) {
	return pconnector.DestinationRunResponse{}, cerrors.New("not used")
}

// TestDestination_Write_IntegerNotRepresentableIsCoded: the refusal of an
// integer a protocol v2 peer would round (#3668) used to come back as a plain,
// recoverable write error. It must carry plugin.integer_not_representable, the
// field path and a fix, and be fatal so the pipeline degrades instead of
// restarting on the same record forever. Anything else keeps no code.
func TestDestination_Write_IntegerNotRepresentableIsCoded(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest, destinationMock := newTestDestination(ctx, t, gomock.NewController(t))
	dest.plugin = destinationMock
	stream := &v2RefusingStream{}
	dest.stream = stream

	wide := opencdc.Record{
		Key: opencdc.StructuredData{"id": int64(9007199254740993)}, // 2^53+1
	}
	err := dest.Write(ctx, []opencdc.Record{wide})
	is.True(err != nil)
	is.Equal(stream.sent, 0) // nothing went out

	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, plugin.CodeIntegerNotRepresentable)
	is.Equal(ce.ConfigPath, "key.id")
	is.True(ce.Suggestion != "")
	is.True(cerrors.IsFatalError(err))
	is.True(cerrors.Is(err, opencdc.ErrIntegerNotRepresentable)) // cause stays reachable
	is.True(!strings.Contains(err.Error(), "9007199254740993"))  // never carries the value

	// A safe integer is written.
	ok2 := opencdc.Record{Key: opencdc.StructuredData{"id": int64(1<<53 - 1)}}
	is.NoErr(dest.Write(ctx, []opencdc.Record{ok2}))
	is.Equal(stream.sent, 1)
}

// TestDestination_Write_OtherErrorsStayUncoded: a plain Send failure is not
// reclassified and stays recoverable.
func TestDestination_Write_OtherErrorsStayUncoded(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest, destinationMock := newTestDestination(ctx, t, gomock.NewController(t))
	dest.plugin = destinationMock
	dest.stream = sendFailStream{}

	err := dest.Write(ctx, []opencdc.Record{{}})
	is.True(err != nil)
	_, ok := conduiterr.Get(err)
	is.True(!ok)
	is.True(!cerrors.IsFatalError(err))
}

type sendFailStream struct{}

func (sendFailStream) Recv() (pconnector.DestinationRunResponse, error) {
	return pconnector.DestinationRunResponse{}, cerrors.New("not used")
}

func (sendFailStream) Send(pconnector.DestinationRunRequest) error { return cerrors.New("broken pipe") }

// TestDestination_RefuseRecord: after a Write was refused, the destination
// attributes the refusal to the records that cause it, with a coded error that
// is not fatal (an engine that nacks per record hands it to the DLQ policy).
// Before any refusal it checks nothing.
func TestDestination_RefuseRecord(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	dest, destinationMock := newTestDestination(ctx, t, gomock.NewController(t))
	dest.plugin = destinationMock
	dest.stream = &v2RefusingStream{}

	wide := opencdc.Record{Key: opencdc.StructuredData{"id": int64(9007199254740993)}}
	safe := opencdc.Record{Key: opencdc.StructuredData{"id": int64(1)}}

	is.True(!dest.RefusesWideIntegers())
	is.NoErr(dest.RefuseRecord(wide)) // nothing is checked before a refusal

	is.True(dest.Write(ctx, []opencdc.Record{safe, wide}) != nil)
	is.True(dest.RefusesWideIntegers())

	is.NoErr(dest.RefuseRecord(safe))
	err := dest.RefuseRecord(wide)
	is.True(err != nil)
	is.True(!cerrors.IsFatalError(err))
	ce, ok := conduiterr.Get(err)
	is.True(ok)
	is.Equal(ce.Code, plugin.CodeIntegerNotRepresentable)
	is.Equal(ce.ConfigPath, "key.id")
	is.True(!strings.Contains(err.Error(), "9007199254740993"))
}
