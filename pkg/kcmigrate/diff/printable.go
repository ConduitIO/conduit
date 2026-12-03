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

import "regexp"

// printableKeys is the only set of config keys whose values kc diff prints.
// Each is matched by exact name; no prefix, pattern or rule-data lookup ever
// adds to it. Every entry is a boolean, an enum, a number, a class name, or
// a topic, table or slot identifier: a value that cannot carry a credential.
// A key that can (anything with a URL, a path, a header, a script, free text,
// a key store, a driver or a transform option) must not be added; the
// allowlist test rejects the known-dangerous prefixes and secret-looking
// names.
//
//nolint:goconst // a list of key names; the repeats are test inputs
var printableKeys = map[string]bool{
	// Identity.
	"name": true, "connector.class": true, "topic.prefix": true, "database.server.name": true,
	"slot.name": true, "publication.name": true, "topics": true,
	"table.include.list": true, "schema.include.list": true,
	"key.converter": true, "value.converter": true,
	// Enums and booleans.
	"snapshot.mode": true, "errors.tolerance": true, "errors.log.enable": true,
	"errors.log.include.messages": true, "errors.deadletterqueue.context.headers.enable": true,
	"errors.deadletterqueue.topic.name":           true,
	"key.converter.schemas.enable":                true,
	"value.converter.schemas.enable":              true,
	"lsn.flush.mode":                              true,
	"flush.lsn.source":                            true,
	"slot.drop.on.stop":                           true,
	"offset.mismatch.strategy":                    true,
	"event.processing.failure.handling.mode":      true,
	"event.deserialization.failure.handling.mode": true,
	"event.converting.failure.handling.mode":      true,
	"publication.autocreate.mode":                 true,
	"decimal.handling.mode":                       true,
	"tombstones.on.delete":                        true,
	"include.schema.changes":                      true,
	"insert.mode":                                 true,
	"pk.mode":                                     true,
	"auto.create":                                 true,
	"auto.evolve":                                 true,
	// Numbers.
	"tasks.max": true, "poll.interval.ms": true, "max.batch.size": true, "max.queue.size": true,
	"heartbeat.interval.ms": true, "errors.retry.timeout": true, "errors.retry.delay.max.ms": true,
	"errors.deadletterqueue.topic.replication.factor": true,
}

// safeValue is the shape every printed value must also have: a short run of
// letters, digits and . _ , * : - only. A URL, a path, a header, a PEM block,
// JSON or a token contains characters outside it (/ @ = space { " \n) and is
// not printed even under an allowlisted key.
var safeValue = regexp.MustCompile(`^[A-Za-z0-9._,*:-]{0,200}$`)

// printable reports whether key's value may be printed. A side that has no
// value (an added or removed key) is printable by definition.
func printable(key, value string, present bool) bool {
	if !printableKeys[key] {
		return false
	}
	return !present || safeValue.MatchString(value)
}
