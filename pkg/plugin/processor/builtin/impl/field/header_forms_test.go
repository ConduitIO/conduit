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

package field

import (
	"context"
	"fmt"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/matryer/is"
)

// These tests pin how field.exclude, field.rename and field.set address a
// metadata key that contains dots, the shape of every Kafka header key
// ("kafka.header.<name>"). They describe behaviour as it is today, so that the
// header SMT translators in docs/design-documents/20261209-processor-gap-pack.md
// (item 6) can rely on it and notice when it changes. They are not a statement
// that every pinned behaviour is desirable; a test that pins a silent data
// change says so and links the issue.

const headerKey = "kafka.header.x"

func processOne(t *testing.T, p sdk.Processor, cfg config.Config, rec opencdc.Record) sdk.ProcessedRecord {
	t.Helper()
	is := is.New(t)
	is.NoErr(p.Configure(context.Background(), cfg))
	out := p.Process(context.Background(), []opencdc.Record{rec})
	is.Equal(len(out), 1)
	return out[0]
}

func TestHeaderForms_Exclude(t *testing.T) {
	t.Run("bracket form removes a present key and keeps the others", func(t *testing.T) {
		is := is.New(t)
		out := processOne(t, NewExcludeProcessor(log.Nop()),
			config.Config{"fields": `.Metadata["` + headerKey + `"]`},
			opencdc.Record{Metadata: opencdc.Metadata{headerKey: "v", "kafka.header.y": "w"}})
		got, ok := out.(sdk.SingleRecord)
		is.True(ok)
		is.Equal(got.Metadata, opencdc.Metadata{"kafka.header.y": "w"})
	})

	t.Run("bracket form on a missing key is a no-op", func(t *testing.T) {
		is := is.New(t)
		out := processOne(t, NewExcludeProcessor(log.Nop()),
			config.Config{"fields": `.Metadata["` + headerKey + `"]`},
			opencdc.Record{Metadata: opencdc.Metadata{"kafka.header.y": "w"}})
		got, ok := out.(sdk.SingleRecord)
		is.True(ok)
		is.Equal(got.Metadata, opencdc.Metadata{"kafka.header.y": "w"})
	})

	t.Run("dotted form is rejected at configure time", func(t *testing.T) {
		is := is.New(t)
		err := NewExcludeProcessor(log.Nop()).Configure(context.Background(),
			config.Config{"fields": ".Metadata." + headerKey})
		is.True(err != nil)
	})
}

func TestHeaderForms_Rename(t *testing.T) {
	t.Run("bracket form renames a present key", func(t *testing.T) {
		is := is.New(t)
		out := processOne(t, NewRenameProcessor(log.Nop()),
			config.Config{"mapping": `.Metadata["` + headerKey + `"]:kafka.header.z`},
			opencdc.Record{Metadata: opencdc.Metadata{headerKey: "v", "kafka.header.y": "w"}})
		got, ok := out.(sdk.SingleRecord)
		is.True(ok)
		is.Equal(got.Metadata, opencdc.Metadata{"kafka.header.z": "v", "kafka.header.y": "w"})
	})

	t.Run("dotted form is rejected at configure time", func(t *testing.T) {
		is := is.New(t)
		err := NewRenameProcessor(log.Nop()).Configure(context.Background(),
			config.Config{"mapping": ".Metadata." + headerKey + ":kafka.header.z"})
		is.True(err != nil)
	})

	// SILENT DATA CHANGE, pinned as current behaviour, not endorsed: see
	// https://github.com/ConduitIO/conduit/issues/3771.
	// Renaming a metadata key that the record does not have does not fail and
	// does not skip: it creates the new key with an empty string value. For a
	// Kafka header that is a header the source never had, now present and empty.
	// The header SMT translators must therefore never emit field.rename over
	// .Metadata. When the issue is fixed (fail with a coded error, or leave the
	// record unchanged), this test must be changed in the same PR.
	t.Run("bracket form on a missing key creates an empty value", func(t *testing.T) {
		is := is.New(t)
		out := processOne(t, NewRenameProcessor(log.Nop()),
			config.Config{"mapping": `.Metadata["` + headerKey + `"]:kafka.header.z`},
			opencdc.Record{Metadata: opencdc.Metadata{"kafka.header.y": "w"}})
		got, ok := out.(sdk.SingleRecord)
		is.True(ok)
		is.Equal(got.Metadata, opencdc.Metadata{"kafka.header.z": "", "kafka.header.y": "w"})
	})
}

func TestHeaderForms_SetFrom(t *testing.T) {
	t.Run("bracket form copies a present header into the payload", func(t *testing.T) {
		is := is.New(t)
		out := processOne(t, NewSetProcessor(log.Nop()),
			config.Config{"field": ".Payload.After.copy", "from": `.Metadata["` + headerKey + `"]`},
			opencdc.Record{
				Metadata: opencdc.Metadata{headerKey: "v"},
				Payload:  opencdc.Change{After: opencdc.StructuredData{"id": 1}},
			})
		got, ok := out.(sdk.SingleRecord)
		is.True(ok)
		after, ok := got.Payload.After.(opencdc.StructuredData)
		is.True(ok)
		is.Equal(after["copy"], "v")
		is.Equal(got.Metadata, opencdc.Metadata{headerKey: "v"}) // from copies, it does not move
	})

	t.Run("bracket form on a missing header fails the record with a coded error", func(t *testing.T) {
		is := is.New(t)
		out := processOne(t, NewSetProcessor(log.Nop()),
			config.Config{"field": ".Payload.After.copy", "from": `.Metadata["` + headerKey + `"]`},
			opencdc.Record{
				Metadata: opencdc.Metadata{"kafka.header.y": "w"},
				Payload:  opencdc.Change{After: opencdc.StructuredData{"id": 1}},
			})
		rec, ok := out.(sdk.ErrorRecord)
		is.True(ok)
		ce, ok := conduiterr.Get(rec.Error)
		is.True(ok)
		is.Equal(ce.Code.Reason(), CodeSetFromMissing.Reason())
	})

	t.Run("dotted form is rejected at configure time", func(t *testing.T) {
		is := is.New(t)
		err := NewSetProcessor(log.Nop()).Configure(context.Background(),
			config.Config{"field": ".Payload.After.copy", "from": ".Metadata." + headerKey})
		is.True(err != nil)
	})
}

