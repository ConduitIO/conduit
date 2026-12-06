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
	"bufio"
	"bytes"
	"encoding/base64"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

// This file is the unit-level golden gate for the encoder: every message real
// Debezium produced for the committed workload (tests/debezium/testdata/golden,
// captured by tests/debezium/capture.sh) is turned back into the typed record
// the Postgres source's Debezium mode emits, run through the debezium.encode
// processor, and the messages that come out must equal the captured ones byte
// for byte (topic, key, value, headers).
//
// The only captured messages that are not compared are listed by reason and
// counted, and the test fails when a count changes, so an exclusion cannot
// grow silently:
//
//   - the <prefix>.transaction topic: not produced in v0.21 (design decision 3).
//
// Logical decoding messages (op m, issue #3384 item 1) are rebuilt as the
// records the source emits (message.go) and compared like any other message.
// With the 3.7.0 captures the processor runs with
// debezium.extended.headers.enabled (issue #3384 item 2) and every header,
// the four __debezium.context.* ones included, is compared; the run id is the
// capture's.

// goldenRoot is the committed capture directory, relative to this package.
var goldenRoot = filepath.Join("..", "..", "..", "..", "..", "..", "tests", "debezium", "testdata", "golden")

// goldenVariants are the captures the encoder reproduces, one per converter
// setting of tests/debezium/README.md (the Avro capture needs the Avro
// converter, which this revision refuses).
var goldenVariants = []struct {
	dir     string
	schemas bool
	decimal string
}{
	{"json", true, decimalBase64},
	{"json-numeric", true, decimalNumeric},
	{"json-txmeta", true, decimalBase64},
	{"json-noschema", false, decimalBase64},
}

// goldenVersions maps a captured Debezium version to its compat level and
// whether that version writes the __debezium.context.* headers by default.
var goldenVersions = []struct {
	version        string
	compat         string
	contextHeaders bool
}{
	{"2.7.4", Compat26, false},
	{"3.7.0", Compat35, true},
}

// Counts of captured messages that are deliberately not compared, per
// version and variant (the workload is the same for every version).
const (
	goldenMessageEvents = 2 // dbz.message, op m
	goldenTxTopicPrefix = "dbz.transaction"
	goldenMessageTopic  = "dbz.message"
)

type goldenBytes struct {
	Text   *string `json:"text"`
	Base64 *string `json:"base64"`
}

func (g *goldenBytes) bytes(t *testing.T) []byte {
	t.Helper()
	switch {
	case g == nil:
		return nil
	case g.Text != nil:
		return []byte(*g.Text)
	case g.Base64 != nil:
		b, err := base64.StdEncoding.DecodeString(*g.Base64)
		if err != nil {
			t.Fatalf("golden base64: %v", err)
		}
		return b
	}
	t.Fatal("golden bytes with neither text nor base64")
	return nil
}

type goldenHeader struct {
	Key   string       `json:"key"`
	Value *goldenBytes `json:"value"`
}

type goldenEvent struct {
	Topic     string         `json:"topic"`
	Partition int            `json:"partition"`
	Offset    int            `json:"offset"`
	Key       *goldenBytes   `json:"key"`
	Value     *goldenBytes   `json:"value"`
	Headers   []goldenHeader `json:"headers"`

	used bool
	// orig is the captured message a converted event came from (the Avro
	// test decodes Avro into json-shaped events and compares against orig).
	orig *goldenEvent
}

func (e *goldenEvent) header(name string) (string, bool) {
	for _, h := range e.Headers {
		if h.Key == name {
			if h.Value == nil || h.Value.Text == nil {
				return "", true
			}
			return *h.Value.Text, true
		}
	}
	return "", false
}

func loadGolden(t *testing.T, version, variant string) []*goldenEvent {
	t.Helper()
	f, err := os.Open(filepath.Join(goldenRoot, version, variant, "events.jsonl"))
	if err != nil {
		t.Fatalf("open golden: %v", err)
	}
	defer f.Close()
	var out []*goldenEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var e goldenEvent
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("parse golden line: %v", err)
		}
		out = append(out, &e)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan golden: %v", err)
	}
	return out
}

// envelope is a captured message with the schema/payload wrapper removed.
type goldenEnvelope struct {
	schema  json.RawMessage // nil when schemas.enable=false
	payload json.RawMessage
}

