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
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/plugin"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
	"github.com/matryer/is"
)

const recoveryBound = "conduit.pipeline.maxSameRecordRetries"

// declaring returns an emit.Declares for the builtin:kafka connector that
// declares exactly the named settings (as source or destination settings).
func declaring(names ...string) emit.Declares {
	set := map[string]bool{}
	for _, n := range names {
		set[n] = true
	}
	return func(plugin, _, name string) bool { return plugin == kafkaPlugin && set[name] }
}

// protectedVersion is the Kafka connector version the fake binary ships.
const protectedVersion = "v0.20.0"

func versionOf(plugin string) string {
	if plugin == kafkaPlugin {
		return protectedVersion
	}
	return ""
}

func mmRunDeclaring(t *testing.T, d emit.Declares) Result {
	t.Helper()
	return mmRunBinary(t, d, emit.Binary{ConduitVersion: "v0.23.0", ConnectorVersion: versionOf})
}

func mmRunBinary(t *testing.T, d emit.Declares, bin emit.Binary) Result {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		ConduitVersion: "v0.23.0", RequiredSettings: BuiltinRequired, Declares: d, Binary: bin,
		Inputs: []kcmigrate.Input{in("mm.properties", mmBase+"topics=orders\nsource.cluster.alias=src\n")},
	}
	res, err := Run(context.Background(), e, withValidator(req))
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func noteCodes(res Result) map[string]kcmigrate.Note {
	out := map[string]kcmigrate.Note{}
	for _, n := range mmConnector(res).Notes {
		out[n.Code] = n
	}
	return out
}

// A Kafka connector that carries the mirror protections (it declares the
// reserved recovery-bound setting, plus the two mirror settings) gets a pipeline
// that preserves partition, headers and timestamp, and a note that lists what
// mirror mode needs. The blocking output-shape note is gone.
func TestMirror_PassthroughWhenTheConnectorIsProtected(t *testing.T) {
	is := is.New(t)
	res := mmRunDeclaring(t, declaring(recoveryBound, "mirror", "emitMirrorMetadata"))

	src := settings(t, res, "pipelines/mm.yaml", "source")
	dst := settings(t, res, "pipelines/mm.yaml", "destination")
	is.Equal(src["emitMirrorMetadata"], "true")
	is.Equal(dst["mirror"], "true")
	// The user never sets the engine-owned setting: migrate does not write it.
	is.True(!strings.Contains(file(res, "pipelines/mm.yaml"), "conduit.pipeline"))

	notes := noteCodes(res)
	_, shape := notes["kc.output_shape_differs"]
	is.True(!shape)
	req, ok := notes["kc.mirror_requirements"]
	is.True(ok)
	is.True(!req.Blocking)
	text := strings.ToLower(req.Reason + " " + req.Fix)
	for _, want := range []string{
		"pipelines.error-recovery.max-same-record-retries", "must already exist", "retention.ms",
		"message.timestamp.type", "dead-letter",
	} {
		is.True(strings.Contains(text, want)) // the note names each requirement
	}
}

// Without the protections the output is what it always was: no mirror
// settings, and the blocking note that says partition, headers and timestamp
// are not preserved. Each of the three declarations is needed.
func TestMirror_NoPassthroughWithoutTheProtections(t *testing.T) {
	cases := map[string]emit.Declares{
		"nothing declared":                nil,
		"mirror settings but no bound":    declaring("mirror", "emitMirrorMetadata"), // v0.18.0 of the connector
		"bound but no mirror":             declaring(recoveryBound, "emitMirrorMetadata"),
		"bound but no emitMirrorMetadata": declaring(recoveryBound, "mirror"),
		"a standalone plugin's namesakes": func(plugin, _, _ string) bool { return plugin != kafkaPlugin },
	}
	for name, d := range cases {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res := mmRunDeclaring(t, d)
			p := file(res, "pipelines/mm.yaml")
			is.True(!strings.Contains(p, "emitMirrorMetadata") && !strings.Contains(p, "mirror: "))
			shape, ok := noteCodes(res)["kc.output_shape_differs"]
			is.True(ok)
			is.True(shape.Blocking)
			_, req := noteCodes(res)["kc.mirror_requirements"]
			is.True(!req)
		})
	}
}

