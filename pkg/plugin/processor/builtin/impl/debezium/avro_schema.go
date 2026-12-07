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
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/goccy/go-json"
)

// This file ports the part of Confluent's AvroData (connect.meta.data=true,
// enhanced.avro.schema.support=false) that turns a Connect schema into the
// Avro schema text the AvroConverter registers. Property order, namespace
// elision and named-type references follow Avro's Schema.toString, and every
// rule here is checked against the schemas of the committed Avro captures
// (tests/debezium/testdata/golden/*/avro/schemas.json): avro_golden_test.go
// requires the generated text of every captured subject to equal the
// registered one.
//
// Anything the captures do not pin is refused with a coded error rather than
// guessed (invariant 6): maps, defaults of types
// other than string, integers, booleans and decimals, and structs without a
// name.

var avroNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// avroSchemaWriter writes one Avro schema, tracking the named types already
// defined so a second use is a reference, as Avro's toString writes it.
type avroSchemaWriter struct {
	b       bytes.Buffer
	defined map[string]bool
}

// avroSchemaText returns the Avro schema text for a Connect schema and the
// full name of its record, which the record-name subject strategies use.
func avroSchemaText(s *schema) (text, recordName string, err error) {
	w := &avroSchemaWriter{defined: map[string]bool{}}
	if err := w.typ(s, ""); err != nil {
		return "", "", err
	}
	return w.b.String(), s.Name, nil
}

func avroInvalid(what, name string) error {
	return newCoded(CodeInvalidName,
		fmt.Sprintf("%s name is not a valid Avro name (%d bytes)", what, len(name)),
		"Use names made of letters, digits and underscores (avro.scrub.invalid.names is not supported), or set schema.name.adjustment.mode on the Postgres source.")
}

func avroUnsupported(msg string) error {
	return newCoded(CodeUnsupportedType, msg,
		"This Connect shape is not verified against real Debezium Avro output yet, so the Avro converter refuses it instead of guessing.")
}

// union writes the Avro type of a field or array item whose Connect schema may
// be optional: an optional schema without a default is ["null", T], one with
// a non-null default is [T, "null"] (the default must match the first branch).
func (w *avroSchemaWriter) union(s *schema, ns string) error {
	if !s.Optional {
		return w.typ(s, ns)
	}
	if s.hasNonNullDefault() {
		w.b.WriteByte('[')
		if err := w.typ(s, ns); err != nil {
			return err
		}
		w.b.WriteString(`,"null"]`)
		return nil
	}
	w.b.WriteString(`["null",`)
	if err := w.typ(s, ns); err != nil {
		return err
	}
	w.b.WriteByte(']')
	return nil
}

func (s *schema) hasNonNullDefault() bool {
	return s.Default != nil && string(s.Default) != "null"
}

// typ writes the non-union Avro type of s. ns is the enclosing namespace.
func (w *avroSchemaWriter) typ(s *schema, ns string) error {
	switch s.Type {
	case typeStruct:
		return w.record(s, ns)
	case typeArray:
		if s.Items == nil || s.Name != "" || s.Version != 0 || s.Doc != "" || len(s.Params) > 0 || s.Default != nil {
			return avroUnsupported("array schema with a name, version, parameters or default")
		}
		w.b.WriteString(`{"type":"array","items":`)
		if err := w.union(s.Items, ns); err != nil {
			return err
		}
		w.b.WriteByte('}')
		return nil
	case typeMap:
		return avroUnsupported("map schema")
	default:
		return w.primitive(s)
	}
}

