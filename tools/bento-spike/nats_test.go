package spike

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"github.com/warpstreamlabs/bento/public/service"
	"go.uber.org/goleak"
)

func natsURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("SPIKE_NATS_URL")
	if u == "" {
		t.Skip("SPIKE_NATS_URL not set; run through run.sh")
	}
	return u
}

// freshStream recreates stream SPIKE and publishes n messages through a Bento
// OwnedOutput (nats_jetstream), which exercises the output against a real
// server as well.
func freshStream(t *testing.T, url string, n int) {
	t.Helper()
	nc, err := nats.Connect(url)
	require.NoError(t, err)
	defer nc.Close()
	js, err := nc.JetStream()
	require.NoError(t, err)
	_ = js.DeleteStream("SPIKE")
	_, err = js.AddStream(&nats.StreamConfig{Name: "SPIKE", Subjects: []string{"spike.in"}})
	require.NoError(t, err)

	out, err := NewOutput(fmt.Sprintf("nats_jetstream:\n  urls: [%q]\n  subject: spike.in\n", url))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var batch service.MessageBatch
	for i := 0; i < n; i++ {
		batch = append(batch, service.NewMessage([]byte(fmt.Sprintf("msg-%02d", i))))
	}
	// Write returns only once the server has accepted the whole batch.
	require.NoError(t, out.WriteBatch(ctx, batch))
	require.NoError(t, out.Close(ctx))
	info, err := js.StreamInfo("SPIKE")
	require.NoError(t, err)
	require.EqualValues(t, n, info.State.Msgs, "output Write returned before the broker had the messages")
}

func buildReader(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "reader")
	out, err := exec.Command("go", "build", "-o", bin, "./cmd/reader").CombinedOutput()
	require.NoError(t, err, string(out))
	return bin
}

type proc struct {
	cmd   *exec.Cmd
	lines chan string
}

func start(t *testing.T, bin string, args ...string) *proc {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Stderr = os.Stderr
	so, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	p := &proc{cmd: cmd, lines: make(chan string, 1000)}
	go func() {
		sc := bufio.NewScanner(so)
		for sc.Scan() {
			p.lines <- sc.Text()
		}
		close(p.lines)
	}()
	return p
}

// until collects output until a line has the prefix, or fails after 30s.
func (p *proc) until(t *testing.T, prefix string) []string {
	t.Helper()
	var got []string
	timeout := time.After(30 * time.Second)
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				t.Fatalf("process ended before %q; got %v", prefix, got)
			}
			got = append(got, l)
			if strings.HasPrefix(l, prefix) {
				return got
			}
		case <-timeout:
			t.Fatalf("timeout waiting for %q; got %v", prefix, got)
		}
	}
}

func bodies(lines []string, kind string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, kind+" ") {
			out = append(out, strings.TrimPrefix(l, kind+" "))
		}
	}
	sort.Strings(out)
	return out
}

func rm(p *proc) { _ = p.cmd.Wait() }

// Ack and nack reach the broker, in-process, with goleak after Close.
func TestJetStreamAckNackReachBroker(t *testing.T) {
	url := natsURL(t)
	freshStream(t, url, 6)
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	in, err := NewInput(fmt.Sprintf(`nats_jetstream:
  urls: [%q]
  stream: SPIKE
  subject: spike.in
  durable: inproc
  deliver: all
  ack_wait: 3s
  auto_replay_nacks: false
`, url))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	acks := map[string]service.AckFunc{}
	for len(acks) < 6 {
		b, ack, err := in.ReadBatch(ctx)
		require.NoError(t, err)
		bs, _ := b[0].AsBytes()
		acks[string(bs)] = ack
	}
	// Ack 0..2, nack 3, leave 4 and 5 for teardown.
	for i := 0; i < 3; i++ {
		require.NoError(t, acks[fmt.Sprintf("msg-%02d", i)](ctx, nil))
	}
	require.NoError(t, acks["msg-03"](ctx, fmt.Errorf("nack")))
	// A nacked message is redelivered by the broker (Nak), via ReadBatch.
	redelivered := false
	for i := 0; i < 20 && !redelivered; i++ {
		rctx, rc := context.WithTimeout(ctx, 2*time.Second)
		b, ack, err := in.ReadBatch(rctx)
		rc()
		if err != nil {
			continue
		}
		bs, _ := b[0].AsBytes()
		if string(bs) == "msg-03" {
			redelivered = true
			require.NoError(t, ack(ctx, nil))
		}
	}
	require.True(t, redelivered, "Nak did not cause redelivery of msg-03")
	// Teardown order from the design: nack the rest, then Close.
	require.NoError(t, acks["msg-04"](ctx, fmt.Errorf("teardown")))
	require.NoError(t, acks["msg-05"](ctx, fmt.Errorf("teardown")))
	cctx, cc := context.WithTimeout(context.Background(), 10*time.Second)
	defer cc()
	require.NoError(t, in.Close(cctx))

	// Broker's view of the durable: 4 acked (0,1,2,3), 2 not.
	nc, err := nats.Connect(url)
	require.NoError(t, err)
	defer nc.Close()
	js, _ := nc.JetStream()
	ci, err := js.ConsumerInfo("SPIKE", "inproc")
	require.NoError(t, err)
	t.Logf("consumer after teardown: ack_floor=%d delivered=%d num_pending=%d ack_pending=%d redelivered=%d",
		ci.AckFloor.Stream, ci.Delivered.Stream, ci.NumPending, ci.NumAckPending, ci.NumRedelivered)
	// Msg.Ack in nats.go is a fire-and-forget publish, so the broker catches up
	// asynchronously. The broker's delivery order is not the stream order, so
	// the contiguous ack floor is not a stable assertion; the number still
	// outstanding is: 6 delivered, 4 acked (0-3), the 2 nacked at teardown are
	// back with the broker for redelivery.
	require.Eventually(t, func() bool {
		ci, err := js.ConsumerInfo("SPIKE", "inproc")
		return err == nil && ci.NumAckPending == 2
	}, 5*time.Second, 100*time.Millisecond, "expected exactly the 2 teardown-nacked messages outstanding")
}

