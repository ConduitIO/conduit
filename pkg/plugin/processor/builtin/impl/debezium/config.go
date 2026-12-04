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

//go:generate paramgen -output=config_paramgen.go encodeConfig

package debezium

import (
	"context"

	"github.com/conduitio/conduit-commons/config"
	sdk "github.com/conduitio/conduit-processor-sdk"
)

// Compat values, matching the Postgres source's debezium.compat boundaries.
const (
	Compat26 = "2.6"
	Compat35 = "3.5"
)

// Converter names.
const (
	converterJSON = "json"
	converterAvro = "avro"
)

// Decimal formats of the JsonConverter (json.decimal.format).
const (
	decimalBase64  = "BASE64"
	decimalNumeric = "NUMERIC"
)

// config is the debezium.encode processor configuration.
type encodeConfig struct {
	// KeyConverter selects the key converter ("json" or "avro").
	//
	// "avro" is the Confluent AvroConverter against a Confluent Schema Registry
	// (the engine's --schema-registry.type must be confluent) and is the
	// default, as in the design.
	KeyConverter string `json:"key.converter" default:"avro" validate:"inclusion=json|avro"`
	// ValueConverter selects the value converter ("json" or "avro").
	ValueConverter string `json:"value.converter" default:"avro" validate:"inclusion=json|avro"`
	// KeySchemasEnable mirrors key.converter.schemas.enable: when true the
	// JsonConverter includes the schema next to the key payload.
	KeySchemasEnable bool `json:"key.json.schemas.enable" default:"true"`
	// ValueSchemasEnable mirrors value.converter.schemas.enable: when true the
	// JsonConverter includes the schema next to the value payload.
	ValueSchemasEnable bool `json:"value.json.schemas.enable" default:"true"`
	// DecimalFormat mirrors decimal.format: "BASE64" writes the unscaled
	// decimal as base64, "NUMERIC" as a JSON number.
	DecimalFormat string `json:"json.decimal.format" default:"BASE64" validate:"inclusion=BASE64|NUMERIC"`
	// TombstonesOnDelete mirrors tombstones.on.delete: a delete expands into a
	// delete event followed by a tombstone (same key, null value).
	TombstonesOnDelete bool `json:"tombstones.on.delete" default:"true"`
	// Compat selects the Debezium source-schema shape (the snapshot enum's
	// allowed list, the source schema .version, and the origin/origin_lsn
	// fields). It must match the source's debezium.compat. Only "2.6" and "3.5"
	// are supported, and the value is checked in Configure (not by an inclusion
	// tag) so a refusal carries the code debezium.config_invalid and a reason.
	Compat string `json:"debezium.compat" default:"3.5"`
	// ExtendedHeaders mirrors extended.headers.enabled: the four
	// __debezium.context.* headers on every table message. Debezium 3.3 and
	// later turn it on by default, so the migration tooling sets it explicitly
	// from the connector config (true for 3.3 and later); a hand-written
	// pipeline gets the design's default, false (issue #3384).
	ExtendedHeaders bool `json:"debezium.extended.headers.enabled" default:"false"`
	// HeaderConverter mirrors header.converter, which serializes the
	// __debezium.newkey / __debezium.oldkey and context header values. Only
	// SimpleHeaderConverter, the default, is verified against real Debezium;
	// StringConverter and JsonConverter would produce other bytes and are
	// rejected instead of guessed.
	HeaderConverter string `json:"header.converter" default:"SimpleHeaderConverter" validate:"inclusion=SimpleHeaderConverter"`

	// KeySubjectStrategy and ValueSubjectStrategy mirror key.subject.name.strategy
	// and value.subject.name.strategy (Avro only).
	KeySubjectStrategy string `json:"schema.subject.name.strategy.key" default:"TopicNameStrategy" validate:"inclusion=TopicNameStrategy|RecordNameStrategy|TopicRecordNameStrategy"`
	// ValueSubjectStrategy is the value counterpart of KeySubjectStrategy.
	ValueSubjectStrategy string `json:"schema.subject.name.strategy.value" default:"TopicNameStrategy" validate:"inclusion=TopicNameStrategy|RecordNameStrategy|TopicRecordNameStrategy"`
	// AutoRegister mirrors auto.register.schemas. false is supported only
	// together with schema.use.latest: the registry client has no lookup of an
	// existing schema by its text.
	AutoRegister bool `json:"schema.auto.register" default:"true"`
	// UseLatest mirrors use.latest.version: instead of registering, the
	// subject's latest registered schema is looked up and its ID used. The
	// latest schema must equal the one Debezium would register for the record;
	// a different one fails the record with debezium.latest_schema_mismatch
	// (converting the data to an arbitrary registered schema is not
	// supported).
	UseLatest bool `json:"schema.use.latest" default:"false"`
	// LatestCacheTTLSeconds mirrors latest.cache.ttl.sec: how long a looked-up
	// latest schema is kept. -1 (the default) never refreshes, 0 asks the
	// registry for every record.
	LatestCacheTTLSeconds int `json:"schema.latest.cache.ttl.sec" default:"-1"`
	// AvroConnectMetaData mirrors connect.meta.data. Only true is supported.
	AvroConnectMetaData bool `json:"avro.connect.meta.data" default:"true"`
	// AvroEnhancedSchemaSupport mirrors enhanced.avro.schema.support. Only
	// false is supported.
	AvroEnhancedSchemaSupport bool `json:"avro.enhanced.schema.support" default:"false"`
	// AvroScrubInvalidNames mirrors scrub.invalid.names. Only false is
	// supported: an invalid name fails with debezium.invalid_name.
	AvroScrubInvalidNames bool `json:"avro.scrub.invalid.names" default:"false"`

	// avro is the Avro serializer, set by Configure when a converter is avro.
	avro *avroSerializer
	// runID identifies this processor run in the context headers.
	runID string
}

func parseConfig(ctx context.Context, c config.Config) (encodeConfig, error) {
	cfg := encodeConfig{}
	err := sdk.ParseConfig(ctx, c, &cfg, cfg.Parameters())
	if err != nil {
		return encodeConfig{}, err
	}
	return cfg, nil
}
