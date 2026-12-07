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
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"github.com/twmb/franz-go/pkg/kgo"
)

// The Kafka tests use a real broker, because a Kafka source with no stored
// position starts at the end: that is the case where a lost position is lost
// records, not duplicates, and a file source cannot show it.
//
// Set CONDUIT_TEST_KAFKA to the broker's address as the host sees it, for
// example localhost:59092 (apache/kafka:4.0.0 with an advertised listener on
// that address). The tests are skipped without it.
const (
	kafkaEnvVar = "CONDUIT_TEST_KAFKA"
	oldBinEnv   = "CONDUIT_DEPLOYRESTART_OLD_BIN"
)

func kafkaAddr(t *testing.T) string {
	t.Helper()
	a := os.Getenv(kafkaEnvVar)
	if a == "" {
		t.Skipf("set %s to a Kafka broker address (for example localhost:59092)", kafkaEnvVar)
	}
	return a
}

// createTopic creates topic by producing one record (value 0) before the
// pipeline starts. The record is skipped by a source that starts at the end, and
// the topic exists when the source subscribes (a consumer that subscribes to a
// topic that does not exist yet notices it only on a slow metadata refresh).
func createTopic(t *testing.T, addr, topic string) { produce(t, addr, topic, 0, 0) }

// produce writes records "from".."to" (their number as the value) to topic.
func produce(t *testing.T, addr, topic string, from, to int) {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(addr), kgo.AllowAutoTopicCreation(), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	var recs []*kgo.Record
	for i := from; i <= to; i++ {
		recs = append(recs, &kgo.Record{Topic: topic, Partition: 0, Value: []byte(fmt.Sprint(i))})
	}
	if err := cl.ProduceSync(context.Background(), recs...).FirstErr(); err != nil {
		t.Fatalf("produce: %v", err)
	}
}

// delivered returns the Kafka record values the file destination wrote, in order.
func delivered(t *testing.T, path string) []string {
	t.Helper()
	var out []string
	for i, l := range readLines(path) {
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
		out = append(out, string(v))
	}
	return out
}

func wantSequence(t *testing.T, got []string, n int) {
	t.Helper()
	if len(got) != n {
		t.Fatalf("delivered %d records, want %d: %v", len(got), n, got)
	}
	for i, v := range got {
		if v != fmt.Sprint(i+1) {
			t.Fatalf("record %d = %q, want %q (loss, duplicate or reorder): %v", i+1, v, fmt.Sprint(i+1), got)
		}
	}
}

func kafkaPipelineYAML(id, topic, addr, out, status string) string {
	return fmt.Sprintf(`version: "2.2"
pipelines:
  - id: %s
    status: %s
    connectors:
      - id: src
        type: source
        plugin: builtin:kafka
        settings:
          servers: %q
          topics: %q
          readFromBeginning: "false"
          groupID: %q
      - id: dst
        type: destination
        plugin: builtin:file
        settings:
          path: %q
`, id, status, addr, topic, "g-"+topic, out)
}

