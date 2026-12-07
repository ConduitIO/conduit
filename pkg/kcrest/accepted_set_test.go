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

package kcrest

import (
	"net/http"
	"testing"

	"github.com/goccy/go-json"
	"github.com/matryer/is"
)

const (
	byteArray = "org.apache.kafka.connect.converters.ByteArrayConverter"
	boolFalse = "false"
	boolTrue  = "true"
)

// acceptedSetCases is the best config each real connector class can be given
// through POST /connectors (no worker file, secrets as references, the Kafka
// bootstrap servers set by an override, the one converter migrate translates),
// and a finding that blocks it. The configs are meant to be as clean as a
// config of the class can be; a few still carry an unsupported key of their own
// (the JDBC source's table.whitelist, the S3 sink's ByteArrayFormat), which does
// not change the class-level blocker the row asserts.
//
// A create is accepted only when migrate translates the config with no blocking
// finding, and no real class does today: the Debezium MySQL, JDBC source, S3
// sink and MirrorMaker source classes carry a blocking note whatever the config
// says, the Elasticsearch sink needs the cluster version no Kafka Connect key
// gives, the JDBC sink blocks every combination of its modes (see
// TestCreate_JDBCSinkIsBlockedForEveryModeCombination), and the Debezium
// Postgres class always has the blocking notes for where its pipeline starts
// and for the Debezium version. GET /connector-plugins lists a class when migrate has
// rules for it, not when a create of it can succeed. This table is that fact
// in code; the v0.23 release notes and docs/operations/kafka-connect-rest-api.md
// state it, and must change with it.
var acceptedSetCases = []struct {
	name, class string
	cfg         map[string]string
	// blocker is a code the translation of this config carries. Empty for the
	// Debezium Postgres class, whose findings are the subject of #3682 and
	// #3683 and change with its rules (it is refused whatever they are).
	blocker string
}{
	{"debezium postgres", "io.debezium.connector.postgresql.PostgresConnector", map[string]string{
		"database.hostname": "pg.internal", "database.port": "5432", "database.user": "u", "database.password": "${file:/s:p}",
		"database.dbname": "shop", "plugin.name": "pgoutput", "topic.prefix": "shop", "table.include.list": "public.orders",
		"key.converter": "org.apache.kafka.connect.json.JsonConverter", "value.converter": "org.apache.kafka.connect.json.JsonConverter",
		"producer.override.bootstrap.servers": "kafka:9092",
	}, ""},
	{"debezium mysql", "io.debezium.connector.mysql.MySqlConnector", map[string]string{
		"database.hostname": "mysql.internal", "database.port": "3306", "database.user": "u", "database.password": "${file:/s:p}",
		"database.server.id": "184054", "topic.prefix": "shop", "database.include.list": "shop", "table.include.list": "shop.orders",
		"key.converter": byteArray, "value.converter": byteArray, "producer.override.bootstrap.servers": "kafka:9092",
	}, "kc.output_shape_differs"},
	{"jdbc source", "io.confluent.connect.jdbc.JdbcSourceConnector", map[string]string{
		"connection.url": "jdbc:postgresql://db.internal:5432/src", "connection.user": "u", "connection.password": "${file:/s:p}",
		"mode": "incrementing", "incrementing.column.name": "id", "table.whitelist": "orders", "topic.prefix": "pg-",
		"key.converter": byteArray, "value.converter": byteArray, "producer.override.bootstrap.servers": "kafka:9092",
	}, "kc.output_shape_differs"},
	{"jdbc sink", "io.confluent.connect.jdbc.JdbcSinkConnector", map[string]string{
		"topics": "orders", "connection.url": "jdbc:postgresql://db.internal:5432/sinkdb", "connection.user": "u",
		"connection.password": "${file:/s:p}", "insert.mode": "insert", "pk.mode": "none", "auto.create": boolFalse,
		"table.name.format": "orders", "key.converter": byteArray, "value.converter": byteArray,
		"consumer.override.bootstrap.servers": "kafka:9092",
	}, "kc.default_differs"},
	{"elasticsearch sink", "io.confluent.connect.elasticsearch.ElasticsearchSinkConnector", map[string]string{
		"topics": "orders", "connection.url": "http://es.internal:9200", "key.ignore": boolFalse, "schema.ignore": boolTrue,
		"write.method": "upsert", "behavior.on.null.values": "delete", "key.converter": byteArray, "value.converter": byteArray,
		"consumer.override.bootstrap.servers": "kafka:9092",
	}, "kc.setting_required"},
	{"s3 sink", "io.confluent.connect.s3.S3SinkConnector", map[string]string{
		"topics": "orders", "s3.bucket.name": "b", "s3.region": "us-east-1", "storage.class": "io.confluent.connect.s3.storage.S3Storage",
		"format.class": "io.confluent.connect.s3.format.bytearray.ByteArrayFormat", "flush.size": "100",
		"key.converter": byteArray, "value.converter": byteArray, "consumer.override.bootstrap.servers": "kafka:9092",
	}, "kc.output_shape_differs"},
	{"mirror source", "org.apache.kafka.connect.mirror.MirrorSourceConnector", map[string]string{
		"source.cluster.alias": "a", "target.cluster.alias": "b", "source.cluster.bootstrap.servers": "src:9092",
		"target.cluster.bootstrap.servers": "dst:9092", "topics": "orders", "key.converter": byteArray, "value.converter": byteArray,
	}, "kc.offsets_not_migrated"},
}

