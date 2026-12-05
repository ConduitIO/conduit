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

package deployposition

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	json "github.com/goccy/go-json"
)

const (
	binEnvVar    = "CONDUIT_DEPLOYPOSITION_BIN"
	oldBinEnvVar = "CONDUIT_DEPLOYPOSITION_OLD_BIN"
	firstBatch   = 100
	waitTimeout  = 90 * time.Second
	exitTimeout  = 30 * time.Second
	pipelineID   = "deployed"
)

func binary(t *testing.T) string {
	t.Helper()
	if b := os.Getenv(binEnvVar); b != "" {
		return b
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "conduit")
	cmd := exec.CommandContext(context.Background(), "go", "build", "-o", out, "./cmd/conduit")
	cmd.Dir = root
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	return out
}

type server struct {
	cmd    *exec.Cmd
	exited chan struct{}
	err    error
	mu     sync.Mutex
	lines  []string
}

func (s *server) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.lines, "\n")
}

func freeAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

type env struct {
	bin, dir, grpc, http string
	// cliBin is the binary the CLI commands run (bin when empty). The
	// older-server test runs the old binary's server and both CLIs.
	cliBin string
}

func (e env) common() []string {
	return []string{
		"--pipelines.path", filepath.Join(e.dir, "pipelines"),
		"--connectors.path", filepath.Join(e.dir, "connectors"),
		"--processors.path", filepath.Join(e.dir, "processors"),
		"--connectors.file.allowed-dirs", e.dir,
		"--db.type", "badger",
		"--db.badger.path", filepath.Join(e.dir, "db"),
		"--api.grpc.address", e.grpc,
		"--api.http.address", e.http,
	}
}

func (e env) startServer(t *testing.T) *server { return e.startServerWith(t) }

// startServerWith starts `conduit run` with extra flags (for example
// --pipelines.allow-position-reset=kp).
func (e env) startServerWith(t *testing.T, extra ...string) *server {
	t.Helper()
	args := append([]string{"run", "--log.format", "json", "--log.level", "info"}, e.common()...)
	args = append(args, extra...)
	cmd := exec.CommandContext(context.Background(), e.bin, args...)
	cmd.Dir = e.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + e.dir}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = w, w
	s := &server{cmd: cmd, exited: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	_ = w.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			s.mu.Lock()
			s.lines = append(s.lines, sc.Text())
			s.mu.Unlock()
		}
	}()
	go func() {
		err := cmd.Wait()
		<-done
		s.err = err
		close(s.exited)
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-s.exited
		_ = r.Close()
	})
	// Wait for the API.
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if _, err := e.cli(t, "pipelines", "ls"); err == nil {
			return s
		}
		select {
		case <-s.exited:
			t.Fatalf("server exited early: %v\n%s", s.err, s.output())
		case <-time.After(300 * time.Millisecond):
		}
	}
	t.Fatalf("server API did not come up\n%s", s.output())
	return nil
}

func (s *server) stop(t *testing.T) {
	t.Helper()
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.exited:
	case <-time.After(exitTimeout):
		t.Fatalf("no exit within %s of SIGTERM\n%s", exitTimeout, s.output())
	}
	if s.err != nil {
		t.Fatalf("exit after SIGTERM: %v\n%s", s.err, s.output())
	}
}

// cli runs a conduit CLI command against the server and returns its combined
// output.
func (e env) cli(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cli := e.cliBin
	if cli == "" {
		cli = e.bin
	}
	cmd := exec.CommandContext(ctx, cli, append(args, "--api.grpc.address", e.grpc)...)
	cmd.Dir = e.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + e.dir}
	b, err := cmd.CombinedOutput()
	return string(b), err
}

func lines(from, to int) string {
	var sb strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&sb, "%d\n", i)
	}
	return sb.String()
}

