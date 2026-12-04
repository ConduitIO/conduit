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
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	"github.com/goccy/go-json"
	"pgregory.net/rapid"
)

// anyRef matches every ${NAME} in a pipeline file, references and the text of
// escaped literals alike: allowlisting a name too many is harmless.
var anyRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// resolvedSettings migrates one connector and returns the settings of each
// connector of its pipeline, by type, as Conduit reads them at start: the file
// parsed by the provisioning YAML parser, then env.ResolveSettings. set holds
// the variables the operator sets; every other variable the file names is set
// to "unrelated-<NAME>" and allowlisted, so a reference that should not be
// there resolves instead of failing.
func resolvedSettings(t *testing.T, name string, cfg map[string]string, set map[string]string) map[string]map[string]string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"name": name, "config": cfg})
	if err != nil {
		t.Fatal(err)
	}
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{{Name: "connector.json", Content: b}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	content := file(res, "pipelines/"+name+".yaml")
	if content == "" {
		t.Fatalf("no pipeline file for %s", name)
	}
	var names []string
	for _, m := range anyRef.FindAllStringSubmatch(content, -1) {
		names = append(names, m[1])
	}
	for n, v := range set {
		names = append(names, n)
		t.Setenv(n, v)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	for _, n := range names {
		if _, ok := set[n]; !ok {
			t.Setenv(n, "unrelated-"+n)
		}
	}
	allow, err := env.NewAllowlist(names)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]string{}
	for _, p := range parsePipelines(t, content) {
		for _, c := range p.Connectors {
			r, err := env.ResolveSettings(allow, c.Settings)
			if err != nil {
				t.Fatalf("Conduit cannot resolve %s's settings: %v", c.ID, err)
			}
			out[c.Type] = r
		}
	}
	return out
}

// Invariant 6: a Kafka Connect literal that spells one of migrate's own
// variables stays a literal. migrate writes ${env:ES_PASSWORD} as
// ${ES_PASSWORD}, so a literal ${ES_PASSWORD} elsewhere in the same config
// must not be written as that reference: Conduit would put the password into
// a topic name or a user name, where the broker and the logs show it. Whether
// a "$" is escaped must not depend on whether the literal's key sorts before
// or after the secret's key, so both orders are tested.
func TestSetting_LiteralSpellingOwnVariableStaysLiteral(t *testing.T) {
	const secret = "es-secret-value"
	es := func(over map[string]string) map[string]string {
		cfg := map[string]string{
			"connector.class":     "io.confluent.connect.elasticsearch.ElasticsearchSinkConnector",
			"topics":              "orders",
			"connection.url":      "https://es.internal.example:9200",
			"connection.username": "elastic",
			"connection.password": "${env:ES_PASSWORD}",
			"key.ignore":          "true",
		}
		for k, v := range over {
			cfg[k] = v
		}
		return cfg
	}
	s3 := func(over map[string]string) map[string]string {
		cfg := map[string]string{
			"connector.class": "io.confluent.connect.s3.S3SinkConnector",
			"topics":          "orders",
			"s3.bucket.name":  "example-bucket",
			"s3.region":       "eu-west-1",
			"format.class":    "io.confluent.connect.s3.format.json.JsonFormat",
			"flush.size":      "100",
		}
		for k, v := range over {
			cfg[k] = v
		}
		return cfg
	}
	for _, tc := range []struct {
		name      string
		cfg       map[string]string
		typ, key  string // the setting that holds the literal
		secretVar string
	}{
		// The reviewer's repro: topics and connection.username sort after
		// connection.password.
		{"es topics after the secret", es(map[string]string{"topics": "${ES_PASSWORD}"}), config.TypeSource, "topics", "ES_PASSWORD"},
		{"es username after the secret", es(map[string]string{"connection.username": "${ES_PASSWORD}"}), config.TypeDestination, "username", "ES_PASSWORD"},
		// The same text with its key before the secret's key, and after it:
		// s3.bucket.name sorts before s3.region.
		{"s3 literal before the secret", s3(map[string]string{"s3.bucket.name": "${S3_SECRET}", "s3.region": "${env:S3_SECRET}"}), config.TypeDestination, "aws.bucket", "S3_SECRET"},
		{"s3 literal after the secret", s3(map[string]string{"s3.bucket.name": "${env:S3_SECRET}", "s3.region": "${S3_SECRET}"}), config.TypeDestination, "aws.region", "S3_SECRET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolvedSettings(t, "spoof", tc.cfg, map[string]string{tc.secretVar: secret})
			want := "${" + tc.secretVar + "}"
			if v := got[tc.typ][tc.key]; v != want {
				t.Errorf("the literal %q in %s.%s resolves to %q", want, tc.typ, tc.key, v)
			}
		})
	}
}

