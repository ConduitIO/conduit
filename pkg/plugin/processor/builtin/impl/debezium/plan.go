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
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	"github.com/goccy/go-json"
)

// frame is the message-plan payload the encoder writes into Payload.After
// with kafka.messages.version=1. The Kafka destination decodes it and
// produces every message before acknowledging the record (design: "One WAL
// change, several messages").
//
// Key, value and header values are base64 strings with an explicit null state:
//   - key: null = absent (Kafka null key); "" = empty bytes; else base64.
//   - value: null = tombstone (Kafka null value); else base64.
//   - header value: null = header with no value; else base64.
type frame struct {
	Version  int       `json:"version"`
	Messages []message `json:"messages"`
}

type message struct {
	Topic   string       `json:"topic"`
	Key     *string      `json:"key"`
	Value   *string      `json:"value"`
	Headers []planHeader `json:"headers,omitempty"`
}

type planHeader struct {
	Key   string  `json:"key"`
	Value *string `json:"value"`
}

// header names of a primary-key change.
const (
	headerNewKey = "__debezium.newkey"
	headerOldKey = "__debezium.oldkey"
)

// expandPlan turns one record into the ordered list of messages Debezium
// would have produced for that WAL change, each with its serialized key,
// value and headers (design table "One WAL change, several messages").
func expandPlan(ctx context.Context, rec opencdc.Record, d *descriptor, cfg encodeConfig, now func() time.Time) ([]message, error) {
	msgs, err := expandPlanMessages(ctx, rec, d, cfg, now)
	if err != nil {
		return nil, err
	}
	if cfg.ExtendedHeaders && rec.Metadata[metaOp] != "m" {
		addContextHeaders(msgs, rec.Metadata, cfg.runID)
	}
	return msgs, nil
}

// context header names (extended.headers.enabled).
const (
	headerContextLogicalName = "__debezium.context.connectorLogicalName"
	headerContextTaskID      = "__debezium.context.taskId"
	headerContextName        = "__debezium.context.connectorName"
	headerContextRunID       = "__debezium.context.runId"
)

// addContextHeaders appends the four __debezium.context.* headers to every
// message of a table event, after any key header, in Debezium's order (the
// 3.7.0 capture: connectorLogicalName, taskId, connectorName, runId). The
// logical name is the topic prefix (source.name), the connector name the
// connector type (source.connector), the task id is 0 (one task), and the run
// id identifies this processor run (volatile, D1). Values are plain UTF-8
// text, as the default SimpleHeaderConverter writes strings. A logical message
// event carries none.
func addContextHeaders(msgs []message, md opencdc.Metadata, runID string) {
	vals := [][2]string{
		{headerContextLogicalName, md[metaSourcePfx+srcName]},
		{headerContextTaskID, "0"},
		{headerContextName, md[metaSourcePfx+srcConnector]},
		{headerContextRunID, runID},
	}
	for i := range msgs {
		for _, kv := range vals {
			msgs[i].Headers = append(msgs[i].Headers, planHeader{Key: kv[0], Value: b64(kv[1])})
		}
	}
}

func expandPlanMessages(ctx context.Context, rec opencdc.Record, d *descriptor, cfg encodeConfig, now func() time.Time) ([]message, error) {
	op := rec.Metadata[metaOp]
	// Refuse an operation this encoder does not encode before reading anything
	// else, so the code is the same whatever else the record carries.
	switch op {
	case "c", "r", "u", "d", "m":
	default:
		// Invariant 3: a record this encoder cannot encode fails; it is never
		// dropped and never encoded as another operation.
		return nil, unsupportedOp(op)
	}
	topic := rec.Metadata[metaTopic]
	if topic == "" {
		return nil, newCoded(CodeDescriptorMissing, "record has no debezium.topic metadata",
			"Run this processor only on records produced by the Postgres source in debezium mode.")
	}

	// The descriptor's Decimal defaults are rendered for decimal.format once
	// per record, so every schema written below is the one the converter would
	// have produced.
	var err error
	if d != nil {
		if d, err = d.forDecimalFormat(cfg.DecimalFormat); err != nil {
			return nil, err
		}
	}
	pc := &planCtx{ctx: ctx, cfg: cfg, topic: topic, descText: rec.Metadata[metaDescriptor], now: now}
	var keySchema *schema
	if d != nil {
		keySchema = d.Key
	}
	src, err := sourcePayload(rec.Metadata, op == "m")
	if err != nil {
		return nil, err
	}
	tx := transactionPayload(rec.Metadata)

	switch op {
	case "m":
		return messagePlan(pc, rec, src, tx)

	case "c", "r":
		key, err := serializeKey(pc, keySchema, rec.Key)
		if err != nil {
			return nil, err
		}
		val, err := serializeValue(pc, nil, rec.Payload.After, d, src, tx, op)
		if err != nil {
			return nil, err
		}
		return []message{{Topic: topic, Key: key, Value: val}}, nil

	case "u":
		if rec.Metadata[metaOldKey] == "" {
			key, err := serializeKey(pc, keySchema, rec.Key)
			if err != nil {
				return nil, err
			}
			val, err := serializeValue(pc, rec.Payload.Before, rec.Payload.After, d, src, tx, "u")
			if err != nil {
				return nil, err
			}
			return []message{{Topic: topic, Key: key, Value: val}}, nil
		}
		return pkChangePlan(pc, rec, keySchema, d, src, tx)

	case "d":
		key, err := serializeKey(pc, keySchema, rec.Key)
		if err != nil {
			return nil, err
		}
		delVal, err := serializeValue(pc, rec.Payload.Before, nil, d, src, tx, "d")
		if err != nil {
			return nil, err
		}
		msgs := []message{{Topic: topic, Key: key, Value: delVal}}
		if cfg.TombstonesOnDelete {
			msgs = append(msgs, message{Topic: topic, Key: key, Value: nil})
		}
		return msgs, nil

	default:
		return nil, unsupportedOp(op) // unreachable: refused above
	}
}

