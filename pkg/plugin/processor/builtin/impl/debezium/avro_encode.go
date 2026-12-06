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
	"encoding/binary"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/lru"
	"github.com/goccy/go-json"
	"github.com/twmb/franz-go/pkg/sr"
)

// schemaRegisterer is the part of the Confluent registry client the Avro
// converter needs. The engine's Confluent client implements it
// (schemaregistry.Client.RegisterSchema, which never writes subject
// configuration); the builtin registry does not, which is how a pipeline
// pointed at it is refused with debezium.registry_not_confluent.
type schemaRegisterer interface {
	RegisterSchema(ctx context.Context, subject string, s sr.Schema) (sr.SubjectSchema, error)
}

// schemaLatestGetter is the registry client's lookup of a subject's latest
// schema, used by schema.use.latest (#1095).
type schemaLatestGetter interface {
	LatestSchema(ctx context.Context, subject string, maxAge time.Duration) (sr.SubjectSchema, error)
}

// Subject name strategies, as the Confluent serializers name them.
const (
	strategyTopicName       = "TopicNameStrategy"
	strategyRecordName      = "RecordNameStrategy"
	strategyTopicRecordName = "TopicRecordNameStrategy"
)

// avroSerializer turns a Connect value into the Confluent wire format: a zero
// magic byte, the 4-byte big-endian schema ID, then the Avro binary encoding.
// Schemas are generated once per (topic, descriptor, compat) and the registry
// answer is cached; a registry failure is not cached.
type avroSerializer struct {
	reg           schemaRegisterer
	keyStrategy   string
	valueStrategy string

	// latest, when set, replaces registration: the subject's latest schema is
	// looked up (kept for latestTTL) and must equal the generated one.
	latest    schemaLatestGetter
	latestTTL time.Duration

	mu    sync.Mutex
	cache *lru.Cache[avroCacheKey, avroEntry]
}

type avroCacheKey struct {
	topic, descriptor, compat string
	key                       bool
}

type avroEntry struct {
	id     int
	schema *schema
	// text and subject are kept for schema.use.latest, which resolves the ID
	// per use (the latest version can move) and compares the registered text
	// with text. checked and checkedID record the last ID whose schema matched:
	// checked is a separate flag because 0 is a valid registry ID, so a zero
	// checkedID cannot mean "nothing verified yet".
	text, subject string
	checked       bool
	checkedID     int
}

// useLatest switches the serializer from registering schemas to looking up the
// subject's latest one.
func (a *avroSerializer) useLatest(l schemaLatestGetter, ttl time.Duration) {
	a.latest = l
	a.latestTTL = ttl
}

// avroCacheMaxEntries bounds the schema cache. Each entry holds a generated
// schema and is keyed by a descriptor text, so unbounded topic or schema churn
// (a source that creates tables or drifts schemas without end) would grow memory
// without end. An evicted entry is regenerated and registered again on its next
// use, which the registry answers with the existing ID.
const avroCacheMaxEntries = 1024

func newAvroSerializer(reg schemaRegisterer, keyStrategy, valueStrategy string) *avroSerializer {
	return &avroSerializer{reg: reg, keyStrategy: keyStrategy, valueStrategy: valueStrategy, cache: lru.New[avroCacheKey, avroEntry](avroCacheMaxEntries)}
}

// registrySafeTopic is the charset Kafka allows in a topic name. A topic is
// part of the registry subject, which becomes a URL path segment, so anything
// else ("../", "/", "?", "%", spaces) is refused before it can reach the
// registry.
var registrySafeTopic = regexp.MustCompile(`^[A-Za-z0-9._-]{1,249}$`)

// subjectName names the registry subject of a schema. The topic must be
// registry-safe whatever the strategy, because it is also the cache key and
// the Kafka topic: a topic outside [A-Za-z0-9._-]{1,249}, or "." or "..", is
// refused with debezium.invalid_name and never reaches the registry.
func subjectName(strategy, topic, record string, isKey bool) (string, error) {
	if !registrySafeTopic.MatchString(topic) || topic == "." || topic == ".." {
		return "", newCoded(CodeInvalidName,
			fmt.Sprintf("debezium.topic is not a registry-safe topic name (%d bytes)", len(topic)),
			"Use topic names of letters, digits, '.', '_' and '-' up to 249 characters; check debezium.topic.prefix on the Postgres source.")
	}
	suffix := "-value"
	if isKey {
		suffix = "-key"
	}
	switch strategy {
	case strategyRecordName:
		return record, nil
	case strategyTopicRecordName:
		return topic + "-" + record, nil
	default:
		return topic + suffix, nil
	}
}