// Round trip: a literal written by migrate and read by Conduit is the literal,
// for any text, including text that spells a variable migrate wrote into the
// same pipeline. One of s3.bucket.name and s3.region holds the value and the
// other the config-provider reference ${env:X}, which migrate writes as ${X},
// so the value's key sorts before the reference's key in one placement and
// after it in the other. The chain is the real one: migrate.Run, the
// provisioning YAML parser, env.ResolveSettings.
func TestSetting_DollarRoundTripProperty(t *testing.T) {
	fixed := []string{"pa$word", "$$", "${X}", "$", "$}", "${", "a$", "$${X}", "${X", "$X", "x$$y", "$$$", "${}", "${1}", "$1", "}$", "${X}${X}"}
	keys := map[string]string{"s3.bucket.name": "aws.bucket", "s3.region": "aws.region"}
	// check returns what is wrong with v's round trip when the key valueKey
	// holds it, "" when nothing is. Setup failures stop the outer test.
	check := func(t *testing.T, v, valueKey string) string {
		t.Helper()
		refKey := "s3.region"
		if valueKey == refKey {
			refKey = "s3.bucket.name"
		}
		got := resolvedSettings(t, "s3", map[string]string{
			"connector.class": "io.confluent.connect.s3.S3SinkConnector",
			"topics":          "orders",
			valueKey:          v,
			refKey:            "${env:X}",
			"format.class":    "io.confluent.connect.s3.format.json.JsonFormat",
			"flush.size":      "100",
		}, map[string]string{"X": "the-secret", "HOME": "/home/conduit", "word": "WORD"})
		if r := got[config.TypeDestination][keys[valueKey]]; r != v {
			return fmt.Sprintf("%s %q resolves to %q", valueKey, v, r)
		}
		if r := got[config.TypeDestination][keys[refKey]]; r != "the-secret" {
			return fmt.Sprintf("the reference ${env:X} in %s resolves to %q, not the variable's value", refKey, r)
		}
		return ""
	}
	for _, valueKey := range []string{"s3.bucket.name", "s3.region"} {
		for _, v := range fixed {
			t.Run(valueKey+"="+v, func(t *testing.T) {
				if msg := check(t, v, valueKey); msg != "" {
					t.Error(msg)
				}
			})
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		v := rapid.StringOfN(rapid.SampledFrom([]rune("${}Xa_1-")), 1, 12, -1).Draw(rt, "value")
		valueKey := rapid.SampledFrom([]string{"s3.bucket.name", "s3.region"}).Draw(rt, "key")
		if msg := check(t, v, valueKey); msg != "" {
			rt.Fatal(msg)
		}
	})
}

// The report names the consumer group the pipeline reads in as Kafka Connect
// names it, not as the pipeline file escapes it, and quotes it in the shell
// command it gives.
func TestReport_ConsumerGroupIsTheSourceValue(t *testing.T) {
	b, err := json.Marshal(map[string]any{"name": "s3$x", "config": map[string]string{
		"connector.class": "io.confluent.connect.s3.S3SinkConnector",
		"topics":          "orders",
		"s3.bucket.name":  "example-bucket",
		"s3.region":       "eu-west-1",
		"format.class":    "io.confluent.connect.s3.format.json.JsonFormat",
		"flush.size":      "100",
	}})
	if err != nil {
		t.Fatal(err)
	}
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", Inputs: []kcmigrate.Input{{Name: "connector.json", Content: b}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	report := file(res, "REPORT.md")
	if !strings.Contains(report, "consumer group connect-s3$x,") {
		t.Errorf("the report does not name the group connect-s3$x:\n%s", report)
	}
	if strings.Contains(report, "connect-s3$$x") {
		t.Errorf("the report shows the escaped group connect-s3$$x:\n%s", report)
	}
	if !strings.Contains(report, "--group 'connect-s3$x'") {
		t.Errorf("the kafka-consumer-groups command does not quote the group:\n%s", report)
	}
}
