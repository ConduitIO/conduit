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

package conduit

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	lifecycle_v2 "github.com/conduitio/conduit/pkg/lifecycle-poc"
	"github.com/matryer/is"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

const budgetSlack = 400 * time.Millisecond

func TestDefaultConfig_ShutdownTimeout(t *testing.T) {
	is := is.New(t)
	is.Equal(DefaultConfig().Shutdown.Timeout, 30*time.Second)
	is.Equal(DefaultShutdownTimeout, 30*time.Second)
}

func TestConfig_Validate_ShutdownTimeout(t *testing.T) {
	valid := func(d time.Duration) Config {
		cfg := DefaultConfig()
		cfg.DB.Type = DBTypeInMemory
		cfg.Shutdown.Timeout = d
		return cfg
	}
	for _, d := range []time.Duration{time.Second, 30 * time.Second, 10 * time.Minute, 24 * time.Hour} {
		is := is.New(t)
		is.NoErr(valid(d).Validate()) // no upper cap
	}
	for _, d := range []time.Duration{0, -time.Second, -1, 30 /* bare 30 in yaml */, 999 * time.Millisecond} {
		t.Run(d.String(), func(t *testing.T) {
			is := is.New(t)
			err := valid(d).Validate()
			ce, ok := conduiterr.Get(err)
			is.True(ok) // coded
			is.Equal(ce.Code, conduiterr.CodeInvalidArgument)
			is.Equal(ce.ConfigPath, "shutdown.timeout")
			is.True(ce.Suggestion != "")
			is.True(strings.Contains(ce.Message, "at least 1s") && strings.Contains(ce.Message, "nanoseconds"))

			// Refused at startup, before anything is opened.
			_, err = NewRuntime(valid(d))
			ce, ok = conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.ConfigPath, "shutdown.timeout")
		})
	}
}

func TestShutdownBudget_OneClockForEveryStep(t *testing.T) {
	is := is.New(t)
	b := &shutdownBudget{timeout: 600 * time.Millisecond}
	first := b.Deadline()
	time.Sleep(300 * time.Millisecond)
	is.Equal(b.Deadline(), first) // later steps do not restart the clock
	is.True(b.Left() < 400*time.Millisecond)
	time.Sleep(400 * time.Millisecond)
	is.Equal(b.Left(), time.Duration(0)) // never negative
}

// shutdownerFunc emulates lifecycle-poc.Service.Shutdown's contract: the drain
// is clean when it ends before the forced stop, which starts in the last sixth
// of the budget it was given, and forced otherwise.
type shutdownerFunc func(timeout time.Duration) error

func (f shutdownerFunc) Shutdown(_ context.Context, timeout time.Duration, _ func(time.Duration)) error {
	return f(timeout)
}

func drainTaking(d time.Duration) shutdownerFunc {
	return func(timeout time.Duration) error {
		if d <= timeout*5/6 {
			time.Sleep(d)
			return nil
		}
		time.Sleep(timeout * 5 / 6)
		return conduiterr.New(lifecycle_v2.CodeShutdownForced, "forced")
	}
}

// A drain longer than the default scaled-down budget finishes cleanly when the
// operator sets a larger shutdown.timeout, and is forced at the smaller one.
// (Scaled: 1.2s of drain, 1s budget against 3s budget.)
func TestShutdownPipelinesV2_DrainLongerThanDefault(t *testing.T) {
	const drain = 1200 * time.Millisecond
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		forced  bool
	}{
		{"default-sized budget forces the stop", time.Second, true},
		{"larger budget drains cleanly", 3 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			cfg := DefaultConfig()
			cfg.Shutdown.Timeout = tc.timeout
			b := &shutdownBudget{timeout: cfg.Shutdown.Timeout}
			err := shutdownPipelinesV2(context.Background(), drainTaking(drain), b, nil)
			is.Equal(isShutdownForced(err), tc.forced)
			if !tc.forced {
				is.NoErr(err)
			}
		})
	}
}

