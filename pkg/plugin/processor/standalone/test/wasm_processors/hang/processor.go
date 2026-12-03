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

//go:build wasm

// Package main is a test processor that answers every lifecycle command
// normally but hangs inside Process, which models a guest stuck in a bug (#2998,
// #3001). The first record's raw payload picks how:
//
//	"spin":  loop on the CPU without ever calling the host. Only wazero's
//	         close-on-context-done, compiled into the loop, can stop it.
//	"block": sleep for an hour in a host call (nanosleep).
//
// Any other payload is returned unchanged, so a test can show the processor
// works before it hangs.
package main

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
)

var counter atomic.Uint64

func main() {
	sdk.Run(&testProcessor{})
}

type testProcessor struct {
	sdk.UnimplementedProcessor
}

func (p *testProcessor) Specification() (sdk.Specification, error) {
	return sdk.Specification{Name: "hang-processor", Version: "v1.0.0"}, nil
}

func (p *testProcessor) Process(_ context.Context, recs []opencdc.Record) []sdk.ProcessedRecord {
	if len(recs) > 0 && recs[0].Payload.After != nil {
		switch string(recs[0].Payload.After.Bytes()) {
		case "spin":
			for {
				counter.Add(1)
			}
		case "block":
			time.Sleep(time.Hour)
		}
	}
	out := make([]sdk.ProcessedRecord, len(recs))
	for i, r := range recs {
		out[i] = sdk.SingleRecord(r)
	}
	return out
}
