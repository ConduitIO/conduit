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

// TestBuiltin_MirrorSourceClientKeys is the regression test for #3648: the
// MirrorSourceConnector client prefixes (source.cluster., consumer.,
// source.consumer.) used to report source.cluster.isolation.level=read_committed
// and every key a catch-all covered, as "None needed". Only consumer. and
// source.consumer. reach MirrorMaker's data consumer; source.cluster. is cut
// to the client keys, so its other keys are ignored.
func TestBuiltin_MirrorSourceClientKeys(t *testing.T) {
	e, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	const class = "org.apache.kafka.connect.mirror.MirrorSourceConnector"
	entry := func(key, val string) kcmigrate.Entry {
		rc := e.Connector(kcmigrate.Connector{Name: "c", Class: class, File: "c.properties", Config: []kcmigrate.KV{{
			Key: key, Value: kcmigrate.NewValue(val), Origin: kcmigrate.Origin{File: "c.properties", Line: 1, Column: 1},
		}}})
		return rc.Entries[0]
	}
	for _, prefix := range []string{"consumer.", "source.consumer."} {
		tests := []struct {
			key, val string
			blocking bool
			status   kcmigrate.Status
		}{
			{"isolation.level", "read_committed", true, kcmigrate.StatusUnsupported},
			{"isolation.level", "READ_COMMITTED", true, kcmigrate.StatusUnsupported},
			{"isolation.level", "read_uncommitted", false, kcmigrate.StatusTranslated},
			{"auto.offset.reset", "none", true, kcmigrate.StatusUnsupported},
			{"auto.offset.reset", "earliest", false, kcmigrate.StatusTranslated},
			{"auto.offset.reset", "latest", false, kcmigrate.StatusTranslated},
			{"interceptor.classes", "com.example.Drop", true, kcmigrate.StatusUnsupported},
		}
		for _, tt := range tests {
			key := prefix + tt.key
			t.Run(key+"="+tt.val, func(t *testing.T) {
				ent := entry(key, tt.val)
				if ent.Status != tt.status || ent.Blocking != tt.blocking {
					t.Errorf("status=%s blocking=%v, want status=%s blocking=%v (reason %q)", ent.Status, ent.Blocking, tt.status, tt.blocking, ent.Reason)
				}
				if strings.HasPrefix(ent.Fix, "None needed") {
					t.Errorf("reported as %q", ent.Fix)
				}
			})
		}
	}
	// source.cluster. keeps only the client keys of
	// MirrorClientConfig.CLIENT_CONFIG_DEF (MirrorConnectorConfig.
	// sourceConsumerConfig retainAll); any other key never reaches the
	// consumer, so it is ignored: non-blocking, never translated, and the
	// report says MirrorMaker ignores it.
	for _, key := range []string{"isolation.level", "auto.offset.reset", "interceptor.classes", "max.poll.records"} {
		for _, val := range []string{"read_committed", "latest", "none", "x"} {
			ent := entry("source.cluster."+key, val)
			if ent.Blocking || ent.Status != kcmigrate.StatusUnsupported || ent.Target != nil || !strings.Contains(ent.Reason, "MirrorMaker ignores this key") {
				t.Errorf("source.cluster.%s=%s: status=%s blocking=%v target=%v reason %q", key, val, ent.Status, ent.Blocking, ent.Target, ent.Reason)
			}
		}
	}
	// No client prefix of the class reports an unnamed key as "None needed":
	// a catch-all must say the key is unchecked, not that it needs nothing.
	for _, prefix := range []string{
		"source.cluster.", "consumer.", "source.consumer.", "consumer.override.", "target.cluster.",
		"producer.", "source.producer.", "target.producer.", "admin.", "source.admin.", "target.admin.",
	} {
		ent := entry(prefix+"some.unnamed.key", "x")
		if strings.HasPrefix(ent.Fix, "None needed") {
			t.Errorf("%ssome.unnamed.key: fix %q", prefix, ent.Fix)
		}
	}
}