// entry registers the Avro schema of s under its subject and caches the ID.
func (a *avroSerializer) entry(ctx context.Context, k avroCacheKey, s *schema) (avroEntry, error) {
	a.mu.Lock()
	e, ok := a.cache.Get(k)
	a.mu.Unlock()
	if ok && a.latest != nil {
		return a.resolveLatest(ctx, k, e)
	}
	if ok {
		return e, nil
	}
	text, record, err := avroSchemaText(s)
	if err != nil {
		return avroEntry{}, err
	}
	strategy := a.valueStrategy
	if k.key {
		strategy = a.keyStrategy
	}
	subject, err := subjectName(strategy, k.topic, record, k.key)
	if err != nil {
		return avroEntry{}, err
	}
	if a.latest != nil {
		// Latest mode: cache the generated text, resolve the ID per use.
		e = avroEntry{schema: s, text: text, subject: subject}
		a.mu.Lock()
		a.cache.Set(k, e)
		a.mu.Unlock()
		return a.resolveLatest(ctx, k, e)
	}
	ss, err := a.reg.RegisterSchema(ctx, subject, sr.Schema{Schema: text, Type: sr.TypeAvro})
	if err != nil {
		// The registry error text can carry a URL or a schema; report only that
		// the registration failed and for which subject.
		return avroEntry{}, newCoded(CodeRegistryUnavailable,
			"failed to register the Avro schema for subject "+subject,
			"Check that the Confluent Schema Registry (--schema-registry.confluent.connection-string) is reachable and accepts the schema; the record is retried.")
	}
	e = avroEntry{id: ss.ID, schema: s}
	a.mu.Lock()
	a.cache.Set(k, e)
	a.mu.Unlock()
	return e, nil
}

// resolveLatest returns e with the ID of the subject's latest schema, after
// checking that schema equals the generated one. A latest schema that differs
// fails the record (debezium.latest_schema_mismatch); an unreachable registry
// is the transient debezium.registry_unavailable.
func (a *avroSerializer) resolveLatest(ctx context.Context, k avroCacheKey, e avroEntry) (avroEntry, error) {
	ss, err := a.latest.LatestSchema(ctx, e.subject, a.latestTTL)
	if err != nil {
		return avroEntry{}, newCoded(CodeRegistryUnavailable,
			"failed to look up the latest Avro schema of subject "+e.subject,
			"Check that the Confluent Schema Registry is reachable and that the subject exists; the record is retried.")
	}
	if !e.checked || ss.ID != e.checkedID {
		if !sameAvroSchema(ss.Schema.Schema, e.text) {
			// guard: latest_schema_matches tests=TestAvroUseLatest
			// Invariant 6: never write data under an ID whose schema is not the
			// one the data was encoded for.
			return avroEntry{}, newCoded(CodeLatestSchemaMismatch,
				"the latest registered schema of subject "+e.subject+" is not the schema Debezium would register for this record",
				"Register the schema the source now produces under the subject, or set schema.use.latest to false so the processor registers it.")
		}
		e.checked, e.checkedID = true, ss.ID
		a.mu.Lock()
		a.cache.Set(k, e)
		a.mu.Unlock()
	}
	e.id = ss.ID
	return e, nil
}

