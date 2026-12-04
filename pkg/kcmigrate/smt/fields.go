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

package smt

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/conduitio/conduit/pkg/kcmigrate"
)

// Classes of the field-adding translators (design B5), without their
// $Key/$Value suffix. Flatten is not among them: it is refused on every class
// (drift check A1, data.go).
const (
	classInsertField = kcTransforms + "InsertField"
	classValueToKey  = kcTransforms + "ValueToKey"
	classHoistField  = kcTransforms + "HoistField"
)

// Processor plugins, record references and setting names the translators
// write.
const (
	pluginFieldExclude = "field.exclude"
	refKey             = ".Key"
	settingField       = "field"
	settingFields      = "fields"
)

// Option names these translators read.
const (
	optStaticField    = "static.field"
	optStaticValue    = "static.value"
	optTopicField     = "topic.field"
	optPartitionField = "partition.field"
	optOffsetField    = "offset.field"
	optTimestampField = "timestamp.field"
	optFields         = "fields"
)

// sideRefusal checks what the value-side B5 translators need and returns the
// refusal when it is not met: the row of a Debezium source after an unwrap
// point (structuredRowRefusal), on a converter that carries no schema (decision
// 8). The $Key variants are refused: the oracle's key runs sit in suites whose
// value is the untouched Debezium envelope, which the Conduit record does not
// have, so no diff of them can be clean (v0.23).
func sideRefusal(c *Chain, t *SMT) *Refusal {
	if r := suffixRefusal(t); r != nil {
		return r
	}
	if t.Side == SideKey {
		return &Refusal{
			Code:   kcmigrate.CodeSMTUnsupported.Reason(),
			Reason: t.Base + "$Key is mapped in v0.23; no oracle case proves the key translation yet.",
			Fix:    fixUntilV023,
		}
	}
	if r := outputRefusal(c); r != nil {
		return r
	}
	if c.SchemaCarrying(SideValue) {
		return SchemaRefusal()
	}
	return structuredRowRefusal(c, t)
}

// fieldRefusal refuses a field name that is not a plain identifier: Kafka
// Connect reads any other name as one literal name, and no oracle case covers
// quoting it.
func fieldRefusal(t *SMT, option, name string) *Refusal {
	if fieldName.MatchString(name) {
		return nil
	}
	return &Refusal{
		Code: kcmigrate.CodeSMTUnsupported.Reason(), Option: option,
		Reason: "A field name in " + option + " is not translated: only names of letters, digits and underscores are, and Kafka Connect reads any other name as one literal name.",
		Fix:    "Keep this connector on Kafka Connect until a migrate release translates such names.",
	}
}

// translateHoistField translates HoistField$Value after an unwrap point on a
// Debezium source: field.hoist, which replaces the side with {<field>: <old
// side>}. Kafka Connect wraps a null value too, and so
// does the processor, so the After copy has no nil guard; a nil Before is "no
// image", not a null, and stays nil (decision 17). The oracle shows a nullable
// column's default is not substituted by HoistField (README, "Findings"),
// which Flatten's refusal rests on the opposite of. Nothing here fails a
// record.
func translateHoistField(c *Chain, t *SMT) (Result, error) {
	if r := sideRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	name, ok := t.Option(optField)
	if !ok || name == "" {
		at := ""
		if ok {
			at = optField
		}
		return refuse(at, "field is not set, and Kafka Connect rejects the config.", "Set transforms."+t.Alias+".field, then re-run.")
	}
	if r := fieldRefusal(t, optField, name); r != nil {
		return refuseWith(r)
	}
	build := func(image string) Processor {
		return Processor{
			Plugin: "field.hoist", Settings: map[string]string{settingField: image, "name": name},
			From: []string{optField}, Reshapes: t.Side,
		}
	}
	return Result{Claimed: []string{optField}, Processors: BothImages(build), Writes: []Path{AfterImage, BeforeImage}}, nil
}

