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

package debezium

import (
	"time"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/internal/exampleutil"
)

// exampleDescriptor is the descriptor of a table customers(id int primary key,
// name text), as the Postgres source's Debezium mode writes it.
const exampleDescriptor = `{"version":1,` +
	`"key":{"type":"struct","fields":[{"type":"int32","optional":false,"field":"id"}],"optional":false,"name":"dbz.public.customers.Key"},` +
	`"value":{"type":"struct","fields":[{"type":"int32","optional":false,"field":"id"},{"type":"string","optional":true,"field":"name"}],"optional":true,"name":"dbz.public.customers.Value"}}`

// exampleConfig keeps the examples short: the JsonConverter's schemas.enable
// is off for key and value, so the messages carry no schema wrapper.
var exampleConfig = config.Config{
	"key.converter":             "json",
	"value.converter":           "json",
	"key.json.schemas.enable":   "false",
	"value.json.schemas.enable": "false",
}

func exampleRecord(op string, operation opencdc.Operation, before, after opencdc.Data) opencdc.Record {
	return opencdc.Record{
		Position:  opencdc.Position("example-position"),
		Operation: operation,
		Key:       opencdc.StructuredData{"id": int32(1)},
		Payload:   opencdc.Change{Before: before, After: after},
		Metadata: opencdc.Metadata{
			metaTopic:                    "dbz.public.customers",
			metaOp:                       op,
			metaDescriptor:               exampleDescriptor,
			metaSourcePfx + srcVersion:   "3.7.0.Final",
			metaSourcePfx + srcConnector: "postgresql",
			metaSourcePfx + srcName:      "dbz",
			metaSourcePfx + srcTSMs:      "1792045811692",
			metaSourcePfx + srcSnapshot:  "false",
			metaSourcePfx + srcDB:        "shop",
			metaSourcePfx + srcSequence:  `["25308336","25308336"]`,
			metaSourcePfx + srcTSUs:      "1792045811692315",
			metaSourcePfx + srcTSNs:      "1792045811692315000",
			metaSourcePfx + srcSchema:    "public",
			metaSourcePfx + srcTable:     "customers",
			metaSourcePfx + srcTxID:      "777",
			metaSourcePfx + srcLSN:       "25308336",
		},
	}
}

// exampleProcessor returns a processor whose encode clock is fixed, so the
// example output (the envelope timestamps are volatile, D1) is reproducible.
func exampleProcessor() *Processor {
	p := NewProcessor(log.Nop())
	p.now = func() time.Time { return time.UnixMilli(1792045811910) }
	return p
}