// sameAvroSchema reports whether two Avro schema texts are the same schema:
// equal as JSON values (object key order and whitespace do not matter, array
// order does, which is where union order lives).
func sameAvroSchema(a, b string) bool {
	var av, bv any
	if json.Unmarshal([]byte(a), &av) != nil || json.Unmarshal([]byte(b), &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func (pc *planCtx) avroKey(keySchema *schema, key map[string]any) (*string, error) {
	cfg := pc.cfg
	e, err := cfg.avro.entry(pc.ctx, avroCacheKey{topic: pc.topic, descriptor: pc.descText, compat: cfg.Compat, key: true}, keySchema)
	if err != nil {
		return nil, err
	}
	return avroWire(e, key)
}

// avroGeneric serializes a value against a schema that does not come from a
// per-table descriptor (a logical message's), keyed by topic and compat.
func (pc *planCtx) avroGeneric(s *schema, values map[string]any) (*string, error) {
	cfg := pc.cfg
	e, err := cfg.avro.entry(pc.ctx, avroCacheKey{topic: pc.topic, descriptor: "generic:" + s.Name, compat: cfg.Compat}, s)
	if err != nil {
		return nil, err
	}
	return avroWire(e, values)
}

func (pc *planCtx) avroValue(d *descriptor, before, after any, src, tx map[string]any, op string, now time.Time) (*string, error) {
	cfg := pc.cfg
	env := envelopeSchema(d.Value, cfg.Compat)
	e, err := cfg.avro.entry(pc.ctx, avroCacheKey{topic: pc.topic, descriptor: pc.descText, compat: cfg.Compat}, env)
	if err != nil {
		return nil, err
	}
	var txv any
	if tx != nil {
		txv = tx
	}
	return avroWire(e, map[string]any{
		"before":      before,
		"after":       after,
		"source":      src,
		"transaction": txv,
		"op":          op,
		"ts_ms":       now.UnixMilli(),
		"ts_us":       now.UnixMicro(),
		"ts_ns":       now.UnixNano(),
	})
}

// avroWire frames the Avro encoding of v with the Confluent wire format.
func avroWire(e avroEntry, v any) (*string, error) {
	var b bytes.Buffer
	b.WriteByte(0)
	var id [4]byte
	binary.BigEndian.PutUint32(id[:], uint32(e.id)) //nolint:gosec // registry IDs are positive int32
	b.Write(id[:])
	if err := avroValue(&b, e.schema, v); err != nil {
		return nil, err
	}
	return b64(b.String()), nil
}

func avroLong(b *bytes.Buffer, n int64) {
	u := uint64(n<<1) ^ uint64(n>>63) //nolint:gosec // zigzag
	for u >= 0x80 {
		b.WriteByte(byte(u) | 0x80)
		u >>= 7
	}
	b.WriteByte(byte(u))
}

func avroBytes(b *bytes.Buffer, p []byte) {
	avroLong(b, int64(len(p)))
	b.Write(p)
}

// avroValue writes v against the Connect schema s in Avro binary, following
// the union layout avroSchemaWriter declares.
func avroValue(b *bytes.Buffer, s *schema, v any) error {
	if s.Optional {
		nullFirst := !s.hasNonNullDefault()
		if v == nil {
			if nullFirst {
				avroLong(b, 0)
			} else {
				avroLong(b, 1)
			}
			return nil
		}
		if nullFirst {
			avroLong(b, 1)
		} else {
			avroLong(b, 0)
		}
	} else if v == nil {
		return newCoded(CodeRecordSchemaMismatch,
			"required field is null", "The record does not match its descriptor; check the pipeline's processors between the source and this encoder.")
	}
	switch s.Type {
	case typeStruct:
		return avroStruct(b, s, v)
	case typeArray:
		return avroArray(b, s, v)
	case typeInt16, typeInt32, typeInt64:
		return avroInt(b, s, v)
	case typeFloat, typeDouble:
		return avroFloat(b, s, v)
	case typeBoolean, typeString, typeBytes:
		return avroScalar(b, s, v)
	}
	return newCoded(CodeUnsupportedType, fmt.Sprintf("Connect type %q is not supported", s.Type), "")
}

func avroArray(b *bytes.Buffer, s *schema, v any) error {
	arr, ok := v.([]any)
	if !ok {
		return newCoded(CodeRecordSchemaMismatch, "array field is not a list", "")
	}
	if len(arr) > 0 {
		avroLong(b, int64(len(arr)))
		for _, e := range arr {
			if err := avroValue(b, s.Items, e); err != nil {
				return err
			}
		}
	}
	avroLong(b, 0)
	return nil
}

func avroInt(b *bytes.Buffer, s *schema, v any) error {
	n, err := asInt64(v)
	if err != nil {
		return err
	}
	switch s.Type {
	case typeInt16:
		if n < math.MinInt16 || n > math.MaxInt16 {
			return newCoded(CodeValueOutOfRange, "int16 value out of range", "")
		}
	case typeInt32:
		if n < math.MinInt32 || n > math.MaxInt32 {
			return newCoded(CodeValueOutOfRange, "int32 value out of range", "")
		}
	}
	avroLong(b, n)
	return nil
}

func avroFloat(b *bytes.Buffer, s *schema, v any) error {
	bits := 64
	if s.Type == typeFloat {
		bits = 32
	}
	f, err := asFloat(v, bits)
	if err != nil {
		return newCoded(CodeRecordSchemaMismatch, err.Error(), "")
	}
	if bits == 32 {
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], math.Float32bits(float32(f)))
		b.Write(buf[:])
		return nil
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], math.Float64bits(f))
	b.Write(buf[:])
	return nil
}

func avroScalar(b *bytes.Buffer, s *schema, v any) error {
	switch s.Type {
	case typeBoolean:
		bl, ok := v.(bool)
		if !ok {
			return newCoded(CodeRecordSchemaMismatch, "boolean field is not a bool", "")
		}
		if bl {
			b.WriteByte(1)
		} else {
			b.WriteByte(0)
		}
	case typeString:
		str, ok := v.(string)
		if !ok {
			return newCoded(CodeRecordSchemaMismatch, "string field is not a string", "")
		}
		avroBytes(b, []byte(str))
	default: // bytes
		if s.Name == nameDecimal {
			return avroDecimal(b, v, s)
		}
		bs, ok := v.([]byte)
		if !ok {
			return newCoded(CodeRecordSchemaMismatch, "bytes field is not bytes", "")
		}
		avroBytes(b, bs)
	}
	return nil
}