// TestSetTemplate_TimestampRouterExpression pins the sprig expression that the
// TimestampRouter translator is planned to emit (design doc item 8): the topic
// is the collection plus the UTC date of opencdc.createdAt, which is Unix
// nanoseconds.
func TestSetTemplate_TimestampRouterExpression(t *testing.T) {
	const tmpl = `{{ index .Metadata "opencdc.collection" }}-` +
		`{{ dateInZone "20060102" (div (int64 (index .Metadata "opencdc.createdAt")) 1000000000) "UTC" }}`

	testCases := []struct {
		name      string
		createdAt string
		want      string
	}{
		{"nanosecond timestamp in December", "1765324800123456789", "orders-20251210"},
		{"last nanosecond of the day stays on that day", "1765411199999999999", "orders-20251210"},
		{"first nanosecond of the next day", "1765411200000000000", "orders-20251211"},
		{"one second after the epoch", "1000000000", "orders-19700101"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			out := processOne(t, NewSetProcessor(log.Nop()),
				config.Config{"field": `.Metadata["opencdc.collection"]`, "value": tmpl},
				opencdc.Record{Metadata: opencdc.Metadata{
					opencdc.MetadataCollection: "orders",
					opencdc.MetadataCreatedAt:  tc.createdAt,
				}})
			got, ok := out.(sdk.SingleRecord)
			is.True(ok)
			is.Equal(got.Metadata[opencdc.MetadataCollection], tc.want)
			is.Equal(got.Metadata[opencdc.MetadataCreatedAt], tc.createdAt) // untouched
		})
	}

	// A missing or unusable opencdc.createdAt used to render orders-19700101:
	// index reads a missing key as "", int64 "" is 0, and dateInZone took the
	// 0 (#3772). dateInZone now fails the record with field.set.time_missing
	// for a missing or zero time. A createdAt that is really 0 fails too.
	for name, md := range map[string]opencdc.Metadata{
		"missing":        {opencdc.MetadataCollection: "orders"},
		"empty":          {opencdc.MetadataCollection: "orders", opencdc.MetadataCreatedAt: ""},
		"not a number":   {opencdc.MetadataCollection: "orders", opencdc.MetadataCreatedAt: "yesterday"},
		"zero":           {opencdc.MetadataCollection: "orders", opencdc.MetadataCreatedAt: "0"},
		"under a second": {opencdc.MetadataCollection: "orders", opencdc.MetadataCreatedAt: "999999999"},
	} {
		t.Run("a record with a "+name+" opencdc.createdAt fails with field.set.time_missing", func(t *testing.T) {
			is := is.New(t)
			out := processOne(t, NewSetProcessor(log.Nop()),
				config.Config{"field": `.Metadata["opencdc.collection"]`, "value": tmpl},
				opencdc.Record{Metadata: md})
			rec, ok := out.(sdk.ErrorRecord) // before: a SingleRecord routed to orders-19700101
			is.True(ok)
			ce, ok := conduiterr.Get(rec.Error)
			is.True(ok)
			is.Equal(ce.Code.Reason(), CodeSetTimeMissing.Reason())
			is.Equal(ce.ConfigPath, "settings.value")
			is.True(ce.Suggestion != "")
		})
	}
}

// Every strict date function fails on a missing or zero time, and renders a
// real one as sprig does. A pre-v0.23.0 template that passes a real time is
// unchanged.
func TestSetTemplate_DateFunctionsRejectMissingTime(t *testing.T) {
	for _, fn := range []string{
		`{{ date "2006" %s }}`,
		`{{ dateInZone "2006" %s "UTC" }}`,
		`{{ date_in_zone "2006" %s "UTC" }}`,
		`{{ htmlDate %s }}`,
		`{{ htmlDateInZone %s "UTC" }}`,
	} {
		for arg, wantErr := range map[string]bool{
			`(index .Metadata "absent")`: true, // ""
			`0`:                          true,
			`(int64 0)`:                  true,
			`0.0`:                        true,
			`.Payload.After.nothing`:     true, // nil
			`86400`:                      false,
			`(int64 86400)`:              false,
		} {
			t.Run(fn+" "+arg, func(t *testing.T) {
				is := is.New(t)
				out := processOne(t, NewSetProcessor(log.Nop()),
					config.Config{"field": `.Metadata["d"]`, "value": fmt.Sprintf(fn, arg)},
					opencdc.Record{Payload: opencdc.Change{After: opencdc.StructuredData{"id": 1}}})
				if wantErr {
					rec, ok := out.(sdk.ErrorRecord)
					is.True(ok)
					ce, ok := conduiterr.Get(rec.Error)
					is.True(ok)
					is.Equal(ce.Code.Reason(), CodeSetTimeMissing.Reason())
					return
				}
				_, ok := out.(sdk.SingleRecord)
				is.True(ok)
			})
		}
	}
}
