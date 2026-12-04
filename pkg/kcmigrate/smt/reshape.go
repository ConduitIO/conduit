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
	"regexp"
	"slices"
	"strings"

	"github.com/conduitio/conduit/pkg/kcmigrate"
)

// Classes of the reshaping and unwrapping translators (design B4b), without
// their $Key/$Value suffix.
const (
	classReplaceField          = kcTransforms + "ReplaceField"
	classExtractField          = kcTransforms + "ExtractField"
	classExtractNewRecordState = "io.debezium.transforms.ExtractNewRecordState"
)

// Option names these translators read.
const (
	optReplaceNull = "replace.null.with.default"
	optExclude     = "exclude"
	optInclude     = "include"
	optRenames     = "renames"
	optField       = "field"
	optSyntax      = "field.syntax.version"
	optDeleteMode  = "delete.tombstone.handling.mode"

	fieldAfter      = "after"
	deleteTombstone = "tombstone"
)

const fixUntilV023 = "Keep this connector on Kafka Connect until v0.23."

// fieldName is the field names the translators write into processor
// settings: a plain identifier needs no quoting in a field reference, and
// Kafka Connect reads a name with a dot or a space as one literal name.
var fieldName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func javaList(v string) []string {
	if v = javaTrim(v); v == "" {
		return nil
	}
	return listSplit.Split(v, -1)
}

// suffixRefusal refuses a class written without the $Key/$Value suffix it
// needs: Kafka Connect cannot instantiate the abstract class and fails the
// connector.
func suffixRefusal(t *SMT) *Refusal {
	if t.Side != SideNone {
		return nil
	}
	return &Refusal{
		Code:   kcmigrate.CodeSMTUnsupported.Reason(),
		Reason: t.Class + " is abstract: Kafka Connect needs " + t.Class + "$Key or $Value and fails the connector.",
		Fix:    "Set transforms." + t.Alias + ".type to " + t.Class + "$Value (or $Key), then re-run.",
	}
}

// nullDefaultRefusal enforces decisions 13 and 19 on a Debezium source
// chain: Kafka Connect writes a column's schema default in place of a NULL
// field unless the SMT's replace.null.with.default is false, and the
// Conduit processors keep the NULL. The oracle shows the default for
// ReplaceField, InsertField, ExtractField and ValueToKey with the option
// left at true (tests/migrate/smt-oracle, README "Findings").
func nullDefaultRefusal(c *Chain, t *SMT) *Refusal {
	if !c.SchemaMode() {
		return nil
	}
	v, ok := t.Option(optReplaceNull)
	switch {
	case ok && strings.EqualFold(v, "false"):
		return nil
	case ok && !strings.EqualFold(v, "true"):
		return &Refusal{
			Code: kcmigrate.CodeSMTUnsupported.Reason(), Option: optReplaceNull,
			Reason: optReplaceNull + " is not true or false, and Kafka Connect rejects the config.",
			Fix:    "Set transforms." + t.Alias + "." + optReplaceNull + "=false, then re-run.",
		}
	}
	r := &Refusal{
		Code: kcmigrate.CodeSMTUnsupported.Reason(),
		Reason: optReplaceNull + " is true (its default when unset), so on a Debezium source Kafka Connect writes a column's schema default " +
			"in place of a NULL field, and the Conduit processors keep the NULL.",
		Fix: "Set transforms." + t.Alias + "." + optReplaceNull + "=false if consumers should see the NULL (it changes what Kafka Connect writes too), then re-run; or keep this connector on Kafka Connect.",
	}
	if ok {
		r.Option = optReplaceNull
	}
	return r
}

// structuredRowRefusal refuses a value-side reshaping SMT anywhere but on
// the row of a Debezium source after an unwrap point: before it the value
// is the Debezium envelope, which native CDC records do not have, and on
// the other chains of this version the value is raw bytes, on which Kafka
// Connect fails the SMT.
func structuredRowRefusal(c *Chain, t *SMT) *Refusal {
	switch {
	case !c.SchemaMode() || c.Shape(SideValue) != ShapeStructured:
		return &Refusal{
			Code:   kcmigrate.CodeSMTUnsupported.Reason(),
			Reason: t.Base + " needs a structured value, and on this connector the value is raw bytes (or its shape is unknown), on which Kafka Connect fails it.",
			Fix:    fixKeep,
		}
	case !c.Unwrapped():
		return &Refusal{
			Code: kcmigrate.CodeSMTUnsupported.Reason(),
			Reason: "The transform runs on the Debezium envelope (before, after, source, op), which the Conduit Postgres source does not emit: its records are the row. " +
				"It is translated only after ExtractNewRecordState or ExtractField$Value with field=after.",
			Fix: "Move the transform after the unwrap, or keep this connector on Kafka Connect.",
		}
	}
	return nil
}

