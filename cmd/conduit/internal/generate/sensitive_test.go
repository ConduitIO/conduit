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

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
)

// sensitivePipeline is a postgres to s3 pipeline that validates, optionally
// with one pipeline-level processor line (indented as a list item body).
func sensitivePipeline(processors string) string {
	base := `version: "2.2"
pipelines:
  - id: postgres-to-s3-customers
    status: running
    connectors:
      - id: source
        type: source
        plugin: "builtin:postgres"
        settings:
          url: "TODO"
          tables: "customers"
          cdcMode: auto
      - id: destination
        type: destination
        plugin: "builtin:s3"
        settings:
          aws.accessKeyId: "TODO"
          aws.secretAccessKey: "TODO"
          aws.region: "TODO"
          aws.bucket: "TODO"
          format: json
`
	if processors == "" {
		return base
	}
	return base + "    processors:\n" + processors
}

const (
	excludeSSN = `      - id: drop-ssn
        plugin: "builtin:field.exclude"
        settings:
          fields: ".Payload.After.ssn"
`
	onlyFilter = `      - id: keep-active
        plugin: "builtin:filter"
        settings:
          condition: '{{ eq .Payload.After.status "active" }}'
`
	standaloneProc = `      - id: scrub
        plugin: "standalone:my-scrubber"
`
)

// The cue table: what counts as a request to remove or mask sensitive data,
// and the near-misses that must not. A false positive rejects a correct
// pipeline (#2943's failure); a false negative lets a masking request through
// with no protective step (#2935's).
func TestSensitiveCue(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		want   bool
	}{
		// Cues.
		{"export postgres customers to s3, but remove the ssn field before writing", true},
		{"drop the password column before writing to kafka", true},
		{"strip out the email and phone fields", true},
		{"redact pii before publishing", true},
		{"mask the credit card number", true},
		{"anonymize the customer data on its way to s3", true},
		{"anonymise customer records", true},
		{"hash the user's ssn before it is written", true},
		{"scrub the token from each record", true},
		{"export the customers table to s3 without the password column", true},
		{"exclude the secret from every record", true},
		{"delete passwords from the export", true},
		// Exposure-side regressions from the security scan: a sensitive noun
		// with a mask verb is a cue whatever else sits in the clause.
		{"mask the topic name and the email field", true},
		{"remove the ssn and keep the id field", true},
		{"keep the id field, the user_id column and every other attribute, but remove the ssn", true},
		{"redact the kafka topic and the password column", true},
		// Near misses: no cue.
		{"read from postgres and write new rows to s3 as json", false},
		{"drop emails flagged as spam", false},
		{"remove duplicates before writing to s3", false},
		{"send an email when the pipeline fails", false},
		{"filter out test events", false},
		{"mask the topic name in the logs", false},
		{"the ssn column is indexed, copy the table to s3", false},
		{"rename the token field to api_token", false},
		{"use hash partitioning for the topic", false},
	} {
		if got := sensitiveCue(tc.prompt) != ""; got != tc.want {
			t.Errorf("sensitiveCue(%q) = %v, want %v", tc.prompt, got, tc.want)
		}
	}
}

// Every processor named as able to change a field must exist in this binary,
// or the check would silently accept nothing (or reject a real processor).
func TestFieldChangingProcessors_AreRealBuiltins(t *testing.T) {
	known := BuiltinProcessorRefs()
	for name := range fieldChangingProcessors {
		if _, ok := known[name]; !ok {
			t.Errorf("%q is not a builtin processor in this binary", name)
		}
	}
}

