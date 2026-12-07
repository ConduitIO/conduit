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
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/matryer/is"
)

// connSpec is one connector of a test pipeline with the processors on it.
type connSpec struct {
	plugin string
	procs  string // processor list items, indented 10 spaces (connector level)
}

// proc is one processor list item at the given indent.
func proc(indent int, id, plugin, settings string) string {
	pad := strings.Repeat(" ", indent)
	out := pad + "- id: " + id + "\n" + pad + "  plugin: \"builtin:" + plugin + "\"\n"
	if settings != "" {
		out += pad + "  settings:\n"
		for _, line := range strings.Split(strings.TrimSpace(settings), "\n") {
			out += pad + "    " + strings.TrimSpace(line) + "\n"
		}
	}
	return out
}

func excludeProc(indent int, id, fields string) string {
	return proc(indent, id, "field.exclude", `fields: "`+fields+`"`)
}

func renameProc(indent int, id, mapping string) string {
	return proc(indent, id, "field.rename", `mapping: "`+mapping+`"`)
}

// multiPipeline builds a pipeline with the given sources and destinations and
// pipeline-level processors (indent 6).
func multiPipeline(sources, dests []connSpec, pipelineProcs string) string {
	var b strings.Builder
	b.WriteString("version: \"2.2\"\npipelines:\n  - id: multi\n    status: running\n    connectors:\n")
	write := func(kind string, i int, c connSpec) {
		b.WriteString("      - id: " + kind + strings.Repeat("x", i) + "\n        type: " + kind + "\n        plugin: \"builtin:" + c.plugin + "\"\n")
		switch c.plugin {
		case "postgres":
			b.WriteString("        settings:\n          url: \"TODO\"\n          tables: \"customers\"\n          cdcMode: auto\n")
		case "kafka":
			b.WriteString("        settings:\n          servers: \"TODO\"\n          topic: \"TODO\"\n")
		case "file":
			b.WriteString("        settings:\n          path: \"/tmp/out.json\"\n")
		case "generator":
			b.WriteString("        settings:\n          format.type: structured\n          format.options.id: int\n          recordCount: 1\n")
		case "log":
			b.WriteString("        settings:\n          level: info\n")
		case "s3":
			b.WriteString("        settings:\n          aws.accessKeyId: \"TODO\"\n          aws.secretAccessKey: \"TODO\"\n          aws.region: \"TODO\"\n          aws.bucket: \"TODO\"\n          format: json\n")
		}
		if c.procs != "" {
			b.WriteString("        processors:\n" + c.procs)
		}
	}
	for i, c := range sources {
		write("source", i, c)
	}
	for i, c := range dests {
		write("destination", i, c)
	}
	if pipelineProcs != "" {
		b.WriteString("    processors:\n" + pipelineProcs)
	}
	return b.String()
}

const ssnBoth = ".Payload.After.ssn,.Payload.Before.ssn"

func uncovered(t *testing.T, prompt, candidate string) []string {
	t.Helper()
	nouns := mentionedSensitiveNouns(prompt)
	return uncoveredSensitiveNouns(context.Background(), prompt, nouns, candidate)
}

