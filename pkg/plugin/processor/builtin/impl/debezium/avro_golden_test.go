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
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/goccy/go-json"
	"github.com/matryer/is"
	"github.com/twmb/franz-go/pkg/sr"
)

// This file is the Avro half of the golden gate. Two checks against the
// committed Confluent AvroConverter captures
// (tests/debezium/testdata/golden/<version>/avro):
//
//  1. Schema text: for every captured table topic, the Avro schema generated
//     from the descriptor equals, byte for byte, the schema Debezium registered
//     under <topic>-key and <topic>-value.
//  2. Message bytes: every captured Avro message is decoded into the typed
//     record the Postgres source would emit, run through the processor with the
//     registry answering from the capture, and the key and value bytes (wire
//     format and schema ID included) must equal the captured ones.
//
// The descriptors come from the json-numeric capture of the same version,
// whose schemas carry the same Connect structure. The two logical decoding
// message subjects (dbz.message-*) have fixed schemas (message.go), checked the
// same way.

// fakeRegistry is a schema registry for tests. In golden mode (known set) it
// answers only schemas the capture registered, naming the first differing byte
// of an unknown one; otherwise it assigns IDs in registration order.
type fakeRegistry struct {
	mu         sync.Mutex
	known      map[string]map[string]int // subject -> schema text -> id
	registered map[string]string
	ids        map[string]int // subject+schema -> id, so registering twice returns the same ID
	calls      int            // RegisterSchema calls
	next       int
	err        error

	// latest answers LatestSchema; in golden mode (known set) a subject
	// without an entry answers with its captured schema.
	latest      map[string]sr.SubjectSchema
	latestCalls int
	latestErr   error
}

// LatestSchema serves schema.use.latest.
func (r *fakeRegistry) LatestSchema(_ context.Context, subject string, _ time.Duration) (sr.SubjectSchema, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.latestCalls++
	if r.latestErr != nil {
		return sr.SubjectSchema{}, r.latestErr
	}
	if ss, ok := r.latest[subject]; ok {
		return ss, nil
	}
	for text, id := range r.known[subject] {
		return sr.SubjectSchema{Subject: subject, ID: id, Version: 1, Schema: sr.Schema{Schema: text, Type: sr.TypeAvro}}, nil
	}
	return sr.SubjectSchema{}, fmt.Errorf("subject %s not found", subject)
}

func (r *fakeRegistry) RegisterSchema(_ context.Context, subject string, s sr.Schema) (sr.SubjectSchema, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.err != nil {
		return sr.SubjectSchema{}, r.err
	}
	if r.registered == nil {
		r.registered = map[string]string{}
	}
	r.registered[subject] = s.Schema
	if r.known != nil {
		if id, ok := r.known[subject][s.Schema]; ok {
			return sr.SubjectSchema{Subject: subject, ID: id, Version: 1, Schema: s}, nil
		}
		return sr.SubjectSchema{}, fmt.Errorf("subject %s: schema not in the capture", subject)
	}
	if r.ids == nil {
		r.ids = map[string]int{}
	}
	idKey := subject + "\x00" + s.Schema
	id, ok := r.ids[idKey]
	if !ok {
		r.next++
		id = r.next
		r.ids[idKey] = id
	}
	return sr.SubjectSchema{Subject: subject, ID: id, Version: 1, Schema: s}, nil
}

func (r *fakeRegistry) CreateSchema(ctx context.Context, subject string, s sr.Schema) (sr.SubjectSchema, error) {
	return r.RegisterSchema(ctx, subject, s)
}

func (*fakeRegistry) SchemaByID(context.Context, int) (sr.Schema, error) {
	return sr.Schema{}, fmt.Errorf("not implemented")
}

func (*fakeRegistry) SchemaBySubjectVersion(context.Context, string, int) (sr.SubjectSchema, error) {
	return sr.SubjectSchema{}, fmt.Errorf("not implemented")
}

type avroCapture struct {
	Subjects map[string][]struct {
		Version int    `json:"version"`
		ID      int    `json:"id"`
		Schema  string `json:"schema"`
	} `json:"subjects"`
	IDs map[string]string `json:"ids"`
}