func (w *avroSchemaWriter) record(s *schema, ns string) error {
	if s.Name == "" {
		return avroUnsupported("struct schema without a name")
	}
	if len(s.Params) > 0 || s.Default != nil {
		return avroUnsupported("struct schema with parameters or a default")
	}
	recNS, short := splitAvroName(s.Name)
	for _, seg := range strings.Split(s.Name, ".") {
		if !avroNameRE.MatchString(seg) {
			return avroInvalid("schema", s.Name)
		}
	}
	if recNS == "" {
		recNS = ns // an unqualified name inherits the enclosing namespace
	}
	full := short
	if recNS != "" {
		full = recNS + "." + short
	}
	if w.defined[full] {
		// A second use is a reference: the short name inside the same
		// namespace, the full name otherwise.
		if recNS == ns {
			writeJSONString(&w.b, short)
		} else {
			writeJSONString(&w.b, full)
		}
		return nil
	}
	w.defined[full] = true

	w.b.WriteString(`{"type":"record","name":`)
	writeJSONString(&w.b, short)
	if recNS != ns {
		w.b.WriteString(`,"namespace":`)
		writeJSONString(&w.b, recNS)
	}
	w.b.WriteString(`,"fields":[`)
	for i, f := range s.Fields {
		if i > 0 {
			w.b.WriteByte(',')
		}
		if err := w.field(f, recNS); err != nil {
			return err
		}
	}
	w.b.WriteByte(']')
	if s.Doc != "" {
		w.b.WriteString(`,"connect.doc":`)
		writeJSONString(&w.b, s.Doc)
	}
	if s.Version != 0 {
		w.b.WriteString(`,"connect.version":`)
		w.b.WriteString(strconv.Itoa(s.Version))
	}
	w.b.WriteString(`,"connect.name":`)
	writeJSONString(&w.b, s.Name)
	w.b.WriteByte('}')
	return nil
}

func (w *avroSchemaWriter) field(f field, ns string) error {
	if !avroNameRE.MatchString(f.Name) {
		return avroInvalid("field", f.Name)
	}
	s := f.Schema
	w.b.WriteString(`{"name":`)
	writeJSONString(&w.b, f.Name)
	w.b.WriteString(`,"type":`)
	if err := w.union(s, ns); err != nil {
		return err
	}
	switch {
	case s.hasNonNullDefault():
		// optional: the union is [T, "null"]; required: T alone. Either way the
		// field default repeats the one in the type's connect.default (the
		// customers capture, NOT NULL DEFAULT true and DEFAULT 7).
		d, err := avroDefaultText(s)
		if err != nil {
			return err
		}
		w.b.WriteString(`,"default":`)
		w.b.WriteString(d)
	case s.Optional:
		w.b.WriteString(`,"default":null`)
	}
	w.b.WriteByte('}')
	return nil
}

func (w *avroSchemaWriter) primitive(s *schema) error {
	base, connectType, err := avroBase(s)
	if err != nil {
		return err
	}
	if s.Name == "" && s.Doc == "" && s.Version == 0 && len(s.Params) == 0 && s.Default == nil && connectType == "" {
		writeJSONString(&w.b, base)
		return nil
	}
	w.b.WriteString(`{"type":`)
	writeJSONString(&w.b, base)
	if connectType != "" {
		w.b.WriteString(`,"connect.type":`)
		writeJSONString(&w.b, connectType)
	}
	isDecimal := s.Name == nameDecimal
	if isDecimal {
		if err := w.decimalProps(s); err != nil {
			return err
		}
	}
	if err := w.connectProps(s); err != nil {
		return err
	}
	if isDecimal {
		w.b.WriteString(`,"logicalType":"decimal"`)
	}
	w.b.WriteByte('}')
	return nil
}

// avroBase maps a Connect primitive type to its Avro type and, for int16, the
// connect.type property that preserves it.
func avroBase(s *schema) (base, connectType string, err error) {
	switch s.Type {
	case typeInt16:
		return "int", "int16", nil
	case typeInt32:
		return "int", "", nil
	case typeInt64:
		return "long", "", nil
	case typeFloat:
		return "float", "", nil
	case typeDouble:
		return "double", "", nil
	case typeBoolean:
		return "boolean", "", nil
	case typeString:
		return "string", "", nil
	case typeBytes:
		return "bytes", "", nil
	}
	return "", "", avroUnsupported(fmt.Sprintf("Connect type %q", s.Type))
}

// decimalProps writes the scale and precision of a Decimal.
func (w *avroSchemaWriter) decimalProps(s *schema) error {
	scale, err := strconv.Atoi(s.param("scale"))
	if err != nil || scale < 0 {
		return newCoded(CodeRecordSchemaMismatch, "decimal schema has no scale parameter", "Regenerate the descriptor from the Postgres source.")
	}
	precision := 64 // Confluent's default when connect.decimal.precision is absent (the money capture)
	if p := s.param("connect.decimal.precision"); p != "" {
		if precision, err = strconv.Atoi(p); err != nil {
			return newCoded(CodeRecordSchemaMismatch, "decimal schema has a non-numeric connect.decimal.precision", "Regenerate the descriptor from the Postgres source.")
		}
	}
	w.b.WriteString(`,"scale":` + strconv.Itoa(scale) + `,"precision":` + strconv.Itoa(precision))
	return nil
}