// The binary under test: what migrate writes follows what its own Kafka
// connector declares. While the pinned connector lacks the protections nothing
// is written (the state of main when this was added); once the pin is bumped to
// a release that has them, the settings must exist in the specification, the
// pipeline must carry them, and the corpus goldens of the Kafka mirror cases
// are updated in the same PR (tests/migrate/corpus/kafka-mirror).
func TestMirror_FollowsTheBuiltinKafkaConnector(t *testing.T) {
	is := is.New(t)
	protected := BuiltinDeclares(kafkaPlugin, roleDestination, recoveryBound)
	res := mmRunDeclaring(t, BuiltinDeclares)
	p := file(res, "pipelines/mm.yaml")

	if !protected {
		is.True(!strings.Contains(p, "emitMirrorMetadata") && !strings.Contains(p, "mirror: "))
		_, shape := noteCodes(res)["kc.output_shape_differs"]
		is.True(shape)
		return
	}
	for side, names := range emit.KafkaMirrorSettings() {
		for _, n := range names {
			is.True(BuiltinDeclares(kafkaPlugin, side, n)) // a written setting the plugin does not declare would not validate
		}
	}
	is.True(strings.Contains(p, "emitMirrorMetadata"))
	is.True(strings.Contains(p, "mirror: "))
}

// A migrated file can be loaded into a Conduit other than the one that ran
// migrate. Conduit before the protections (built-in Kafka v0.14 to v0.18.0)
// declares "mirror" and would run it with neither refusal, so the plugin
// reference of both sides is pinned to the protected version: a Conduit with
// another built-in Kafka connector refuses a builtin reference with a version it
// does not hold (plugin-not-found). Without the pin this test fails.
func TestMirror_PinsThePluginToTheProtectedVersion(t *testing.T) {
	is := is.New(t)
	res := mmRunDeclaring(t, declaring(recoveryBound, "mirror", "emitMirrorMetadata"))
	p := file(res, "pipelines/mm.yaml")
	is.Equal(strings.Count(p, "plugin: builtin:kafka@"+protectedVersion+"\n"), 2) // source and destination
	is.True(!strings.Contains(p, "plugin: builtin:kafka\n"))

	// The compatibility report states the minimum Conduit version.
	req := noteCodes(res)["kc.mirror_requirements"]
	is.True(strings.Contains(req.Reason, "Minimum Conduit version: v0.23.0, the first release"))
	is.True(strings.Contains(req.Reason, "builtin:kafka@"+protectedVersion))
}

// The "Minimum Conduit version" in the report is a fixed floor, the first
// release whose built-in Kafka connector is the pinned one. It must not echo the
// version of the binary that ran the migration: a nightly or locally built binary
// reports a pseudo-version or "(devel)", which names no release anyone can install
// (#3671). Before the fix this test fails: the note carried the binary's version.
func TestMirror_MinimumConduitVersionIsAFloorNotTheRunningBinary(t *testing.T) {
	for _, running := range []string{"(devel)", "v0.23.0-nightly.20261205", "v0.99.0", "v0.22.2"} {
		t.Run(running, func(t *testing.T) {
			is := is.New(t)
			res := mmRunBinary(t, declaring(recoveryBound, "mirror", "emitMirrorMetadata"),
				emit.Binary{ConduitVersion: running, ConnectorVersion: versionOf})
			req := noteCodes(res)["kc.mirror_requirements"]
			is.True(strings.Contains(req.Reason,
				"Minimum Conduit version: v0.23.0, the first release whose built-in Kafka connector is "+protectedVersion+". "))
			is.True(!strings.Contains(req.Reason, running)) // the running binary's version is not in the note
		})
	}
}

