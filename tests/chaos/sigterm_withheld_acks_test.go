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
}