func readLines(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	s := strings.TrimRight(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func waitForOutput(t *testing.T, path string, n int, srv *server) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if len(readLines(path)) >= n {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("output has %d lines after %s, want %d\n%s", len(readLines(path)), waitTimeout, n, srv.output())
}

func (e env) layout(t *testing.T) (in, out string) {
	t.Helper()
	for _, d := range []string{"pipelines", "connectors", "processors"} {
		if err := os.MkdirAll(filepath.Join(e.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	in = filepath.Join(e.dir, "input.txt")
	out = filepath.Join(e.dir, "output.txt")
	if err := os.WriteFile(in, []byte(lines(1, firstBatch)), 0o600); err != nil {
		t.Fatal(err)
	}
	return in, out
}

// spec writes a deploy file whose source connector has the given id.
func (e env) spec(t *testing.T, name, sourceID, in, out string) string {
	t.Helper()
	path := filepath.Join(e.dir, name)
	yaml := fmt.Sprintf(`version: "2.2"
pipelines:
  - id: %s
    status: stopped
    connectors:
      - id: %s
        type: source
        plugin: builtin:file
        settings:
          path: %q
      - id: dst
        type: destination
        plugin: builtin:file
        settings:
          path: %q
`, pipelineID, sourceID, in, out)
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendLines(t *testing.T, path string, from, to int) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(lines(from, to)); err != nil {
		t.Fatal(err)
	}
}

// startAndDrain starts the pipeline and waits until the output has n lines.
func (e env) startAndDrain(t *testing.T, srv *server, out string, n int) {
	t.Helper()
	if o, err := e.cli(t, "pipelines", "start", pipelineID); err != nil {
		t.Fatalf("start: %v\n%s", err, o)
	}
	waitForOutput(t, out, n, srv)
	// Stop through the CLI so the position is persisted before the next step.
	if o, err := e.cli(t, "pipelines", "stop", pipelineID); err != nil {
		t.Fatalf("stop: %v\n%s", err, o)
	}
	time.Sleep(time.Second)
}

// TestSourceRename_RefusedWithoutFlag_KeepsPosition covers bug B's second and
// third problems with this tree's server and CLI. A deployed pipeline has read
// 100 records. The file is changed to rename the source connector (so the plan
// deletes the old id and creates a new one):
//
//   - the plan, with --json, names the dropped position;
//   - `--apply --yes` is refused with provisioning.position_reset_refused, and
//     nothing changes: the pipeline resumes from its position (no replay);
//   - with --allow-position-reset the apply goes through, and the renamed
//     connector re-reads from the start (the consequence the flag names).
func TestSourceRename_RefusedWithoutFlag_KeepsPosition(t *testing.T) {
	e := env{bin: binary(t), dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	in, out := e.layout(t)
	srv := e.startServer(t)

	if o, err := e.cli(t, "pipelines", "deploy", e.spec(t, "v1.yaml", "src", in, out), "--apply", "--yes"); err != nil {
		t.Fatalf("deploy: %v\n%s", err, o)
	}
	e.startAndDrain(t, srv, out, firstBatch)

	renamed := e.spec(t, "v2.yaml", "src2", in, out)

	// 1. The plan says it.
	o, err := e.cli(t, "pipelines", "deploy", renamed, "--json")
	if err != nil {
		t.Fatalf("plan: %v\n%s", err, o)
	}
	var plan struct {
		Summary struct {
			DropsPosition []string `json:"dropsPosition"`
		} `json:"summary"`
	}
	if err := json.Unmarshal([]byte(o), &plan); err != nil {
		t.Fatalf("plan is not JSON: %v\n%s", err, o)
	}
	if len(plan.Summary.DropsPosition) != 1 || plan.Summary.DropsPosition[0] != pipelineID+":src" {
		t.Fatalf("summary.dropsPosition = %v, want [%s:src]\n%s", plan.Summary.DropsPosition, pipelineID, o)
	}
	human, _ := e.cli(t, "pipelines", "deploy", renamed)
	if !strings.Contains(human, "DROPS STORED SOURCE POSITION") {
		t.Fatalf("human plan does not name the position drop:\n%s", human)
	}

	// 2. Apply is refused.
	o, err = e.cli(t, "pipelines", "deploy", renamed, "--apply", "--yes")
	if err == nil || !strings.Contains(o, "provisioning.position_reset_refused") {
		t.Fatalf("apply of a rename without the flag: err=%v, want position_reset_refused\n%s", err, o)
	}
	// ... and nothing changed: new records are read once, from the stored position.
	appendLines(t, in, firstBatch+1, firstBatch+20)
	e.startAndDrain(t, srv, out, firstBatch+20)
	if got := len(readLines(out)); got != firstBatch+20 {
		t.Fatalf("after the refused apply the output has %d lines, want %d (the position must be intact)", got, firstBatch+20)
	}

	// 3. With the explicit flag it applies, and the new connector starts over.
	if o, err := e.cli(t, "pipelines", "deploy", renamed, "--apply", "--yes", "--allow-position-reset"); err != nil {
		t.Fatalf("apply with --allow-position-reset: %v\n%s", err, o)
	}
	e.startAndDrain(t, srv, out, firstBatch+20+firstBatch+20)
	srv.stop(t)
}

// TestRestartThenRedeployUnchanged_PlansNothingKeepsPosition is the
// interaction of the two deploy fixes (#3605, planner and connector identity;
// #3606, origin tracking across restarts). A deployed pipeline reads 100
// records, the server restarts (the pipeline must be kept, not deleted), 50
// more records arrive, and the same file is deployed again. The plan must be
// empty: no delete, no create, no dropped position. After the apply and a
// start, the output is exactly the 150 input lines in order.
//
// This is a regression pin for the combination of #3605 and #3606, not a test
// of either planner fix: it also passes on a main without #3605, because a
// pipeline deployed and re-deployed by the same CLI stores and sends the same
// (doubled) ids. The upgrade test below is the one that needs the planner.
func TestRestartThenRedeployUnchanged_PlansNothingKeepsPosition(t *testing.T) {
	e := env{bin: binary(t), dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	in, out := e.layout(t)
	srv := e.startServer(t)

	spec := e.spec(t, "v1.yaml", "src", in, out)
	if o, err := e.cli(t, "pipelines", "deploy", spec, "--apply", "--yes"); err != nil {
		t.Fatalf("deploy: %v\n%s", err, o)
	}
	e.startAndDrain(t, srv, out, firstBatch)
	srv.stop(t)

	appendLines(t, in, firstBatch+1, firstBatch+50)
	srv2 := e.startServer(t)
	defer srv2.stop(t)

	o, err := e.cli(t, "pipelines", "deploy", spec, "--json")
	if err != nil {
		t.Fatalf("plan after restart: %v\n%s\nserver:\n%s", err, o, srv2.output())
	}
	var plan struct {
		Changes []json.RawMessage `json:"changes"`
		Summary struct {
			DropsPosition []string `json:"dropsPosition"`
		} `json:"summary"`
	}
	if err := json.Unmarshal([]byte(o), &plan); err != nil {
		t.Fatalf("plan is not JSON: %v\n%s", err, o)
	}
	if len(plan.Changes) != 0 || len(plan.Summary.DropsPosition) != 0 {
		t.Fatalf("an unchanged file after a restart plans %d changes, dropsPosition=%v, want none\n%s",
			len(plan.Changes), plan.Summary.DropsPosition, o)
	}
	if o, err := e.cli(t, "pipelines", "deploy", spec, "--apply", "--yes"); err != nil {
		t.Fatalf("apply of an unchanged file after a restart: %v\n%s", err, o)
	}

	total := firstBatch + 50
	e.startAndDrain(t, srv2, out, total)
	time.Sleep(2 * time.Second) // give a replay time to show up
	if got := readLines(out); len(got) != total {
		t.Fatalf("output has %d lines, want %d (a replay means the position was lost)", len(got), total)
	}
}

// TestUpgradedDeploy_V022DoubledIDs_ApplyKeepsPositionNoDeletes is the upgrade
// path of #3605 and #3606 together, on real binaries and one store. A pipeline
// is deployed by v0.22.0 (server and CLI): its connectors are stored as
// `deployed:deployed:src` and `deployed:deployed:dst`, 100 records are
// delivered. The server is replaced by this tree's binary, 50 more records
// arrive. The pipeline must come up kept and stopped (origin unknown, nothing
// deleted), the documented remedy `conduit pipelines apply <file> --yes` must
// plan zero changes (no delete, no create, no dropped position) and claim the
// pipeline, and after a restart and start the output is exactly the 150 input
// lines in order: no replay, no skip. Set CONDUIT_DEPLOYPOSITION_OLD_BIN to a
// v0.22.0 binary; skipped otherwise.
func TestUpgradedDeploy_V022DoubledIDs_ApplyKeepsPositionNoDeletes(t *testing.T) {
	oldBin := os.Getenv(oldBinEnvVar)
	if oldBin == "" {
		t.Skipf("set %s to a binary built from v0.22.0", oldBinEnvVar)
	}
	oldEnv := env{bin: oldBin, dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	in, out := oldEnv.layout(t)
	spec := oldEnv.spec(t, "v1.yaml", "src", in, out)

	oldSrv := oldEnv.startServer(t)
	if o, err := oldEnv.cli(t, "pipelines", "deploy", spec, "--apply", "--yes"); err != nil {
		t.Fatalf("deploy with v0.22.0: %v\n%s", err, o)
	}
	oldEnv.startAndDrain(t, oldSrv, out, firstBatch)
	oldSrv.stop(t)
	appendLines(t, in, firstBatch+1, firstBatch+50)

	e := oldEnv
	e.bin = binary(t)
	srv := e.startServer(t)

	// Kept, not deleted, not resumed.
	if o, err := e.cli(t, "pipelines", "describe", pipelineID); err != nil || !strings.Contains(o, "provisioning.pipeline_origin_unknown") {
		t.Fatalf("after the upgrade the pipeline is not kept and stopped with pipeline_origin_unknown: err=%v\n%s\nserver:\n%s", err, o, srv.output())
	}

	// The unchanged file plans nothing.
	o, err := e.cli(t, "pipelines", "deploy", spec, "--json")
	if err != nil {
		t.Fatalf("plan after the upgrade: %v\n%s", err, o)
	}
	var plan struct {
		Changes []json.RawMessage `json:"changes"`
		Summary struct {
			DropsPosition []string `json:"dropsPosition"`
		} `json:"summary"`
	}
	if err := json.Unmarshal([]byte(o), &plan); err != nil {
		t.Fatalf("plan is not JSON: %v\n%s", err, o)
	}
	if len(plan.Changes) != 0 || len(plan.Summary.DropsPosition) != 0 {
		t.Fatalf("the unchanged file plans %d changes, dropsPosition=%v, want none (the stored connector must be kept)\n%s",
			len(plan.Changes), plan.Summary.DropsPosition, o)
	}

	// The documented remedy: apply, not deploy --apply.
	if o, err := e.cli(t, "pipelines", "apply", spec, "--yes"); err != nil {
		t.Fatalf("pipelines apply of the unchanged file: %v\n%s", err, o)
	}
	srv.stop(t)
	srv2 := e.startServer(t)
	defer srv2.stop(t)
	// describe still shows the old stopped error until the pipeline starts;
	// what matters is that the restart no longer finds the origin unknown.
	if strings.Contains(srv2.output(), "pipeline_origin_unknown") {
		t.Fatalf("after apply and a restart the pipeline is still origin-unknown:\n%s", srv2.output())
	}

	total := firstBatch + 50
	e.startAndDrain(t, srv2, out, total)
	time.Sleep(2 * time.Second) // give a replay time to show up
	got := readLines(out)
	want := readLines(in)
	if len(got) != total || len(want) != total {
		t.Fatalf("output has %d lines, want %d (more is a replay, fewer a skip)", len(got), total)
	}
	for i := range want {
		var rec struct {
			Payload struct {
				After string `json:"after"`
			} `json:"payload"`
		}
		if err := json.Unmarshal([]byte(got[i]), &rec); err != nil {
			t.Fatalf("output line %d is not a record: %v\n%s", i+1, err, got[i])
		}
		v, err := base64.StdEncoding.DecodeString(rec.Payload.After)
		if err != nil || string(v) != want[i] {
			t.Fatalf("output record %d has payload %q, want %q (order or replay)", i+1, v, want[i])
		}
	}
}

// TestNewCLIRefusesOlderServer covers bug B's first problem: this tree's CLI
// against a server that predates position accounting (set
// CONDUIT_DEPLOYPOSITION_OLD_BIN to a v0.22.0 binary; skipped otherwise). The
// pipeline is deployed by the old CLI, so its connectors are stored under the
// doubled ids. The new CLI must refuse with provisioning.server_too_old, for
// the plan and the apply, and the position must be intact afterwards.
func TestNewCLIRefusesOlderServer(t *testing.T) {
	oldBin := os.Getenv(oldBinEnvVar)
	if oldBin == "" {
		t.Skipf("set %s to a binary built from a release before this change (for example v0.22.0)", oldBinEnvVar)
	}
	e := env{bin: oldBin, dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	in, out := e.layout(t)
	srv := e.startServer(t)

	file := e.spec(t, "v1.yaml", "src", in, out)
	if o, err := e.cli(t, "pipelines", "deploy", file, "--apply", "--yes"); err != nil {
		t.Fatalf("deploy with the old CLI: %v\n%s", err, o)
	}
	e.startAndDrain(t, srv, out, firstBatch)

	newCLI := e
	newCLI.cliBin = binary(t)
	for _, args := range [][]string{
		{"pipelines", "deploy", file},
		{"pipelines", "deploy", file, "--apply", "--yes"},
		{"pipelines", "deploy", file, "--apply", "--yes", "--allow-position-reset"},
	} {
		o, err := newCLI.cli(t, args...)
		if err == nil || !strings.Contains(o, "provisioning.server_too_old") {
			t.Fatalf("%v against an older server: err=%v, want provisioning.server_too_old\n%s", args, err, o)
		}
	}

	// The position is intact: more input is read once.
	appendLines(t, in, firstBatch+1, firstBatch+20)
	e.startAndDrain(t, srv, out, firstBatch+20)
	if got := len(readLines(out)); got != firstBatch+20 {
		t.Fatalf("output has %d lines, want %d (the position must be intact)", got, firstBatch+20)
	}
	srv.stop(t)
}