func ExampleProcessor_insert() {
	p := exampleProcessor()

	exampleutil.RunExample(p, exampleutil.Example{
		Summary: "Encode an insert as a Debezium create event",
		Description: "In this example the processor turns one record from the Postgres source's Debezium mode into the message " +
			"Debezium would have written for the insert: the key and the `before`/`after` envelope, serialized with the JsonConverter " +
			"(`schemas.enable` true). The messages are written as a plan into `.Payload.After`, marked with `kafka.messages.version`, " +
			"for the Kafka destination. Base64 values are the message bytes.",
		Config: exampleConfig,
		Have:   exampleRecord("c", opencdc.OperationCreate, nil, opencdc.StructuredData{"id": int32(1), "name": "Ada"}),
		Want: sdk.SingleRecord{
			Position:  opencdc.Position("example-position"),
			Operation: opencdc.OperationCreate,
			Key:       opencdc.StructuredData{"id": int32(1)},
			Metadata:  exampleWantMetadata("c"),
			Payload:   opencdc.Change{After: opencdc.RawData(`{"version":1,"messages":[{"topic":"dbz.public.customers","key":"eyJpZCI6MX0=","value":"eyJiZWZvcmUiOm51bGwsImFmdGVyIjp7ImlkIjoxLCJuYW1lIjoiQWRhIn0sInNvdXJjZSI6eyJ2ZXJzaW9uIjoiMy43LjAuRmluYWwiLCJjb25uZWN0b3IiOiJwb3N0Z3Jlc3FsIiwibmFtZSI6ImRieiIsInRzX21zIjoxNzkyMDQ1ODExNjkyLCJzbmFwc2hvdCI6ImZhbHNlIiwiZGIiOiJzaG9wIiwic2VxdWVuY2UiOiJbXCIyNTMwODMzNlwiLFwiMjUzMDgzMzZcIl0iLCJ0c191cyI6MTc5MjA0NTgxMTY5MjMxNSwidHNfbnMiOjE3OTIwNDU4MTE2OTIzMTUwMDAsInNjaGVtYSI6InB1YmxpYyIsInRhYmxlIjoiY3VzdG9tZXJzIiwidHhJZCI6Nzc3LCJsc24iOjI1MzA4MzM2LCJ4bWluIjpudWxsLCJvcmlnaW4iOm51bGwsIm9yaWdpbl9sc24iOm51bGx9LCJ0cmFuc2FjdGlvbiI6bnVsbCwib3AiOiJjIiwidHNfbXMiOjE3OTIwNDU4MTE5MTAsInRzX3VzIjoxNzkyMDQ1ODExOTEwMDAwLCJ0c19ucyI6MTc5MjA0NTgxMTkxMDAwMDAwMH0="}]}`)},
		},
	})
	// Output:
	// processor transformed record:
	// --- before
	// +++ after
	// @@ -1,32 +1,30 @@
	//  {
	//    "position": "ZXhhbXBsZS1wb3NpdGlvbg==",
	//    "operation": "create",
	//    "metadata": {
	//      "debezium.descriptor": "{\"version\":1,\"key\":{\"type\":\"struct\",\"fields\":[{\"type\":\"int32\",\"optional\":false,\"field\":\"id\"}],\"optional\":false,\"name\":\"dbz.public.customers.Key\"},\"value\":{\"type\":\"struct\",\"fields\":[{\"type\":\"int32\",\"optional\":false,\"field\":\"id\"},{\"type\":\"string\",\"optional\":true,\"field\":\"name\"}],\"optional\":true,\"name\":\"dbz.public.customers.Value\"}}",
	//      "debezium.op": "c",
	//      "debezium.source.connector": "postgresql",
	//      "debezium.source.db": "shop",
	//      "debezium.source.lsn": "25308336",
	//      "debezium.source.name": "dbz",
	//      "debezium.source.schema": "public",
	//      "debezium.source.sequence": "[\"25308336\",\"25308336\"]",
	//      "debezium.source.snapshot": "false",
	//      "debezium.source.table": "customers",
	//      "debezium.source.ts_ms": "1792045811692",
	//      "debezium.source.ts_ns": "1792045811692315000",
	//      "debezium.source.ts_us": "1792045811692315",
	//      "debezium.source.txId": "777",
	//      "debezium.source.version": "3.7.0.Final",
	// -    "debezium.topic": "dbz.public.customers"
	// +    "debezium.topic": "dbz.public.customers",
	// -  },
	// +    "kafka.messages.version": "1"
	// +  },
	//    "key": {
	//      "id": 1
	//    },
	//    "payload": {
	//      "before": null,
	// -    "after": {
	// -      "id": 1,
	// -      "name": "Ada"
	// -    }
	// +    "after": "{\"version\":1,\"messages\":[{\"topic\":\"dbz.public.customers\",\"key\":\"eyJpZCI6MX0=\",\"value\":\"eyJiZWZvcmUiOm51bGwsImFmdGVyIjp7ImlkIjoxLCJuYW1lIjoiQWRhIn0sInNvdXJjZSI6eyJ2ZXJzaW9uIjoiMy43LjAuRmluYWwiLCJjb25uZWN0b3IiOiJwb3N0Z3Jlc3FsIiwibmFtZSI6ImRieiIsInRzX21zIjoxNzkyMDQ1ODExNjkyLCJzbmFwc2hvdCI6ImZhbHNlIiwiZGIiOiJzaG9wIiwic2VxdWVuY2UiOiJbXCIyNTMwODMzNlwiLFwiMjUzMDgzMzZcIl0iLCJ0c191cyI6MTc5MjA0NTgxMTY5MjMxNSwidHNfbnMiOjE3OTIwNDU4MTE2OTIzMTUwMDAsInNjaGVtYSI6InB1YmxpYyIsInRhYmxlIjoiY3VzdG9tZXJzIiwidHhJZCI6Nzc3LCJsc24iOjI1MzA4MzM2LCJ4bWluIjpudWxsLCJvcmlnaW4iOm51bGwsIm9yaWdpbl9sc24iOm51bGx9LCJ0cmFuc2FjdGlvbiI6bnVsbCwib3AiOiJjIiwidHNfbXMiOjE3OTIwNDU4MTE5MTAsInRzX3VzIjoxNzkyMDQ1ODExOTEwMDAwLCJ0c19ucyI6MTc5MjA0NTgxMTkxMDAwMDAwMH0=\"}]}"
	//    }
	//  }
}

