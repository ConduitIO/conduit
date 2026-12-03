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

package diff

import (
	"regexp"
	"strings"

	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// A value is printed only for a key on the allowlist below, matched by exact
// name, and only when the value matches that key's own shape. A shape is a
// fixed set, a number, a boolean, a class from the rule data, or an identifier
// grammar strict enough to exclude a token: lowercase words, short segments,
// few digits. None of them accepts a string such as sk_live_..., ghp_...,
// AKIA..., a JWT, a hex digest, a URL, a header or a path, and a test checks
// that for every entry. A key whose values cannot be given such a shape (any
// free-text, URL, path, script, header, key store, driver or transform
// option) must not be added.

// shape reports whether a value is printable for its key.
type shape func(eng *rules.Engine, v string) bool

func set(vals ...string) shape {
	m := make(map[string]bool, len(vals))
	for _, v := range vals {
		m[v] = true
	}
	return func(_ *rules.Engine, v string) bool { return m[v] }
}

var (
	count   = regexp.MustCompile(`^\d{1,9}$`)
	boolean = set("true", "false")
)

func number(_ *rules.Engine, v string) bool { return count.MatchString(v) }

// identSeg is one lowercase word of an identifier: letters and digits, at
// most 24 characters, at most 3 digits.
func identSeg(seg string) bool {
	if seg == "" || len(seg) > 24 {
		return false
	}
	d := 0
	for _, c := range seg {
		switch {
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
			d++
		default:
			return false
		}
	}
	return d <= 3
}

// ident is a lowercase identifier: words joined by . _ or -, starting with a
// letter, at most 100 characters (a Kafka topic, a Postgres table or slot).
// Uppercase, long runs and digit-heavy runs fail, which excludes tokens.
func ident(v string) bool {
	if v == "" || len(v) > 100 || v[0] < 'a' || v[0] > 'z' {
		return false
	}
	for _, seg := range identSplit.Split(v, -1) {
		if !identSeg(seg) {
			return false
		}
	}
	return true
}

var identSplit = regexp.MustCompile(`[._-]+`)

func identifier(_ *rules.Engine, v string) bool { return ident(v) }

// identList is a comma-separated list of at most 20 identifiers.
func identList(_ *rules.Engine, v string) bool {
	parts := strings.Split(v, ",")
	if len(parts) > 20 {
		return false
	}
	for _, p := range parts {
		if !ident(p) {
			return false
		}
	}
	return true
}

// knownClass accepts a connector class the rule data has a file for.
func knownClass(eng *rules.Engine, v string) bool {
	if eng == nil {
		return false
	}
	_, ok := eng.KnownClass(v)
	return ok
}

var converters = set(
	"org.apache.kafka.connect.json.JsonConverter",
	"org.apache.kafka.connect.storage.StringConverter",
	"org.apache.kafka.connect.converters.ByteArrayConverter",
	"org.apache.kafka.connect.converters.IntegerConverter",
	"org.apache.kafka.connect.converters.LongConverter",
	"org.apache.kafka.connect.converters.DoubleConverter",
	"io.confluent.connect.avro.AvroConverter",
	"io.confluent.connect.protobuf.ProtobufConverter",
	"io.confluent.connect.json.JsonSchemaConverter",
)

var (
	debeziumFailureModes = set("fail", "warn", "skip", "ignore")
	errorsTolerance      = set("none", "all")
)

// printableShapes is the allowlist: key name to the shape of its values.
//
//nolint:goconst // a list of key names; the repeats are in tests and rule lookups
var printableShapes = map[string]shape{
	// Identity.
	"name":            identifier,
	"connector.class": knownClass,
	"topic.prefix":    identifier, "database.server.name": identifier,
	"slot.name": identifier, "publication.name": identifier,
	"topics":              identList,
	"table.include.list":  identList,
	"schema.include.list": identList,
	"key.converter":       converters, "value.converter": converters,
	"errors.deadletterqueue.topic.name": identifier,

	// Enums.
	"snapshot.mode":    set("always", "initial", "initial_only", "no_data", "never", "when_needed", "configuration_based", "custom"),
	"errors.tolerance": errorsTolerance,
	"lsn.flush.mode":   set("connector", "manual", "connector_and_driver"), "offset.mismatch.strategy": set("no_validation", "validation", "adjust"),
	"event.processing.failure.handling.mode":      debeziumFailureModes,
	"event.deserialization.failure.handling.mode": debeziumFailureModes,
	"event.converting.failure.handling.mode":      debeziumFailureModes,
	"publication.autocreate.mode":                 set("all_tables", "disabled", "filtered", "no_tables"),
	"decimal.handling.mode":                       set("precise", "double", "string", "precise_decimal", "double_decimal", "string_decimal"),
	"insert.mode":                                 set("insert", "upsert", "update"),
	"pk.mode":                                     set("none", "kafka", "record_key", "record_value"),

	// Booleans.
	"errors.log.enable": boolean, "errors.log.include.messages": boolean,
	"errors.deadletterqueue.context.headers.enable": boolean,
	"key.converter.schemas.enable":                  boolean, "value.converter.schemas.enable": boolean,
	"flush.lsn.source": boolean, "slot.drop.on.stop": boolean, "tombstones.on.delete": boolean,
	"include.schema.changes": boolean, "auto.create": boolean, "auto.evolve": boolean,

	// Numbers.
	"tasks.max": number, "poll.interval.ms": number, "max.batch.size": number, "max.queue.size": number,
	"heartbeat.interval.ms": number, "errors.retry.timeout": number, "errors.retry.delay.max.ms": number,
	"errors.deadletterqueue.topic.replication.factor": number,
}

// printable reports whether key's value may be printed. A side that has no
// value (an added or removed key) is printable by definition.
func printable(eng *rules.Engine, key, value string, present bool) bool {
	sh, ok := printableShapes[key]
	if !ok {
		return false
	}
	return !present || sh(eng, value)
}
