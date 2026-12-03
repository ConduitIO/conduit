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

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/lint"
)

// Subject derivation. A connector writes (or reads) schemas under subjects
// the registry-backed converters name; the default TopicNameStrategy names
// them <topic>-key and <topic>-value. Derivation is deliberately narrow: it
// answers only when the config determines the topics and the strategy, and
// otherwise says why it cannot, instead of guessing a subject name that
// would produce a confident but wrong "no drift".

// registryConverters are the converters that talk to a Schema Registry.
var registryConverters = map[string]bool{
	"io.confluent.connect.avro.AvroConverter":         true,
	"io.confluent.connect.protobuf.ProtobufConverter": true,
	"io.confluent.connect.json.JsonSchemaConverter":   true,
}

const (
	keyTopics      = "topics"
	keyTopicPrefix = "topic.prefix"
	postgresClass  = "io.debezium.connector.postgresql.PostgresConnector"
	mysqlClass     = "io.debezium.connector.mysql.MySqlConnector"
	topicStrategy  = "TopicNameStrategy"
)

// literalTable is a Debezium table.include.list entry that names exactly one
// table (schema.table); anything else is a regular expression.
var literalTable = regexp.MustCompile(`^[A-Za-z0-9_$-]+\.[A-Za-z0-9_$-]+$`)

// subject is a derived subject with the config key it came from.
type subject struct {
	Name string
	// Key is the connector config key that determined the topics.
	Key string
}

// derivation is the outcome for one connector. Why is non-empty when part of
// the subjects could not be derived; Subjects holds what could.
type derivation struct {
	Subjects []subject
	Why      []string
}

// lookup reads a key from the connector, then from the worker's defaults.
type lookup struct {
	conn   map[string]kcmigrate.KV
	worker map[string]kcmigrate.KV
}

func (l lookup) get(key string) (string, bool) {
	if kv, ok := l.conn[key]; ok {
		return strings.TrimSpace(kv.Value.Reveal()), true
	}
	if kv, ok := l.worker[key]; ok {
		return strings.TrimSpace(kv.Value.Reveal()), true
	}
	return "", false
}

func deriveSubjects(c kcmigrate.Connector, w *kcmigrate.Worker, scope string) derivation {
	l := lookup{conn: effective(c.Config)}
	if w != nil {
		l.worker = effective(w.Props)
	}
	var d derivation

	topics, topicKey := deriveTopics(c, l, scope, &d)
	if len(topics) == 0 {
		return d
	}
	// A subject is printed, so a topic that is not a plain name is not used.
	for _, t := range topics {
		if !safeValue.MatchString(t) {
			d.Why = append(d.Why, "a topic name has a shape that is not shown, so the subjects were not derived")
			return d
		}
	}
	var sides []string
	for _, side := range []string{"key", "value"} {
		conv, ok := l.get(side + ".converter")
		switch {
		case !ok:
			d.Why = append(d.Why, side+".converter is not set on the connector and no worker file supplies it, so whether it uses a registry is unknown")
			continue
		case !registryConverters[conv]:
			continue // not a registry converter: no subject, nothing to assess
		}
		strategy, _ := l.get(side + ".converter." + side + ".subject.name.strategy")
		if strategy != "" && !strings.HasSuffix(strategy, topicStrategy) {
			d.Why = append(d.Why, side+" subjects use the "+lint.ShownValue(shortName(strategy))+" strategy, which names subjects after record schemas, not topics")
			continue
		}
		sides = append(sides, side)
	}
	for _, t := range topics {
		for _, side := range sides {
			d.Subjects = append(d.Subjects, subject{Name: t + "-" + side, Key: topicKey})
		}
	}
	return d
}

func shortName(class string) string {
	if i := strings.LastIndex(class, "."); i >= 0 {
		return class[i+1:]
	}
	return class
}

// deriveTopics returns the topics the connector reads or writes, and the key
// that names them.
func deriveTopics(c kcmigrate.Connector, l lookup, scope string, d *derivation) ([]string, string) {
	switch {
	case c.Class == postgresClass || c.Class == mysqlClass:
		return debeziumTopics(c, l, d)
	case scope == "sink" || c.Type == "sink" || has(l, "topics") || has(l, "topics.regex"):
		// A sink deserializes with the converter before any transform runs,
		// so a routing transform does not change the subjects it reads.
		if v, ok := l.get("topics"); ok && v != "" {
			return splitList(v), keyTopics
		}
		if has(l, "topics.regex") {
			d.Why = append(d.Why, "topics.regex selects topics by pattern, so the subjects cannot be listed offline")
		} else {
			d.Why = append(d.Why, "the sink sets neither topics nor topics.regex")
		}
		return nil, ""
	default:
		d.Why = append(d.Why, "the topics a "+orUnknown(c.Class)+" source writes cannot be derived from its config")
		return nil, ""
	}
}

func orUnknown(class string) string {
	if class == "" {
		return "connector"
	}
	return lint.ShownValue(class)
}

func has(l lookup, key string) bool {
	v, ok := l.get(key)
	return ok && v != ""
}

func debeziumTopics(c kcmigrate.Connector, l lookup, d *derivation) ([]string, string) {
	// A routing transform renames the topic before the converter runs on a
	// source, so the default names would be wrong.
	if aliases, ok := l.get("transforms"); ok {
		for _, a := range splitList(aliases) {
			if typ, _ := l.get("transforms." + a + ".type"); strings.Contains(typ, "Router") {
				d.Why = append(d.Why, "the transform "+lint.ShownValue(a)+" ("+lint.ShownValue(shortName(typ))+") can rename topics, so the subjects cannot be derived offline")
				return nil, ""
			}
		}
	}
	if has(l, "topic.naming.strategy") {
		d.Why = append(d.Why, "topic.naming.strategy is set, so topic names are not the defaults")
		return nil, ""
	}
	prefix, ok := l.get("topic.prefix")
	key := keyTopicPrefix
	if !ok || prefix == "" {
		prefix, ok = l.get("database.server.name") // the legacy name
		key = "database.server.name"
	}
	if !ok || prefix == "" {
		d.Why = append(d.Why, "no topic.prefix, so the topic names are unknown")
		return nil, ""
	}
	list, ok := l.get("table.include.list")
	if !ok || list == "" {
		d.Why = append(d.Why, "table.include.list is not set, so the connector captures every table and the topics cannot be listed offline")
		return nil, ""
	}
	var topics []string
	for _, t := range splitList(list) {
		if !literalTable.MatchString(t) {
			d.Why = append(d.Why, "a table.include.list entry is a pattern, so the topics cannot be listed offline")
			return nil, ""
		}
		topics = append(topics, prefix+"."+t)
	}
	return topics, key
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