// The drain gets what is left on the shared clock, not a timeout of its own.
func TestShutdownPipelinesV2_GetsTimeLeftOfSharedBudget(t *testing.T) {
	is := is.New(t)
	b := &shutdownBudget{timeout: 2 * time.Second}
	b.Deadline()
	time.Sleep(500 * time.Millisecond) // an earlier step used this
	var got time.Duration
	err := shutdownPipelinesV2(context.Background(), shutdownerFunc(func(timeout time.Duration) error {
		got = timeout
		return nil
	}), b, nil)
	is.NoErr(err)
	is.True(got <= 1500*time.Millisecond)
	is.True(got > 1*time.Second)
}

// A stop that never returns does not hold the process past the budget, and the
// wait that follows is never started with a fresh full timeout.
func TestStopWithinBudget_ParkedStopIsBounded(t *testing.T) {
	is := is.New(t)
	b := &shutdownBudget{timeout: 300 * time.Millisecond}
	release := make(chan struct{})
	defer close(release)
	var waited atomic.Bool
	start := time.Now()
	err := stopWithinBudget(b, func() { <-release }, func(time.Duration) error {
		waited.Store(true)
		return nil
	})
	is.True(cerrors.Is(err, context.DeadlineExceeded))
	is.True(!waited.Load())
	is.True(time.Since(start) < b.timeout+budgetSlack)
}

// Every step together stays inside the budget: the stop takes part of it and
// the wait gets only the rest. With a timeout of its own per step (the old
// constant), the wait below would be handed the full budget and the total would
// be 1.5x.
func TestStopWithinBudget_StepsShareOneBudget(t *testing.T) {
	is := is.New(t)
	b := &shutdownBudget{timeout: 600 * time.Millisecond}
	var waitGiven time.Duration
	start := time.Now()
	err := stopWithinBudget(b,
		func() { time.Sleep(300 * time.Millisecond) },
		func(timeout time.Duration) error {
			waitGiven = timeout
			time.Sleep(timeout) // a pipeline that never stops: Wait times out
			return context.DeadlineExceeded
		})
	is.True(cerrors.Is(err, context.DeadlineExceeded))
	is.True(waitGiven <= 300*time.Millisecond)
	is.True(time.Since(start) < b.timeout+budgetSlack)
}

func TestStopWithinBudget_CleanStop(t *testing.T) {
	is := is.New(t)
	b := &shutdownBudget{timeout: time.Second}
	is.NoErr(stopWithinBudget(b, func() {}, func(time.Duration) error { return nil }))
}

// The gRPC close gives up at the shared deadline, not a full timeout after it
// starts.
func TestStopGRPCWithin_SharesBudget(t *testing.T) {
	is := is.New(t)
	srv := grpc.NewServer()
	grpc_health_v1.RegisterHealthServer(srv, health.NewServer())
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	is.NoErr(err)
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	is.NoErr(err)
	defer conn.Close()
	// An open Watch stream keeps GracefulStop waiting.
	stream, err := grpc_health_v1.NewHealthClient(conn).Watch(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	is.NoErr(err)
	_, err = stream.Recv()
	is.NoErr(err)

	b := &shutdownBudget{timeout: 800 * time.Millisecond}
	b.Deadline()
	time.Sleep(600 * time.Millisecond) // the drain used most of the budget
	start := time.Now()
	err = stopGRPCWithin(srv, b)
	is.True(err != nil)                               // the budget ended before the stream did
	is.True(time.Since(start) < 400*time.Millisecond) // ~200ms left, not a fresh 800ms
}

type fakeHTTPServer struct{ deadline time.Time }

func (f *fakeHTTPServer) Shutdown(ctx context.Context) error {
	f.deadline, _ = ctx.Deadline()
	return nil
}

func TestShutdownHTTPWithin_UsesSharedDeadline(t *testing.T) {
	is := is.New(t)
	b := &shutdownBudget{timeout: 5 * time.Second}
	want := b.Deadline()
	time.Sleep(50 * time.Millisecond)
	f := &fakeHTTPServer{}
	is.NoErr(shutdownHTTPWithin(f, b))
	is.Equal(f.deadline, want)
}
