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

package smtoracle

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"golang.org/x/mod/modfile"
)

// The fixtures hold what Conduit's built-in connectors produced, so a bump of a
// connector in go.mod changes what the translators are tested against. These tests
// fail offline, in the ordinary `test` job, when the capture is older than go.mod
// (SMT pack design, drift check A6). The fix is a re-capture, never an edit of
// provenance.json: capture.sh writes it from go.mod.

// connectorModules maps a key of provenance.json's "conduit" object to the Go
// module whose version it records. A key not listed here fails the test, so a
// connector added to the capture cannot go unchecked.
var connectorModules = map[string]string{
	"postgresConnector": "github.com/conduitio/conduit-connector-postgres",
	"fileConnector":     "github.com/conduitio/conduit-connector-file",
}

type provenance struct {
	Kafka    pinned            `json:"kafka"`
	Debezium pinned            `json:"debezium"`
	Postgres pinned            `json:"postgres"`
	JDK      pinned            `json:"jdk"`
	Conduit  map[string]string `json:"conduit"`
}

type pinned struct {
	Version string `json:"version"`
	Image   string `json:"image"`
}

func readProvenance(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("goldens/" + provenanceFile)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// checkConnectorVersions returns one line per way provenance and go.mod disagree.
func checkConnectorVersions(provJSON, goMod []byte) ([]string, error) {
	var p provenance
	if err := json.Unmarshal(provJSON, &p); err != nil {
		return nil, fmt.Errorf("provenance.json: %w", err)
	}
	mf, err := modfile.ParseLax("go.mod", goMod, nil)
	if err != nil {
		return nil, fmt.Errorf("go.mod: %w", err)
	}
	required := map[string]string{}
	for _, r := range mf.Require {
		required[r.Mod.Path] = r.Mod.Version
	}

	var problems []string
	keys := make([]string, 0, len(p.Conduit))
	for k := range p.Conduit {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		mod, ok := connectorModules[k]
		if !ok {
			problems = append(problems, fmt.Sprintf("provenance.json conduit.%s has no module in connectorModules: add it, with the module go.mod pins", k))
			continue
		}
		if got := required[mod]; got != p.Conduit[k] {
			problems = append(problems, fmt.Sprintf("conduit.%s is %q in provenance.json but go.mod pins %s at %q", k, p.Conduit[k], mod, got))
		}
	}
	for k, mod := range connectorModules {
		if _, ok := p.Conduit[k]; !ok {
			problems = append(problems, fmt.Sprintf("provenance.json has no conduit.%s (%s)", k, mod))
		}
	}
	sort.Strings(problems)
	return problems, nil
}

func TestProvenanceMatchesGoMod(t *testing.T) {
	goMod, err := os.ReadFile("../../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	problems, err := checkConnectorVersions(readProvenance(t), goMod)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) > 0 {
		t.Fatalf("the committed fixtures were captured with other connector versions than go.mod pins:\n  %s\n"+
			"re-capture with tests/migrate/smt-oracle/capture.sh and review the diff (README, \"Re-capturing\")",
			strings.Join(problems, "\n  "))
	}
}

// TestProvenanceCheckCanFail keeps the check above honest: a go.mod that moved a
// connector, and a provenance with a missing or unknown key, are all reported.
func TestProvenanceCheckCanFail(t *testing.T) {
	const prov = `{"conduit": {"postgresConnector": "v0.21.0", "fileConnector": "v0.13.0"}}`
	const goMod = "module x\n\ngo 1.25\n\nrequire (\n" +
		"\tgithub.com/conduitio/conduit-connector-postgres %s\n" +
		"\tgithub.com/conduitio/conduit-connector-file v0.13.0\n)\n"
	for name, tc := range map[string]struct {
		prov, goMod string
		want        string
	}{
		"equal":           {prov, fmt.Sprintf(goMod, "v0.21.0"), ""},
		"postgres bumped": {prov, fmt.Sprintf(goMod, "v0.24.1"), `conduit.postgresConnector is "v0.21.0" in provenance.json but go.mod pins github.com/conduitio/conduit-connector-postgres at "v0.24.1"`},
		"key missing":     {`{"conduit": {"fileConnector": "v0.13.0"}}`, fmt.Sprintf(goMod, "v0.21.0"), "has no conduit.postgresConnector"},
		"unknown key":     {`{"conduit": {"postgresConnector": "v0.21.0", "fileConnector": "v0.13.0", "kafkaConnector": "v0.18.0"}}`, fmt.Sprintf(goMod, "v0.21.0"), "conduit.kafkaConnector has no module"},
	} {
		t.Run(name, func(t *testing.T) {
			problems, err := checkConnectorVersions([]byte(tc.prov), []byte(tc.goMod))
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(problems, "\n")
			if tc.want == "" && got != "" || !strings.Contains(got, tc.want) {
				t.Fatalf("problems = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestProvenanceMatchesCapturePins checks provenance.json against the pins at the top
// of capture.sh, which is what a capture pulled. A hand edit of either (the Postgres pin was
// moved once without capture.sh's written version) is reported here, not at the next nightly.
func TestProvenanceMatchesCapturePins(t *testing.T) {
	sh, err := os.ReadFile("capture.sh")
	if err != nil {
		t.Fatal(err)
	}
	var p provenance
	if err := json.Unmarshal(readProvenance(t), &p); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		envVar, key string
		got         pinned
	}{
		{"KAFKA_IMAGE", "kafka", p.Kafka},
		{"DEBEZIUM_IMAGE", "debezium", p.Debezium},
		{"POSTGRES_IMAGE", "postgres", p.Postgres},
		{"JDK_IMAGE", "jdk", p.JDK},
	} {
		t.Run(tc.key, func(t *testing.T) {
			m := regexp.MustCompile(`(?m)^` + tc.envVar + `=\$\{` + tc.envVar + `:-[^@}]+@(sha256:[0-9a-f]{64})\}`).FindSubmatch(sh)
			if m == nil {
				t.Fatalf("no pinned default for %s in capture.sh", tc.envVar)
			}
			if string(m[1]) != tc.got.Image {
				t.Errorf("provenance.json %s image is %s, capture.sh pins %s", tc.key, tc.got.Image, m[1])
			}
			// The version capture.sh writes into provenance.json.
			v := regexp.MustCompile(`"` + tc.key + `": \{"version": "([^"]*)"`).FindSubmatch(sh)
			if v == nil {
				t.Fatalf("capture.sh writes no %s version", tc.key)
			}
			if string(v[1]) != tc.got.Version {
				t.Errorf("provenance.json %s version is %q, capture.sh writes %q", tc.key, tc.got.Version, v[1])
			}
		})
	}
}
