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

package generate

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/matryer/is"
)

// Drift section G3: the capability table was written before flatten,
// field.hoist, field.set with "from", and the standalone ai.embed. A request
// that needs one of them could not be judged, so it was not judged.
func TestExtractCapabilities_NewProcessorTags(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		want         []string
	}{
		{"flatten", "flatten the nested payload before writing to s3", []string{capFlatten}},
		{"flattening", "read from kafka and write flattening each record to postgres", []string{capFlatten}},
		{"flat file is not flatten", "write a flat file to s3", nil},
		{"hoist", "hoist the payload under a field called data", []string{capHoist}},
		{"wrap under", "wrap the key under a field named id", []string{capHoist}},
		{"wrap up is not hoist", "wrap up the migration and write to s3", nil},
		{"copy a field", "copy the user_id field to customer_id", []string{capSet}},
		{"copy into a field", "copy the email column into contact_email", []string{capSet}},
		{"copy every field is not a field copy", "copy every field to s3", nil},
		{"copy between connectors is not a field copy", "copy kafka to s3", nil},
		{"copy the table is not a field copy", "copy the customers table from postgres to s3", nil},
		// #3594 review: a determiner, "as is" or a pipeline noun after the
		// preposition made these read as a field copy, which rejects a correct
		// pipeline.
		{"as is is no target", "copy the id field as is from postgres to kafka", nil},
		{"as-is is no target", "copy the id field as-is to kafka", nil},
		{"destination topic is not a field", "copy the name field to the destination topic", nil},
		{"the output is not a field", "duplicate the id field into the output", nil},
		{"the sink is not a field", "copy the id field to the sink", nil},
		{"a determiner before a real target", "copy the user_id field to the customer_id field", []string{capSet}},
		{"a determiner before a real target, into", "copy the email column into the contact_email column", []string{capSet}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractCapabilities(tc.prompt); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v\n  prompt=%q", got, tc.want, tc.prompt)
			}
		})
	}
}

func procs(plugins ...string) []config.Processor {
	out := make([]config.Processor, len(plugins))
	for i, p := range plugins {
		out[i] = config.Processor{ID: "p", Plugin: p}
	}
	return out
}

// capEmbed accepts the standalone ai.embed, the documented embedding path
// (ROADMAP.md), beside the built-ins it will replace. An advisory standalone
// reference for any other plugin still counts for nothing.
func TestHasCapability_EmbedAcceptsStandaloneAIEmbed(t *testing.T) {
	for _, tc := range []struct {
		plugin string
		want   bool
	}{
		{"standalone:ai.embed", true},
		{"standalone:ai.embed@1.0.0", true},
		{"builtin:openai.embed", true},
		{"builtin:cohere.embed", true},
		{"standalone:ai.chunk", false},
		{"standalone:some.other.embed", false},
		{"builtin:ai.embed", false}, // not a builtin
	} {
		if got := hasCapability(procs(tc.plugin), capEmbed); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.plugin, got, tc.want)
		}
	}
	// A standalone reference satisfies only the capabilities that name it.
	if hasCapability(procs("standalone:ai.embed"), capMask) {
		t.Error("standalone:ai.embed must not satisfy mask")
	}
}

// End to end through the judge: an embedding request answered with the
// standalone processor is accepted, and with no processor is not.
func TestSemanticVerdict_EmbedRequest(t *testing.T) {
	is := is.New(t)
	prompt := "read documents from postgres, generate embeddings, and write them to kafka"
	intent := ExtractIntent(prompt, CatalogNames(BuiltinCatalog()))
	is.True(slices.Contains(intent.Capabilities, capEmbed))

	base := strings.Replace(sensitivePipeline(""), "builtin:s3", "builtin:kafka", 1)
	base = strings.Replace(base, "          aws.accessKeyId: \"TODO\"\n          aws.secretAccessKey: \"TODO\"\n          aws.region: \"TODO\"\n          aws.bucket: \"TODO\"\n          format: json\n",
		"          servers: \"localhost:9092\"\n          topics: \"docs\"\n", 1)

	with := base + "    processors:\n      - id: embed\n        plugin: \"standalone:ai.embed\"\n"
	is.True(semanticVerdict(context.Background(), prompt, intent, with, false).Match)
	is.True(!semanticVerdict(context.Background(), prompt, intent, base, false).Match)
}

// The retry names every processor that satisfies a capability, the
// standalone ones included, and marks them as installed separately.
func TestMissingCapabilityHint_NamesStandaloneAlternatives(t *testing.T) {
	hint := missingCapabilityHint(capEmbed)
	for _, want := range []string{`"builtin:openai.embed"`, `"builtin:cohere.embed"`, `"standalone:ai.embed"`, "installed separately"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint missing %q: %s", want, hint)
		}
	}
	if h := missingCapabilityHint(capFlatten); !strings.Contains(h, `"builtin:flatten"`) {
		t.Errorf("flatten hint: %s", h)
	}
	if h := missingCapabilityHint(capHoist); !strings.Contains(h, `"builtin:field.hoist"`) {
		t.Errorf("hoist hint: %s", h)
	}
}

// Every standalone name in the table must be a plugin name, not a typo that
// silently satisfies nothing, and must not shadow a capability tag that does
// not exist.
func TestCapabilityStandalone_AreKnownTags(t *testing.T) {
	for tag, names := range capabilityStandalone {
		if _, ok := capabilityProcessors[tag]; !ok {
			t.Errorf("capabilityStandalone names tag %q, which capabilityProcessors does not know", tag)
		}
		for n := range names {
			if n == "" || strings.ContainsAny(n, ": ") {
				t.Errorf("tag %q: %q is not a bare plugin name", tag, n)
			}
		}
	}
}