func loadAvroCapture(t *testing.T, version string) avroCapture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(goldenRoot, version, "avro", "schemas.json"))
	if err != nil {
		t.Fatalf("read schemas.json: %v", err)
	}
	var c avroCapture
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatalf("parse schemas.json: %v", err)
	}
	return c
}

func (c avroCapture) registry() *fakeRegistry {
	r := &fakeRegistry{known: map[string]map[string]int{}}
	for subject, versions := range c.Subjects {
		r.known[subject] = map[string]int{}
		for _, v := range versions {
			r.known[subject][v.Schema] = v.ID
		}
	}
	return r
}

func TestAvroGoldenSchemaText(t *testing.T) {
	t.Parallel()
	for _, ver := range goldenVersions {
		t.Run(ver.version, func(t *testing.T) {
			t.Parallel()
			is := is.New(t)
			c := loadAvroCapture(t, ver.version)
			checked := 0
			for topic, descText := range goldenDescriptors(t, ver.version) {
				d, err := parseDescriptor(descText)
				is.NoErr(err)
				// the descriptor's Decimal defaults are numeric literals; the
				// Avro path accepts that form directly (and base64).
				if d.Key != nil {
					text, _, err := avroSchemaText(d.Key)
					is.NoErr(err)
					wantKey := c.Subjects[topic+"-key"]
					is.Equal(len(wantKey), 1)
					requireSameText(t, topic+"-key", wantKey[0].Schema, text)
					checked++
				} else {
					is.Equal(len(c.Subjects[topic+"-key"]), 0) // keyless table: no key subject
				}
				text, _, err := avroSchemaText(envelopeSchema(d.Value, ver.compat))
				is.NoErr(err)
				wantVal := c.Subjects[topic+"-value"]
				is.Equal(len(wantVal), 1)
				requireSameText(t, topic+"-value", wantVal[0].Schema, text)
				checked++
			}
			// the logical-message subjects: fixed schemas, not descriptor-derived
			keyText, _, err := avroSchemaText(messageKeySchema())
			is.NoErr(err)
			requireSameText(t, "dbz.message-key", c.Subjects["dbz.message-key"][0].Schema, keyText)
			valText, _, err := avroSchemaText(messageValueSchema(ver.compat))
			is.NoErr(err)
			requireSameText(t, "dbz.message-value", c.Subjects["dbz.message-value"][0].Schema, valText)
			checked += 2
			// every captured subject is accounted for
			is.Equal(checked, len(c.Subjects))
		})
	}
}

func requireSameText(t *testing.T, what, want, got string) {
	t.Helper()
	if want == got {
		return
	}
	i := 0
	for i < len(want) && i < len(got) && want[i] == got[i] {
		i++
	}
	lo := max(i-80, 0)
	t.Errorf("%s: generated schema differs from the captured one at byte %d\n want: ...%s\n  got: ...%s",
		what, i, want[lo:min(i+120, len(want))], got[lo:min(i+120, len(got))])
}

// avroReader decodes Avro binary against a Connect schema, the inverse of
// avroValue, into the typed values the encoder consumes.
type avroReader struct {
	r *bytes.Reader
	t *testing.T
}

func (a *avroReader) long() int64 {
	u, err := binary.ReadUvarint(a.r)
	if err != nil {
		a.t.Fatalf("avro varint: %v", err)
	}
	return int64(u>>1) ^ -int64(u&1)
}

func (a *avroReader) bytes() []byte {
	n := a.long()
	out := make([]byte, n)
	if _, err := a.r.Read(out); err != nil && n > 0 {
		a.t.Fatalf("avro bytes: %v", err)
	}
	return out
}

func (a *avroReader) value(s *schema) any {
	if s.Optional {
		idx := a.long()
		nullIdx := int64(0)
		if s.hasNonNullDefault() {
			nullIdx = 1
		}
		if idx == nullIdx {
			return nil
		}
	}
	switch s.Type {
	case typeStruct:
		if s.Name == nameVariableScaleDecimal {
			scale := int(a.long())
			return unscaledLiteralBytes(a.t, a.bytes(), scale)
		}
		m := map[string]any{}
		for _, f := range s.Fields {
			m[f.Name] = a.value(f.Schema)
		}
		return m
	case typeArray:
		var out []any
		for {
			n := a.long()
			if n == 0 {
				if out == nil {
					out = []any{}
				}
				return out
			}
			for range n {
				out = append(out, a.value(s.Items))
			}
		}
	default:
		return a.scalar(s)
	}
}