// outputRefusal is the refusal of a transform that changes the value in
// Debezium output mode (drift check A7): the encoder works from the source's
// schema, so the transform either breaks it or is silently ignored. The
// chain applies the same refusal to any result that changes a record; the
// translators ask first so that a reshape after a refused unwrap carries
// this code and not the envelope-position one.
func outputRefusal(c *Chain) *Refusal {
	if !c.DebeziumOutput() {
		return nil
	}
	r := debeziumOutputRefusal()
	return &r
}

// unwrapRefusal refuses an unwrap point (ExtractNewRecordState, ExtractField
// of after) anywhere but on a Debezium source chain whose value converter
// carries no schema.
func unwrapRefusal(c *Chain, t *SMT) *Refusal {
	switch {
	case c.DebeziumOutput():
		return outputRefusal(c)
	case !c.SchemaMode():
		return &Refusal{
			Code: kcmigrate.CodeSMTUnsupported.Reason(),
			Reason: "The transform unwraps a Debezium envelope, and on this connector the value is not one in Conduit: it is raw bytes " +
				"(on a sink, unwrap.debezium would need the payload wrapper of schemas.enable=true, which this version refuses).",
			Fix: fixKeep,
		}
	case c.SchemaCarrying(SideValue):
		return SchemaRefusal()
	case t.Predicate != "":
		return &Refusal{
			Code:   kcmigrate.CodeSMTUnsupported.Reason(),
			Reason: "The unwrap has a predicate, so Kafka Connect leaves the envelope on the records it does not match, which native CDC records cannot reproduce.",
			Fix:    "Remove the predicate from the unwrap, or keep this connector on Kafka Connect.",
		}
	}
	return nil
}

// translateReplaceField translates ReplaceField$Value's exclude and renames
// after an unwrap point on a Debezium source (design, "Mapping and
// exactness"): field.exclude, then field.rename per mapping, on
// .Payload.After and .Payload.Before.
//
// Kafka Connect builds the new value from the original field names: a field
// is dropped when excluded, renamed when mapped, and each output field is
// read back through the reverse mapping. A record fails when a rename target
// is already one of its fields (a duplicate when the source is there too, a
// missing source's lookup otherwise); the After copy fails such a record with
// an error processor, as Kafka Connect does. Renames run in sequence in
// Conduit and at once in Kafka Connect, so a target that is also a source,
// two mappings of one source or onto one target, and a field both renamed and
// excluded are refused.
//
// A delete's after-image is nil, which Kafka Connect passes through (its
// value is null after the unwrap), so the After copies skip it. The Before
// copies are always nil-guarded (decision 17) and apply only where they
// cannot fail (decision 12).
func translateReplaceField(c *Chain, t *SMT) (Result, error) {
	if r := suffixRefusal(t); r != nil {
		return refuseWith(r)
	}
	if t.Side == SideKey {
		return refuse("", "ReplaceField$Key is mapped in v0.23; no oracle case proves the key translation yet.", fixUntilV023)
	}
	if r := outputRefusal(c); r != nil {
		return refuseWith(r)
	}
	if c.SchemaCarrying(SideValue) {
		return refuseWith(SchemaRefusal())
	}
	if r := structuredRowRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	if r := nullDefaultRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	claimed, exclude, r := parseExcludeInclude(t)
	if r != nil {
		return refuseWith(r)
	}
	renames, r := parseRenames(t, exclude)
	if r != nil {
		return refuseWith(r)
	}
	if _, ok := t.Option(optRenames); ok {
		claimed = append(claimed, optRenames)
	}
	res := Result{Claimed: claimed}
	if len(exclude) > 0 {
		res.Processors = append(res.Processors, BothImages(func(img string) Processor {
			fields := make([]string, len(exclude))
			for i, f := range exclude {
				fields[i] = img + "." + f
				res.Writes = append(res.Writes, Path(fields[i]))
			}
			p := Processor{Plugin: pluginFieldExclude, Settings: map[string]string{settingFields: strings.Join(fields, ",")}, From: []string{optExclude}, Reshapes: SideValue}
			if img == AfterImage {
				p.Condition = NilGuard(SideValue) // Kafka Connect passes a null value through
			}
			return p
		})...)
	}
	for _, m := range renames {
		from, to := m[0], m[1]
		for _, img := range []string{AfterImage, BeforeImage} {
			res.Writes = append(res.Writes, Path(img+"."+from), Path(img+"."+to))
		}
		res.Processors = append(res.Processors,
			failIfTarget(t.Alias, to),
			Processor{
				Plugin: "field.rename", Settings: map[string]string{"mapping": AfterImage + "." + from + ":" + to},
				Condition: FieldPresentAt(AfterImage, from), From: []string{optRenames}, Reshapes: SideValue, NeedsDecoded: SideValue,
			},
			// Decision 12: the before-image has no Kafka Connect
			// counterpart, so it is renamed only where the rename succeeds,
			// and a record that Kafka Connect passes through (a delete) or an
			// image without the field never fails on it.
			Processor{
				Plugin: "field.rename", Settings: map[string]string{"mapping": BeforeImage + "." + from + ":" + to},
				Condition: And(notNil(BeforeImage), FieldPresentAt(BeforeImage, from), Not(FieldPresentAt(BeforeImage, to))),
				From:      []string{optRenames}, Reshapes: SideValue, NeedsDecoded: SideValue,
			},
		)
	}
	if len(res.Processors) == 0 {
		res.Reason = "No field is excluded or renamed, and Kafka Connect passes the record through unchanged."
	}
	return res, nil
}