// kill -9 mid-read: read 8, ack 3, leave 5 un-acked, SIGKILL. A fresh reader
// on the same durable must get exactly the 5 un-acked (after ack_wait) and
// none of the 3 acked.
func TestKillMinus9MidRead(t *testing.T) {
	url := natsURL(t)
	freshStream(t, url, 8)
	bin := buildReader(t)

	p := start(t, bin, "-url", url, "-durable", "kill9", "-read", "8", "-ack", "3")
	first := p.until(t, "READY")
	require.Len(t, bodies(first, "READ"), 8)
	acked := bodies(first, "ACKED")
	require.Len(t, acked, 3)
	require.NoError(t, p.cmd.Process.Kill()) // SIGKILL on this pid only
	rm(p)

	q := start(t, bin, "-url", url, "-durable", "kill9", "-idle", "6s", "-ack", "100", "-then", "close")
	second := q.until(t, "CLOSED")
	rm(q)
	redelivered := bodies(second, "READ")
	var dup []string
	for _, a := range acked {
		for _, r := range redelivered {
			if a == r {
				dup = append(dup, a)
			}
		}
	}
	t.Logf("acked before kill:         %v", acked)
	t.Logf("redelivered after kill -9: %v", redelivered)
	t.Logf("acked AND redelivered (duplicates): %v", dup)
	// Invariant 3: nothing lost. Every message is either acked-before-kill or
	// redelivered afterwards.
	all := uniq(append(append([]string{}, acked...), redelivered...))
	require.Len(t, all, 8, "a message was neither acked nor redelivered: loss")
	// Everything that was never acked must come back.
	for _, m := range unacked(8, acked) {
		require.Contains(t, redelivered, m)
	}
}

// Same as above, but the kill waits until the broker's ack floor shows the 3
// acks arrived. Isolates the cause of the duplicates above: Msg.Ack is
// fire-and-forget, so an AckFunc that returned nil has not necessarily reached
// the server. With the ack settled, kill -9 redelivers exactly the 5 un-acked.
func TestKillMinus9AfterAckSettled(t *testing.T) {
	url := natsURL(t)
	freshStream(t, url, 8)
	bin := buildReader(t)
	p := start(t, bin, "-url", url, "-durable", "settled", "-read", "8", "-ack", "3")
	first := p.until(t, "READY")
	acked := bodies(first, "ACKED")

	nc, err := nats.Connect(url)
	require.NoError(t, err)
	defer nc.Close()
	js, _ := nc.JetStream()
	require.Eventually(t, func() bool {
		ci, err := js.ConsumerInfo("SPIKE", "settled")
		return err == nil && ci.AckFloor.Consumer == 3
	}, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, p.cmd.Process.Kill())
	rm(p)

	q := start(t, bin, "-url", url, "-durable", "settled", "-idle", "6s", "-then", "close")
	got := q.until(t, "CLOSED")
	rm(q)
	redelivered := uniq(bodies(got, "READ"))
	t.Logf("redelivered after kill -9 with acks settled: %v", redelivered)
	sort.Strings(redelivered)
	require.Equal(t, unacked(8, acked), redelivered, "exactly the un-acked messages, no duplicates of settled acks")
}

// Graceful Close with outstanding AckFuncs that were never called: Close must
// not block forever, must not ack, and the messages must be redelivered. The
// reader here nacks nothing and acks nothing, so Close has to be released by
// the context deadline; we assert the redelivery regardless. (GA item 8.)
func TestCloseWithoutAckThenRedelivery(t *testing.T) {
	url := natsURL(t)
	freshStream(t, url, 4)
	bin := buildReader(t)
	p := start(t, bin, "-url", url, "-durable", "closeunacked", "-read", "4", "-then", "close")
	out := p.until(t, "CLOSED")
	rm(p)
	t.Logf("close with 4 outstanding AckFuncs: %s", out[len(out)-1])
	q := start(t, bin, "-url", url, "-durable", "closeunacked", "-read", "4", "-then", "close", "-ack", "4")
	got := q.until(t, "CLOSED")
	rm(q)
	require.Len(t, bodies(got, "READ"), 4, "messages must be redelivered after a Close that acked nothing")
}

// unacked returns the messages of msg-00..msg-(n-1) not in acked.
func unacked(n int, acked []string) []string {
	var out []string
	for i := 0; i < n; i++ {
		m := fmt.Sprintf("msg-%02d", i)
		found := false
		for _, a := range acked {
			found = found || a == m
		}
		if !found {
			out = append(out, m)
		}
	}
	return out
}

func uniq(s []string) []string {
	m := map[string]bool{}
	var out []string
	for _, x := range s {
		if !m[x] {
			m[x] = true
			out = append(out, x)
		}
	}
	return out
}