// pkChangePlan builds the three messages of a primary-key change: a delete
// and a tombstone for the old key, then a create for the new key (design:
// RelationalChangeRecordEmitter.emitUpdateAsPrimaryKeyChangeRecord).
func pkChangePlan(pc *planCtx, rec opencdc.Record, keySchema *schema, d *descriptor, src, tx map[string]any) ([]message, error) {
	topic := pc.topic
	oldKeyText := rec.Metadata[metaOldKey]
	oldKey, err := parseOldKey(oldKeyText)
	if err != nil {
		return nil, newCoded(CodeOldKeyUnavailable,
			"primary-key change carries an unparsable debezium.old_key: "+err.Error(),
			"Run this processor only on records produced by the Postgres source in debezium mode.")
	}
	newKey, err := recordKey(rec.Key)
	if err != nil {
		return nil, err
	}

	oldKeyBytes, err := serializeKeyMap(pc, keySchema, oldKey)
	if err != nil {
		return nil, err
	}
	newKeyBytes, err := serializeKeyMap(pc, keySchema, newKey)
	if err != nil {
		return nil, err
	}
	newKeyHeader, err := keyHeaderValue(keySchema, newKey)
	if err != nil {
		return nil, err
	}
	oldKeyHeader, err := keyHeaderValue(keySchema, oldKey)
	if err != nil {
		return nil, err
	}

	delVal, err := serializeValue(pc, rec.Payload.Before, nil, d, src, tx, "d")
	if err != nil {
		return nil, err
	}
	// Debezium counts the create as the next event of the transaction: in the
	// goldens the delete carries total_order and data_collection_order n and
	// the create n+1. The record carries the delete's counters.
	createVal, err := serializeValue(pc, nil, rec.Payload.After, d, src, nextEventTx(tx), "c")
	if err != nil {
		return nil, err
	}

	return []message{
		{Topic: topic, Key: oldKeyBytes, Value: delVal, Headers: []planHeader{{Key: headerNewKey, Value: &newKeyHeader}}},
		{Topic: topic, Key: oldKeyBytes, Value: nil, Headers: []planHeader{{Key: headerNewKey, Value: &newKeyHeader}}},
		{Topic: topic, Key: newKeyBytes, Value: createVal, Headers: []planHeader{{Key: headerOldKey, Value: &oldKeyHeader}}},
	}, nil
}

// unsupportedOp is the refusal for a debezium.op the encoder does not encode.
// Each refusal names the feature it is about: a truncate is not a logical
// message, and an unknown operation is neither.
func unsupportedOp(op string) error {
	switch op {
	case "t":
		return newCoded(CodeOperationUnsupported,
			`debezium.op "t" (truncate) is not supported by this encoder`,
			"Truncate events are not encoded: Debezium skips them by default (skipped.operations=t) and no capture verifies the event. Keep skipped.operations at t on the source, or do not route truncate records to this processor.")
	case "":
		return newCoded(CodeOperationUnsupported,
			"record has no debezium.op metadata",
			"Run this processor only on records produced by the Postgres source in debezium mode.")
	default:
		return newCoded(CodeOperationUnsupported,
			fmt.Sprintf("debezium.op %q is not a Debezium operation this encoder knows", op),
			"This encoder handles c, r, u, d and m. Run it only on records produced by the Postgres source in debezium mode.")
	}
}

