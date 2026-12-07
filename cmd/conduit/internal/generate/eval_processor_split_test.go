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
	"strings"
	"testing"
)

// The split separates requests that need a processor from those that need
// none, and both sides sum to the whole.
func TestSplitByProcessor(t *testing.T) {
	records := []evalRecord{
		{ID: "a", ValidatePass: true, SemanticMatch: true, GenerateOK: true},
		{ID: "b", ValidatePass: true, SemanticMatch: true, GenerateOK: true},
		{ID: "c", Capabilities: []string{"mask"}, ValidatePass: true},
		{ID: "d", Capabilities: []string{"filter", "json-encode"}, ValidatePass: true, SemanticMatch: true},
		{ID: "e", Capabilities: []string{"split"}},
	}
	s := splitByProcessor(records)

	if s.None.Total != 2 || s.None.SemanticMatch != 2 || s.None.GenerateOK != 2 {
		t.Errorf("none = %+v", s.None)
	}
	if s.Required.Total != 3 || s.Required.ValidatePass != 2 || s.Required.SemanticMatch != 1 || s.Required.GenerateOK != 0 {
		t.Errorf("required = %+v", s.Required)
	}
	if s.None.Total+s.Required.Total != len(records) {
		t.Error("the two sides do not sum to the corpus")
	}

	out := renderProcessorSplit(s)
	for _, want := range []string{"need a processor | 3 | 2 (66.7%) | 1 (33.3%) | 0 (0.0%)", "need no processor | 2"} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered table missing %q:\n%s", want, out)
		}
	}
}

// Every corpus capability tag is a processor tag, so "has a capability" is
// "needs a processor". A tag outside capabilityProcessors would put a
// non-processor request on the wrong side.
func TestSplitByProcessor_CorpusTagsAreProcessorTags(t *testing.T) {
	requests, err := LoadRequests("testdata/eval_requests.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range requests {
		for _, tag := range r.Expect.RequiredCapabilities {
			if _, ok := capabilityProcessors[tag]; !ok {
				t.Errorf("%s: capability %q is not a processor tag", r.ID, tag)
			}
		}
	}
}
