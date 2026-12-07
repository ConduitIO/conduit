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

package offsets

import (
	"fmt"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"pgregory.net/rapid"
)

// TestResolveTopic_Property: the offsets topic's semantics against a model.
// Any sequence of writes and tombstones over a few partitions, for this and
// another connector, resolves to exactly what a map of live keys says: one
// live partition is returned with its last value, none is offset_not_found,
// several are ambiguous_partition (never a pick), and a server narrows to its
// own partition. Nothing is ever returned that was deleted.
func TestResolveTopic_Property(t *testing.T) {
	servers := []string{"a", "b", "c"}
	rapid.Check(t, func(t *rapid.T) {
		type op struct {
			connector, server string
			tombstone         bool
		}
		ops := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) op {
			return op{
				connector: rapid.SampledFrom([]string{"c1", "c1", "c2"}).Draw(t, "connector"),
				server:    rapid.SampledFrom(servers).Draw(t, "server"),
				tombstone: rapid.Bool().Draw(t, "tombstone"),
			}
		}), 0, 30).Draw(t, "ops")
		filter := rapid.SampledFrom(append([]string{""}, servers...)).Draw(t, "server filter")

		live := map[string]string{} // server -> value, for c1
		var recs []TopicRecord
		for i, o := range ops {
			key := []byte(fmt.Sprintf(`["%s",{"server":"%s"}]`, o.connector, o.server))
			var val []byte
			if !o.tombstone {
				val = []byte(fmt.Sprintf(`{"lsn_commit":%d}`, i+1))
			}
			recs = append(recs, TopicRecord{Key: key, Value: val})
			if o.connector != "c1" {
				continue
			}
			if o.tombstone {
				delete(live, o.server)
			} else {
				live[o.server] = string(val)
			}
		}
		want := map[string]string{}
		for s, v := range live {
			if filter == "" || filter == s {
				want[s] = v
			}
		}

		got, err := ResolveTopic(recs, "connect-offsets", "c1", filter)
		switch len(want) {
		case 0:
			assertCode(t, err, "migrate.kafka_connect.offset_not_found")
		case 1:
			if err != nil {
				t.Fatalf("one live partition, got %v", err)
			}
			for _, v := range want {
				if string(got.Offset) != v {
					t.Fatalf("returned %s, last value is %s", got.Offset, v)
				}
			}
		default:
			assertCode(t, err, "migrate.kafka_connect.ambiguous_partition")
		}
	})
}

func assertCode(t *rapid.T, err error, want string) {
	var ce *conduiterr.ConduitError
	if !cerrors.As(err, &ce) || ce.Code.Reason() != want {
		t.Fatalf("want %s, got %v", want, err)
	}
}
