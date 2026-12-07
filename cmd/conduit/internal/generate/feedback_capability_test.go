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
	"os"
	"strings"
	"testing"

	"github.com/matryer/is"
)

// Every capability the judge can require must have a specific correction,
// naming each processor that satisfies it by the registered name the prompt
// lists.
func TestMissingCapabilityHint_CoversEveryCapability(t *testing.T) {
	for tag, plugins := range capabilityProcessors {
		if _, ok := capabilityRequests[tag]; !ok {
			t.Errorf("capability %q has no entry in capabilityRequests", tag)
			continue
		}
		hint := missingCapabilityHint(tag)
		if strings.HasPrefix(hint, missingCapabilityIssuePrefix) {
			t.Errorf("capability %q fell back to the generic wording: %s", tag, hint)
		}
		for p := range plugins {
			if !strings.Contains(hint, `"builtin:`+p+`"`) {
				t.Errorf("hint for %q does not name %q: %s", tag, p, hint)
			}
		}
	}
	for tag := range capabilityRequests {
		if _, ok := capabilityProcessors[tag]; !ok {
			t.Errorf("capabilityRequests has %q, which capabilityProcessors does not know", tag)
		}
	}
}

func TestMissingCapabilityHint_UnknownTagIsGeneric(t *testing.T) {
	got := missingCapabilityHint("no-such-tag")
	if !strings.HasPrefix(got, missingCapabilityIssuePrefix) {
		t.Errorf("got %q", got)
	}
}

// The #2937 example, word for word: a request to split batched records,
// answered with a pipeline that has no split processor. The retry prompt must
// say which processor to add, and not repeat the internal tag wording.
func TestGenerate_MissingCapabilityIsFedBackAsTheProcessorToAdd(t *testing.T) {
	is := is.New(t)
	prompt := "archive kafka messages to s3, splitting any batched records into individual records first"
	missing, err := os.ReadFile("testdata/candidates/kafka-to-s3-split-batches-captured-missing-split.yaml")
	is.NoErr(err)
	p := &fakeProvider{replies: []string{string(missing)}}

	_, genErr := Generate(context.Background(), Input{Prompt: prompt, Provider: p, MaxAttempts: 2})
	is.True(genErr != nil)

	is.Equal(len(p.requests), 2)
	retry := p.requests[1].Prompt
	is.True(strings.Contains(retry, `the request asks to split batched records; add a processor: "builtin:split"`))
	is.True(!strings.Contains(retry, "missing required capability"))
	is.True(strings.Contains(retry, "/pipelines/0/processors"))
}

// Each capability #2935 reported as accepted-when-missing gets its processor
// named in the retry, from the candidates the model actually produced.
func TestGenerate_RetryNamesTheProcessorForEachCapturedMiss(t *testing.T) {
	requests, err := LoadRequests("testdata/eval_requests.yaml")
	if err != nil {
		t.Fatal(err)
	}
	prompts := map[string]string{}
	for _, r := range requests {
		prompts[r.ID] = r.Prompt
	}
	for _, tc := range []struct{ id, file, want string }{
		{"kafka-connect-unwrap-to-postgres", "kafka-connect-unwrap-to-postgres-captured-missing-unwrap.yaml", `"builtin:unwrap.kafkaconnect"`},
		{"kafka-to-s3-split-batches", "kafka-to-s3-split-batches-captured-missing-split.yaml", `"builtin:split"`},
		{"postgres-to-kafka-set-derived-field", "postgres-to-kafka-set-derived-field-captured-missing-set.yaml", `"builtin:field.set"`},
		{"postgres-to-kafka-convert-types", "postgres-to-kafka-convert-types-captured-missing-convert.yaml", `"builtin:field.convert"`},
		{"kafka-to-s3-rename-field", "kafka-to-s3-rename-field-captured-missing-rename.yaml", `"builtin:field.rename"`},
		{"file-to-file-base64-decode", "file-to-file-base64-decode-captured-missing-decode.yaml", `"builtin:base64.decode"`},
		{"postgres-to-s3-mask-pii", "postgres-to-s3-mask-pii-captured-missing-mask.yaml", `"builtin:field.exclude"`},
	} {
		t.Run(tc.id, func(t *testing.T) {
			is := is.New(t)
			candidate, err := os.ReadFile("testdata/candidates/" + tc.file)
			is.NoErr(err)
			p := &fakeProvider{replies: []string{string(candidate)}}
			_, _ = Generate(context.Background(), Input{Prompt: prompts[tc.id], Provider: p, MaxAttempts: 2})
			is.Equal(len(p.requests), 2)
			is.True(strings.Contains(p.requests[1].Prompt, tc.want))
			is.True(!strings.Contains(p.requests[1].Prompt, "no matching processor present"))
		})
	}
}

