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

package emit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matryer/is"
)

// The floor compiled into migrate and the floor the release gate reads
// (.github/kafka-mirror-min-version.txt) must be the same number, or a release
// could pass the gate with a connector that migrate would refuse to pin, or the
// reverse.
func TestMirrorFloor_AgreesWithTheReleaseGateFile(t *testing.T) {
	is := is.New(t)
	b, err := os.ReadFile(filepath.Join("..", "..", "..", ".github", "kafka-mirror-min-version.txt"))
	is.NoErr(err)
	var floor string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			floor = l
		}
	}
	is.Equal(floor, MinKafkaMirrorConnectorVersion)
}

func TestAtLeastMirrorFloor(t *testing.T) {
	is := is.New(t)
	for v, want := range map[string]bool{
		"v0.18.0": false, "v0.18.1": false, "v0.19.0-rc.1": false, "v0.18.2-0.20261201000000-abcdef123456": false,
		"": false, "(devel)": false, "0.19.0": false,
		"v0.19.0": true, "v0.19.1": true, "v0.20.0": true, "v1.0.0": true,
	} {
		is.Equal(AtLeastMirrorFloor(v), want) // v
	}
}
