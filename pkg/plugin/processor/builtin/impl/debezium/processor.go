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
	"context"
	"time"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/lang"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/schemaregistry"
	"github.com/google/uuid"
)

// Processor is the debezium.encode built-in processor. It turns one
// Debezium-mode record (typed values, debezium.* metadata, an in-record
// descriptor) into the converter bytes and the message plan Debezium would
// have produced for that WAL change, and writes the plan into Payload.After
// with kafka.messages.version=1 for the Kafka destination.
type Processor struct {
	sdk.UnimplementedProcessor

	logger   log.CtxLogger
	cfg      encodeConfig
	registry schemaregistry.Registry
	// now returns the encode wall clock (D1: the envelope timestamps are
	// volatile). Tests replace it to make output deterministic.
	now func() time.Time
}

// NewProcessor returns a debezium.encode processor.
func NewProcessor(logger log.CtxLogger) *Processor {
	return &Processor{logger: logger, now: time.Now}
}

// SetSchemaRegistry hands the engine's schema registry to the processor. It is
// used only by the Avro converter, which needs a Confluent registry.
func (p *Processor) SetSchemaRegistry(r schemaregistry.Registry) {
	p.registry = r
}

// configureAvro validates the Avro settings and builds the serializer when a
// converter is avro. Settings the encoder does not implement are refused, not
// ignored (invariant 6).
func (p *Processor) configureAvro(cfg *encodeConfig) error {
	if cfg.KeyConverter != converterAvro && cfg.ValueConverter != converterAvro {
		return nil
	}
	refuse := func(path, why, fix string) error {
		e := conduiterr.New(CodeConfigInvalid, path+": "+why)
		e.ConfigPath = path
		e.Suggestion = fix
		return e
	}
	switch {
	case !cfg.AutoRegister && !cfg.UseLatest:
		return refuse("schema.auto.register", "false is supported only with schema.use.latest=true: the registry client cannot look up an existing schema by its text", "Set schema.use.latest to true, or leave schema.auto.register at true; registering a schema the registry already holds returns its existing ID.")
	case cfg.LatestCacheTTLSeconds < -1:
		return refuse("schema.latest.cache.ttl.sec", "must be -1 (never refresh), 0 (always ask) or positive", "Use -1, 0 or a number of seconds.")
	case !cfg.AvroConnectMetaData:
		return refuse("avro.connect.meta.data", "false is not supported: the connect.* schema properties are not removable yet", "Leave avro.connect.meta.data at true, as Debezium's Avro converter does by default.")
	case cfg.AvroEnhancedSchemaSupport:
		return refuse("avro.enhanced.schema.support", "true is not supported: enums and unions are not mapped", "Leave avro.enhanced.schema.support at false.")
	case cfg.AvroScrubInvalidNames:
		return refuse("avro.scrub.invalid.names", "true is not supported: a name that is not a valid Avro name fails with debezium.invalid_name", "Leave avro.scrub.invalid.names at false and use valid names (or the source's schema.name.adjustment.mode).")
	}
	reg, ok := p.registry.(schemaRegisterer)
	var latest schemaLatestGetter
	if cfg.UseLatest {
		latest, ok = p.registry.(schemaLatestGetter)
	}
	if !ok {
		e := conduiterr.New(CodeRegistryNotConfluent, "the Avro converter needs a Confluent Schema Registry, and the engine's schema registry is not one")
		e.ConfigPath = "key.converter"
		e.Suggestion = "Start Conduit with --schema-registry.type=confluent pointed at the registry the consumers use, or set key.converter and value.converter to json."
		return e
	}
	cfg.avro = newAvroSerializer(reg, cfg.KeySubjectStrategy, cfg.ValueSubjectStrategy)
	if cfg.UseLatest {
		cfg.avro.useLatest(latest, time.Duration(cfg.LatestCacheTTLSeconds)*time.Second)
	}
	return nil
}