// The specific hints are not clipped (a clip would cut the processor name
// off), but the findings are still capped and the sensitive finding still
// comes first.
func TestFeedbackFromSemantic_MissingCapabilitiesKeepTheCapAndOrder(t *testing.T) {
	is := is.New(t)
	res := SemanticResult{
		MissingCapabilities: []string{capFilter, capMask},
		Issues: []string{
			`missing required capability "filter" (no matching processor present)`,
			`missing required capability "mask" (no matching processor present)`,
			`expected source category "postgres", found "kafka"`,
		},
		SensitiveIssue: sensitiveIssue([]string{nounSSN}, "fix"),
	}
	fb := FeedbackFromSemantic(res)

	is.Equal(len(fb.Items), 4) // sensitive, filter, mask, category; the generic duplicates are gone
	is.Equal(fb.Items[0].Code, CodeSensitiveIntentUnverified.String())
	is.True(strings.Contains(fb.Items[1].Suggestion, `"builtin:filter"`))
	is.True(len(fb.Items[1].Suggestion) > MaxFeedbackValueLen) // not clipped
	is.True(strings.Contains(fb.Items[3].Suggestion, "expected source category"))
}

// An issue list built without MissingCapabilities (an older caller) is not
// silently dropped.
func TestFeedbackFromSemantic_GenericIssuesSurviveWithoutTheStructuredList(t *testing.T) {
	is := is.New(t)
	fb := FeedbackFromSemantic(SemanticResult{Issues: []string{`missing required capability "split" (no matching processor present)`}})
	is.Equal(len(fb.Items), 1)
}

// #3592 review: the mask hint taught an After-only path while the sensitive
// floor (#3589) rejects it for every source with a before image, so one retry
// message could carry two contradictory fixes. The hint names both images, in
// the same form as the floor's own suggested fix.
func TestMissingCapabilityHint_MaskNamesBothImagesLikeTheFloor(t *testing.T) {
	is := is.New(t)
	hint := missingCapabilityHint(capMask)
	fix := suggestedSensitiveFix("", []string{nounSSN})
	is.True(strings.Contains(fix, ".Payload.After.ssn,.Payload.Before.ssn"))
	is.True(strings.Contains(hint, ".Payload.After.ssn,.Payload.Before.ssn"))
	// No After-only example survives anywhere in the hint.
	for _, part := range strings.Split(hint, ".Payload.After.ssn")[1:] {
		is.True(strings.HasPrefix(part, ",.Payload.Before.ssn"))
	}
}

// When the sensitive finding and the missing-mask finding fire together, the
// one feedback message must not contradict itself.
func TestFeedbackFromSemantic_SensitiveAndMaskHintsAgree(t *testing.T) {
	is := is.New(t)
	res := SemanticResult{
		SensitiveIssue:      sensitiveIssue([]string{nounSSN}, suggestedSensitiveFix("", []string{nounSSN})),
		MissingCapabilities: []string{capMask},
		Issues:              []string{missingCapabilityHint(capMask)},
	}
	var text strings.Builder
	for _, it := range FeedbackFromSemantic(res).Items {
		text.WriteString(it.Suggestion + "\n")
	}
	all := text.String()
	is.True(strings.Contains(all, ".Payload.Before.ssn"))
	for _, part := range strings.Split(all, ".Payload.After.ssn")[1:] {
		is.True(strings.HasPrefix(part, ",.Payload.Before.ssn"))
	}
}