func avroDecimal(b *bytes.Buffer, v any, s *schema) error {
	if raw, ok := v.(decimalBytes); ok {
		avroBytes(b, raw)
		return nil
	}
	str, ok := asDecimalString(v)
	if !ok {
		return newCoded(CodeRecordSchemaMismatch, "decimal field is not a string", "")
	}
	scale, err := strconv.Atoi(s.param("scale"))
	if err != nil || scale < 0 {
		return newCoded(CodeRecordSchemaMismatch, "decimal schema has no scale parameter", "")
	}
	n, err := decimalUnscaled(str, scale)
	if err != nil {
		return newCoded(CodeValueOutOfRange, err.Error(), "")
	}
	avroBytes(b, javaBigIntBytes(n))
	return nil
}

func avroStruct(b *bytes.Buffer, s *schema, v any) error {
	if s.Name == nameVariableScaleDecimal {
		str, ok := asDecimalString(v)
		if !ok {
			return newCoded(CodeRecordSchemaMismatch, "variable-scale decimal field is not a string", "")
		}
		scale, unscaled, err := variableScaleDecimal(str)
		if err != nil {
			return newCoded(CodeValueOutOfRange, err.Error(), "")
		}
		avroLong(b, int64(scale))
		avroBytes(b, javaBigIntBytes(unscaled))
		return nil
	}
	m, err := asMap(v)
	if err != nil {
		return newCoded(CodeRecordSchemaMismatch, "struct field is not an object: "+err.Error(), "")
	}
	for _, f := range s.Fields {
		fv := m[f.Name]
		if fv == nil && f.Schema.hasNonNullDefault() {
			// The AvroConverter reads the field with Struct.get, which returns the
			// schema default for a null (see writeStructValue).
			def, err := avroDefaultValue(f.Schema)
			if err != nil {
				return err
			}
			fv = def
		}
		if err := avroValue(b, f.Schema, fv); err != nil {
			return err
		}
	}
	return nil
}

// decimalBytes is the unscaled big-endian value of a Decimal, already in the
// form Avro writes it, for a default that the descriptor carries as base64.
type decimalBytes []byte

// avroDefaultValue returns the typed value of a field's schema default, the
// value the converter writes for a null. Only the default types the captures
// pin are supported; anything else fails the record instead of guessing.
func avroDefaultValue(s *schema) (any, error) {
	raw := bytes.TrimSpace(s.Default)
	unsupported := func() (any, error) {
		return nil, avroUnsupported("a null replaced by a default of type " + s.Type)
	}
	switch {
	case s.Name == nameDecimal:
		var str string
		if len(raw) > 0 && raw[0] == '"' {
			if err := json.Unmarshal(raw, &str); err != nil {
				return unsupported()
			}
			bs, err := base64.StdEncoding.DecodeString(str)
			if err != nil {
				return unsupported()
			}
			return decimalBytes(bs), nil
		}
		return string(raw), nil // a numeric literal at the column scale
	case s.Type == typeString:
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return unsupported()
		}
		return str, nil
	case s.Type == typeInt16 || s.Type == typeInt32 || s.Type == typeInt64:
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return unsupported()
		}
		return n, nil
	case s.Type == typeBoolean:
		switch string(raw) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
	}
	return unsupported()
}

// asInt64 accepts the integer shapes record data uses, like writeInt.
func asInt64(v any) (int64, error) {
	switch n := v.(type) {
	case int:
		return int64(n), nil
	case int8:
		return int64(n), nil
	case int16:
		return int64(n), nil
	case int32:
		return int64(n), nil
	case int64:
		return n, nil
	case uint64:
		if n > math.MaxInt64 {
			return 0, newCoded(CodeValueOutOfRange, "integer does not fit int64", "")
		}
		return int64(n), nil
	case json.Number:
		x, err := n.Int64()
		if err != nil {
			return 0, newCoded(CodeValueOutOfRange, "integer field is not an integer the type holds", "")
		}
		return x, nil
	case float64:
		if n != math.Trunc(n) || n < -(1<<53) || n > 1<<53 {
			return 0, newCoded(CodeValueOutOfRange, "integer field is a float64 that is not exactly an integer", "")
		}
		return int64(n), nil
	}
	return 0, newCoded(CodeRecordSchemaMismatch, fmt.Sprintf("integer field is a %T", v), "")
}