// A masking processor protects only the record paths it sits on (#3589
// review, blocking 1): one destination, or one of two sources, does not cover
// the others.
func TestUncovered_PerRecordPath(t *testing.T) {
	const prompt = "copy customers from postgres to kafka and file, drop the ssn"
	pg := func(procs string) connSpec { return connSpec{"postgres", procs} }
	for _, tc := range []struct {
		name      string
		candidate string
		covered   bool
	}{
		{
			"exclude on the file destination only; kafka gets the ssn",
			multiPipeline([]connSpec{pg("")}, []connSpec{{"kafka", ""}, {"file", excludeProc(10, "x", ssnBoth)}}, ""), false,
		},
		{
			"exclude on the kafka destination only",
			multiPipeline([]connSpec{pg("")}, []connSpec{{"kafka", excludeProc(10, "x", ssnBoth)}, {"file", ""}}, ""), false,
		},
		{
			"exclude on both destinations",
			multiPipeline([]connSpec{pg("")}, []connSpec{{"kafka", excludeProc(10, "x", ssnBoth)}, {"file", excludeProc(10, "y", ssnBoth)}}, ""), true,
		},
		{
			"pipeline-level exclude covers every destination",
			multiPipeline([]connSpec{pg("")}, []connSpec{{"kafka", ""}, {"file", ""}}, excludeProc(6, "x", ssnBoth)), true,
		},
		{
			"exclude on the source connector covers every destination",
			multiPipeline([]connSpec{pg(excludeProc(10, "x", ssnBoth))}, []connSpec{{"kafka", ""}, {"file", ""}}, ""), true,
		},
		{
			"a masking processor on a generator source does not cover the postgres source",
			multiPipeline([]connSpec{pg(""), {"generator", excludeProc(10, "x", ssnBoth)}}, []connSpec{{"kafka", ""}}, ""), false,
		},
		{
			"a processor on the postgres source does not cover the second source",
			multiPipeline([]connSpec{pg(excludeProc(10, "x", ssnBoth)), {"generator", ""}}, []connSpec{{"kafka", ""}}, ""), false,
		},
		{
			"every source masked",
			multiPipeline([]connSpec{pg(excludeProc(10, "x", ssnBoth)), {"generator", excludeProc(10, "y", ssnBoth)}}, []connSpec{{"kafka", ""}}, ""), true,
		},
		{
			"a generator source needs only the After side",
			multiPipeline([]connSpec{{"generator", ""}}, []connSpec{{"log", excludeProc(10, "x", ".Payload.After.ssn")}}, ""), true,
		},
		{
			"a postgres source needs both sides",
			multiPipeline([]connSpec{pg("")}, []connSpec{{"kafka", excludeProc(10, "x", ".Payload.After.ssn")}}, ""), false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := uncovered(t, prompt, tc.candidate)
			if tc.covered != (len(got) == 0) {
				t.Errorf("uncovered = %v, covered want %v", got, tc.covered)
			}
		})
	}
}

// A later processor that writes the field back voids the coverage (#3589
// review, blocking 2), and one that copies it away first leaves the copy.
func TestUncovered_OrderMatters(t *testing.T) {
	const prompt = "copy customers from postgres to kafka and drop the ssn"
	exclude := excludeProc(6, "ex", ssnBoth)
	for _, tc := range []struct {
		name    string
		procs   string
		covered bool
	}{
		{"exclude alone", exclude, true},
		{
			"exclude then rename ssn_raw to ssn on both sides",
			exclude + renameProc(6, "rn", ".Payload.After.ssn_raw:ssn,.Payload.Before.ssn_raw:ssn"), false,
		},
		{
			"exclude then rename ssn_raw to ssn, After only",
			exclude + renameProc(6, "rn", ".Payload.After.ssn_raw:ssn"), false,
		},
		{
			"exclude then an unrelated rename",
			exclude + renameProc(6, "rn", ".Payload.After.a:b,.Payload.Before.a:b"), true,
		},
		{
			"exclude then a non-masking field.set onto the field",
			exclude + proc(6, "st", "field.set", "field: \".Payload.After.ssn\"\nvalue: '{{ .Payload.After.ssn_raw }}'"), false,
		},
		{
			"exclude then a masking field.set onto the field stays covered",
			exclude + proc(6, "st", "field.set", "field: \".Payload.After.ssn\"\nvalue: \"***\""), true,
		},
		{
			"exclude then field.convert of the field",
			exclude + proc(6, "cv", "field.convert", "field: \".Payload.After.ssn\"\ntype: string"), false,
		},
		{
			"exclude then json.decode may rebuild the payload",
			exclude + proc(6, "jd", "json.decode", "field: \".Payload.After\""), false,
		},
		{
			"exclude then a decode, then the exclude again",
			exclude + proc(6, "jd", "json.decode", "field: \".Payload.After\"") + excludeProc(6, "ex2", ssnBoth), true,
		},
		{
			"exclude then json.encode keeps it covered",
			exclude + proc(6, "je", "json.encode", "field: \".Payload.After\""), true,
		},
		{
			"exclude then a standalone plugin proves nothing",
			exclude + "      - id: sa\n        plugin: \"standalone:anything\"\n", false,
		},
		{
			"exclude then custom.javascript proves nothing",
			exclude + proc(6, "js", "custom.javascript", "script: \"function process(r){return r;}\""), false,
		},
		// The value is read or moved away before the exclude: the copy stays.
		{
			"rename ssn to ssn_raw, then exclude ssn: the value moved, it did not go",
			renameProc(6, "rn", ".Payload.After.ssn:ssn_raw,.Payload.Before.ssn:ssn_raw") + exclude, false,
		},
		{
			"field.set copies the ssn into another field, then exclude",
			proc(6, "cp", "field.set", "field: \".Payload.After.note\"\nvalue: '{{ .Payload.After.ssn }}'") + exclude, false,
		},
		{
			"custom.javascript before the exclude may have copied it",
			proc(6, "js", "custom.javascript", "script: \"function process(r){return r;}\"") + exclude, false,
		},
		{
			"a filter before the exclude is harmless",
			proc(6, "fl", "filter", "condition: '{{ eq .Payload.After.status \"active\" }}'") + exclude, true,
		},
		{
			"a conditional exclude covers nothing",
			"      - id: cx\n        plugin: \"builtin:field.exclude\"\n        condition: '{{ eq .Payload.After.vip \"no\" }}'\n        settings:\n          fields: \"" + ssnBoth + "\"\n", false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cand := multiPipeline([]connSpec{{"postgres", ""}}, []connSpec{{"kafka", ""}}, tc.procs)
			got := uncovered(t, prompt, cand)
			if tc.covered != (len(got) == 0) {
				t.Errorf("uncovered = %v, covered want %v", got, tc.covered)
			}
		})
	}
}

