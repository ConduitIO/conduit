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

package rules

import (
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/matryer/is"
)

// TestBuiltin loads the embedded production rule data: invalid rule data is
// a build failure, never a runtime surprise.
func TestBuiltin(t *testing.T) {
	is := is.New(t)
	e, err := Builtin()
	is.NoErr(err)
	is.True(e != nil)
	is.Equal(loadValid(t).Classes(), []string{exampleClass})
}

// TestBuiltin_ClientKeysThatChangeData is the regression test for #3238: the
// worker's producer./consumer./admin. catch-all and the shared
// producer.override./consumer.override. prefixes used to report every client
// key as non-blocking tuning with the fix "None needed", including keys that
// change which records a pipeline delivers. A key that changes data semantics
// must never be reported as needing nothing, and a value the Kafka connector
// cannot honour (isolation.level=read_committed) must block.
func TestBuiltin_ClientKeysThatChangeData(t *testing.T) {
	e, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	const sink = "io.confluent.connect.s3.S3SinkConnector"
	tests := []struct {
		key, val string
		blocking bool
		status   kcmigrate.Status
	}{
		{"isolation.level", "read_committed", true, kcmigrate.StatusUnsupported},
		{"isolation.level", "READ_COMMITTED", true, kcmigrate.StatusUnsupported},
		{"isolation.level", "bogus", true, kcmigrate.StatusUnsupported},
		{"isolation.level", "read_uncommitted", false, kcmigrate.StatusTranslated},
		{"enable.idempotence", "false", false, kcmigrate.StatusApproximated},
		{"max.in.flight.requests.per.connection", "5", false, kcmigrate.StatusApproximated},
		{"delivery.timeout.ms", "30000", false, kcmigrate.StatusApproximated},
		{"transactional.id", "tx-1", true, kcmigrate.StatusUnsupported},
		{"partition.assignment.strategy", "x", false, kcmigrate.StatusUnsupported},
		{"max.poll.interval.ms", "1000", false, kcmigrate.StatusUnsupported},
		{"session.timeout.ms", "1000", false, kcmigrate.StatusUnsupported},
	}
	for _, tt := range tests {
		for _, prefix := range []string{"consumer.", "consumer.override.", "producer.", "producer.override."} {
			isConsumer := strings.HasPrefix(prefix, "consumer.")
			// A key is meaningful on one side only; skip the other.
			switch tt.key {
			case "isolation.level", "partition.assignment.strategy", "max.poll.interval.ms", "session.timeout.ms":
				if !isConsumer {
					continue
				}
			default:
				if isConsumer {
					continue
				}
			}
			key := prefix + tt.key
			t.Run(key+"="+tt.val, func(t *testing.T) {
				var ent kcmigrate.Entry
				if strings.Contains(prefix, "override") {
					rc := e.Connector(kcmigrate.Connector{Name: "c", Class: sink, File: "c.properties", Config: []kcmigrate.KV{{
						Key: key, Value: kcmigrate.NewValue(tt.val), Origin: kcmigrate.Origin{File: "c.properties", Line: 1, Column: 1},
					}}})
					ent = rc.Entries[0]
				} else {
					_, rc := e.Worker(kcmigrate.Worker{File: "connect.properties", Props: []kcmigrate.KV{{
						Key: key, Value: kcmigrate.NewValue(tt.val), Origin: kcmigrate.Origin{File: "connect.properties", Line: 1, Column: 1},
					}}})
					ent = rc.Entries[0]
				}
				if ent.Status != tt.status || ent.Blocking != tt.blocking {
					t.Errorf("status=%s blocking=%v, want status=%s blocking=%v (reason %q)", ent.Status, ent.Blocking, tt.status, tt.blocking, ent.Reason)
				}
				if strings.HasPrefix(ent.Fix, "None needed") {
					t.Errorf("a key that changes data or rebalance behaviour is reported as %q", ent.Fix)
				}
			})
		}
	}
}