// Specification returns the processor specification.
func (p *Processor) Specification() (sdk.Specification, error) {
	return sdk.Specification{
		Name:    "debezium.encode",
		Summary: "Encodes a Debezium-mode Postgres CDC record into the Debezium envelope and message plan.",
		Description: `Turns one record from the Postgres source's Debezium mode (debezium.enabled=true)
into the messages Debezium would have produced: the before/after envelope, the source block, the
operation and tombstone semantics. A delete expands into a delete event plus a tombstone, and a
primary-key change expands into delete, tombstone and create.

The result is a message plan in Payload.After (kafka.messages.version=1) that the Kafka destination
writes as one acknowledged unit. Keys and values are serialized with the Confluent Avro converter (the default,
which needs a Confluent Schema Registry) or the JsonConverter. Run this processor last, directly before the Kafka destination.`,
		Version:    "v0.1.0",
		Author:     "ConduitIO",
		Parameters: encodeConfig{}.Parameters(),
	}, nil
}

// Configure parses and validates the processor settings.
func (p *Processor) Configure(ctx context.Context, c config.Config) error {
	cfg, err := parseConfig(ctx, c)
	if err != nil {
		return cerrors.Errorf("invalid config: %w", err)
	}
	if err := checkCompat(cfg.Compat); err != nil {
		return err
	}
	if err := p.configureAvro(&cfg); err != nil {
		return err
	}
	if cfg.ExtendedHeaders {
		id, err := uuid.NewV7()
		if err != nil {
			return cerrors.Errorf("failed generating the run id: %w", err)
		}
		cfg.runID = id.String()
	}
	p.cfg = cfg
	return nil
}

// Process encodes each record into its message plan.
func (p *Processor) Process(ctx context.Context, records []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, 0, len(records))
	for _, rec := range records {
		proc, err := p.processRecord(ctx, rec)
		if err != nil {
			out = append(out, sdk.ErrorRecord{Error: err})
			continue
		}
		out = append(out, proc)
	}
	return out
}

func (p *Processor) processRecord(ctx context.Context, rec opencdc.Record) (sdk.ProcessedRecord, error) {
	// A logical decoding message has no per-table descriptor.
	var d *descriptor
	if rec.Metadata[metaOp] != "m" {
		var err error
		if d, err = parseDescriptor(rec.Metadata[metaDescriptor]); err != nil {
			return nil, err
		}
	}

	msgs, err := expandPlan(ctx, rec, d, p.cfg, p.now)
	if err != nil {
		return nil, err
	}

	frameBytes, err := encodeFrame(msgs)
	if err != nil {
		return nil, cerrors.Errorf("failed encoding message plan: %w", err)
	}

	rec.Payload.Before = nil
	rec.Payload.After = opencdc.RawData(frameBytes)
	if rec.Metadata == nil {
		rec.Metadata = opencdc.Metadata{}
	}
	rec.Metadata[metaPlanVersion] = planVersion
	return sdk.SingleRecord(rec), nil
}

// MiddlewareOptions turns the SDK's schema middleware off. The source's Debezium
// mode carries its own Connect descriptor in the record and turns schema
// extraction off, and the plan this processor writes into Payload.After is a
// frame, not a row: the middleware decoding the key and payload on the way in,
// or encoding the frame against a payload schema on the way out, would corrupt
// the message bytes (invariant 6).
func (*Processor) MiddlewareOptions() []sdk.ProcessorMiddlewareOption {
	return []sdk.ProcessorMiddlewareOption{
		sdk.ProcessorWithSchemaEncodeConfig{
			PayloadEnabled: lang.Ptr(false),
			KeyEnabled:     lang.Ptr(false),
		},
		sdk.ProcessorWithSchemaDecodeConfig{
			PayloadEnabled: lang.Ptr(false),
			KeyEnabled:     lang.Ptr(false),
		},
	}
}

// Teardown is a no-op.
func (p *Processor) Teardown(context.Context) error {
	return nil
}

// checkCompat refuses a debezium.compat value other than the two with a
// capture behind them, naming why for the two the design lists.
func checkCompat(compat string) error {
	if compat == Compat26 || compat == Compat35 {
		return nil
	}
	reason := "is not a supported Debezium compat level"
	switch compat {
	case "3.0.5":
		reason = "is not supported yet: it changes the Avro allowed set of the snapshot enum (DBZ-8496) and no 3.0.5 capture exists to verify it"
	case "pre-2.6":
		reason = "is not supported: it is a Tier B version with no capture"
	}
	e := conduiterr.New(CodeConfigInvalid, "debezium.compat "+reason)
	e.ConfigPath = "debezium.compat"
	e.Suggestion = "Set debezium.compat to 2.6 (Debezium 2.6.0.Beta1 to 3.0.4) or 3.5 (3.5 and later)."
	return e
}
