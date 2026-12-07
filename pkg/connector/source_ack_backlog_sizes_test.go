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
// positions grow with the number of tables (see below).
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
		// postgres v0.24.0 (position version 6), one table. Positions keep
		// one short hash per table, so they still grow with the number of
		// tables and there is no format maximum; see
		// TestSource_AckBacklogPostgresPositionGrowth.
		"postgres (1 table)": len(postgresPosition(1)),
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
// bound costs for multi-table Postgres pipelines. Since connector v0.24.0
// (position version 6, conduit-connector-postgres#482) a CDC position carries
// one 16-character hash per captured table, so it still grows with the table
// count: about 3.6 KB at 50 tables and 14 KB at 200, and the 64 MiB budget
// holds only up to about 22 tables (see
// docs/design-documents/20261130-bounded-source-ack-backlog.md, "Status").
// It is not asserted against maxAckBacklogBytes. It pins the version 6 size so
// a return to the version 5 format (7,566 B at 50 tables) fails here.
func TestSource_AckBacklogPostgresPositionGrowth(t *testing.T) {
	// The connector's own Test_ToSDKPosition_V6Format pins 3,616 B at 50
	// tables for the same table names; version 5 was 7,566 B.
	const maxV6At50Tables = 4000

	prev := 0
	for _, tables := range []int{1, 10, 50, 200} {
		size := len(postgresPosition(tables))
		t.Logf("postgres: %d tables: %d B per position, %.1f MiB at the limit",
			tables, size, float64(size*DefaultSourceAckBacklogLimit)/(1<<20))
		if size <= prev {
			t.Fatalf("expected Postgres positions to grow with the table count; %d tables gave %d B", tables, size)
		}
		if tables == 50 && size > maxV6At50Tables {
			t.Errorf("postgres: 50 tables gave %d B per position, over %d B; positions have grown back toward the version 5 size (#482)", size, maxV6At50Tables)
		}
		prev = size
	}
}

// postgresPosition builds a version 6 CDC position the way the connector's
// handler does: one RecordSchemaVersion per table with a short hash.
func postgresPosition(tables int) []byte {
	p := pgpos.Position{
		Version: pgpos.CurrentPositionVersion,
		Type:    pgpos.TypeCDC,
		LastLSN: "1A/2B3C4D5E",
	}
	for i := 0; i < tables; i++ {
		p.RecordSchemaVersion(
			fmt.Sprintf("public.some_reasonably_named_table_%03d", i),
			pgpos.ShortHashColumnSet([]pgpos.ColumnIdentity{{Name: "c0", DataType: 23}}),
		)
	}
	return p.ToSDKPosition()
}
