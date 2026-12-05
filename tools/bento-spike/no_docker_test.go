package spike

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/warpstreamlabs/bento/public/service"
	"go.uber.org/goleak"
)

func body(t *testing.T, b service.MessageBatch) string {
	t.Helper()
	require.Len(t, b, 1)
	bs, err := b[0].AsBytes()
	require.NoError(t, err)
	return string(bs)
}

// gen builds a generate input. Bloblang's count() counter is process-global
// and keyed by name, so each input gets its own counter name.
var genSeq atomic.Int64

func gen(count int, autoReplay bool) string {
	return fmt.Sprintf(`generate:
  count: %d
  interval: ""
  mapping: 'root = "m%%d".format(count("c%d"))'
  auto_replay_nacks: %t
`, count, genSeq.Add(1), autoReplay)
}

// Premise: an input builds and reads outside a stream, and an ack reaches it.
// generate has no upstream, so end-of-input after count proves the acks were
// consumed rather than replayed.
func TestInputBuildsAndReads(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	in, err := NewInput(gen(3, false))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var seen []string
	for {
		b, ack, err := in.ReadBatch(ctx)
		if errors.Is(err, service.ErrEndOfInput) {
			break
		}
		require.NoError(t, err)
		seen = append(seen, body(t, b))
		require.NoError(t, ack(ctx, nil))
	}
	require.Equal(t, []string{"m1", "m2", "m3"}, seen)
	require.NoError(t, in.Close(ctx))
}

// P21: with auto_replay_nacks true (the default) the component replays a nack
// in-process: the same message comes back from ReadBatch and nothing is
// upstream-visible. Observed at v1.23.0: Close returns nil but Bento's reader
// goroutines are still alive afterwards. That is one more reason the manifest
// forces auto_replay_nacks off; it is logged, not asserted, because it is a
// Bento behaviour and not ours to pin.
func TestNackReplayedInProcessWhenAutoReplayOn(t *testing.T) {
	in, err := NewInput(gen(3, true))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, ack, err := in.ReadBatch(ctx)
	require.NoError(t, err)
	require.Equal(t, "m1", body(t, b))
	require.NoError(t, ack(ctx, errors.New("nack")))
	// The reader has already read ahead, so the replay is not necessarily next.
	var order []string
	var acks []service.AckFunc
	for i := 0; i < 3; i++ {
		b, ack, err = in.ReadBatch(ctx)
		require.NoError(t, err)
		order = append(order, body(t, b))
		acks = append(acks, ack)
	}
	t.Logf("after nacking m1, next reads: %v", order)
	require.Contains(t, order, "m1", "a nack must be replayed in-process")
	for _, a := range acks {
		require.NoError(t, a(ctx, nil))
	}
	require.NoError(t, in.Close(ctx))
	t.Logf("goroutines still alive after Close with auto_replay_nacks=true: %v", goleak.Find() != nil)
}

// With auto_replay_nacks false the nack goes to the component's own nack. For
// generate that is a no-op, so the message is gone: this is why the design
// forbids auto_replay_nacks=false only where the input has a real upstream.
func TestNackDroppedWhenAutoReplayOff(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	in, err := NewInput(gen(3, false))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, ack, err := in.ReadBatch(ctx)
	require.NoError(t, err)
	require.Equal(t, "m1", body(t, b))
	require.NoError(t, ack(ctx, errors.New("nack")))
	b, ack, err = in.ReadBatch(ctx)
	require.NoError(t, err)
	require.Equal(t, "m2", body(t, b))
	require.NoError(t, ack(ctx, nil))
	require.NoError(t, in.Close(ctx))
}

// Close with an outstanding, never-called AckFunc does NOT return: it waits
// for the ack. With a context deadline it returns the deadline error and Bento
// goroutines stay alive until process exit. The adapter therefore nacks every
// open ledger entry before Close (design section 3), and treats a Close that
// times out as fatal (exit non-zero).
func TestCloseWithOutstandingAckBlocks(t *testing.T) {
	in, err := NewInput(gen(100, false))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err = in.ReadBatch(ctx) // ack never called
	require.NoError(t, err)
	cctx, ccancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ccancel()
	t0 := time.Now()
	err = in.Close(cctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.GreaterOrEqual(t, time.Since(t0), 2*time.Second)
	t.Logf("goroutines still alive after the Close deadline: %v", goleak.Find(goleak.IgnoreCurrent()) != nil)
}

// The teardown order the design specifies: nack what is outstanding, then
// Close. Close returns at once and nothing leaks.
func TestNackThenCloseReleasesEverything(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	in, err := NewInput(gen(100, false))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var acks []service.AckFunc
	for i := 0; i < 5; i++ {
		_, ack, err := in.ReadBatch(ctx)
		require.NoError(t, err)
		acks = append(acks, ack)
	}
	for _, ack := range acks {
		require.NoError(t, ack(ctx, errors.New("teardown")))
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ccancel()
	t0 := time.Now()
	require.NoError(t, in.Close(cctx))
	require.Less(t, time.Since(t0), 2*time.Second)
}

// Output: Write blocks until the output has finished, and an output error
// comes back from Write.
func TestOutputWriteBlocksAndReportsErrors(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	path := filepath.Join(t.TempDir(), "out.txt")
	out, err := NewOutput(fmt.Sprintf("file:\n  path: %s\n  codec: lines\n", path))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, out.Write(ctx, service.NewMessage([]byte("hello"))))
	require.NoError(t, out.WriteBatch(ctx, service.MessageBatch{
		service.NewMessage([]byte("a")), service.NewMessage([]byte("b")),
	}))
	require.NoError(t, out.Close(ctx))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "hello\na\nb\n", string(got))
}

func TestOutputErrorSurfaces(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	out, err := NewOutput(fmt.Sprintf("http_client:\n  url: %s\n  verb: POST\n  retries: 0\n  timeout: 2s\n", srv.URL))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = out.Write(ctx, service.NewMessage([]byte("x")))
	require.Error(t, err)
	t.Logf("Write error: %v", err)
	require.NoError(t, out.Close(ctx))
}