func (a *avroReader) scalar(s *schema) any {
	switch s.Type {
	case typeInt16, typeInt32, typeInt64:
		return a.long()
	case typeFloat:
		var buf [4]byte
		if _, err := a.r.Read(buf[:]); err != nil {
			a.t.Fatalf("avro float: %v", err)
		}
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(buf[:])))
	case typeDouble:
		var buf [8]byte
		if _, err := a.r.Read(buf[:]); err != nil {
			a.t.Fatalf("avro double: %v", err)
		}
		return math.Float64frombits(binary.LittleEndian.Uint64(buf[:]))
	case typeBoolean:
		c, err := a.r.ReadByte()
		if err != nil {
			a.t.Fatalf("avro boolean: %v", err)
		}
		return c == 1
	case typeString:
		return string(a.bytes())
	case typeBytes:
		if s.Name == nameDecimal {
			scale, err := strconv.Atoi(s.param("scale"))
			if err != nil {
				a.t.Fatalf("decimal scale: %v", err)
			}
			return unscaledLiteralBytes(a.t, a.bytes(), scale)
		}
		return a.bytes()
	}
	a.t.Fatalf("avro decode: type %s", s.Type)
	return nil
}

// unscaledLiteralBytes renders Java BigInteger bytes as a decimal literal with
// scale fractional digits.
func unscaledLiteralBytes(t *testing.T, b []byte, scale int) string {
	t.Helper()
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

// decodeWire decodes a Confluent-framed Avro message against schema s and
// returns the schema ID and the typed value.
func decodeWire(t *testing.T, wire []byte, s *schema) (int, any) {
	t.Helper()
	if len(wire) < 5 || wire[0] != 0 {
		t.Fatalf("not Confluent wire format")
	}
	id := int(binary.BigEndian.Uint32(wire[1:5]))
	r := &avroReader{r: bytes.NewReader(wire[5:]), t: t}
	v := r.value(s)
	if r.r.Len() != 0 {
		t.Fatalf("%d trailing bytes after the Avro value", r.r.Len())
	}
	return id, v
}

// avroEventsAsJSON turns the captured Avro messages into json-numeric-shaped
// events so the JSON test's grouping and record rebuilding apply unchanged.
// Each converted event keeps the original message in orig for the byte
// comparison.
func avroEventsAsJSON(t *testing.T, version string, descs map[string]string, compat string) []*goldenEvent {
	t.Helper()
	f, err := os.Open(filepath.Join(goldenRoot, version, "avro", "events.jsonl"))
	if err != nil {
		t.Fatalf("open avro golden: %v", err)
	}
	defer f.Close()
	var out []*goldenEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var e goldenEvent
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			t.Fatalf("parse avro golden line: %v", err)
		}
		orig := e
		e.orig = &orig
		if e.Topic == goldenMessageTopic {
			// logical message: fixed key and value schemas
			ks, vs := messageKeySchema(), messageValueSchema(compat)
			_, kv := decodeWire(t, orig.Key.bytes(t), ks)
			_, vv := decodeWire(t, orig.Value.bytes(t), vs)
			var kb, vb bytes.Buffer
			kb.WriteString(`{"payload":`)
			if err := writeValue(&kb, ks, kv, decimalNumeric); err != nil {
				t.Fatalf("render message key: %v", err)
			}
			kb.WriteByte('}')
			vb.WriteString(`{"payload":`)
			if err := writeValue(&vb, vs, vv, decimalNumeric); err != nil {
				t.Fatalf("render message value: %v", err)
			}
			vb.WriteByte('}')
			ktxt, vtxt := kb.String(), vb.String()
			e.Key, e.Value = &goldenBytes{Text: &ktxt}, &goldenBytes{Text: &vtxt}
			out = append(out, &e)
			continue
		}
		d, err := parseDescriptor(descs[e.Topic])
		if err != nil {
			t.Fatalf("descriptor of %s: %v", e.Topic, err)
		}
		if e.Key != nil {
			_, kv := decodeWire(t, orig.Key.bytes(t), d.Key)
			var b bytes.Buffer
			b.WriteString(`{"payload":`)
			if err := writeValue(&b, d.Key, kv, decimalNumeric); err != nil {
				t.Fatalf("render key: %v", err)
			}
			b.WriteByte('}')
			txt := b.String()
			e.Key = &goldenBytes{Text: &txt}
		}
		if e.Value != nil {
			_, vv := decodeWire(t, orig.Value.bytes(t), envelopeSchema(d.Value, compat))
			var b bytes.Buffer
			b.WriteString(`{"payload":`)
			if err := writeValue(&b, envelopeSchema(d.Value, compat), vv, decimalNumeric); err != nil {
				t.Fatalf("render value: %v", err)
			}
			b.WriteByte('}')
			txt := b.String()
			e.Value = &goldenBytes{Text: &txt}
		}
		out = append(out, &e)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan avro golden: %v", err)
	}
	return out
}