func ExampleProcessor_delete() {
	p := exampleProcessor()

	exampleutil.RunExample(p, exampleutil.Example{
		Summary: "Encode a delete as a delete event and a tombstone",
		Description: "A delete expands into two messages, as with Debezium's default `tombstones.on.delete=true`: the delete event " +
			"and a tombstone with the same key and a null value (`\"value\": null` in the plan).",
		Config: exampleConfig,
		Have:   exampleRecord("d", opencdc.OperationDelete, opencdc.StructuredData{"id": int32(1), "name": "Ada"}, nil),
		Want: sdk.SingleRecord{
			Position:  opencdc.Position("example-position"),
			Operation: opencdc.OperationDelete,
			Key:       opencdc.StructuredData{"id": int32(1)},
			Metadata:  exampleWantMetadata("d"),
			Payload:   opencdc.Change{After: opencdc.RawData(`{"version":1,"messages":[{"topic":"dbz.public.customers","key":"eyJpZCI6MX0=","value":"eyJiZWZvcmUiOnsiaWQiOjEsIm5hbWUiOiJBZGEifSwiYWZ0ZXIiOm51bGwsInNvdXJjZSI6eyJ2ZXJzaW9uIjoiMy43LjAuRmluYWwiLCJjb25uZWN0b3IiOiJwb3N0Z3Jlc3FsIiwibmFtZSI6ImRieiIsInRzX21zIjoxNzkyMDQ1ODExNjkyLCJzbmFwc2hvdCI6ImZhbHNlIiwiZGIiOiJzaG9wIiwic2VxdWVuY2UiOiJbXCIyNTMwODMzNlwiLFwiMjUzMDgzMzZcIl0iLCJ0c191cyI6MTc5MjA0NTgxMTY5MjMxNSwidHNfbnMiOjE3OTIwNDU4MTE2OTIzMTUwMDAsInNjaGVtYSI6InB1YmxpYyIsInRhYmxlIjoiY3VzdG9tZXJzIiwidHhJZCI6Nzc3LCJsc24iOjI1MzA4MzM2LCJ4bWluIjpudWxsLCJvcmlnaW4iOm51bGwsIm9yaWdpbl9sc24iOm51bGx9LCJ0cmFuc2FjdGlvbiI6bnVsbCwib3AiOiJkIiwidHNfbXMiOjE3OTIwNDU4MTE5MTAsInRzX3VzIjoxNzkyMDQ1ODExOTEwMDAwLCJ0c19ucyI6MTc5MjA0NTgxMTkxMDAwMDAwMH0="},{"topic":"dbz.public.customers","key":"eyJpZCI6MX0=","value":null}]}`)},
		},
	})
	// Output:
	// processor transformed record:
	// --- before
	// +++ after
	// @@ -1,32 +1,30 @@
	//  {
	//    "position": "ZXhhbXBsZS1wb3NpdGlvbg==",
	//    "operation": "delete",
	//    "metadata": {
	//      "debezium.descriptor": "{\"version\":1,\"key\":{\"type\":\"struct\",\"fields\":[{\"type\":\"int32\",\"optional\":false,\"field\":\"id\"}],\"optional\":false,\"name\":\"dbz.public.customers.Key\"},\"value\":{\"type\":\"struct\",\"fields\":[{\"type\":\"int32\",\"optional\":false,\"field\":\"id\"},{\"type\":\"string\",\"optional\":true,\"field\":\"name\"}],\"optional\":true,\"name\":\"dbz.public.customers.Value\"}}",
	//      "debezium.op": "d",
	//      "debezium.source.connector": "postgresql",
	//      "debezium.source.db": "shop",
	//      "debezium.source.lsn": "25308336",
	//      "debezium.source.name": "dbz",
	//      "debezium.source.schema": "public",
	//      "debezium.source.sequence": "[\"25308336\",\"25308336\"]",
	//      "debezium.source.snapshot": "false",
	//      "debezium.source.table": "customers",
	//      "debezium.source.ts_ms": "1792045811692",
	//      "debezium.source.ts_ns": "1792045811692315000",
	//      "debezium.source.ts_us": "1792045811692315",
	//      "debezium.source.txId": "777",
	//      "debezium.source.version": "3.7.0.Final",
	// -    "debezium.topic": "dbz.public.customers"
	// +    "debezium.topic": "dbz.public.customers",
	// -  },
	// +    "kafka.messages.version": "1"
	// +  },
	//    "key": {
	//      "id": 1
	//    },
	//    "payload": {
	// -    "before": {
	// +    "before": null,
	// -      "id": 1,
	// -      "name": "Ada"
	// -    },
	// -    "after": null
	// +    "after": "{\"version\":1,\"messages\":[{\"topic\":\"dbz.public.customers\",\"key\":\"eyJpZCI6MX0=\",\"value\":\"eyJiZWZvcmUiOnsiaWQiOjEsIm5hbWUiOiJBZGEifSwiYWZ0ZXIiOm51bGwsInNvdXJjZSI6eyJ2ZXJzaW9uIjoiMy43LjAuRmluYWwiLCJjb25uZWN0b3IiOiJwb3N0Z3Jlc3FsIiwibmFtZSI6ImRieiIsInRzX21zIjoxNzkyMDQ1ODExNjkyLCJzbmFwc2hvdCI6ImZhbHNlIiwiZGIiOiJzaG9wIiwic2VxdWVuY2UiOiJbXCIyNTMwODMzNlwiLFwiMjUzMDgzMzZcIl0iLCJ0c191cyI6MTc5MjA0NTgxMTY5MjMxNSwidHNfbnMiOjE3OTIwNDU4MTE2OTIzMTUwMDAsInNjaGVtYSI6InB1YmxpYyIsInRhYmxlIjoiY3VzdG9tZXJzIiwidHhJZCI6Nzc3LCJsc24iOjI1MzA4MzM2LCJ4bWluIjpudWxsLCJvcmlnaW4iOm51bGwsIm9yaWdpbl9sc24iOm51bGx9LCJ0cmFuc2FjdGlvbiI6bnVsbCwib3AiOiJkIiwidHNfbXMiOjE3OTIwNDU4MTE5MTAsInRzX3VzIjoxNzkyMDQ1ODExOTEwMDAwLCJ0c19ucyI6MTc5MjA0NTgxMTkxMDAwMDAwMH0=\"},{\"topic\":\"dbz.public.customers\",\"key\":\"eyJpZCI6MX0=\",\"value\":null}]}"
	//    }
	//  }
}

func exampleWantMetadata(op string) opencdc.Metadata {
	md := exampleRecord(op, opencdc.OperationCreate, nil, nil).Metadata
	md[metaPlanVersion] = planVersion
	return md
}
