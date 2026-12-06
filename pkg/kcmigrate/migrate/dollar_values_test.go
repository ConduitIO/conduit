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
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/conduitio/conduit/pkg/foundation/env"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	provyaml "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
	"github.com/goccy/go-json"
)

func s3Settings(t *testing.T, over map[string]string) map[string]string {
	t.Helper()
	cfg := map[string]string{
		"connector.class": "io.confluent.connect.s3.S3SinkConnector",
		"topics":          "orders",
		"s3.bucket.name":  "example-bucket",
		"s3.region":       "eu-west-1",
		"format.class":    "io.confluent.connect.s3.format.json.JsonFormat",
		"flush.size":      "100",
		"key.converter":   "org.apache.kafka.connect.json.JsonConverter",
		"value.converter": "org.apache.kafka.connect.json.JsonConverter",
	}
	for k, v := range over {
		cfg[k] = v
	}
	e, err := rules.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(context.Background(), e, withValidator(Request{
		ConduitVersion: "v", RequiredSettings: BuiltinRequired,
		Inputs: []kcmigrate.Input{dollarInput(t, cfg)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range parsePipelines(t, file(res, "pipelines/s3.yaml")) {
		for _, c := range p.Connectors {
			if c.Type == config.TypeDestination {
				return c.Settings
			}
		}
	}
	t.Fatal("no destination")
	return nil
}

// Invariant 6: Conduit expands ${NAME} and $NAME in every setting when the
// pipeline starts and reads "$$" as a literal "$" (env.ResolveEnv). A Kafka
// Connect literal with a "$" must resolve back to itself; the worst case is an
// unrelated secret read from the Conduit process's environment.
func TestSetting_DollarInLiteralsIsEscaped(t *testing.T) {
	t.Setenv("AWS_SECRET_ACCESS_KEY", "UNRELATED-SECRET")
	t.Setenv("HOME", "/home/conduit")
	all, err := env.NewAllowlist([]string{"AWS_SECRET_ACCESS_KEY", "HOME", "word"})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"pa$word", "${HOME}", "$$", "$", "a$", "${AWS_SECRET_ACCESS_KEY}", "$1", "x$$y", "$${HOME}"} {
		t.Run(v, func(t *testing.T) {
			got := s3Settings(t, map[string]string{"s3.bucket.name": v})["aws.bucket"]
			resolved, err := env.ResolveEnv(all, got)
			if err != nil {
				t.Fatalf("Conduit cannot resolve the written value %q: %v", got, err)
			}
			if resolved != v {
				t.Errorf("literal %q is written as %q and resolves to %q", v, got, resolved)
			}
		})
	}
}

// A variable migrate wrote itself (a required setting the Kafka Connect config
// does not give) stays a reference, next to the escaped literals.
func TestSetting_ReferencesMigrateWroteStayReferences(t *testing.T) {
	got := s3Settings(t, map[string]string{"s3.bucket.name": "pa$word"})
	if got["aws.bucket"] != "pa$$word" {
		t.Errorf("bucket = %q", got["aws.bucket"])
	}
	var refs int
	for k, v := range got {
		if strings.Contains(v, "KC_S3_") {
			refs++
			if !strings.HasPrefix(v, "${KC_S3_") || strings.Contains(v, "$$") {
				t.Errorf("%s = %q: a variable migrate wrote was escaped", k, v)
			}
		}
	}
	if refs == 0 {
		t.Errorf("no required-setting variable in %v", got)
	}
}

func parsePipelines(t *testing.T, content string) []config.Pipeline {
	t.Helper()
	ps, err := provyaml.NewParser(log.Nop()).Parse(context.Background(), bytes.NewReader([]byte(content)))
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

func dollarInput(t *testing.T, cfg map[string]string) kcmigrate.Input {
	t.Helper()
	b, err := json.Marshal(map[string]any{"name": "s3", "config": cfg})
	if err != nil {
		t.Fatal(err)
	}
	return kcmigrate.Input{Name: "connector.json", Content: b}
}