// insertTarget splits InsertField's field spec: a trailing "?" (optional) or
// "!" (required) only decides whether the field's schema is optional, which
// the string value never changes.
func insertTarget(spec string) string {
	switch {
	case strings.HasSuffix(spec, "?"):
		return strings.TrimSuffix(spec, "?")
	case strings.HasSuffix(spec, "!"):
		return strings.TrimSuffix(spec, "!")
	}
	return spec
}

// translateInsertField translates InsertField$Value after an unwrap point on a
// Debezium source, for one static field or the topic (design, "Mapping and
// exactness"): a string field.set on .Payload.After and on .Payload.Before. A
// record that already has a field of that name fails in Kafka Connect (schema
// mode throws on the duplicate), so an error processor fails it the same way; a delete's
// nil after-image is passed through, as Kafka Connect passes a null value. The
// Before copy runs only where the image exists and lacks the field, so it never
// overwrites a column or fails a record Kafka Connect passes (decision 12).
//
// partition.field and offset.field are refused (the Kafka source emits them
// only in mirror mode; a Debezium record has no consumed partition),
// timestamp.field too. static.field with topic.field together is refused: no
// oracle case runs them on a Debezium record.
func translateInsertField(c *Chain, t *SMT) (Result, error) {
	if r := sideRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	if r := nullDefaultRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	for _, o := range []string{optPartitionField, optOffsetField, optTimestampField} {
		if _, ok := t.Option(o); ok {
			return refuse(o, o+" is mapped in v0.23: the Debezium record Kafka Connect inserts it from has a null partition and timestamp, and Conduit has no counterpart for the offset.",
				fixUntilV023)
		}
	}
	claimed := []string{}
	if _, ok := t.Option(optReplaceNull); ok {
		claimed = append(claimed, optReplaceNull)
	}
	staticSpec, hasStatic := t.Option(optStaticField)
	staticValue, hasValue := t.Option(optStaticValue)
	topicSpec, hasTopic := t.Option(optTopicField)
	switch {
	case hasStatic && hasTopic:
		return refuse(optTopicField, "static.field together with topic.field is mapped in v0.23: no oracle case runs both on a Debezium record.",
			"Split it into two InsertField transforms, or keep this connector on Kafka Connect until v0.23.")
	case !hasStatic && !hasTopic:
		return refuse("", "No field is configured to insert (static.field or topic.field), and Kafka Connect rejects the config.",
			"Set transforms."+t.Alias+".static.field and static.value, or topic.field, then re-run.")
	case hasValue && !hasStatic:
		return refuse(optStaticValue, "static.value is set without static.field, which Kafka Connect ignores.", "Remove "+optStaticValue+" or set "+optStaticField+", then re-run.")
	}
	spec, option := staticSpec, optStaticField
	if hasTopic {
		spec, option = topicSpec, optTopicField
	}
	name := insertTarget(spec)
	if name == "" {
		return refuse(option, option+" names no field.", "Set "+option+" to a field name, then re-run.")
	}
	if r := fieldRefusal(t, option, name); r != nil {
		return refuseWith(r)
	}
	var value string
	if hasStatic {
		if !hasValue || staticValue == "" {
			at := ""
			if hasValue {
				at = optStaticValue
			}
			return refuse(at, "static.value is not set or is empty; Kafka Connect rejects a static field without a value, and an empty value is not verified.",
				"Set transforms."+t.Alias+".static.value to a non-empty string, then re-run.")
		}
		value = "{{ " + strconv.Quote(staticValue) + " }}"
		claimed = append(claimed, optStaticField, optStaticValue)
	} else {
		topic, known := c.Topic()
		if !known {
			return refuseWith(c.TopicRefusal())
		}
		value = "{{ " + topic + " }}"
		claimed = append(claimed, optTopicField)
	}
	res := Result{Claimed: claimed}
	set := func(image string) Processor {
		return Processor{
			Plugin: "field.set", Settings: map[string]string{"field": image + "." + name, "value": value, "type": "string"},
			From: []string{option}, Reshapes: t.Side,
		}
	}
	fail := func(image string) Processor {
		p := FailRecord(FieldPresentAt(image, name), fmt.Sprintf(
			"transform %s (InsertField): the field %s is already a field of the record, which Kafka Connect fails (duplicate field name)", t.Alias, name))
		p.From, p.NeedsDecoded = []string{option}, t.Side
		return p
	}
	after := set(AfterImage)
	after.Condition = NilGuard(SideValue) // Kafka Connect passes a null value through
	before := set(BeforeImage)
	// Only a structured image that lacks the field: a raw one has nothing to
	// add a field to, and Kafka Connect has no before-image to compare.
	before.Condition = And(notNil(BeforeImage), `eq (printf "%T" `+BeforeImage+`) "opencdc.StructuredData"`, Not(FieldPresentAt(BeforeImage, name)))
	// The fail processor comes first, so the set never sees a duplicate.
	res.Processors = []Processor{fail(AfterImage), after, before}
	res.Writes = []Path{Path(AfterImage + "." + name), Path(BeforeImage + "." + name)}
	return res, nil
}