// TestCreate_NoRealClassIsAcceptedToday: every real connector class that
// GET /connector-plugins lists is refused with kc.rest.translation_blocked, for
// the best config it can be given. When a class starts to translate cleanly
// this test fails; update it, and the release notes and the REST runbook, which
// say which classes a create accepts.
func TestCreate_NoRealClassIsAcceptedToday(t *testing.T) {
	h := newHarness(t, rulesBuiltin(t), nil)
	listed := map[string]bool{}
	w := h.send(http.MethodGet, "/connector-plugins", nil)
	var plugins []pluginInfo
	is.New(t).NoErr(json.Unmarshal(w.Body.Bytes(), &plugins))
	for _, p := range plugins {
		listed[p.Class] = true
	}
	// Every listed class has a row. A class that gets a rule file later is
	// listed and never posted otherwise, and the claim that no listed class is
	// accepted would go stale without a failure.
	rows := map[string]bool{}
	for _, tt := range acceptedSetCases {
		rows[tt.class] = true
	}
	for class := range listed {
		if !rows[class] {
			t.Fatalf("GET /connector-plugins lists %s, which has no row in acceptedSetCases: post its best config and name what blocks it", class)
		}
	}
	for class := range rows {
		if !listed[class] {
			t.Fatalf("acceptedSetCases has a row for %s, which GET /connector-plugins does not list", class)
		}
	}
	for _, tt := range acceptedSetCases {
		t.Run(tt.name, func(t *testing.T) {
			is := is.New(t)
			is.True(listed[tt.class]) // listed: migrate has rules for it
			cfg := map[string]string{"connector.class": tt.class, "tasks.max": "1"}
			for k, v := range tt.cfg {
				cfg[k] = v
			}
			w := h.post("probe", cfg)
			is.Equal(w.Code, http.StatusBadRequest) // ... and a create of it is refused
			var b struct {
				errorBody
				Report []blockingFinding `json:"report"`
			}
			is.NoErr(json.Unmarshal(w.Body.Bytes(), &b))
			// Refused either way: blocked outright, or blocked only by gaps a
			// Conduit-Accept-Gap-Codes header could accept by name (the JDBC sink).
			is.True(b.ConduitCode == "kc.rest.translation_blocked" || b.ConduitCode == "kc.rest.gap_acceptance_required")
			is.True(len(b.Report) > 0)
			if tt.blocker == "" {
				return
			}
			var found bool
			for _, f := range b.Report {
				found = found || f.Code == tt.blocker
			}
			if !found {
				t.Fatalf("the class's blocking finding %s is not in the report: %+v", tt.blocker, b.Report)
			}
		})
	}
	// Nothing was created by any of the refusals.
	recs, err := NewStore(h.db).List(t.Context())
	is.New(t).NoErr(err)
	is.New(t).Equal(len(recs), 0)
}

// The classes with no pipeline (MirrorMaker's heartbeat and checkpoint
// connectors) and a class migrate has no rules for are refused as unsupported,
// before any translation.
func TestCreate_ClassesWithoutRulesAreUnsupported(t *testing.T) {
	h := newHarness(t, rulesBuiltin(t), nil)
	for _, class := range []string{
		"org.apache.kafka.connect.mirror.MirrorHeartbeatConnector",
		"org.apache.kafka.connect.mirror.MirrorCheckpointConnector",
		"io.aiven.kafka.connect.opensearch.OpensearchSinkConnector",
		"io.debezium.connector.jdbc.JdbcSinkConnector",
	} {
		w := h.post("x", map[string]string{"connector.class": class})
		is.New(t).Equal(w.Code, http.StatusBadRequest)
		is.New(t).Equal(decode[errorBody](t, w).ConduitCode, "kc.connector_class_unsupported")
	}
}

// Every combination of the JDBC sink's insert.mode, pk.mode and delete.enabled
// on both dialects is refused: a tombstone either fails Kafka Connect's task or
// deletes a row (kc.default_differs, kc.delivery_semantics_differ), and
// migrate does not reproduce either, so the sink has no config a create
// accepts.
func TestCreate_JDBCSinkIsBlockedForEveryModeCombination(t *testing.T) {
	h := newHarness(t, rulesBuiltin(t), nil)
	n := 0
	for _, dialect := range []string{"postgresql", "mysql"} {
		for _, insert := range []string{"insert", "upsert", "update"} {
			for _, pk := range []string{"none", "record_key", "record_value", "kafka"} {
				for _, del := range []string{"", boolTrue, boolFalse} {
					cfg := map[string]string{
						"connector.class": "io.confluent.connect.jdbc.JdbcSinkConnector", "tasks.max": "1", "topics": "orders",
						"connection.url": "jdbc:" + dialect + "://db.internal:5432/sinkdb", "connection.user": "u",
						"connection.password": "${file:/s:p}", "insert.mode": insert, "pk.mode": pk, "auto.create": boolFalse,
						"table.name.format": "orders", "key.converter": byteArray, "value.converter": byteArray,
						"consumer.override.bootstrap.servers": "kafka:9092",
					}
					if pk == "record_key" || pk == "record_value" {
						cfg["pk.fields"] = "id"
					}
					if del != "" {
						cfg["delete.enabled"] = del
					}
					w := h.post("probe", cfg)
					if w.Code == http.StatusCreated {
						t.Fatalf("a JDBC sink config was accepted: %v", cfg)
					}
					n++
				}
			}
		}
	}
	is.New(t).Equal(n, 72)
}