// parseExcludeInclude reads ReplaceField's replace.null.with.default,
// include and exclude: the options it claims, the fields to exclude, and the
// refusal of what does not translate. An empty include keeps every field.
func parseExcludeInclude(t *SMT) (claimed, exclude []string, r *Refusal) {
	if _, ok := t.Option(optReplaceNull); ok {
		claimed = append(claimed, optReplaceNull)
	}
	if v, ok := t.Option(optInclude); ok {
		if len(javaList(v)) > 0 {
			return nil, nil, &Refusal{
				Code: kcmigrate.CodeSMTUnsupported.Reason(), Option: optInclude,
				Reason: "ReplaceField include is mapped in v0.23 (design decision 7).",
				Fix:    "Keep this connector on Kafka Connect until v0.23, or express the same with exclude and re-run.",
			}
		}
		claimed = append(claimed, optInclude)
	}
	if v, ok := t.Option(optExclude); ok {
		claimed = append(claimed, optExclude)
		for _, f := range javaList(v) {
			if !fieldName.MatchString(f) {
				return nil, nil, &Refusal{
					Code: kcmigrate.CodeSMTUnsupported.Reason(), Option: optExclude,
					Reason: "A field name in exclude is not translated: only names of letters, digits and underscores are, and Kafka Connect reads any other name as one literal name.",
					Fix:    "Keep this connector on Kafka Connect until a migrate release translates such names.",
				}
			}
			exclude = append(exclude, f)
		}
	}
	return claimed, exclude, nil
}

// failIfTarget fails a record whose after-image already has the rename
// target, as Kafka Connect does (see translateReplaceField). Its condition
// reads the after-image's fields, so the side is decoded first
// (Processor.NeedsDecoded). The message holds the alias and the target name,
// never a value.
func failIfTarget(alias, target string) Processor {
	p := FailRecord(FieldPresentAt(AfterImage, target), fmt.Sprintf(
		"transform %s (ReplaceField): the rename target %s is already a field of the record, which Kafka Connect fails", alias, target))
	p.From, p.NeedsDecoded = []string{optRenames}, SideValue
	return p
}

// parseRenames reads ReplaceField's renames (old:new pairs) and refuses
// what does not translate exactly.
func parseRenames(t *SMT, exclude []string) ([][2]string, *Refusal) {
	v, ok := t.Option(optRenames)
	if !ok {
		return nil, nil
	}
	bad := func(reason string) *Refusal {
		return &Refusal{
			Code: kcmigrate.CodeSMTUnsupported.Reason(), Option: optRenames, Reason: reason,
			Fix: "Rename in two steps (two transforms) or keep this connector on Kafka Connect.",
		}
	}
	var out [][2]string
	sources, targets := map[string]bool{}, map[string]bool{}
	for n, m := range javaList(v) {
		at := fmt.Sprintf("Mapping %d of renames", n+1) // never the value: it stays out of the report
		parts := strings.Split(m, ":")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, &Refusal{
				Code: kcmigrate.CodeSMTUnsupported.Reason(), Option: optRenames,
				Reason: at + " is not old:new, and Kafka Connect rejects it.",

				Fix: "Write each mapping as old:new, then re-run.",
			}
		}
		from, to := parts[0], parts[1]
		switch {
		case !fieldName.MatchString(from) || !fieldName.MatchString(to):
			return nil, bad(at + " is not translated: only names of letters, digits and underscores are.")
		case from == to:
			return nil, bad(at + " renames a field to itself.")
		case sources[from]:
			return nil, bad(at + " renames a field that an earlier mapping renames.")
		case targets[to]:
			return nil, bad(at + " renames to a name that an earlier mapping renames to.")
		case slices.Contains(exclude, from):
			return nil, bad(at + " renames a field that exclude lists; Kafka Connect then reads the excluded field's value into the rename target.")
		case slices.Contains(exclude, to):
			return nil, bad(at + " renames to a field that exclude lists; the translation fails a record that has the target, which Kafka Connect does not when it is excluded.")
		}
		sources[from], targets[to] = true, true
		out = append(out, [2]string{from, to})
	}
	for n, m := range out {
		if sources[m[1]] {
			return nil, bad(fmt.Sprintf("Mapping %d of renames renames to a field that another mapping renames (a swap or a chain); Kafka Connect renames all fields at once from their original names, Conduit in sequence.", n+1))
		}
	}
	return out, nil
}

