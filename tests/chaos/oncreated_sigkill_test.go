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

package chaos

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/matryer/is"
)

// TestSIGKILL_AfterOpen_OnCreatedNotRedelivered is #3813. A source gets the
// "created" lifecycle event, its plugin opens and reads, and the process is
// SIGKILLed before the persister's timer would have written LastActiveConfig
// (the timer is set to 10 minutes, so on a version that writes it in the
// background the kill always lands inside that window). The restart must not
// deliver "created" again: connectors read it as "first run ever", and a
// Kinesis source with startFromLatest restarts at the tip of the stream on
// it, skipping every record it read but did not ack and every record written
// while it was down (invariant 3).
//
// On a version with the bug the second child delivers the event again and the
// log holds two lines.
func TestSIGKILL_AfterOpen_OnCreatedNotRedelivered(t *testing.T) {
	is := is.New(t)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "oncreated.log")
	cfg := childConfig{
		dbDir:          dir + "/db",
		upstreamDir:    dir + "/upstream",
		total:          100,
		holdAt:         10,
		persistDelayMS: 600_000, // only Open's own write can make LastActiveConfig durable
	}
	env := append(cfg.env(), envOnCreatedMode+"="+envValueTrue, envOnCreatedLog+"="+logPath)

	first := spawnChildWithEnv(t, env)
	first.waitForMarker(t, markerOnCreatedReading, 60*time.Second)
	first.sigkill(t)
	is.Equal(countCreated(t, logPath), 1) // the first start is a first start

	second := spawnChildWithEnv(t, env)
	second.waitForMarker(t, markerOnCreatedReading, 60*time.Second)
	second.sigkill(t)
	if got := countCreated(t, logPath); got != 1 {
		t.Fatalf("\"created\" was delivered %d times across a SIGKILL after the plugin opened, want 1 (#3813)\n%s",
			got, second.diagnostics())
	}
}

// countCreated counts the "created" lines the plugin wrote to path.
func countCreated(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return strings.Count(string(b), "created\n")
}
