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

package migrate

import (
	"regexp"
	"strings"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// esClass is the Confluent Elasticsearch sink connector class.
const esClass = "io.confluent.connect.elasticsearch.ElasticsearchSinkConnector"

// Rules of the Elasticsearch sink's notes, as the report carries them in
// Note.Rule. The first two report a silent change of what is stored (a merge
// where Kafka Connect replaced the document, document ids that differ), so
// they are in NamedAcceptanceRules: --accept-gaps alone does not accept them.
const (
	esRuleWriteMethod = "elasticsearch-sink/notes/write-method"
	esRuleKeyID       = "elasticsearch-sink/notes/key-id"
	esRuleIndexName   = "elasticsearch-sink/notes/index-name"
)

// esSafeIndex is a topic name that Elasticsearch accepts verbatim as an index
// name, and that Kafka Connect therefore has no reason to rewrite: lowercase
// letters, digits, dot, underscore and hyphen, not starting with a symbol.
var esSafeIndex = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// esNotes returns the connector-level notes of an Elasticsearch sink that
// depend on several keys (and on the worker's converter), which a key rule
// cannot express.
func esNotes(cl rules.Classified, worker []rules.Decision) []kcmigrate.Note {
	if cl.Rules == nil || cl.Rules.Class != esClass {
		return nil
	}
	var out []kcmigrate.Note
	if n, ok := esWriteMethodNote(cl.Decisions); ok {
		out = append(out, n)
	}
	if n, ok := esKeyIDNote(cl.Decisions, worker); ok {
		out = append(out, n)
	}
	if n, ok := esIndexNameNote(cl.Decisions); ok {
		out = append(out, n)
	}
	return out
}

// esWriteMethodNote: write.method INSERT (also the default) replaces the whole
// document in Kafka Connect (Confluent configuration reference, "write.method"),
// while the elasticsearch destination always sends an update with
// doc_as_upsert, which merges the record into the stored document. A field
// removed from a record stays in the stored document: stored data silently
// differs (invariant 6). UPSERT merges in both.
func esWriteMethodNote(ds []rules.Decision) (kcmigrate.Note, bool) {
	v, ok := lastValue(ds, "write.method")
	what := "write.method is absent, so Kafka Connect uses INSERT"
	switch {
	case ok && strings.EqualFold(v, "upsert"):
		return kcmigrate.Note{}, false
	case ok && strings.EqualFold(v, "insert"):
		what = "write.method is INSERT"
	case ok:
		return kcmigrate.Note{}, false // another value: the key's own entry blocks
	}
	// The destination has no replace mode: every write is an update with
	// doc_as_upsert (internal/elasticsearch/v5..v8/client.go, v0.6.1) and its
	// spec has no setting that changes that, so there is nothing to translate
	// INSERT to. The code is this note's own, so naming it accepts nothing else.
	code := kcmigrate.CodeWriteMethodDiffers.Reason()
	return kcmigrate.Note{
		Code: code, Blocking: true, Rule: esRuleWriteMethod,
		Reason: what + ", which replaces the whole document with the record value. The elasticsearch destination has no replace mode: it always writes an update with doc_as_upsert, which merges the record into the stored document, so a field a later record no longer has stays in the stored document.",
		Fix:    "Set write.method=upsert on the Kafka Connect connector (it merges the same way) and re-run migrate; or accept the difference with --accept-gaps --accept-gap-code " + code + ".",
	}, true
}

// esKeyIDNote: the document id. Kafka Connect forms it from the converted
// record key (key.ignore=false) or from topic+partition+offset
// (key.ignore=true). The elasticsearch destination uses the raw key bytes
// (destination.go, string(record.Key.Bytes()) in v0.6.1) and a generated id
// for a keyless record. Only a StringConverter key is the same text in both.
// Documents land under new ids next to the old ones, so later updates and
// deletes miss them: stored data silently differs (invariant 6).
func esKeyIDNote(connector, worker []rules.Decision) (kcmigrate.Note, bool) {
	ignore, set := lastValue(connector, "key.ignore")
	var reason string
	if set && strings.EqualFold(ignore, "true") {
		reason = "key.ignore is true, so Kafka Connect names each document topic+partition+offset. The elasticsearch destination names it after the record key, and writes a keyless record under a generated id, so a replayed keyless record is stored twice."
	} else {
		conv := effectiveConverter(connector, worker, "key")
		if conv.class == stringConverter {
			return kcmigrate.Note{}, false
		}
		which := "key.converter is " + conv.class
		if conv.class == "" {
			which = "key.converter is not set on the connector or the worker"
		}
		reason = "Kafka Connect names each document after the converted record key. " + which + ", so the key bytes are not the text Kafka Connect used (a JSON key keeps its JSON encoding, an Avro or Protobuf key keeps its framing and binary form), and the elasticsearch destination names the document after the raw key bytes. Documents would be stored under new ids next to the old ones, and later updates and deletes would miss them."
	}
	return kcmigrate.Note{
		Code: kcmigrate.CodeDocumentIDDiffers.Reason(), Blocking: true, Rule: esRuleKeyID,
		Reason: reason,
		Fix:    "Use a StringConverter for the key on the Kafka Connect connector and re-run, or accept the new document ids with --accept-gaps --accept-gap-code " + kcmigrate.CodeDocumentIDDiffers.Reason() + ".",
	}, true
}

// esIndexNameNote: Kafka Connect names the index after the topic and the
// design document says it lowercases the name and replaces characters
// Elasticsearch rejects in index names; the elasticsearch destination's
// default index is the collection, which the Kafka source sets to the topic
// verbatim. A topic that is not already a valid index name would be written
// under a different name (or refused by Elasticsearch). Not verified against
// the connector source.
func esIndexNameNote(ds []rules.Decision) (kcmigrate.Note, bool) {
	list, ok := lastValue(ds, "topics")
	if !ok {
		return kcmigrate.Note{}, false // topics.regex or none: the key's own entry blocks
	}
	var bad []string
	for _, t := range strings.Split(list, ",") {
		if t = strings.TrimSpace(t); t != "" && !esSafeIndex.MatchString(t) && !rules.IsReference(t) {
			bad = append(bad, t)
		}
	}
	if len(bad) == 0 {
		return kcmigrate.Note{}, false
	}
	if len(bad) > 5 {
		bad = append(bad[:5], "...")
	}
	return kcmigrate.Note{
		Code: kcmigrate.CodeOutputShapeDiffers.Reason(), Blocking: true, Rule: esRuleIndexName,
		Reason: "Kafka Connect derives the index name from the topic and rewrites a name that is not a valid index name (uppercase letters, characters Elasticsearch rejects); the elasticsearch destination uses the topic name verbatim. These topics are not valid index names as written: " + strings.Join(bad, ", ") + ".",
		Fix:    "Set the destination's index setting in the generated pipeline to the index name your data is in, or rename the topic, then accept the difference with --accept-gaps.",
	}, true
}
