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

package smt_test

import (
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate/smt"
	"github.com/conduitio/conduit/pkg/lifecycle/enginefatal"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl"
	"github.com/conduitio/conduit/pkg/plugin/processor/builtin/impl/field"
	"github.com/matryer/is"
)

// timestampRouterSet is the field.set the TimestampRouter translator is
// planned to emit (docs/design-documents/20261209-processor-gap-pack.md,
// item 8): the collection plus the UTC date of opencdc.createdAt. On its own
// it routes a record without a timestamp to <topic>-19700101 (#3772).
const timestampRouterSet = `{{ index .Metadata "opencdc.collection" }}-` +
	`{{ dateInZone "20060102" (div (int64 (index .Metadata "opencdc.createdAt")) 1000000000) "UTC" }}`

// runTimestampChain runs rec through the chain a TimestampRouter is emitted
// as: the guard, then the field.set. Both are configured from the emitted
// settings, and the guard's condition decides, as the engine does.
func runTimestampChain(t *testing.T, guard smt.Processor, rec opencdc.Record) sdk.ProcessedRecord {
	t.Helper()
	is := is.New(t)
	ctx := context.Background()
	if conditionTrue(t, smt.Template(guard.Condition), rec) {
		p := impl.NewErrorProcessor(log.Nop())
		cfg := config.Config{}
		for k, v := range guard.Settings {
			cfg[k] = v
		}
		is.NoErr(p.Configure(ctx, cfg))
		return p.Process(ctx, []opencdc.Record{rec})[0]
	}
	p := field.NewSetProcessor(log.Nop())
	is.NoErr(p.Configure(ctx, config.Config{"field": `.Metadata["opencdc.collection"]`, "value": timestampRouterSet}))
	return p.Process(ctx, []opencdc.Record{rec})[0]
}

func TestRequireRecordTimestamp(t *testing.T) {
	guard := smt.RequireRecordTimestamp("route")
	is := is.New(t)
	is.Equal(guard.Plugin, "error")
	is.Equal(guard.Settings["code"], impl.CodeSMTRecordRejected.Reason())

	record := func(md opencdc.Metadata) opencdc.Record {
		if md != nil {
			md[opencdc.MetadataCollection] = "orders"
		}
		return opencdc.Record{Metadata: md}
	}
	ts := func(v string) opencdc.Record { return record(opencdc.Metadata{opencdc.MetadataCreatedAt: v}) }

	t.Run("a valid timestamp is routed by its UTC date", func(t *testing.T) {
		for v, want := range map[string]string{
			"1765324800123456789": "orders-20251210",
			"1765411199999999999": "orders-20251210",
			"1765411200000000000": "orders-20251211",
			"8999999999999999999": "orders-22550314", // the largest accepted value
			"1000000000":          "orders-19700101",
		} {
			is := is.New(t)
			got, ok := runTimestampChain(t, guard, ts(v)).(sdk.SingleRecord)
			is.True(ok)
			is.Equal(got.Metadata[opencdc.MetadataCollection], want)
		}
	})

	t.Run("a zero timestamp passes the guard and fails field.set", func(t *testing.T) {
		is := is.New(t)
		out, ok := runTimestampChain(t, guard, ts("0")).(sdk.ErrorRecord)
		is.True(ok)
		ce, ok := conduiterr.Get(out.Error)
		is.True(ok)
		is.Equal(ce.Code, field.CodeSetTimeMissing)
	})

	t.Run("a missing or unusable timestamp fails the record with smt.record_rejected", func(t *testing.T) {
		for name, rec := range map[string]opencdc.Record{
			"nil metadata":        {},
			"key missing":         record(opencdc.Metadata{}),
			"empty":               ts(""),
			"not a number":        ts("yesterday"),
			"a date":              ts("2025-12-10T00:00:00Z"),
			"a fraction":          ts("1765324800.5"),
			"negative":            ts("-1"),
			"padded":              ts(" 1765324800123456789"),
			"hex":                 ts("0x10"),
			"past the int64 max":  ts("9223372036854775808"),
			"19 digits, over 8.9": ts("9000000000000000000"),
			"20 digits":           ts("17653248001234567890"),
		} {
			t.Run(name, func(t *testing.T) {
				is := is.New(t)
				out, ok := runTimestampChain(t, guard, rec).(sdk.ErrorRecord)
				is.True(ok) // routed to <topic>-19700101 without the guard
				ce, ok := conduiterr.Get(out.Error)
				is.True(ok)
				is.Equal(ce.Code, impl.CodeSMTRecordRejected)
				is.True(enginefatal.IsFatalCode(out.Error))
			})
		}
	})

	t.Run("the failure names the alias and no record value", func(t *testing.T) {
		is := is.New(t)
		out, ok := runTimestampChain(t, guard, ts("SECRET-4711")).(sdk.ErrorRecord)
		is.True(ok)
		is.True(strings.Contains(out.Error.Error(), "transform route (TimestampRouter)"))
		is.True(strings.Contains(out.Error.Error(), "opencdc.createdAt"))
		is.True(!strings.Contains(out.Error.Error(), "SECRET-4711"))
	})

	t.Run("the key is the one the sources set", func(t *testing.T) {
		is.Equal(smt.RecordTimestampKey, opencdc.MetadataCreatedAt)
	})
}

// TestTimestampRouter_NeverEmittedWithoutTheGuard fails when the TimestampRouter
// translator lands without RequireRecordTimestamp in front of the processor
// that reads opencdc.createdAt (#3772). Until it lands the class is refused,
// and nothing is emitted.
func TestTimestampRouter_NeverEmittedWithoutTheGuard(t *testing.T) {
	is := is.New(t)
	for _, env := range []smt.Env{s3Env, kafkaEnv, debeziumEnv} {
		out, ds := run(t, env, with("t", []string{
			"transforms.t.type", kc + "TimestampRouter",
			"transforms.t.topic.format", "${topic}-${timestamp}",
			"transforms.t.timestamp.format", "yyyyMMdd",
		})...)
		if len(out.Processors) == 0 {
			is.Equal(got(entry(ds, "transforms.t.type")), refused) // not translated: nothing to guard
			continue
		}
		guard := smt.RequireRecordTimestamp("t")
		first := out.Processors[0]
		is.Equal(first.Plugin, guard.Plugin)
		is.Equal(first.Condition, guard.Condition)
		is.Equal(first.Settings["code"], guard.Settings["code"])
		hasSet := false
		for _, p := range out.Processors[1:] {
			hasSet = hasSet || p.Plugin == "field.set"
		}
		is.True(hasSet) // a guard with nothing after it guards nothing
	}
}
