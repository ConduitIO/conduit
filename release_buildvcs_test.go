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

package conduit

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestReleaseBuildsStampVCS: Go records vcs.revision in a binary only when it
// builds a package of the main module; a build from a .go file ("go build
// ./cmd/conduit/main.go") carries no VCS settings at all. The v0.23.0 release
// was built that way, and its Kafka Connect API answered GET / with
// "commit":"unknown". Every config that builds the conduit binary must name the
// package, and GoReleaser must run scripts/check-build-vcs.sh after each build
// so a release without the stamp fails instead of shipping.
func TestReleaseBuildsStampVCS(t *testing.T) {
	goFile := regexp.MustCompile(`\./cmd/conduit/\S*\.go\b`)

	t.Run("goreleaser", func(t *testing.T) {
		b, err := os.ReadFile(".goreleaser.yml")
		if err != nil {
			t.Fatal(err)
		}
		mains := regexp.MustCompile(`(?m)^\s+-?\s*main:\s*(\S+)\s*$`).FindAllStringSubmatch(string(b), -1)
		if len(mains) == 0 {
			t.Fatal(".goreleaser.yml: no build main found; update this test if the build moved")
		}
		for _, m := range mains {
			if strings.HasSuffix(m[1], ".go") {
				t.Errorf(".goreleaser.yml: main %s is a file; name the package (./cmd/conduit) so the binary carries vcs.revision", m[1])
			}
		}
		if !regexp.MustCompile(`(?m)^\s+- cmd: \./scripts/check-build-vcs\.sh "\{\{ \.Path \}\}" "\{\{ \.FullCommit \}\}"\s*$`).Match(b) {
			t.Error(".goreleaser.yml: the build must run scripts/check-build-vcs.sh on every binary with {{ .Path }} and {{ .FullCommit }} as a post hook")
		}
	})

	t.Run("Makefile", func(t *testing.T) {
		b, err := os.ReadFile("Makefile")
		if err != nil {
			t.Fatal(err)
		}
		builds := 0
		for _, line := range logicalLines(string(b)) {
			if strings.HasPrefix(strings.TrimSpace(line), "#") || !strings.Contains(line, "go build ") || !strings.Contains(line, "./cmd/conduit") {
				continue
			}
			builds++
			if goFile.MatchString(line) {
				t.Errorf("Makefile: go build of a file carries no vcs.revision; name the package: %s", strings.TrimSpace(line))
			}
		}
		if builds == 0 {
			t.Error("Makefile: no go build of ./cmd/conduit found; update this test if the build moved")
		}
	})
}
