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

// Command standalonehold is a standalone destination that takes records and
// never acknowledges them: Write blocks until the plugin is stopped. It stands
// in for any destination that buffers internally and acks only when a flush
// trigger the engine cannot send arrives (#2990). The chaos test
// sigterm_withheld_acks_test.go drives a real Conduit process against it.
//
// When a file named hold-release exists in the working directory at Open, the
// destination instead accepts every record: it appends each payload and a
// newline to received.txt in the working directory and acks the write. The
// chaos test uses that on the restart after a forced stop, to show the held
// records were delivered again and none was lost.
package main

import (
	"context"
	"os"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-connector-sdk"
)

// destinationConfig has no settings and the destination runs without the SDK
// middleware: it only has to take a write and not answer it.
type destinationConfig struct {
	sdk.DefaultDestinationMiddleware
}

func (c destinationConfig) Validate(ctx context.Context) error {
	return c.DefaultDestinationMiddleware.Validate(ctx)
}

type destination struct {
	sdk.UnimplementedDestination
	config destinationConfig
	accept bool
}

func (d *destination) Config() sdk.DestinationConfig { return &d.config }

func (d *destination) Open(context.Context) error {
	_, err := os.Stat("hold-release")
	d.accept = err == nil
	return nil
}

func (d *destination) Write(ctx context.Context, records []opencdc.Record) (int, error) {
	if d.accept {
		f, err := os.OpenFile("received.txt", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		for _, r := range records {
			if _, err := f.Write(append(r.Payload.After.Bytes(), '\n')); err != nil {
				return 0, err
			}
		}
		return len(records), f.Sync()
	}
	// The marker the test waits for: the destination now holds records and will
	// not ack them.
	sdk.Logger(ctx).Warn().Int("records", len(records)).Msg("HOLD_WRITE_STARTED")
	<-ctx.Done()
	return 0, ctx.Err()
}

func main() {
	sdk.Serve(sdk.Connector{
		NewSpecification: func() sdk.Specification {
			return sdk.Specification{
				Name:        "hold",
				Summary:     "test destination that never acknowledges a write",
				Description: "test destination that never acknowledges a write",
				Version:     "v0.0.0-test",
				Author:      "test",
			}
		},
		NewDestination: func() sdk.Destination { return &destination{} },
	})
}