func TestAvroGoldenEncodeMatchesRealDebezium(t *testing.T) {
	t.Parallel()
	runAvroGoldenEncode(t, nil)
}

// TestAvroGoldenEncodeUseLatest runs the same byte comparison with
// schema.use.latest: nothing is registered, the capture's registered schema is
// looked up as the subject's latest, and the bytes are still Debezium's.
func TestAvroGoldenEncodeUseLatest(t *testing.T) {
	t.Parallel()
	runAvroGoldenEncode(t, map[string]string{"schema.use.latest": "true", "schema.auto.register": "false"})
}

func runAvroGoldenEncode(t *testing.T, extra map[string]string) {
	t.Helper()
	for _, ver := range goldenVersions {
		t.Run(ver.version, func(t *testing.T) {
			t.Parallel()
			is := is.New(t)
			descs := goldenDescriptors(t, ver.version)
			capture := loadAvroCapture(t, ver.version)
			events := avroEventsAsJSON(t, ver.version, descs, ver.compat)
			is.True(len(events) > 0)

			// the JSON builder reads schemas.enable=true shaped payloads
			b := &goldenBuilder{t: t, descs: descs, schemas: true, decimal: decimalNumeric}
			groups, txTopic, logical := b.group(events)
			is.Equal(len(txTopic), 0)
			is.Equal(len(logical), goldenMessageEvents)

			reg := capture.registry()
			cfg := map[string]string{
				"debezium.compat":                   ver.compat,
				"debezium.extended.headers.enabled": strconv.FormatBool(ver.contextHeaders),
			}
			runID := goldenRunID(events)
			is.Equal(runID != "", ver.contextHeaders)
			for k, v := range extra {
				cfg[k] = v
			}
			compared := 0
			for _, g := range groups {
				p := NewProcessor(log.Nop())
				p.SetSchemaRegistry(reg)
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
				if er, ok := out[0].(sdk.ErrorRecord); ok {
					t.Fatalf("record at %s/%d/%d failed: %v", g.events[0].Topic, g.events[0].Partition, g.events[0].Offset, er.Error)
				}
				got := frameOf(t, out[0])
				is.Equal(len(got.Messages), len(g.events))
				for i, ev := range g.events {
					where := ev.Topic + "/" + strconv.Itoa(ev.Partition) + "/" + strconv.Itoa(ev.Offset)
					m := got.Messages[i]
					is.Equal(m.Topic, ev.Topic)
					compareBytes(t, where+" key", ev.orig.Key, m.Key)
					compareBytes(t, where+" value", ev.orig.Value, m.Value)
					wantHdrs := ev.Headers
					is.Equal(len(m.Headers), len(wantHdrs))
					for j, h := range wantHdrs {
						is.Equal(m.Headers[j].Key, h.Key)
						compareBytes(t, where+" header "+h.Key, h.Value, m.Headers[j].Value)
					}
					compared++
				}
			}
			is.Equal(compared, len(events))
			if extra != nil {
				reg.mu.Lock()
				defer reg.mu.Unlock()
				is.Equal(len(reg.registered), 0) // use.latest registers nothing
				is.True(reg.latestCalls > 0)
			}
		})
	}
}