// nextEventTx returns the transaction block of the event after the one tx
// describes: both order counters advance by one. nil stays nil (transaction
// metadata off).
func nextEventTx(tx map[string]any) map[string]any {
	if tx == nil {
		return nil
	}
	out := make(map[string]any, len(tx))
	for k, v := range tx {
		out[k] = v
	}
	for _, k := range []string{"total_order", "data_collection_order"} {
		if n, ok := out[k].(int64); ok {
			out[k] = n + 1
		}
	}
	return out
}

// recordKey extracts the record key as a map.
func recordKey(k opencdc.Data) (map[string]any, error) {
	sd, ok := k.(opencdc.StructuredData)
	if !ok {
		if k == nil {
			return nil, nil
		}
		return nil, newCoded(CodeRecordSchemaMismatch, "record key is not structured", "")
	}
	return map[string]any(sd), nil
}

// parseOldKey parses the schemaless key JSON in debezium.old_key, preserving
// number text with json.Number so decimal scale round-trips.
func parseOldKey(text string) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(text)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// serializeKey serializes the record key with the key converter and returns
// its base64, or nil for an absent key.
func serializeKey(pc *planCtx, keySchema *schema, key opencdc.Data) (*string, error) {
	m, err := recordKey(key)
	if err != nil {
		return nil, err
	}
	return serializeKeyMap(pc, keySchema, m)
}

// serializeKeyMap serializes a key map with the key schema and converter.
func serializeKeyMap(pc *planCtx, keySchema *schema, key map[string]any) (*string, error) {
	if keySchema == nil || key == nil {
		return nil, nil // absent
	}
	cfg := pc.cfg
	if cfg.KeyConverter == converterAvro {
		return pc.avroKey(keySchema, key)
	}
	var b bytes.Buffer
	if cfg.KeySchemasEnable {
		b.WriteString(`{"schema":`)
		keySchema.write(&b, "")
		b.WriteString(`,"payload":`)
	}
	if err := writeValue(&b, keySchema, key, cfg.DecimalFormat); err != nil {
		return nil, err
	}
	if cfg.KeySchemasEnable {
		b.WriteByte('}')
	}
	return b64(b.String()), nil
}

// serializeValue writes the envelope value (before/after are per-message row
// values, nil = null) with the value converter, and returns its base64.
func serializeValue(pc *planCtx, before, after any, d *descriptor, src, tx map[string]any, op string) (*string, error) {
	cfg := pc.cfg
	now := pc.now()
	if cfg.ValueConverter == converterAvro {
		return pc.avroValue(d, before, after, src, tx, op, now)
	}
	env := envelopeSchema(d.Value, cfg.Compat)
	srcSchema := sourceSchema(cfg.Compat)

	var payload bytes.Buffer
	if err := writeEnvelopePayload(&payload, before, after, d.Value, srcSchema, src, tx, op, cfg.DecimalFormat, now.UnixMilli(), now.UnixMicro(), now.UnixNano()); err != nil {
		return nil, err
	}

	var b bytes.Buffer
	if cfg.ValueSchemasEnable {
		b.WriteString(`{"schema":`)
		env.write(&b, "")
		b.WriteString(`,"payload":`)
		b.Write(payload.Bytes())
		b.WriteByte('}')
	} else {
		b.Write(payload.Bytes())
	}
	return b64(b.String()), nil
}

// keyHeaderValue writes the schemaless key JSON used as the
// __debezium.newkey / __debezium.oldkey header value: fields in key order,
// decimals as JSON numbers, bytes as base64 (the SimpleHeaderConverter form).
func keyHeaderValue(keySchema *schema, key map[string]any) (string, error) {
	var b bytes.Buffer
	if err := writeValue(&b, keySchema, key, decimalNumeric); err != nil {
		return "", err
	}
	return *b64(b.String()), nil
}

// encodeFrame marshals the message plan.
func encodeFrame(msgs []message) ([]byte, error) {
	f := frame{Version: 1, Messages: msgs}
	return json.Marshal(f)
}

// b64 returns the base64 of s.
func b64(s string) *string {
	out := base64.StdEncoding.EncodeToString([]byte(s))
	return &out
}

// planCtx carries what serializing one record's messages needs besides the
// record itself.
type planCtx struct {
	ctx      context.Context
	cfg      encodeConfig
	topic    string
	descText string
	// now is read once per serialized value message: Debezium stamps each
	// message with its own clock read (D1: volatile).
	now func() time.Time
}