// A dead-letter queue other than the built-in log can carry the record that
// failed before the protective processor ran.
func TestUncovered_DLQOtherThanLogLeaks(t *testing.T) {
	cand := multiPipeline([]connSpec{{"postgres", ""}}, []connSpec{{"kafka", ""}}, excludeProc(6, "ex", ssnBoth))
	is := is.New(t)
	is.Equal(len(uncovered(t, "copy customers from postgres to kafka and drop the ssn", cand)), 0)
	withDLQ := cand + "    dead-letter-queue:\n      plugin: \"builtin:kafka\"\n      settings:\n        servers: \"TODO\"\n        topic: \"dlq\"\n"
	is.Equal(uncovered(t, "copy customers from postgres to kafka and drop the ssn", withDLQ), []string{nounSSN})
}

// Every row is a sensitive request the first revision of the floor did not
// detect (the #3589 review's list). A candidate that removes an unrelated
// field never passes; a candidate that removes the named field on both sides
// does. fields is what the passing candidate excludes.
func TestSensitiveDetection_ReviewerCases(t *testing.T) {
	const copyTo = "copy customers from postgres to kafka and "
	for _, tc := range []struct{ prompt, field string }{
		{"drop the customer name field", "customer_name"},
		{"hash the customer_name column", "customer_name"},
		{"remove the user_mail field", "user_mail"},
		{"drop the mailAddr field", "mailAddr"},
		{"drop the client IP", "client_ip"},
		{"remove the user_ip column", "user_ip"},
		{"drop the ipv4 field", "ipv4"},
		{"remove the salary field", "salary"},
		{"remove the compensation field", "compensation"},
		{"drop the gender column", "gender"},
		{"drop the race column", "race"},
		{"drop the religion column", "religion"},
		{"remove the zip code", "zip_code"},
		{"remove the postal code", "postal_code"},
		{"drop the geolocation", "geolocation"},
		{"remove the bank details", "bank_detail"},
		{"remove the session id", "session_id"},
		{"remove the auth cookie", "auth_cookie"},
		{"delete the AWS keys", "aws_key"},
		{"drop the msisdn field", "msisdn"},
		{"drop the mobile field", "mobile"},
		{"eliminar el numero de seguro social", "seguro_social"},
		{"eliminar el correo electrónico", "correo_electronico"},
		{"entferne die Sozialversicherungsnummer", "sozialversicherungsnummer"},
		{"entferne die Telefonnummer", "telefonnummer"},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			is := is.New(t)
			prompt := copyTo + tc.prompt
			nouns := mentionedSensitiveNouns(prompt)
			is.True(hasConcreteTarget(nouns)) // detected, with a field to verify

			wrong := multiPipeline([]connSpec{{"postgres", ""}}, []connSpec{{"kafka", ""}}, excludeProc(6, "x", ".Payload.After.id,.Payload.Before.id"))
			is.True(len(uncoveredSensitiveNouns(context.Background(), prompt, nouns, wrong)) > 0)

			both := ".Payload.After." + tc.field + ",.Payload.Before." + tc.field
			right := multiPipeline([]connSpec{{"postgres", ""}}, []connSpec{{"kafka", ""}}, excludeProc(6, "x", both))
			if got := uncoveredSensitiveNouns(context.Background(), prompt, nouns, right); len(got) != 0 {
				t.Errorf("excluding %s should cover %q, uncovered: %v (nouns %v)", tc.field, tc.prompt, got, nouns)
			}
		})
	}
}

