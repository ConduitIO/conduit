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

package connector

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	kafkapos "github.com/conduitio/conduit-connector-kafka/source"
	pgpos "github.com/conduitio/conduit-connector-postgres/source/position"
	s3pos "github.com/conduitio/conduit-connector-s3/source/position"
)

// maxAckBacklogBytes is the memory the ack backlog may pin for a built-in
// source whose positions are bounded by their format (#3446). Postgres
// positions are not bounded by format (see below).
const maxAckBacklogBytes = 64 << 20

// TestSource_AckBacklogPositionSizes derives each built-in source's
// worst-case position from its format (field maxima, not samples) and checks
// that DefaultSourceAckBacklogLimit of them fit in maxAckBacklogBytes. A
// format that grows past that fails here and reopens
// docs/design-documents/20261130-bounded-source-ack-backlog.md with a byte
// bound.
func TestSource_AckBacklogPositionSizes(t *testing.T) {
	cases := map[string]int{
		// file v0.13.0 position.go: "v1:" offset ":" dev ":" ino ":" fpLen ":" sha256 hex.
		"file": len("v1:" + strconv.FormatInt(math.MaxInt64, 10) +
			":" + strconv.FormatUint(math.MaxUint64, 10) +
			":" + strconv.FormatUint(math.MaxUint64, 10) +
			":" + strconv.FormatInt(math.MaxInt64, 10) +
			":" + strings.Repeat("f", 64)),
		// kafka v0.18.0: JSON of GroupID, Topic, Partition, Offset. Kafka caps
		// topic names at 249 characters; it does not cap group IDs, so 255 is
		// an assumption (a configured value, not data).
		"kafka": len(kafkapos.Position{
			GroupID:   strings.Repeat("g", 255),
			Topic:     strings.Repeat("t", 249),
			Partition: math.MaxInt32,
			Offset:    math.MaxInt64,
		}.ToSDKPosition()),
		// s3 v0.13.0: key "_" type-char unix-seconds. S3 caps keys at 1024 bytes.
		"s3": len(s3pos.Position{
			Key:       strings.Repeat("k", 1024),
			Timestamp: time.Unix(math.MaxInt64/2, 0),
			Type:      s3pos.TypeCDC,
		}.ToRecordPosition()),
		// postgres v0.22.0, one table with one schema version. Positions grow
		// with the number of tables and schema versions (every CDC position
		// carries the full SchemaHistory), so there is no format maximum; see
		// TestSource_AckBacklogPostgresPositionGrowth and
		// conduit-connector-postgres#482.
		"postgres (1 table)": len(postgresPosition(1, 1)),
	}
	for name, size := range cases {
		total := size * DefaultSourceAckBacklogLimit
		t.Logf("%s: worst-case position %d B, %d positions = %.1f MiB", name, size, DefaultSourceAckBacklogLimit, float64(total)/(1<<20))
		if total > maxAckBacklogBytes {
			t.Errorf("%s: %d positions of %d B = %d B exceeds %d B; the ack backlog needs a byte bound (#3446)",
				name, DefaultSourceAckBacklogLimit, size, total, maxAckBacklogBytes)
		}
	}
}

// TestSource_AckBacklogPostgresPositionGrowth records what the position-count
// bound costs for multi-table Postgres pipelines, whose positions carry the
// full SchemaHistory (conduit-connector-postgres#482). It is not asserted
// against maxAckBacklogBytes: that is the accepted gap until #482 shrinks the
// position. It pins the growth so a change in either direction is noticed.
func TestSource_AckBacklogPostgresPositionGrowth(t *testing.T) {
	prev := 0
	for _, tables := range []int{1, 10, 50, 200} {
		size := len(postgresPosition(tables, 1))
		t.Logf("postgres: %d tables, 1 schema version: %d B per position, %.0f MiB at the limit",
			tables, size, float64(size*DefaultSourceAckBacklogLimit)/(1<<20))
		if size <= prev {
			t.Fatalf("expected Postgres positions to grow with the table count (#482); %d tables gave %d B", tables, size)
		}
		prev = size
	}
}

func postgresPosition(tables, versions int) []byte {
	h := pgpos.SchemaHistories{}
	for i := 0; i < tables; i++ {
		var vs []pgpos.SchemaVersion
		for v := 0; v < versions; v++ {
			vs = append(vs, pgpos.SchemaVersion{
				ColumnSetHash: pgpos.HashColumnSet([]pgpos.ColumnIdentity{{Name: fmt.Sprintf("c%d", v), DataType: 23}}),
				FirstSeenLSN:  "1A/2B3C4D5E",
			})
		}
		h[fmt.Sprintf("public.some_reasonably_named_table_%03d", i)] = vs
	}
	return pgpos.Position{
		Version:       pgpos.CurrentPositionVersion,
		Type:          pgpos.TypeCDC,
		LastLSN:       "1A/2B3C4D5E",
		SchemaHistory: h,
	}.ToSDKPosition()
}
