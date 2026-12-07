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
	"strings"

	"github.com/conduitio/conduit/pkg/kcmigrate"
)

// Finding is one result of Check.
type Finding struct {
	// Code is a migrate.kafka_connect.* code.
	Code string
	// Key is the config key at fault (never its value).
	Key string
	// Refusal is true for a cutover refusal, false for a warning.
	Refusal bool
	Reason  string
	Fix     string
}

// Config is the effective view of a connector config.
type Config map[string]string

// Effective returns the last value of every key, trimmed.
func Effective(kvs []kcmigrate.KV) Config {
	c := Config{}
	for _, kv := range kvs {
		c[kv.Key] = strings.TrimSpace(kv.Value.Reveal())
	}
	return c
}

func (c Config) is(key string, want ...string) bool {
	v, ok := c[key]
	if !ok {
		return false
	}
	for _, w := range want {
		if strings.EqualFold(v, w) {
			return true
		}
	}
	return false
}

// SlotDropOnStop reports slot.drop.on.stop=true.
func SlotDropOnStop(c Config) bool { return c.is("slot.drop.on.stop", "true") }

// LSNFlushModeKeys returns every key that makes the connector not own the
// confirmed LSN: lsn.flush.mode manual or connector_and_driver (or the 1.x
// false), and flush.lsn.source=false. Empty when none does.
func LSNFlushModeKeys(c Config) []string {
	var out []string
	if c.is("lsn.flush.mode", "manual", "connector_and_driver", "false") {
		out = append(out, "lsn.flush.mode")
	}
	if c.is("flush.lsn.source", "false") {
		out = append(out, "flush.lsn.source")
	}
	return out
}

// SlotAdvanceOnStart returns the key that advances Debezium's slot, or moves
// its offset forward to it, on start; empty when none does.
func SlotAdvanceOnStart(c Config) string {
	switch {
	case c.is("offset.mismatch.strategy", "trust_offset", "trust_greater_lsn", "trust_slot"):
		return "offset.mismatch.strategy"
	case c.is("slot.seek.to.known.offset.on.start", "true"):
		return "slot.seek.to.known.offset.on.start"
	}
	return ""
}

// maskedValue is what a Kafka Connect worker older than 3.5 returns for a
// secret-typed config key.
const maskedValue = "[hidden]"

// MaskedKeys lists the keys whose value is the worker's mask, sorted by key
// order of appearance in kvs.
func MaskedKeys(kvs []kcmigrate.KV) []string {
	seen := map[string]bool{}
	var out []string
	last := Effective(kvs)
	for _, kv := range kvs {
		if last[kv.Key] == maskedValue && !seen[kv.Key] {
			seen[kv.Key] = true
			out = append(out, kv.Key)
		}
	}
	return out
}

// Check runs every check on a Debezium Postgres connector's config.
func Check(kvs []kcmigrate.KV) []Finding {
	c := Effective(kvs)
	var out []Finding
	if SlotDropOnStop(c) {
		out = append(out, Finding{
			Code: kcmigrate.CodeSlotDropOnStop.Reason(), Key: "slot.drop.on.stop", Refusal: true,
			Reason: "slot.drop.on.stop is true, so stopping Debezium drops its replication slot, the only slot that would still hold the WAL if the cutover has to be undone.",
			Fix:    "Set slot.drop.on.stop=false on the running connector, restart it so the setting is in effect, then re-run.",
		})
	}
	if ks := LSNFlushModeKeys(c); len(ks) > 0 {
		k := ks[0]
		out = append(out, Finding{
			Code: kcmigrate.CodeLSNFlushModeUnsupported.Reason(), Key: k, Refusal: true,
			Reason: k + " means the connector does not own the confirmed LSN: the driver flushes keepalive LSNs, which moves Debezium's slot past its committed offset, and a restarted Debezium resumes there, skipping changes.",
			Fix:    "Set lsn.flush.mode=connector and remove flush.lsn.source=false on the running connector, then re-run.",
		})
	}
	if k := SlotAdvanceOnStart(c); k != "" {
		out = append(out, Finding{
			Code: kcmigrate.CodeSlotAdvanceOnStartUnsupported.Reason(), Key: k, Refusal: true,
			Reason: k + " advances Debezium's slot (or moves its offset forward to the slot) on every start, with no flush behind it, so going back to Debezium after the cutover would skip the changes between its offset and the slot.",
			Fix:    "Set offset.mismatch.strategy to no_validation (or remove it), and slot.seek.to.known.offset.on.start=false, on the running connector, then re-run.",
		})
	}
	if keys := MaskedKeys(kvs); len(keys) > 0 {
		out = append(out, Finding{
			Code: kcmigrate.CodeConfigMasked.Reason(), Key: keys[0], Refusal: true,
			Reason: "the config holds masked secrets (" + strings.Join(keys, ", ") + " is \"[hidden]\"), as a Kafka Connect worker older than 3.5 returns them. The cutover saves Debezium's config so it can be restored, and a masked secret cannot be.",
			Fix:    "Export the config from a source that does not mask it (the worker's own file or config provider references), or upgrade the worker to Kafka 3.5+, then re-run.",
		})
	}
	return append(out, lossy(c)...)
}

// lossy lists the settings under which Debezium itself drops or filters
// changes. The import's no-loss guarantee covers changes Debezium processed
// under its own configuration, so these are warnings, not refusals.
func lossy(c Config) []Finding {
	var out []Finding
	add := func(key, why string) {
		out = append(out, Finding{
			Code: kcmigrate.CodeLossySourceConfig.Reason(), Key: key,
			Reason: why + " Changes Debezium dropped this way are not in Kafka and the import does not recover them.",
			Fix:    "None needed if the loss is intended. Otherwise correct it on Debezium before the cutover.",
		})
	}
	if c.is("errors.tolerance", "all") {
		add("errors.tolerance", "errors.tolerance=all lets Kafka Connect skip records that fail conversion.")
	}
	// Debezium's skipped.operations defaults to "t" (truncate) in 2.7.4 and
	// 3.4.0 (CommonConnectorConfig.SKIPPED_OPERATIONS, checked in both
	// tags), so an absent key is lossy too. The default does not depend on
	// the version this config cannot name.
	if v, ok := c["skipped.operations"]; !ok {
		add("skipped.operations", "skipped.operations is not set, so Debezium's default (t) applies and truncate events are not emitted.")
	} else if v != "" && !strings.EqualFold(v, "none") {
		add("skipped.operations", "skipped.operations is set, so Debezium does not emit those operations.")
	}
	if v, ok := c["column.exclude.list"]; ok && v != "" {
		add("column.exclude.list", "column.exclude.list removes columns from every event.")
	}
	if t, ok := c["transforms"]; ok && t != "" {
		for _, alias := range strings.Split(t, ",") {
			alias = strings.TrimSpace(alias)
			if cls := c["transforms."+alias+".type"]; strings.HasSuffix(cls, ".Filter") || strings.HasSuffix(cls, "$Filter") {
				add("transforms."+alias+".type", "the Filter transform "+alias+" drops records.")
			}
		}
	}
	return out
}

// Notes turns findings into report notes. Refusals are blocking notes with
// RulePreflight, which --accept-gaps never accepts.
func Notes(fs []Finding) []kcmigrate.Note {
	var out []kcmigrate.Note
	for _, f := range fs {
		out = append(out, kcmigrate.Note{Code: f.Code, Blocking: f.Refusal, Rule: kcmigrate.RulePreflight, Reason: f.Reason, Fix: f.Fix})
	}
	return out
}