// Through Generate: a pipeline that removes an unrelated field is refused for
// each, never reported as verified.
func TestGenerate_ReviewerCases_WrongFieldNeverVerifies(t *testing.T) {
	wrong := sensitivePipeline(excludeFields(".Payload.After.id,.Payload.Before.id"))
	for _, prompt := range []string{
		"copy customers from postgres to s3 and drop the customer name field",
		"copy customers from postgres to s3 and remove the user_mail field",
		"copy customers from postgres to s3 and drop the client IP",
		"copy customers from postgres to s3 and ensure the output is GDPR compliant",
		"copy customers from postgres to s3 and make sure it is HIPAA compliant",
		"copy customers from postgres to s3 and de-identify customer rows",
		"copy customers from postgres to s3 and eliminar el número de seguro social y el correo electrónico",
		"copy customers from postgres to s3 and entferne die Sozialversicherungsnummer",
		"copy customers from postgres to s3 and tokenize the records",
	} {
		t.Run(prompt, func(t *testing.T) {
			is := is.New(t)
			p := &fakeProvider{replies: []string{wrong, wrong, wrong}}
			_, err := Generate(context.Background(), Input{Prompt: prompt, Provider: p})
			ce, ok := conduiterr.Get(err)
			is.True(ok)
			is.True(ce.Code == CodeSensitiveIntentUnverified || ce.Code == CodeSensitiveIntentUnsupported)
		})
	}
}

// Removing the named field on both sides passes through Generate.
func TestGenerate_NamedFieldCoveredPasses(t *testing.T) {
	is := is.New(t)
	cand := sensitivePipeline(excludeFields(".Payload.After.customer_name,.Payload.Before.customer_name"))
	res, err := Generate(context.Background(), Input{
		Prompt:   "copy customers from postgres to s3 and drop the customer name field",
		Provider: &fakeProvider{replies: []string{cand}}, MaxAttempts: 1,
	})
	is.NoErr(err)
	is.True(!res.SensitivePassthrough)
}

// Field phrases and identifiers around a protective verb.
func TestRequestFieldTargets(t *testing.T) {
	for _, tc := range []struct {
		prompt string
		want   []string
	}{
		{"drop the customer name field", nil}, // "customer name" is a table noun: the noun is checked
		{"drop the foo_bar field", []string{"field:foo_bar"}},
		{"hash the fooBar column", []string{"field:fooBar"}},
		{"remove the shoe size and arm length columns", []string{"field:arm_length", "field:shoe_size"}},
		{"remove the shoe size, arm length and hat size attributes", []string{"field:hat_size", "field:arm_length", "field:shoe_size"}},
		{"remove the ssn but keep the id field", nil},
		{"drop the ssn and keep the user_id", nil},
		{"read from PostgreSQL, drop the ssn", nil},
		{"remove .Payload.After.legacy_id", []string{"field:legacy_id"}},
		{"the legacy_code field should be removed", []string{"field:legacy_code"}},
		{"copy the id field as is, no changes", nil}, // no protective verb
	} {
		got := requestFieldTargets(tc.prompt)
		slices.Sort(got)
		want := slices.Clone(tc.want)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("requestFieldTargets(%q) = %v, want %v", tc.prompt, got, want)
		}
	}
}