// Drift section G4. A request to remove or mask sensitive data is not
// matched by a pipeline that has no processor able to change a field, even
// when extraction learned nothing about it. The rows with no processor are
// the exposure: before this check they validated, matched and were handed
// back.
func TestGenerate_SensitiveIntentFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prompt    string
		candidate string
		wantOK    bool
	}{
		{"remove ssn, no processor", "export postgres customer records to s3, but remove the ssn field before writing", sensitivePipeline(""), false},
		{"remove ssn, field.exclude", "export postgres customer records to s3, but remove the ssn field before writing", sensitivePipeline(excludeSSN), true},
		// Extraction learns nothing from "anonymize": the capability judge
		// alone accepted this.
		{"anonymize, no processor", "anonymize customer records from postgres to s3", sensitivePipeline(""), false},
		{"anonymize, field.exclude", "anonymize customer records from postgres to s3", sensitivePipeline(excludeSSN), true},
		{"redact pii, only a filter", "copy postgres customers to s3 and redact pii", sensitivePipeline(onlyFilter), false},
		{"anonymize, standalone processor", "copy postgres customers to s3 and anonymize the data", sensitivePipeline(standaloneProc), true},
		{"keep and mask verbs, no processor", "copy postgres customers to s3, remove the ssn and keep the id field", sensitivePipeline(""), false},
		{"mask beside a denied object, no processor", "copy postgres customers to s3 and mask the topic name and the email field", sensitivePipeline(""), false},
		{"no cue, no processor", "copy postgres customers to s3", sensitivePipeline(""), true},
		{"no cue, spam emails filtered", "copy postgres customers to s3 but drop emails flagged as spam", sensitivePipeline(onlyFilter), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			is := is.New(t)
			p := &fakeProvider{replies: []string{tc.candidate}}
			res, err := Generate(context.Background(), Input{Prompt: tc.prompt, Provider: p, MaxAttempts: 1})
			is.True(res.Attempts[0].Report.OK()) // validates either way; only the judge differs
			if tc.wantOK {
				is.NoErr(err)
				is.Equal(res.SensitiveRequest, sensitiveCue(tc.prompt) != "")
				return
			}
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.Equal(ce.Code, CodeSensitiveIntentUnverified)
			is.Equal(ce.ConfigPath, "/pipelines/0/processors")
			is.True(ce.Suggestion != "")
			is.True(!res.Attempts[0].Semantic.Match)
			is.True(res.Attempts[0].Semantic.SensitiveIssue != "")
		})
	}
}

// The retry loop feeds the finding back, naming the code, and a corrected
// second candidate is accepted.
func TestGenerate_SensitiveIntentIsCorrectedInsideTheBudget(t *testing.T) {
	is := is.New(t)
	p := &fakeProvider{replies: []string{sensitivePipeline(""), sensitivePipeline(excludeSSN)}}
	prompt := "anonymize customer records from postgres to s3"

	res, err := Generate(context.Background(), Input{Prompt: prompt, Provider: p})

	is.NoErr(err)
	is.Equal(len(p.requests), 2)
	is.True(strings.Contains(p.requests[1].Prompt, "generate.sensitive_intent_unverified"))
	is.True(strings.Contains(res.Candidate, "field.exclude"))
}

// The sensitive finding survives the feedback cap even with many other
// issues, because it is listed first.
func TestFeedbackFromSemantic_SensitiveIssueSurvivesTheCap(t *testing.T) {
	is := is.New(t)
	issues := make([]string, MaxFeedbackFindings+3)
	for i := range issues {
		issues[i] = "missing required capability"
	}
	fb := FeedbackFromSemantic(SemanticResult{Issues: issues, SensitiveIssue: sensitiveIssue("ssn")})

	is.Equal(len(fb.Items), MaxFeedbackFindings)
	is.Equal(fb.Items[0].Code, CodeSensitiveIntentUnverified.String())
	is.Equal(fb.Truncated, 4)
}

// A candidate that cannot be parsed has no processor, so it fails closed.
func TestCandidateChangesFields(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, candidate string
		want            bool
	}{
		{"field.exclude", sensitivePipeline(excludeSSN), true},
		{"filter only", sensitivePipeline(onlyFilter), false},
		{"standalone", sensitivePipeline(standaloneProc), true},
		{"none", sensitivePipeline(""), false},
		{"garbage", ": : not yaml [", false},
	} {
		if got := candidateChangesFields(ctx, tc.candidate); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
