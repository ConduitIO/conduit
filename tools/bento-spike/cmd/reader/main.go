// Command reader is the subject of the kill -9 test. It reads from a NATS
// JetStream input through OwnedInput, acks some batches, leaves the rest
// un-acked, then either holds (to be killed) or closes.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	spike "github.com/conduitio/conduit/tools/bento-spike"
)

func main() {
	url := flag.String("url", "nats://127.0.0.1:56190", "nats url")
	durable := flag.String("durable", "spike", "durable consumer")
	n := flag.Int("read", 10, "messages to read")
	ack := flag.Int("ack", 0, "ack the first N messages read")
	nack := flag.Int("nack", 0, "nack the next N messages after the acked ones")
	then := flag.String("then", "hold", "hold | close")
	wait := flag.Duration("wait", 20*time.Second, "read deadline")
	idle := flag.Duration("idle", 0, "if set, read until no message arrives for this long (-read is ignored)")
	flag.Parse()

	in, err := spike.NewInput(fmt.Sprintf(`nats_jetstream:
  urls: [%q]
  stream: SPIKE
  subject: spike.in
  durable: %s
  deliver: all
  ack_wait: 3s
  auto_replay_nacks: false
`, *url, *durable))
	must(err)

	ctx, cancel := context.WithTimeout(context.Background(), *wait)
	defer cancel()
	type got struct {
		body string
		ackf func(context.Context, error) error
	}
	var msgs []got
	for *idle > 0 || len(msgs) < *n {
		rctx := ctx
		var rcancel context.CancelFunc = func() {}
		if *idle > 0 {
			rctx, rcancel = context.WithTimeout(ctx, *idle)
		}
		b, af, err := in.ReadBatch(rctx)
		rcancel()
		if *idle > 0 && err != nil && ctx.Err() == nil {
			break // idle
		}
		must(err)
		for _, m := range b {
			bs, _ := m.AsBytes()
			fmt.Printf("READ %s\n", bs)
			if *idle > 0 { // drain mode: ack as we go
				must(af(context.Background(), nil))
				fmt.Printf("ACKED %s\n", bs)
				continue
			}
			msgs = append(msgs, got{string(bs), af})
		}
	}
	for i, m := range msgs {
		switch {
		case i < *ack:
			must(m.ackf(context.Background(), nil))
			fmt.Printf("ACKED %s\n", m.body)
		case i < *ack+*nack:
			must(m.ackf(context.Background(), fmt.Errorf("spike nack")))
			fmt.Printf("NACKED %s\n", m.body)
		}
	}
	fmt.Println("READY")
	if *then == "close" {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer ccancel()
		t0 := time.Now()
		err := in.Close(cctx)
		fmt.Printf("CLOSED err=%v after=%s\n", err, time.Since(t0).Round(time.Millisecond))
		return
	}
	time.Sleep(10 * time.Minute)
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "ERR", err)
		os.Exit(1)
	}
}