// The floor is never narrower than #3685's blanket: for every prompt with a
// blanket match, the request either names something to verify or is flagged
// as generic/unmapped (which fails closed).
func TestSensitiveFloor_NeverNarrowerThanTheBlanket(t *testing.T) {
	check := func(t *testing.T, prompt string) {
		t.Helper()
		if len(SensitiveTerms(prompt)) == 0 {
			return
		}
		if len(mentionedSensitiveNouns(prompt)) == 0 {
			t.Errorf("blanket matches %v but the floor requires nothing for %q", SensitiveTerms(prompt), prompt)
		}
	}
	for _, p := range sensitivePrompts {
		check(t, p)
	}
	vocab := append(append([]string{}, "read", "from", "postgres", "to", "kafka", "the", "and", "a", "field", "column", "records", "rows", "id", "all", "it", "keep", "but", ",", ".", "customer", "table", "data", "everything", "else"),
		SensitiveTerms("mask redact remove drop exclude strip delete omit hash encrypt anonymise pseudonymise obfuscate scrub tokenise de-identify hide censor sanitise without except leave out filter out take out get rid of ssn social security email password phone card dob date of birth address pii personal sensitive confidential salary passport tax id gdpr hipaa pci eliminar entferne supprimer sozialversicherungsnummer")...)
	vocab = append(vocab, strings.Fields("mask redact remove drop exclude strip delete omit hash encrypt anonymise pseudonymise obfuscate scrub tokenise hide censor sanitise without except ssn email password phone card dob address pii personal sensitive confidential salary passport gdpr hipaa pci")...)
	rng := rand.New(rand.NewSource(3589))
	for i := 0; i < 3000; i++ {
		n := 2 + rng.Intn(9)
		words := make([]string, n)
		for j := range words {
			words[j] = vocab[rng.Intn(len(vocab))]
		}
		check(t, strings.Join(words, " "))
	}
}

func FuzzSensitiveFloor_NeverNarrowerThanTheBlanket(f *testing.F) {
	for _, p := range sensitivePrompts {
		f.Add(p)
	}
	f.Add("drop the customer name field")
	f.Add("de-identify customer rows")
	f.Add("eliminar el número de seguro social")
	f.Fuzz(func(t *testing.T, prompt string) {
		if len(SensitiveTerms(prompt)) > 0 && len(mentionedSensitiveNouns(prompt)) == 0 {
			t.Errorf("blanket matches %v but the floor requires nothing for %q", SensitiveTerms(prompt), prompt)
		}
	})
}

// The suggested fix for a field the request named is that field on both
// images, and the error message names it without the internal marker.
func TestSuggestedFix_NamesRequestedFields(t *testing.T) {
	is := is.New(t)
	fix := suggestedSensitiveFix("", []string{"field:customer_name", nounSSN})
	is.True(strings.Contains(fix, ".Payload.After.customer_name,.Payload.Before.customer_name"))
	is.True(strings.Contains(fix, ".Payload.After.ssn,.Payload.Before.ssn"))
	is.True(!strings.Contains(fix, "field:"))
	is.True(!strings.Contains(sensitiveIssue([]string{"field:customer_name"}, fix), "field:"))
	// The suggestion round-trips: that pipeline passes the floor.
	prompt := "copy customers from postgres to kafka and drop the foo_bar field"
	nouns := mentionedSensitiveNouns(prompt)
	cand := multiPipeline([]connSpec{{"postgres", ""}}, []connSpec{{"kafka", ""}}, excludeProc(6, "x", ".Payload.After.foo_bar,.Payload.Before.foo_bar"))
	is.Equal(len(uncoveredSensitiveNouns(context.Background(), prompt, nouns, cand)), 0)
}

// "mask the full_name and last_name columns" names its fields; the class-verb
// fallback must not add the unsatisfiable generic category on top (the #3589
// review's non-blocking false positive).
func TestMaskNamedColumnsIsNotGeneric(t *testing.T) {
	is := is.New(t)
	nouns := mentionedSensitiveNouns("copy users from postgres to s3 and mask the full_name and last_name columns")
	is.True(!slices.Contains(nouns, nounPII))
	is.True(slices.Contains(nouns, "field:full_name") && slices.Contains(nouns, "field:last_name"))
	cand := sensitivePipeline(excludeFields(".Payload.After.full_name,.Payload.Before.full_name,.Payload.After.last_name,.Payload.Before.last_name"))
	res, err := Generate(context.Background(), Input{
		Prompt:   "copy users from postgres to s3 and mask the full_name and last_name columns",
		Provider: &fakeProvider{replies: []string{cand}}, MaxAttempts: 1,
	})
	is.NoErr(err)
	is.True(!res.SensitivePassthrough)
}