func (e env) kafkaLayout(t *testing.T) {
	t.Helper()
	for _, d := range []string{"pipelines", "connectors", "processors"} {
		if err := os.MkdirAll(filepath.Join(e.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// settle gives the Kafka source time to join its group and take its partition;
// a source that starts at the end only sees records produced after that.
func settle() { time.Sleep(8 * time.Second) }

func waitDelivered(t *testing.T, out string, n int, srv *server) {
	t.Helper()
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if len(readLines(out)) >= n {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	var errs []string
	for _, l := range strings.Split(srv.output(), "\n") {
		if strings.Contains(l, `"level":"error"`) || strings.Contains(l, `"level":"warn"`) {
			errs = append(errs, l)
		}
	}
	t.Fatalf("output has %d lines after %s, want %d\nserver errors and warnings:\n%s", len(readLines(out)), waitTimeout, n, strings.Join(errs, "\n"))
}

// TestKafka_DeployedPipelineResumesAfterRestart: bug A with a source whose lost
// position is lost records. A deployed Kafka pipeline reads 50 records, the
// server stops, 50 more arrive, the server restarts. The pipeline must still
// exist, resume normally (a deploy-owned pipeline is not stopped), and deliver
// exactly records 1..100. On v0.22.0 the restart deletes the pipeline and a
// re-deploy would start at the end, skipping 51..100.
func TestKafka_DeployedPipelineResumesAfterRestart(t *testing.T) {
	addr := kafkaAddr(t)
	e := env{bin: binary(t), dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	e.kafkaLayout(t)
	topic := "deployed-" + fmt.Sprint(time.Now().UnixNano())
	out := filepath.Join(e.dir, "output.txt")
	spec := filepath.Join(e.dir, "deploy.yaml")
	if err := os.WriteFile(spec, []byte(kafkaPipelineYAML("kp", topic, addr, out, "stopped")), 0o600); err != nil {
		t.Fatal(err)
	}

	createTopic(t, addr, topic)
	srv := e.startServer(t)
	if o, err := e.cli(t, "pipelines", "deploy", spec, "--apply", "--yes"); err != nil {
		t.Fatalf("deploy: %v\n%s", err, o)
	}
	if o, err := e.cli(t, "pipelines", "start", "kp"); err != nil {
		t.Fatalf("start: %v\n%s", err, o)
	}
	settle()
	produce(t, addr, topic, 1, 50)
	waitDelivered(t, out, 50, srv)
	srv.stop(t)

	produce(t, addr, topic, 51, 100)

	srv2 := e.startServer(t)
	if o, _ := e.cli(t, "pipelines", "ls"); !strings.Contains(o, "kp") {
		t.Fatalf("pipeline was deleted by the restart\n%s\nserver:\n%s", o, srv2.output())
	}
	waitDelivered(t, out, 100, srv2)
	time.Sleep(3 * time.Second)
	wantSequence(t, delivered(t, out), 100)
	if strings.Contains(srv2.output(), "pipeline_origin_unknown") {
		t.Fatalf("a deploy-owned pipeline must not trigger the origin-unknown path:\n%s", srv2.output())
	}
	srv2.stop(t)
}

// TestKafka_OrphanFilePipelineIsKeptButNotResumed: a pipeline that an older
// release provisioned from a file (so no origin record exists), whose file was
// removed before the restart. It is kept with its position, NOT resumed (it
// must not keep consuming and writing: the operator removed the file to stop
// that), and marked stopped with the coded error. Applying the config claims
// it, and it then resumes from its stored position: exactly 1..100.
//
// It needs CONDUIT_DEPLOYRESTART_OLD_BIN, a binary of a release without origin
// records (v0.22.0), to create the legacy state.
func TestKafka_OrphanFilePipelineIsKeptButNotResumed(t *testing.T) {
	addr := kafkaAddr(t)
	oldBin := os.Getenv(oldBinEnv)
	if oldBin == "" {
		t.Skipf("set %s to a v0.22.0 binary to create the legacy file-provisioned state", oldBinEnv)
	}
	grpc, http := freeAddr(t), freeAddr(t)
	dir := t.TempDir()
	legacy := env{bin: oldBin, dir: dir, grpc: grpc, http: http}
	fixed := env{bin: binary(t), dir: dir, grpc: grpc, http: http}
	fixed.kafkaLayout(t)
	topic := "orphan-" + fmt.Sprint(time.Now().UnixNano())
	out := filepath.Join(dir, "output.txt")
	file := filepath.Join(dir, "pipelines", "orphan.yaml")
	body := kafkaPipelineYAML("orphan", topic, addr, out, "running")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	createTopic(t, addr, topic)
	srv := legacy.startServer(t)
	settle()
	produce(t, addr, topic, 1, 50)
	waitDelivered(t, out, 50, srv)
	srv.stop(t)

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	produce(t, addr, topic, 51, 100)

	srv2 := fixed.startServer(t)
	o, err := fixed.cli(t, "pipelines", "describe", "orphan")
	if err != nil || !strings.Contains(o, "orphan") {
		t.Fatalf("the pipeline must be kept: err=%v\n%s", err, o)
	}
	if !strings.Contains(strings.ToLower(o), "stopped") || !strings.Contains(o, "provisioning.pipeline_origin_unknown") {
		t.Fatalf("the pipeline must be stopped with the coded error:\n%s", o)
	}
	time.Sleep(10 * time.Second)
	if got := len(delivered(t, out)); got != 50 {
		t.Fatalf("the orphan kept running: %d records delivered, want 50\n%s", got, srv2.output())
	}

	// Claim it by applying its config; it then resumes from its position.
	cfg := filepath.Join(dir, "claim.yaml")
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if o, err := fixed.cli(t, "pipelines", "apply", cfg, "--yes"); err != nil {
		t.Fatalf("apply: %v\n%s", err, o)
	}
	if o, err := fixed.cli(t, "pipelines", "start", "orphan"); err != nil {
		t.Fatalf("start: %v\n%s", err, o)
	}
	waitDelivered(t, out, 100, srv2)
	time.Sleep(3 * time.Second)
	wantSequence(t, delivered(t, out), 100)
	srv2.stop(t)

	// And the claim holds across a restart: it resumes without the file.
	srv3 := fixed.startServer(t)
	o, _ = fixed.cli(t, "pipelines", "ls")
	if !strings.Contains(o, "orphan") {
		t.Fatalf("a claimed pipeline must survive a restart\n%s", o)
	}
	srv3.stop(t)
}

// TestKafka_DevWatcherPipelineKeepsFileSemantics: a pipeline that the
// `conduit run --dev` watcher creates from a file in pipelines.path is a file
// pipeline, not a deployed one. Removing its file and restarting without --dev
// must remove it, as v0.22.0 does; it must not resume silently and deliver
// records 51..100 (the fail-open the #3606 re-review reproduced, when the
// watcher recorded a deploy origin).
func TestKafka_DevWatcherPipelineKeepsFileSemantics(t *testing.T) {
	addr := kafkaAddr(t)
	e := env{bin: binary(t), dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	e.kafkaLayout(t)
	topic := "dev-" + fmt.Sprint(time.Now().UnixNano())
	out := filepath.Join(e.dir, "output.txt")
	file := filepath.Join(e.dir, "pipelines", "dev.yaml")

	createTopic(t, addr, topic)
	srv := e.startServerWith(t, "--dev")
	// The watcher creates the pipeline from the new file.
	if err := os.WriteFile(file, []byte(kafkaPipelineYAML("devp", topic, addr, out, "running")), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if o, _ := e.cli(t, "pipelines", "ls"); strings.Contains(o, "devp") {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	settle()
	produce(t, addr, topic, 1, 50)
	waitDelivered(t, out, 50, srv)

	// Dev leaves the pipeline running when its file is removed (documented).
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	srv.stop(t)
	produce(t, addr, topic, 51, 100)

	srv2 := e.startServer(t) // without --dev
	o, _ := e.cli(t, "pipelines", "ls")
	if strings.Contains(o, "devp") {
		t.Fatalf("a dev-watcher pipeline whose file was removed must be deleted by the restart, as for any file pipeline:\n%s\nserver:\n%s", o, srv2.output())
	}
	time.Sleep(10 * time.Second)
	if got := len(delivered(t, out)); got != 50 {
		t.Fatalf("the pipeline kept running without its file: %d records delivered, want 50\n%s", got, srv2.output())
	}
	srv2.stop(t)
}
