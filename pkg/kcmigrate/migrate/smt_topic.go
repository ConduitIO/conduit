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
	"strconv"

	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// pgTopicPart is what Debezium keeps unchanged in a topic name segment:
// ASCII letters, digits, '.', '_' and '-' (it replaces any other character
// with '_', which the template does not model).
var pgTopicPart = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Debezium topic settings that change the topic name.
const (
	keyTopicDelimiter      = "topic.delimiter"
	keyTopicNamingStrategy = "topic.naming.strategy"
)

// pgCollection is the bare table name the Postgres source writes to
// opencdc.collection for every table of its tables setting, in snapshot and
// in CDC records alike (pgTables accepts only these names). A record of any
// other table carries <schema>.<table> (conduit-connector-postgres v0.24.1,
// source/logrepl/handler.go tableName: a table the tables setting does not
// name, which only a publication wider than the setting streams, or a table
// renamed while the pipeline runs).
const pgCollection = `^[a-z0-9_]+$`

// postgresTopic returns the template of the topic Kafka Connect gives a
// record of a Debezium Postgres connector, <topic.prefix>.<schema>.<table>
// with the default topic.delimiter and naming strategy, built from the
// record's opencdc.collection; or, when it cannot be derived exactly, why not.
// guard is a condition that is true for a record whose collection is not a
// bare table name of the tables setting, whose Kafka Connect topic the
// template would get wrong (design, "Topic expression"; the SMT pass fails
// such a record when a transform reads the topic).
func postgresTopic(plan *emit.Plan, ds []rules.Decision) (topic, why, guard string) {
	schema, ok := plan.PostgresSchema()
	if !ok {
		return "", "The Debezium Postgres topic is <topic.prefix>.<schema>.<table>, and migrate knows the schema only from a translated table.include.list (every table in one schema).", ""
	}
	prefix, ok := lastValue(ds, "topic.prefix")
	switch {
	case !ok || prefix == "":
		return "", "topic.prefix is not set, so the Debezium Postgres topic <topic.prefix>.<schema>.<table> is unknown.", ""
	case rules.IsReference(prefix) || !pgTopicPart.MatchString(prefix):
		return "", "topic.prefix is a config-provider reference or holds a character Debezium rewrites in topic names, so the Debezium Postgres topic is not known exactly.", ""
	}
	for _, k := range []string{keyTopicDelimiter, keyTopicNamingStrategy} {
		if _, set := lastValue(ds, k); set {
			return "", k + " is set, and migrate derives the Debezium Postgres topic only with its default.", ""
		}
	}
	coll := `(index .Metadata "opencdc.collection")`
	return `{{ printf ` + strconv.Quote(prefix+"."+schema+".%s") + ` ` + coll + ` }}`, "",
		`not (regexMatch ` + strconv.Quote(pgCollection) + ` ` + coll + `)`
}

// postgresTopicGuardMessage is the message of the error processor that
// carries the guard.
const postgresTopicGuardMessage = "The record's opencdc.collection is not the bare name of a table in the tables setting, " +
	"so it comes from a table Debezium would not have captured (a publication wider than tables, or a table renamed while running), and the topic Kafka Connect gives it is unknown."
