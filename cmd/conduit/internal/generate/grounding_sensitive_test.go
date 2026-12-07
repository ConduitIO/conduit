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
	"strings"
	"testing"

	"github.com/matryer/is"
)

// The prompt teaches the form the sensitive floor accepts (#3590 review): a
// model that copies the example onto a CDC source must not be sent back for a
// retry because the example masked .Payload.After alone.
func TestGroundingProcessorExample_SatisfiesTheFloorOnACDCSource(t *testing.T) {
	is := is.New(t)
	// The example's generator source has no before image; the same processors
	// on a postgres source are what a model produces for "drop the ssn".
	cdc := strings.Replace(groundingProcessorExample,
		"plugin: \"builtin:generator\"\n        settings:\n          format.type: structured",
		"plugin: \"builtin:postgres\"\n        settings:\n          url: \"TODO\"\n          tables: \"customers\"\n          cdcMode: auto", 1)
	is.True(cdc != groundingProcessorExample) // the replacement applied

	const prompt = "copy customers from postgres to the log and drop the ssn"
	nouns := mentionedSensitiveNouns(prompt)
	is.Equal(nouns, []string{nounSSN})
	is.Equal(len(uncoveredSensitiveNouns(context.Background(), prompt, nouns, cdc)), 0)
	// And on the example as shipped (generator source, After side only needed).
	is.Equal(len(uncoveredSensitiveNouns(context.Background(), prompt, nouns, groundingProcessorExample)), 0)
}

// The rule line says it, so a model that never copies the example still learns
// both images.
func TestProcessorRules_NameBothImages(t *testing.T) {
	is := is.New(t)
	is.True(strings.Contains(processorRules, ".Payload.Before"))
	is.True(strings.Contains(processorRules, ".Payload.After.<field>,.Payload.Before.<field>"))
	// The rule and the example agree with the floor's own suggested fix.
	is.True(strings.Contains(groundingProcessorExample, ".Payload.After.ssn,.Payload.Before.ssn"))
	is.True(strings.Contains(suggestedSensitiveFix("", []string{nounSSN}), ".Payload.After.ssn,.Payload.Before.ssn"))
}