// A connector version no release bundles has no recorded floor. The note says so
// rather than naming a release it cannot vouch for.
func TestMirror_UnreleasedConnectorVersionNamesNoRelease(t *testing.T) {
	is := is.New(t)
	res := mmRunBinary(t, declaring(recoveryBound, "mirror", "emitMirrorMetadata"),
		emit.Binary{ConduitVersion: "v0.23.0", ConnectorVersion: func(string) string { return "v0.99.0" }})
	req := noteCodes(res)["kc.mirror_requirements"]
	is.True(strings.Contains(req.Reason, "Minimum Conduit version: no published release bundles Kafka connector v0.99.0 yet"))
}

// Without the pin the mirror settings must not be written either: a binary that
// cannot name the connector version it proved protected fails closed to the
// output it always produced.
func TestMirror_NoVersionNoMirrorSettings(t *testing.T) {
	for name, bin := range map[string]emit.Binary{
		"no version function": {ConduitVersion: "v0.23.0"},
		"unknown version":     {ConduitVersion: "v0.23.0", ConnectorVersion: func(string) string { return "" }},
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res := mmRunBinary(t, declaring(recoveryBound, "mirror", "emitMirrorMetadata"), bin)
			p := file(res, "pipelines/mm.yaml")
			is.True(!strings.Contains(p, "emitMirrorMetadata") && !strings.Contains(p, "mirror: ") && !strings.Contains(p, "@"))
			shape, ok := noteCodes(res)["kc.output_shape_differs"]
			is.True(ok)
			is.True(shape.Blocking)
		})
	}
}

// A binary whose Kafka connector declares the reserved key but is below the
// first release that carries the whole stack writes nothing: the key arrived
// with the first stacked connector PR, so declaring it proves less than the
// note promises. Without the floor in emit.kafkaMirror this test fails.
func TestMirror_BelowTheVersionFloorWritesNothing(t *testing.T) {
	d := declaring(recoveryBound, "mirror", "emitMirrorMetadata")
	for name, v := range map[string]string{
		"v0.18.1, no refusals":         "v0.18.1",
		"pseudo-version after v0.18.1": "v0.18.2-0.20261201000000-abcdef123456",
		"pre-release of the floor":     "v0.19.0-rc.1",
		"unparseable (devel)":          "(devel)",
		"unparseable without a v":      "0.19.0",
	} {
		t.Run(name, func(t *testing.T) {
			is := is.New(t)
			res := mmRunBinary(t, d, emit.Binary{ConduitVersion: "v0.23.0", ConnectorVersion: func(string) string { return v }})
			p := file(res, "pipelines/mm.yaml")
			is.True(!strings.Contains(p, "emitMirrorMetadata") && !strings.Contains(p, "mirror: ") && !strings.Contains(p, "@"))
			shape, ok := noteCodes(res)["kc.output_shape_differs"]
			is.True(ok)
			is.True(shape.Blocking)
		})
	}
	for _, v := range []string{emit.MinKafkaMirrorConnectorVersion, "v0.19.1", "v0.20.0"} {
		is := is.New(t)
		res := mmRunBinary(t, d, emit.Binary{ConduitVersion: "v0.23.0", ConnectorVersion: func(string) string { return v }})
		is.True(strings.Contains(file(res, "pipelines/mm.yaml"), "plugin: builtin:kafka@"+v+"\n"))
	}
}

// The version the pin names is the one the plugin registry matches a builtin
// reference against.
func TestBuiltinConnectorVersion_MatchesTheRegistry(t *testing.T) {
	is := is.New(t)
	reg := builtin.NewRegistry(log.Nop(), builtin.DefaultBuiltinConnectors, nil)
	reg.Init(context.Background())
	n := 0
	for full, spec := range reg.List() {
		if full.PluginVersion() == plugin.PluginVersionLatest {
			continue
		}
		n++
		is.Equal(BuiltinConnectorVersion("builtin:"+spec.Name), spec.Version)
	}
	is.True(n > 0)
	is.Equal(BuiltinConnectorVersion("standalone:kafka"), "")
	is.Equal(BuiltinConnectorVersion("builtin:no-such"), "")
}
