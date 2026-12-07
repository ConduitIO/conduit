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
	"bytes"

	"github.com/conduitio/conduit-commons/opencdc"
)

// Logical decoding messages (pg_logical_emit_message, op m, issue #3384 item 1).
//
// Debezium writes each to <prefix>.message with a fixed pair of schemas, not a
// per-table one, so the record carries no descriptor. The record shape the
// Postgres source's Debezium mode emits for one:
//
//   - debezium.op = "m", debezium.topic = "<prefix>.message", Operation create;
//   - Key: StructuredData{"prefix": <string or nil>};
//   - Payload.After: StructuredData{"prefix": <string or nil>, "content": <[]byte or nil>};
//   - debezium.source.* as for any event, with schema and table empty strings
//     (the captures: "For messages, source.schema and source.table are empty
//     strings"), and debezium.tx.* when transaction metadata is on.
//
// A message event has no context headers (the 3.7.0 capture), whatever
// debezium.extended.headers.enabled says.

const (
	messageKeyName   = "io.debezium.connector.postgresql.MessageKey"
	messageValueName = "io.debezium.connector.postgresql.MessageValue"
	messageName      = "io.debezium.connector.postgresql.Message"
)

func messageKeySchema() *schema {
	return &schema{
		Type:    typeStruct,
		Name:    messageKeyName,
		Version: 1,
		Fields:  []field{optStr("prefix")},
	}
}

// messageValueSchema is the value schema of a logical message. The
// transaction block is part of it from the 3.5 compat boundary (the 3.7.0
// capture has it, 2.7.4 does not); where between the two captured versions it
// appeared is not pinned by a capture, so the 2.6 and 3.5 boundaries of the
// other Debezium-version differences are reused.
func messageValueSchema(compat string) *schema {
	fields := []field{
		reqStr("op"),
		optInt64("ts_ms"),
		{Name: "source", Schema: sourceSchema(compat)},
	}
	if compat == Compat35 {
		fields = append(fields, field{Name: "transaction", Schema: transactionSchema()})
	}
	fields = append(fields, field{Name: "message", Schema: &schema{
		Type:    typeStruct,
		Name:    messageName,
		Version: 1,
		Fields: []field{
			optStr("prefix"),
			{Name: "content", Schema: &schema{Type: typeBytes, Optional: true}},
		},
	}})
	return &schema{
		Type:    typeStruct,
		Name:    messageValueName,
		Version: 1,
		Fields:  fields,
	}
}

// messagePlan builds the single message of a logical decoding message record.
func messagePlan(pc *planCtx, rec opencdc.Record, src, tx map[string]any) ([]message, error) {
	content, err := messageContent(rec.Payload.After)
	if err != nil {
		return nil, err
	}
	keySchema := messageKeySchema()
	key, err := recordKey(rec.Key)
	if err != nil {
		return nil, err
	}
	if key == nil {
		return nil, newCoded(CodeRecordSchemaMismatch, "logical message record has no key",
			"A logical message record carries Key {prefix}; run this processor only on records produced by the Postgres source in debezium mode.")
	}
	keyBytes, err := serializeKeyMap(pc, keySchema, key)
	if err != nil {
		return nil, err
	}
	var txv any
	if tx != nil {
		txv = tx
	}
	now := pc.now()
	valSchema := messageValueSchema(pc.cfg.Compat)
	values := map[string]any{
		"op":          "m",
		"ts_ms":       now.UnixMilli(),
		"source":      src,
		"transaction": txv,
		"message":     content,
	}
	val, err := pc.serializeGeneric(valSchema, values)
	if err != nil {
		return nil, err
	}
	return []message{{Topic: pc.topic, Key: keyBytes, Value: val}}, nil
}

// messageContent reads Payload.After of a message record into the Message
// struct's values. It never coerces: a prefix that is not a string or a
// content that is not bytes fails the record.
func messageContent(after opencdc.Data) (map[string]any, error) {
	m, err := asMap(after)
	if err != nil {
		return nil, newCoded(CodeRecordSchemaMismatch, "logical message payload is not structured: "+err.Error(),
			"A logical message record carries Payload.After {prefix, content}.")
	}
	out := map[string]any{"prefix": nil, "content": nil}
	if p, ok := m["prefix"]; ok && p != nil {
		if _, isStr := p.(string); !isStr {
			return nil, newCoded(CodeRecordSchemaMismatch, "logical message prefix is not a string", "")
		}
		out["prefix"] = p
	}
	if c, ok := m["content"]; ok && c != nil {
		if _, isBytes := c.([]byte); !isBytes {
			return nil, newCoded(CodeRecordSchemaMismatch, "logical message content is not bytes", "")
		}
		out["content"] = c
	}
	return out, nil
}

// serializeGeneric serializes a value written against an arbitrary Connect
// schema with the value converter: the JsonConverter (schema and payload, or the
// payload alone) or the Avro converter.
func (pc *planCtx) serializeGeneric(s *schema, values map[string]any) (*string, error) {
	cfg := pc.cfg
	if cfg.ValueConverter == converterAvro {
		return pc.avroGeneric(s, values)
	}
	var payload bytes.Buffer
	if err := writeValue(&payload, s, values, cfg.DecimalFormat); err != nil {
		return nil, err
	}
	if !cfg.ValueSchemasEnable {
		return b64(payload.String()), nil
	}
	var b bytes.Buffer
	b.WriteString(`{"schema":`)
	s.write(&b, "")
	b.WriteString(`,"payload":`)
	b.Write(payload.Bytes())
	b.WriteByte('}')
	return b64(b.String()), nil
}
