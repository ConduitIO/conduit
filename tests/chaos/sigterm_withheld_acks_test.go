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

//go:build unix

package chaos

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ConduitIO/conduit#2990: a graceful stop on arch-v2 waits for the acks of the
// batch the destination holds. A destination that buffers and never acks (the
// standalonehold plugin: Write blocks) therefore parked the runtime's
// StopAll(ctx, false), which ran before the forced-stop escalation was armed,
// and SIGTERM never completed: the process had to be SIGKILLed. Invariant 7
// requires the exit to be bounded; the runtime's exitTimeout is 30s, and the
// forced stop fires in its last sixth.
const (
	// withheldAcksExitBound is the runtime's 30s exit timeout plus slack for a
	// loaded runner. The bug had no bound at all.
	withheldAcksExitBound = 50 * time.Second
	withheldAcksHoldWait  = 60 * time.Second
)

var (
	holdBuildOnce sync.Once
	holdPlugin    string
	errHoldBuild  error
)

func buildHoldPlugin(t *testing.T) string {
	t.Helper()
	holdBuildOnce.Do(func() {
		root, err := filepath.Abs(filepath.Join("..", ".."))
		if err != nil {
			errHoldBuild = err
			return
		}
		dir, err := os.MkdirTemp("", "chaos-hold-")
		if err != nil {
			errHoldBuild = err
			return
		}
		afterTests = append(afterTests, func() { _ = os.RemoveAll(dir) })
		holdPlugin = filepath.Join(dir, "conduit-connector-hold")
		cmd := exec.CommandContext(context.Background(), "go", "build", "-o", holdPlugin, "./tests/chaos/testdata/standalonehold")
		cmd.Dir = root
		if b, err := cmd.CombinedOutput(); err != nil {
			errHoldBuild = fmt.Errorf("go build standalonehold: %w\n%s", err, b)
		}
	})
	if errHoldBuild != nil {
		t.Fatalf("build hold plugin: %v", errHoldBuild)
	}
	return holdPlugin
}

// TestSIGTERM_DestinationWithholdingAcks_ExitsWithinBound runs the real binary
// on arch-v2 against a destination that never acks, sends SIGTERM once it holds
// records, and requires the process to exit on its own within the bound.
// Invariant 7 (bounded exit); invariant 1: nothing was acked upstream, so the
// held records replay on restart (the exit is the forced stop, at-least-once).
func TestSIGTERM_DestinationWithholdingAcks_ExitsWithinBound(t *testing.T) {
	conduitBin, _ := buildStandaloneBinaries(t)
	plugin := buildHoldPlugin(t)

	dir := t.TempDir()
	for _, d := range []string{"pipelines", "connectors", "processors"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(plugin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "connectors", "conduit-connector-hold"), b, 0o755); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(dir, "input.txt")
	var in strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&in, "%d\n", i)
	}
	if err := os.WriteFile(input, []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	pipeline := fmt.Sprintf(`version: "2.2"
pipelines:
  - id: p2990
    status: running
    connectors:
      - id: src
        type: source
        plugin: builtin:file
        settings:
          path: %q
      - id: dst
        type: destination
        plugin: standalone:hold
`, input)
	if err := os.WriteFile(filepath.Join(dir, "pipelines", "p.yaml"), []byte(pipeline), 0o600); err != nil {
		t.Fatal(err)
	}

	p := startConduit(t, conduitBin, dir, "HOLD_WRITE_STARTED", "--preview.pipeline-arch-v2")
	select {
	case <-p.seen:
	case <-p.exited:
		t.Fatalf("conduit exited before the destination held records: %v\n%s", p.err, p.output())
	case <-time.After(withheldAcksHoldWait):
		t.Fatalf("destination never received records within %s\n%s", withheldAcksHoldWait, p.output())
	}

	start := time.Now()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	select {
	case <-p.exited:
	case <-time.After(withheldAcksExitBound):
		t.Fatalf("conduit did not exit within %s of SIGTERM while a destination withheld acks (ConduitIO/conduit#2990)\n%s",
			withheldAcksExitBound, p.output())
	}
	t.Logf("exited %s after SIGTERM: %v", time.Since(start).Round(time.Millisecond), p.err)

	out := p.output()
	if !strings.Contains(out, "waiting for pipelines to stop running") {
		t.Fatalf("the shutdown progress was never logged\n%s", out)
	}

	// #3492: a forced stop is not a clean drain, and the exit status says so.
	// Before, the process exited 0 after the forced stop.
	if code := p.cmd.ProcessState.ExitCode(); code != 1 {
		t.Fatalf("exit code after a forced stop = %d, want 1 (runtime); a supervisor cannot tell it from a clean drain (#3492)\n%s", code, out)
	}
	if !strings.Contains(out, "code: lifecycle_v2.shutdown_forced") {
		t.Fatalf("the exit did not carry the stable error code lifecycle_v2.shutdown_forced\n%s", out)
	}

	verifyRedeliveredAfterForcedStop(t, conduitBin, dir)
}

// verifyRedeliveredAfterForcedStop restarts Conduit on the working directory a
// forced stop left behind, now with a destination that takes records, and
// requires all 100 records delivered and a clean (exit 0) drain on SIGTERM.
func verifyRedeliveredAfterForcedStop(t *testing.T, conduitBin, dir string) {
	t.Helper()
	// Invariant 7 / invariant 3: kill -9 at any instant is recoverable without
	// loss, and the forced stop is that. Nothing was acked upstream, so the
	// restart, now with a destination that takes records, delivers all 100.
	if err := os.WriteFile(filepath.Join(dir, "hold-release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p2 := startConduit(t, conduitBin, dir, "never", "--preview.pipeline-arch-v2")
	received := filepath.Join(dir, "received.txt")
	deadline := time.Now().Add(withheldAcksHoldWait)
	var got map[int]bool
	for {
		got = readReceived(t, received)
		if len(got) == 100 {
			break
		}
		select {
		case <-p2.exited:
			t.Fatalf("conduit exited before redelivering: %v\n%s", p2.err, p2.output())
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			var missing []int
			for i := 1; i <= 100; i++ {
				if !got[i] {
					missing = append(missing, i)
				}
			}
			sort.Ints(missing)
			t.Fatalf("restart delivered %d of 100 records, missing %v: records lost across a forced stop\n%s", len(got), missing, p2.output())
		}
	}

	// And the clean drain on the restart exits 0.
	if err := p2.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	select {
	case <-p2.exited:
	case <-time.After(withheldAcksExitBound):
		t.Fatalf("restart did not exit within %s of SIGTERM\n%s", withheldAcksExitBound, p2.output())
	}
	if code := p2.cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("exit code after a clean drain = %d, want 0\n%s", code, p2.output())
	}
}

// readReceived returns the set of record payloads (the file source's line
// numbers) the hold plugin wrote in accept mode. A missing file is empty.
func readReceived(t *testing.T, path string) map[int]bool {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	got := map[int]bool{}
	for _, l := range strings.Fields(string(b)) {
		if n, err := strconv.Atoi(l); err == nil {
			got[n] = true
		}
	}
	return got
}
