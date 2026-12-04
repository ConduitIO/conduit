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

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/emit"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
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

func mmRunDeclaring(t *testing.T, d emit.Declares) Result {
	t.Helper()
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	req := Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired, Declares: d,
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
	is.True(!strings.Contains(file(res, "pipelines/mm.yaml"), "conduit."))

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