func unwrapGolden(t *testing.T, b []byte, schemas bool) goldenEnvelope {
	t.Helper()
	if !schemas {
		return goldenEnvelope{payload: b}
	}
	var w struct {
		Schema  json.RawMessage `json:"schema"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		t.Fatalf("unwrap golden: %v", err)
	}
	return goldenEnvelope{schema: w.Schema, payload: w.Payload}
}

func compactJSON(t *testing.T, b []byte) string {
	t.Helper()
	var out bytes.Buffer
	if err := json.Compact(&out, b); err != nil {
		t.Fatalf("compact: %v", err)
	}
	return out.String()
}

// goldenDescriptors reads every table's key and value schema from the
// schema-carrying "json-numeric" capture of a version and uses them for every
// variant. That capture is the descriptor's documented form: a Decimal schema
// default is the numeric literal (schema.go), and the encoder must render it
// as the converter's decimal.format asks (base64 in the default mode), so the
// BASE64 captures exercise that conversion.
func goldenDescriptors(t *testing.T, version string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, e := range loadGolden(t, version, "json-numeric") {
		if e.Value == nil || strings.HasPrefix(e.Topic, goldenTxTopicPrefix) || e.Topic == goldenMessageTopic {
			continue // tombstone, transaction topic, logical messages: no table schema
		}
		if _, ok := out[e.Topic]; ok {
			continue
		}
		val := unwrapGolden(t, e.Value.bytes(t), true)
		env, err := parseSchema(val.schema)
		if err != nil {
			t.Fatalf("envelope schema of %s: %v", e.Topic, err)
		}
		if len(env.Fields) == 0 || env.Fields[0].Name != "before" {
			t.Fatalf("envelope schema of %s has no before field first", e.Topic)
		}
		var b bytes.Buffer
		b.WriteString(`{"version":1,"key":`)
		if e.Key == nil {
			b.WriteString("null")
		} else {
			key := unwrapGolden(t, e.Key.bytes(t), true)
			ks, err := parseSchema(key.schema)
			if err != nil {
				t.Fatalf("key schema of %s: %v", e.Topic, err)
			}
			ks.write(&b, "")
		}
		b.WriteString(`,"value":`)
		env.Fields[0].Schema.write(&b, "")
		b.WriteByte('}')
		out[e.Topic] = b.String()
	}
	return out
}

// typedFromJSON turns a captured JSON payload value back into the typed value
// the source emits for the schema: decimals as literals at the column scale,
// bytes as []byte, numbers as json.Number.
func typedFromJSON(t *testing.T, s *schema, raw any, decimal string) any {
	t.Helper()
	if raw == nil {
		return nil
	}
	switch s.Type {
	case typeStruct:
		m := raw.(map[string]any)
		if s.Name == nameVariableScaleDecimal {
			scale, err := strconv.Atoi(string(m["scale"].(json.Number)))
			if err != nil {
				t.Fatalf("variable scale: %v", err)
			}
			return unscaledLiteral(t, m["value"].(string), scale)
		}
		out := map[string]any{}
		for _, f := range s.Fields {
			out[f.Name] = typedFromJSON(t, f.Schema, m[f.Name], decimal)
		}
		return out
	case typeArray:
		in := raw.([]any)
		out := make([]any, len(in))
		for i, e := range in {
			out[i] = typedFromJSON(t, s.Items, e, decimal)
		}
		return out
	case typeMap:
		return raw
	case typeBytes:
		if s.Name == nameDecimal {
			if decimal == decimalNumeric {
				return string(raw.(json.Number))
			}
			scale, err := strconv.Atoi(s.param("scale"))
			if err != nil {
				t.Fatalf("decimal scale: %v", err)
			}
			return unscaledLiteral(t, raw.(string), scale)
		}
		b, err := base64.StdEncoding.DecodeString(raw.(string))
		if err != nil {
			t.Fatalf("bytes: %v", err)
		}
		return b
	case typeFloat, typeDouble:
		// Jackson writes NaN and the infinities as quoted strings.
		if str, ok := raw.(string); ok {
			switch str {
			case "NaN":
				return math.NaN()
			case "Infinity":
				return math.Inf(1)
			case "-Infinity":
				return math.Inf(-1)
			}
		}
		return raw
	default:
		return raw // json.Number, string, bool
	}
}

// unscaledLiteral decodes Java BigInteger bytes (base64) into a decimal
// literal with scale fractional digits.
func unscaledLiteral(t *testing.T, b64 string, scale int) string {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decimal bytes: %v", err)
	}
	n := new(big.Int).SetBytes(b)
	if len(b) > 0 && b[0]&0x80 != 0 {
		n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(8*len(b))))
	}
	neg := n.Sign() < 0
	digits := new(big.Int).Abs(n).String()
	if scale > 0 {
		for len(digits) <= scale {
			digits = "0" + digits
		}
		digits = digits[:len(digits)-scale] + "." + digits[len(digits)-scale:]
	}
	if neg {
		digits = "-" + digits
	}
	return digits
}

func decodeUseNumber(t *testing.T, raw []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return v
}

// goldenGroup is the captured messages Debezium wrote for one WAL change and
// the record the source would have emitted for it.
type goldenGroup struct {
	events []*goldenEvent
	rec    opencdc.Record
	// nows are the capture instants of the group's value messages, in order:
	// Debezium stamps every message with its own clock read, and the encoder
	// reads its clock once per value message.
	nows []time.Time
}

type goldenBuilder struct {
	t       *testing.T
	descs   map[string]string
	schemas bool
	decimal string
}

// record builds the source-mode record for one captured create/read/update/
// delete message. before and after come from the given messages (a
// primary-key change takes before from the delete and after from the create).
func (b *goldenBuilder) record(topic, op string, keyEv, beforeEv, afterEv, srcEv *goldenEvent, oldKey string) (opencdc.Record, time.Time) {
	t := b.t
	t.Helper()
	descText := b.descs[topic]
	d, err := parseDescriptor(descText)
	if err != nil {
		t.Fatalf("descriptor of %s: %v", topic, err)
	}

	payloadOf := func(ev *goldenEvent) map[string]any {
		env := unwrapGolden(t, ev.Value.bytes(t), b.schemas)
		return decodeUseNumber(t, env.payload).(map[string]any)
	}
	srcPayload := payloadOf(srcEv)

	md := opencdc.Metadata{
		metaTopic:      topic,
		metaOp:         op,
		metaDescriptor: descText,
	}
	if oldKey != "" {
		md[metaOldKey] = oldKey
	}
	fillSourceMetadata(md, srcPayload)

	rec := opencdc.Record{Metadata: md}
	if keyEv.Key != nil {
		kenv := unwrapGolden(t, keyEv.Key.bytes(t), b.schemas)
		k := typedFromJSON(t, d.Key, decodeUseNumber(t, kenv.payload), b.decimal)
		rec.Key = opencdc.StructuredData(k.(map[string]any))
	}
	if beforeEv != nil {
		if v := payloadOf(beforeEv)["before"]; v != nil {
			rec.Payload.Before = opencdc.StructuredData(typedFromJSON(t, d.Value, v, b.decimal).(map[string]any))
		}
	}
	if afterEv != nil {
		if v := payloadOf(afterEv)["after"]; v != nil {
			rec.Payload.After = opencdc.StructuredData(typedFromJSON(t, d.Value, v, b.decimal).(map[string]any))
		}
	}
	// The envelope timestamps are the encode wall clock (D1); replay the
	// captured instant so the bytes can be compared.
	ns, err := srcPayload["ts_ns"].(json.Number).Int64()
	if err != nil {
		t.Fatalf("ts_ns: %v", err)
	}
	return rec, time.Unix(0, ns)
}

func jsonText(v any) string {
	switch x := v.(type) {
	case json.Number:
		return x.String()
	case string:
		return x
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// opOf returns the Debezium op of a captured message, "" for a tombstone.
func (b *goldenBuilder) opOf(ev *goldenEvent) string {
	if ev.Value == nil {
		return ""
	}
	env := unwrapGolden(b.t, ev.Value.bytes(b.t), b.schemas)
	p := decodeUseNumber(b.t, env.payload).(map[string]any)
	op, _ := p["op"].(string)
	return op
}

// keyText returns the compact JSON of a captured message's key.
func (b *goldenBuilder) keyText(ev *goldenEvent) string {
	if ev.Key == nil {
		return ""
	}
	return compactJSON(b.t, unwrapGolden(b.t, ev.Key.bytes(b.t), b.schemas).payload)
}

// nextTombstone finds the tombstone that follows a delete: same topic,
// partition and key, the first one not yet used.
func (b *goldenBuilder) nextTombstone(events []*goldenEvent, del *goldenEvent) *goldenEvent {
	for _, e := range events {
		if !e.used && e.Value == nil && e.Topic == del.Topic && e.Partition == del.Partition &&
			e.Offset > del.Offset && b.keyText(e) == b.keyText(del) {
			return e
		}
	}
	return nil
}

// group collects the captured messages into WAL-change groups. It returns the
// groups and the messages it deliberately did not group, by reason.
func (b *goldenBuilder) group(events []*goldenEvent) (groups []goldenGroup, txTopic, logical []*goldenEvent) {
	t := b.t
	t.Helper()
	opOf := b.opOf
	nextTombstone := func(del *goldenEvent) *goldenEvent { return b.nextTombstone(events, del) }

	for _, ev := range events {
		if ev.used {
			continue
		}
		switch {
		case strings.HasPrefix(ev.Topic, goldenTxTopicPrefix):
			ev.used = true
			txTopic = append(txTopic, ev)
			continue
		case ev.Value == nil:
			continue // a tombstone: consumed with its delete below
		}
		op := opOf(ev)
		if op == "" {
			t.Fatalf("captured message at %s/%d/%d has no op", ev.Topic, ev.Partition, ev.Offset)
		}
		if op == "m" {
			ev.used = true
			logical = append(logical, ev)
			groups = append(groups, b.messageGroup(ev))
			continue
		}

		if _, ok := ev.header(headerNewKey); ok && op == "d" {
			groups = append(groups, b.pkChangeGroup(events, ev, opOf, nextTombstone))
			continue
		}
		if _, ok := ev.header(headerOldKey); ok && op == "c" {
			continue // the create of a primary-key change, consumed with its delete
		}

		g := b.simpleGroup(ev, op, nextTombstone)
		groups = append(groups, g)
	}
	requireAllUsed(t, events)
	return groups, txTopic, logical
}

// requireAllUsed fails when a captured message was grouped into no WAL change.
func requireAllUsed(t *testing.T, events []*goldenEvent) {
	t.Helper()
	for _, ev := range events {
		if !ev.used {
			t.Fatalf("captured message at %s/%d/%d was grouped into no WAL change", ev.Topic, ev.Partition, ev.Offset)
		}
	}
}

// messageGroup builds the group of a logical decoding message: the record in
// the shape message.go documents, from the captured message.
func (b *goldenBuilder) messageGroup(ev *goldenEvent) goldenGroup {
	t := b.t
	t.Helper()
	payload := decodeUseNumber(t, unwrapGolden(t, ev.Value.bytes(t), b.schemas).payload).(map[string]any)
	md := opencdc.Metadata{metaTopic: ev.Topic, metaOp: "m"}
	fillSourceMetadata(md, payload)

	keyPayload := decodeUseNumber(t, unwrapGolden(t, ev.Key.bytes(t), b.schemas).payload).(map[string]any)
	msg := payload["message"].(map[string]any)
	content := map[string]any{"prefix": nil, "content": nil}
	if p, ok := msg["prefix"].(string); ok {
		content["prefix"] = p
	}
	if c, ok := msg["content"].(string); ok {
		raw, err := base64.StdEncoding.DecodeString(c)
		if err != nil {
			t.Fatalf("message content: %v", err)
		}
		content["content"] = raw
	}
	key := opencdc.StructuredData{"prefix": nil}
	if p, ok := keyPayload["prefix"].(string); ok {
		key["prefix"] = p
	}
	ms, err := payload["ts_ms"].(json.Number).Int64()
	if err != nil {
		t.Fatalf("message ts_ms: %v", err)
	}
	return goldenGroup{
		events: []*goldenEvent{ev},
		rec:    opencdc.Record{Operation: opencdc.OperationCreate, Key: key, Payload: opencdc.Change{After: opencdc.StructuredData(content)}, Metadata: md},
		nows:   []time.Time{time.UnixMilli(ms)},
	}
}

// fillSourceMetadata copies the source block and transaction block of a
// captured envelope into the debezium.source.* and debezium.tx.* metadata.
func fillSourceMetadata(md opencdc.Metadata, payload map[string]any) {
	srcMap := payload["source"].(map[string]any)
	for _, f := range []string{
		srcVersion, srcConnector, srcName, srcTSMs, srcSnapshot, srcDB, srcSequence,
		srcTSUs, srcTSNs, srcSchema, srcTable, srcTxID, srcLSN, srcOrigin, srcOriginLSN,
	} {
		if v, ok := srcMap[f]; ok && v != nil {
			md[metaSourcePfx+f] = jsonText(v)
		}
	}
	if tx, ok := payload["transaction"].(map[string]any); ok {
		md[metaTxID] = tx["id"].(string)
		md[metaTxTotal] = jsonText(tx["total_order"])
		md[metaTxCollOrder] = jsonText(tx["data_collection_order"])
	}
}

// goldenRunID returns the run id the capture's context headers carry.
func goldenRunID(events []*goldenEvent) string {
	for _, e := range events {
		for _, h := range e.Headers {
			if h.Key == headerContextRunID && h.Value != nil && h.Value.Text != nil {
				return *h.Value.Text
			}
		}
	}
	return ""
}

// simpleGroup builds the group of a create, read, update or delete (a delete
// takes its tombstone with it).
func (b *goldenBuilder) simpleGroup(ev *goldenEvent, op string, nextTombstone func(*goldenEvent) *goldenEvent) goldenGroup {
	t := b.t
	t.Helper()
	rec, now := b.record(ev.Topic, op, ev, ev, ev, ev, "")
	g := goldenGroup{events: []*goldenEvent{ev}, rec: rec, nows: []time.Time{now}}
	ev.used = true
	if op == "d" {
		tomb := nextTombstone(ev)
		if tomb == nil {
			t.Fatalf("delete at %s/%d/%d has no tombstone", ev.Topic, ev.Partition, ev.Offset)
		}
		tomb.used = true
		g.events = append(g.events, tomb)
	}
	return g
}

// pkChangeGroup builds the group of a primary-key change starting at its
// delete: delete (+ newkey header), tombstone, create (+ oldkey header). All
// three come from one WAL change, so they share the source position; the
// create can be on another partition.
func (b *goldenBuilder) pkChangeGroup(events []*goldenEvent, ev *goldenEvent, opOf func(*goldenEvent) string, nextTombstone func(*goldenEvent) *goldenEvent) goldenGroup {
	t := b.t
	t.Helper()
	tomb := nextTombstone(ev)
	if tomb == nil {
		t.Fatalf("primary-key change delete at %s/%d/%d has no tombstone", ev.Topic, ev.Partition, ev.Offset)
	}
	seq := sourceSequence(t, ev, b.schemas)
	var create *goldenEvent
	for _, c := range events {
		if c.used || c == ev || c.Topic != ev.Topic || c.Value == nil || opOf(c) != "c" {
			continue
		}
		if _, ok := c.header(headerOldKey); ok && sourceSequence(t, c, b.schemas) == seq {
			if create != nil {
				t.Fatalf("primary-key change delete at %s/%d/%d matches two creates", ev.Topic, ev.Partition, ev.Offset)
			}
			create = c
		}
	}
	if create == nil {
		t.Fatalf("primary-key change delete at %s/%d/%d has no matching create", ev.Topic, ev.Partition, ev.Offset)
	}
	oldHdr, _ := create.header(headerOldKey)
	rec, delNow := b.record(ev.Topic, "u", create, ev, create, ev, oldHdr)
	_, createNow := b.record(ev.Topic, "c", create, nil, create, create, "")
	ev.used, tomb.used, create.used = true, true, true
	return goldenGroup{events: []*goldenEvent{ev, tomb, create}, rec: rec, nows: []time.Time{delNow, createNow}}
}

// sourceSequence returns the source.sequence of a captured message, which
// identifies the WAL change it came from.
func sourceSequence(t *testing.T, ev *goldenEvent, schemas bool) string {
	t.Helper()
	p := decodeUseNumber(t, unwrapGolden(t, ev.Value.bytes(t), schemas).payload).(map[string]any)
	return p["source"].(map[string]any)["sequence"].(string)
}

func TestGoldenEncodeMatchesRealDebezium(t *testing.T) {
	t.Parallel()
	for _, ver := range goldenVersions {
		descs := goldenDescriptors(t, ver.version)
		for _, v := range goldenVariants {
			t.Run(ver.version+"/"+v.dir, func(t *testing.T) {
				t.Parallel()
				is := is.New(t)

				events := loadGolden(t, ver.version, v.dir)
				is.True(len(events) > 0)

				b := &goldenBuilder{t: t, descs: descs, schemas: v.schemas, decimal: v.decimal}
				groups, txTopic, logical := b.group(events)
				is.Equal(len(logical), goldenMessageEvents)
				if v.dir == "json-txmeta" {
					is.True(len(txTopic) > 0)
				} else {
					is.Equal(len(txTopic), 0)
				}

				cfg := map[string]string{
					"key.converter":             converterJSON,
					"value.converter":           converterJSON,
					"debezium.compat":           ver.compat,
					"key.json.schemas.enable":   strconv.FormatBool(v.schemas),
					"value.json.schemas.enable": strconv.FormatBool(v.schemas),
					"json.decimal.format":       v.decimal,
					// Debezium 3.3 and later write the context headers by default.
					"debezium.extended.headers.enabled": strconv.FormatBool(ver.contextHeaders),
				}
				runID := goldenRunID(events)
				is.Equal(runID != "", ver.contextHeaders)
				compared := 0
				for _, g := range groups {
					p := NewProcessor(log.Nop())
					is.NoErr(p.Configure(t.Context(), cfg))
					p.cfg.runID = runID
					next := 0
					p.now = func() time.Time {
						n := g.nows[next]
						next++
						return n
					}
					out := p.Process(t.Context(), []opencdc.Record{g.rec})
					is.Equal(len(out), 1)
					got := frameOf(t, out[0])

					is.Equal(len(got.Messages), len(g.events))
					for i, ev := range g.events {
						where := ev.Topic + "/" + strconv.Itoa(ev.Partition) + "/" + strconv.Itoa(ev.Offset)
						m := got.Messages[i]
						is.Equal(m.Topic, ev.Topic)
						compareBytes(t, where+" key", ev.Key, m.Key)
						compareBytes(t, where+" value", ev.Value, m.Value)
						wantHdrs := ev.Headers
						is.Equal(len(m.Headers), len(wantHdrs))
						for j, h := range wantHdrs {
							is.Equal(m.Headers[j].Key, h.Key)
							compareBytes(t, where+" header "+h.Key, h.Value, m.Headers[j].Value)
						}
						compared++
					}
				}

				// Every captured message is accounted for: compared, or one of
				// the excluded kinds above (messages are compared).
				is.Equal(compared+len(txTopic), len(events))
			})
		}
	}
}

func compareBytes(t *testing.T, where string, want *goldenBytes, got *string) {
	t.Helper()
	wantB := want.bytes(t)
	if want == nil || (want.Text == nil && want.Base64 == nil) {
		if got != nil {
			t.Errorf("%s: want null, got %q", where, decodeStr(t, got))
		}
		return
	}
	if got == nil {
		t.Errorf("%s: want %q, got null", where, wantB)
		return
	}
	gotB, err := base64.StdEncoding.DecodeString(*got)
	if err != nil {
		t.Fatalf("%s: base64: %v", where, err)
	}
	if !bytes.Equal(wantB, gotB) {
		i := 0
		for i < len(wantB) && i < len(gotB) && wantB[i] == gotB[i] {
			i++
		}
		lo := max(i-60, 0)
		t.Errorf("%s differs from real Debezium at byte %d (want %d bytes, got %d)\n want: ...%s\n  got: ...%s",
			where, i, len(wantB), len(gotB), clip(wantB, lo, i+80), clip(gotB, lo, i+80))
	}
}

// frameOf decodes the message plan a processed record carries, and checks the
// record is marked as a plan.
func frameOf(t *testing.T, r sdk.ProcessedRecord) frame {
	t.Helper()
	single, ok := r.(sdk.SingleRecord)
	if !ok {
		t.Fatalf("processed record is a %T, want a single record (error: %v)", r, r)
	}
	rec := opencdc.Record(single)
	if rec.Metadata[metaPlanVersion] != planVersion {
		t.Fatalf("record is not marked as a plan: %v", rec.Metadata)
	}
	var f frame
	if err := json.Unmarshal(rec.Payload.After.Bytes(), &f); err != nil {
		t.Fatalf("decode plan frame: %v", err)
	}
	if f.Version != 1 {
		t.Fatalf("plan frame version %d", f.Version)
	}
	return f
}

func clip(b []byte, lo, hi int) []byte {
	hi = min(hi, len(b))
	if lo > hi {
		lo = hi
	}
	return b[lo:hi]
}