// translateExtractNewRecordState: on a Debezium source the Conduit Postgres
// source already emits the row, so the default mode (tombstone: a delete
// becomes a null value, which a native delete's nil after-image already is)
// needs no processor. Every other mode and option changes the record and is
// refused with its own reason. Debezium's own tombstone after a delete has
// no native counterpart (the kc.output_shape_differs note covers it).
func translateExtractNewRecordState(c *Chain, t *SMT) (Result, error) {
	if r := variantRefusal(t); r != nil {
		return refuseWith(r)
	}
	if r := unwrapRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	if r := nullDefaultRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	res := Result{Unwraps: true, Claimed: []string{}}
	for _, o := range t.Options() {
		switch o.Name {
		case optReplaceNull:
			res.Claimed = append(res.Claimed, o.Name)
		case optDeleteMode:
			if o.Value() != deleteTombstone {
				return refuse(o.Name, fmt.Sprintf("%s%s is mapped in v0.23 (only the default, tombstone, translates).", o.Name, shownValue(o.Value())),
					"Keep this connector on Kafka Connect until v0.23, or use tombstone.")
			}
			res.Claimed = append(res.Claimed, o.Name)
		case "add.fields", "add.fields.prefix", "add.headers", "add.headers.prefix",
			"drop.fields.header.name", "drop.fields.from.key", "drop.fields.keep.schema.compatible", "route.by.field":
			return refuse(o.Name, "ExtractNewRecordState's "+o.Name+" is mapped in v0.23.", "Keep this connector on Kafka Connect until v0.23, or remove "+o.Key+" and re-run.")
		case "delete.handling.mode", "drop.tombstones":
			return refuse(o.Name, o.Name+" is not an option of ExtractNewRecordState in Debezium 3.7, which ignores it, so the behavior it asks for does not happen in Kafka Connect either.",
				"Remove "+o.Key+" (use "+optDeleteMode+"), then re-run.")
		}
	}
	res.Reason = "No processor: the Conduit Postgres source already emits the row, and a delete's after-image is nil, as Kafka Connect's value is null in tombstone mode."
	return res, nil
}

// plainWord is a config value that is safe to show in a report: a short word.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,32}$`)

// shownValue returns "=<value>" for a value that is a short plain word, and
// nothing otherwise. A report is printed to a terminal and rendered as
// Markdown, and a value of the Kafka Connect config can hold escape
// sequences, newlines and links, so a reason never quotes one.
func shownValue(v string) string {
	if plainWord.MatchString(v) {
		return "=" + v
	}
	return ""
}

// translateExtractField translates ExtractField$Value with field=after on a
// Debezium source before any unwrap point (design decision 18): Kafka
// Connect's value becomes the row (null for a delete), which the native CDC
// record already is. Every other field is refused: on debezium-postgres
// every column is a scalar, which cannot become an OpenCDC side without
// changing its bytes.
func translateExtractField(c *Chain, t *SMT) (Result, error) {
	if r := suffixRefusal(t); r != nil {
		return refuseWith(r)
	}
	if t.Side == SideKey {
		return refuse("", "ExtractField$Key is mapped in v0.23.", fixUntilV023)
	}
	if r := unwrapRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	field, ok := t.Option(optField)
	switch {
	case !ok || field == "":
		return refuse("", "field is not set, and Kafka Connect rejects the config.", "Set transforms."+t.Alias+".field, then re-run.")
	case field != fieldAfter || c.Unwrapped():
		return refuse(optField, "Only field=after on the Debezium envelope translates: a column is a scalar, which cannot become a record value in Conduit without changing its bytes (v0.23).",
			"Keep this connector on Kafka Connect, or use ExtractNewRecordState.")
	}
	res := Result{Unwraps: true, Claimed: []string{optField}}
	if v, ok := t.Option(optSyntax); ok {
		if v != "V1" && v != "V2" {
			return refuse(optSyntax, optSyntax+" is not V1 or V2.", "Set "+optSyntax+" to V1 or V2, then re-run.")
		}
		res.Claimed = append(res.Claimed, optSyntax) // after has no dot: both versions read it alike
	}
	if r := nullDefaultRefusal(c, t); r != nil {
		return refuseWith(r)
	}
	if _, ok := t.Option(optReplaceNull); ok {
		res.Claimed = append(res.Claimed, optReplaceNull)
	}
	res.Reason = "No processor: the Conduit Postgres source already emits the row as the record's after-image, and a delete's is nil, as Kafka Connect's value is null."
	return res, nil
}