// translateValueToKey translates ValueToKey after an unwrap point on a Debezium
// source: the key becomes a record of the named value fields, each copied with
// its type (field.set from). Kafka Connect throws on a null value ("Only Struct
// objects supported") and on a record that lacks a listed field ("Field does
// not exist"), so an error processor fails a nil after-image, and field.set
// from fails a missing field (field.set.from_missing); a field that holds null
// is copied as null. field.exclude of .Key empties the old key first, so
// the fields written after it are the whole key, as in Kafka Connect.
//
// The record is failed, not passed through: under the default DLQ a
// deterministic failure retries without end until the engine-fatal codes of
// drift check A4 land.
func translateValueToKey(c *Chain, t *SMT) (Result, error) {
	if t.Side != SideNone {
		return refuseWith(variantRefusal(t))
	}
	if r := outputRefusal(c); r != nil {
		return refuseWith(r)
	}
	if c.SchemaCarrying(SideValue) {
		return refuseWith(SchemaRefusal())
	}
	if r := structuredRowRefusal(c, &SMT{Base: t.Base, Alias: t.Alias, Side: SideValue}); r != nil {
		return refuseWith(r)
	}
	if c.SchemaCarrying(SideKey) {
		return refuseWith(SchemaRefusal())
	}
	if r := nullDefaultRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	v, ok := t.Option(optFields)
	if !ok || len(javaList(v)) == 0 {
		at := ""
		if ok {
			at = optFields
		}
		return refuse(at, "fields is not set, and Kafka Connect rejects the config.", "Set transforms."+t.Alias+".fields, then re-run.")
	}
	var fields []string
	for _, f := range javaList(v) {
		if r := fieldRefusal(t, optFields, f); r != nil {
			return refuseWith(r)
		}
		if slices.Contains(fields, f) {
			return refuse(optFields, "fields lists a field twice, which Kafka Connect rejects as a duplicate field name.", "List each field once, then re-run.")
		}
		fields = append(fields, f)
	}
	claimed := []string{optFields}
	if _, ok := t.Option(optReplaceNull); ok {
		claimed = append(claimed, optReplaceNull)
	}
	fail := FailRecord(Not(NilGuard(SideValue)), fmt.Sprintf(
		"transform %s (ValueToKey): the value is null, which Kafka Connect fails (only Struct values are supported)", t.Alias))
	res := Result{Claimed: claimed, Writes: []Path{refKey}}
	fail.From = []string{optFields}
	res.Processors = append(res.Processors, fail, Processor{
		Plugin: pluginFieldExclude, Settings: map[string]string{settingFields: refKey},
		From: []string{optFields}, Reshapes: SideKey,
	})
	for _, f := range fields {
		res.Processors = append(res.Processors, Processor{
			Plugin: "field.set", Settings: map[string]string{"field": ".Key." + f, "from": AfterImage + "." + f},
			From: []string{optFields}, Reshapes: SideKey,
		})
	}
	return res, nil
}
