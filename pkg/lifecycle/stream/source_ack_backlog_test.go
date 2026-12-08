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

package stream

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/cchan"
	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/metrics/noop"
	"github.com/conduitio/conduit/pkg/lifecycle/stream/mock"
	"github.com/matryer/is"
	"go.uber.org/mock/gomock"
)

// Compile-time: the production source implements the release seam; otherwise
// the type assertion in stopGraceful fails open and a hung plugin wedges every
// classic stop (#3446).
var _ AckWaitReleaser = (*connector.Source)(nil)

// releasingSource wraps a mock Source with the ack-backlog release seam and
// signals when a release happens.
type releasingSource struct {
	Source
	released  chan struct{}
	once      sync.Once
	releases  atomic.Int32
	rearms    atomic.Int32
	finalized atomic.Bool
}

func (s *releasingSource) ReleaseAckWaiters() func() {
	s.releases.Add(1)
	s.once.Do(func() { close(s.released) })
	var once sync.Once
	return func() { once.Do(func() { s.rearms.Add(1) }) }
}

func (s *releasingSource) FinalizeAckRelease() { s.finalized.Store(true) }

// TestSourceNode_StopReleasesAckWaiters is the guard's test
// (classic-stop-releases-ack-waiters). It models a full ack backlog on a hung
// plugin: the next node (the acker, blocked behind a parked Ack) reads nothing
// until the source's acks are released, so Run is stuck in Send and cannot read
// the stop message. The release must come before the stop message is injected,
// or the stop waits until its deadline (TestSourceNode_StopWhileNextNodeIsStuck
// is the same shape without a release).
func TestSourceNode_StopReleasesAckWaiters(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)

	mockSrc, _ := newMockSource(ctrl, 1, nil)
	src := &releasingSource{Source: mockSrc, released: make(chan struct{})}
	node := &SourceNode{Name: "source-node", Source: src, PipelineTimer: noop.Timer{}}
	out := node.Pub()

	nodeDone := make(chan error, 1)
	go func() { nodeDone <- node.Run(ctx) }()

	// The "acker": unblocked only by the release, then drains and acks.
	go func() {
		<-src.released
		for msg := range out {
			_ = msg.Ack()
		}
	}()
	time.Sleep(10 * time.Millisecond) // let the source read and block in Send

	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	is.NoErr(node.Stop(stopCtx, nil))
	is.Equal(src.releases.Load(), int32(1))
	is.Equal(src.rearms.Load(), int32(0))

	select {
	case err := <-nodeDone:
		is.NoErr(err)
	case <-time.After(5 * time.Second):
		t.Fatal("node did not stop after the release")
	}
}

// TestSourceNode_FailedStopRearmsBound: when the stop message cannot be
// injected the stop did not commit, so it re-arms exactly its own release.
func TestSourceNode_FailedStopRearmsBound(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	nodeCtx, cancelNode := context.WithCancel(ctx)
	defer cancelNode()
	ctrl := gomock.NewController(t)

	mockSrc, _ := newMockSource(ctrl, 1, nil)
	src := &releasingSource{Source: mockSrc, released: make(chan struct{})}
	node := &SourceNode{Name: "source-node", Source: src, PipelineTimer: noop.Timer{}}
	out := node.Pub()
	nodeDone := make(chan struct{})
	go func() { defer close(nodeDone); _ = node.Run(nodeCtx) }()
	time.Sleep(10 * time.Millisecond) // nobody reads out: Run stays stuck in Send

	stopCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	err := node.Stop(stopCtx, nil)
	is.True(cerrors.Is(err, context.DeadlineExceeded))
	is.Equal(src.releases.Load(), int32(1))
	is.Equal(src.rearms.Load(), int32(1))

	cancelNode()
	_, _, err = cchan.ChanOut[struct{}](nodeDone).RecvTimeout(ctx, 5*time.Second)
	is.NoErr(err)
	for range out { //nolint:revive // drain until closed
	}
}

// TestSourceNode_ForceStopFinalizesRelease: a force-stop is final.
func TestSourceNode_ForceStopFinalizesRelease(t *testing.T) {
	is := is.New(t)
	ctrl := gomock.NewController(t)
	src := &releasingSource{Source: mock.NewSource(ctrl), released: make(chan struct{})}
	node := &SourceNode{Name: "source-node", Source: src, PipelineTimer: noop.Timer{}}
	node.ForceStop(context.Background())
	is.True(src.finalized.Load())
}

// TestSourceAckerNode_AckWaitCanceled: an ack whose backlog wait was cancelled
// by a stop is not a pipeline failure (#3446, #1659), on the ack path and on
// the nack path after the DLQ write.
func TestSourceAckerNode_AckWaitCanceled(t *testing.T) {
	is := is.New(t)
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	src := mock.NewSource(ctrl)
	helper := sourceAckerNodeTestHelper{ctrl: ctrl}
	_, in, out := helper.newSourceAckerNode(ctx, t, src)

	want := &Message{Ctx: ctx, Record: opencdc.Record{Position: []byte("foo")}}
	src.EXPECT().Ack(want.Ctx, []opencdc.Position{want.Record.Position}).
		Return(&connector.AckWaitCanceledError{Err: context.Canceled})
	in <- want
	got := <-out
	is.NoErr(got.Ack())

	close(in)
	_, ok, err := cchan.ChanOut[*Message](out).RecvTimeout(ctx, time.Second)
	is.NoErr(err)
	is.True(!ok)
}