// connectProps writes the connect.* properties in the order the captures show:
// doc, version, parameters, default, name.
func (w *avroSchemaWriter) connectProps(s *schema) error {
	if s.Doc != "" {
		w.b.WriteString(`,"connect.doc":`)
		writeJSONString(&w.b, s.Doc)
	}
	if s.Version != 0 {
		w.b.WriteString(`,"connect.version":`)
		w.b.WriteString(strconv.Itoa(s.Version))
	}
	if len(s.Params) > 0 {
		w.b.WriteString(`,"connect.parameters":{`)
		for i, p := range s.Params {
			if i > 0 {
				w.b.WriteByte(',')
			}
			writeJSONString(&w.b, p.Key)
			w.b.WriteByte(':')
			writeJSONString(&w.b, p.Value)
		}
		w.b.WriteByte('}')
	}
	if s.Default != nil {
		d, err := avroDefaultText(s)
		if err != nil {
			return err
		}
		w.b.WriteString(`,"connect.default":`)
		w.b.WriteString(d)
	}
	if s.Name != "" {
		w.b.WriteString(`,"connect.name":`)
		writeJSONString(&w.b, s.Name)
	}
	return nil
}

// splitAvroName splits a full name at its last dot.
func splitAvroName(full string) (namespace, name string) {
	if i := strings.LastIndexByte(full, '.'); i >= 0 {
		return full[:i], full[i+1:]
	}
	return "", full
}

// avroDefaultText renders a Connect default as Avro JSON text. Only the
// default types the captures pin are rendered; anything else is refused.
func avroDefaultText(s *schema) (string, error) {
	raw := bytes.TrimSpace(s.Default)
	switch {
	case s.Name == nameDecimal:
		return avroDecimalDefault(s, raw)
	case s.Type == typeString && s.Name == "" || s.Type == typeString && len(raw) > 0 && raw[0] == '"':
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return "", avroUnsupported("string default is not a JSON string")
		}
		var b bytes.Buffer
		writeJSONString(&b, str)
		return b.String(), nil
	case s.Type == typeInt32 || s.Type == typeInt64:
		if _, err := strconv.ParseInt(string(raw), 10, 64); err != nil {
			return "", avroUnsupported("integer default is not an integer literal")
		}
		return string(raw), nil
	case s.Type == typeBoolean:
		if string(raw) != "true" && string(raw) != "false" {
			return "", avroUnsupported("boolean default is not true or false")
		}
		return string(raw), nil
	}
	return "", avroUnsupported("default of type " + s.Type + " (only string, int, long, boolean and decimal defaults are verified)")
}

// avroDecimalDefault renders a Decimal default as bytes: the unscaled value,
// one char per byte (ISO-8859-1), written with Jackson's escaping. The
// descriptor carries the numeric literal; a base64 string (already rendered for
// decimal.format) is accepted too.
func avroDecimalDefault(s *schema, raw []byte) (string, error) {
	var unscaled []byte
	if len(raw) > 0 && raw[0] == '"' {
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return "", avroUnsupported("decimal default is not a JSON string or number")
		}
		b, err := base64.StdEncoding.DecodeString(str)
		if err != nil {
			return "", avroUnsupported("decimal default is not base64")
		}
		unscaled = b
	} else {
		scale, err := strconv.Atoi(s.param("scale"))
		if err != nil {
			return "", newCoded(CodeRecordSchemaMismatch, "decimal schema has no scale parameter", "Regenerate the descriptor from the Postgres source.")
		}
		n, err := decimalUnscaled(string(raw), scale)
		if err != nil {
			return "", newCoded(CodeValueOutOfRange, "decimal default: "+err.Error(), "Regenerate the descriptor from the Postgres source.")
		}
		unscaled = javaBigIntBytes(n)
	}
	runes := make([]rune, len(unscaled))
	for i, c := range unscaled {
		runes[i] = rune(c)
	}
	var b bytes.Buffer
	writeJSONString(&b, string(runes))
	return b.String(), nil
}
