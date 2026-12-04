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

package deployrestart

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
	binEnvVar   = "CONDUIT_DEPLOYRESTART_BIN"
	firstBatch  = 100
	secondBatch = 50
	waitTimeout = 90 * time.Second
	exitTimeout = 30 * time.Second
	pipelineID  = "deployed"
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

// startServerWith starts `conduit run` with extra flags (for example --dev).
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
	cmd := exec.CommandContext(ctx, e.bin, append(args, "--api.grpc.address", e.grpc)...)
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

// TestDeployedPipelineSurvivesRestartWithPosition is the regression test for
// bug A. See the package doc.
func TestDeployedPipelineSurvivesRestartWithPosition(t *testing.T) {
	e := env{bin: binary(t), dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	for _, d := range []string{"pipelines", "connectors", "processors"} {
		if err := os.MkdirAll(filepath.Join(e.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	in := filepath.Join(e.dir, "input.txt")
	out := filepath.Join(e.dir, "output.txt")
	if err := os.WriteFile(in, []byte(lines(1, firstBatch)), 0o600); err != nil {
		t.Fatal(err)
	}
	// The file lives outside pipelines.path on purpose: the pipeline is created
	// by deploy, never by the config-file provisioner.
	spec := filepath.Join(e.dir, "deploy.yaml")
	yaml := fmt.Sprintf(`version: "2.2"
pipelines:
  - id: %s
    status: stopped
    connectors:
      - id: src
        type: source
        plugin: builtin:file
        settings:
          path: %q
      - id: dst
        type: destination
        plugin: builtin:file
        settings:
          path: %q
`, pipelineID, in, out)
	if err := os.WriteFile(spec, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := e.startServer(t)
	if o, err := e.cli(t, "pipelines", "deploy", spec, "--apply", "--yes"); err != nil {
		t.Fatalf("deploy: %v\n%s\nserver:\n%s", err, o, srv.output())
	}
	if o, err := e.cli(t, "pipelines", "start", pipelineID); err != nil {
		t.Fatalf("start: %v\n%s", err, o)
	}
	waitForOutput(t, out, firstBatch, srv)
	srv.stop(t)

	// Records arrive while the server is down.
	f, err := os.OpenFile(in, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(lines(firstBatch+1, firstBatch+secondBatch)); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	srv2 := e.startServer(t)
	o, err := e.cli(t, "pipelines", "ls")
	if err != nil {
		t.Fatalf("ls after restart: %v\n%s", err, o)
	}
	if !strings.Contains(o, pipelineID) {
		t.Fatalf("pipeline %q was deleted by the restart (invariants 2 and 3)\nls:\n%s\nserver:\n%s", pipelineID, o, srv2.output())
	}

	// The restarted pipeline resumes from its stored position: exactly the
	// 150 input lines in order. A lost position replays from line 1 (more than
	// 150); a lost pipeline never delivers the second batch.
	total := firstBatch + secondBatch
	waitForOutput(t, out, total, srv2)
	time.Sleep(2 * time.Second) // give a replay time to show up
	got := readLines(out)
	if len(got) != total {
		t.Fatalf("output has %d lines, want %d (replay or loss)", len(got), total)
	}
	for i, l := range got {
		// The file destination writes one JSON record per line; the payload is
		// the input line, base64 encoded.
		var rec struct {
			Payload struct {
				After string `json:"after"`
			} `json:"payload"`
		}
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("output line %d is not a record: %v\n%s", i+1, err, l)
		}
		v, err := base64.StdEncoding.DecodeString(rec.Payload.After)
		if err != nil {
			t.Fatalf("output line %d payload: %v", i+1, err)
		}
		if want := fmt.Sprint(i + 1); string(v) != want {
			t.Fatalf("output line %d = %q, want %q", i+1, v, want)
		}
	}
	srv2.stop(t)
}
