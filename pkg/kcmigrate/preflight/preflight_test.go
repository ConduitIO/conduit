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

package preflight

import (
	"testing"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/matryer/is"
)

func kvs(pairs ...string) []kcmigrate.KV {
	var out []kcmigrate.KV
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, kcmigrate.KV{Key: pairs[i], Value: kcmigrate.NewValue(pairs[i+1])})
	}
	return out
}

func codes(fs []Finding) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Code)
	}
	return out
}

func TestCheck_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  []kcmigrate.KV
		want []string
	}{
		"clean":                  {kvs("slot.name", "dbz"), nil},
		"drop on stop":           {kvs("slot.drop.on.stop", "true"), []string{"migrate.kafka_connect.slot_drop_on_stop"}},
		"drop on stop, any case": {kvs("slot.drop.on.stop", " TRUE "), []string{"migrate.kafka_connect.slot_drop_on_stop"}},
		"drop on stop false":     {kvs("slot.drop.on.stop", "false"), nil},
		"last occurrence wins":   {kvs("slot.drop.on.stop", "true", "slot.drop.on.stop", "false"), nil},
		"flush manual":           {kvs("lsn.flush.mode", "manual"), []string{"migrate.kafka_connect.lsn_flush_mode_unsupported"}},
		"flush driver":           {kvs("lsn.flush.mode", "connector_and_driver"), []string{"migrate.kafka_connect.lsn_flush_mode_unsupported"}},
		"flush connector":        {kvs("lsn.flush.mode", "connector"), nil},
		"flush source false":     {kvs("flush.lsn.source", "false"), []string{"migrate.kafka_connect.lsn_flush_mode_unsupported"}},
		"trust_offset":           {kvs("offset.mismatch.strategy", "trust_offset"), []string{"migrate.kafka_connect.slot_advance_on_start_unsupported"}},
		"trust_greater_lsn":      {kvs("offset.mismatch.strategy", "trust_greater_lsn"), []string{"migrate.kafka_connect.slot_advance_on_start_unsupported"}},
		"trust_slot":             {kvs("offset.mismatch.strategy", "trust_slot"), []string{"migrate.kafka_connect.slot_advance_on_start_unsupported"}},
		"no_validation":          {kvs("offset.mismatch.strategy", "no_validation"), nil},
		"seek on start":          {kvs("slot.seek.to.known.offset.on.start", "true"), []string{"migrate.kafka_connect.slot_advance_on_start_unsupported"}},
		"masked":                 {kvs("database.password", "[hidden]"), []string{"migrate.kafka_connect.config_masked"}},
		"masked then replaced":   {kvs("database.password", "[hidden]", "database.password", "${env:PW}"), nil},
		"all of them, in order":  {kvs("slot.drop.on.stop", "true", "lsn.flush.mode", "manual", "offset.mismatch.strategy", "trust_slot", "x.secret", "[hidden]"), []string{"migrate.kafka_connect.slot_drop_on_stop", "migrate.kafka_connect.lsn_flush_mode_unsupported", "migrate.kafka_connect.slot_advance_on_start_unsupported", "migrate.kafka_connect.config_masked"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := codes(Check(tc.cfg))
			is.New(t).Equal(got, tc.want)
		})
	}
}

func TestCheck_LossyConfigWarnsAndDoesNotRefuse(t *testing.T) {
	is := is.New(t)
	fs := Check(kvs(
		"errors.tolerance", "all", "skipped.operations", "t,u", "column.exclude.list", "public.t.secret",
		"transforms", "drop,keep", "transforms.drop.type", "org.apache.kafka.connect.transforms.Filter", "transforms.keep.type", "org.apache.kafka.connect.transforms.RegexRouter",
	))
	is.Equal(len(fs), 4)
	for _, f := range fs {
		is.Equal(f.Code, "migrate.kafka_connect.lossy_source_config")
		is.True(!f.Refusal)
	}
	is.Equal(len(Check(kvs("skipped.operations", "none"))), 0)
	is.Equal(len(Check(kvs("errors.tolerance", "none"))), 0)
}

// Notes turns a refusal into a blocking note the verdict never accepts, and a
// warning into a non-blocking one; values never reach a note.
func TestNotes_RefusalIsBlockingWithRulePreflight(t *testing.T) {
	is := is.New(t)
	ns := Notes(Check(kvs("slot.drop.on.stop", "true", "errors.tolerance", "all", "database.password", "hunter2")))
	is.Equal(len(ns), 2)
	is.True(ns[0].Blocking && ns[0].Rule == kcmigrate.RulePreflight && ns[0].Fix != "")
	is.True(!ns[1].Blocking)
	for _, n := range ns {
		is.True(!contains(n.Reason+n.Fix, "hunter2"))
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
