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

func kafkaPipelineYAML(id, topic, addr, out, status, sourceID string) string {
	return fmt.Sprintf(`version: "2.2"
pipelines:
  - id: %s
    status: %s
    connectors:
      - id: %s
        type: source
        plugin: builtin:kafka
        settings:
          servers: %q
          topics: %q
          readFromBeginning: "false"
      - id: dst
        type: destination
        plugin: builtin:file
        settings:
          path: %q
`, id, status, sourceID, addr, topic, out)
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

// No groupID is set: with a fixed group id a new source would resume from the group's
// committed offsets and hide the loss; without one, no position means the end.

// TestKafka_RenamedSourceInPipelinesPath_RefusedAtRestart is the regression test
// for the silent position reset on restart. A file-provisioned Kafka pipeline
// delivers records 1..10, the server stops, the source connector is renamed in
// the file (a delete of the old id with its position and a create of the new
// one), records 11..20 are produced, and the server restarts. The new source
// would start at the end of the topic and skip 11..20 with no warning (observed
// at c8ad31b9). The restart must instead refuse the change with
// provisioning.position_reset_refused, keep the old connector and its position,
// and not start the pipeline. A server flag that lists another pipeline does not
// unlock it. With --pipelines.allow-position-reset=kp the rename goes through,
// and the consequence is the one the flag names: 11..20 are skipped. The pipeline
// config schema is unchanged (version 2.2 throughout).
func TestKafka_RenamedSourceInPipelinesPath_RefusedAtRestart(t *testing.T) {
	addr := kafkaAddr(t)
	e := env{bin: binary(t), dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	e.kafkaLayout(t)
	topic := "rename-" + fmt.Sprint(time.Now().UnixNano())
	out := filepath.Join(e.dir, "output.txt")
	file := filepath.Join(e.dir, "pipelines", "kp.yaml")
	write := func(sourceID string) {
		if err := os.WriteFile(file, []byte(kafkaPipelineYAML("kp", topic, addr, out, "running", sourceID)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("src")

	createTopic(t, addr, topic)
	srv := e.startServer(t)
	settle()
	produce(t, addr, topic, 1, 10)
	waitDelivered(t, out, 10, srv)
	srv.stop(t)

	write("src2") // the rename
	produce(t, addr, topic, 11, 20)

	srv2 := e.startServer(t)
	o, err := e.cli(t, "pipelines", "describe", "kp")
	if err != nil {
		t.Fatalf("describe: %v\n%s", err, o)
	}
	if !strings.Contains(o, "provisioning.position_reset_refused") || !strings.Contains(strings.ToLower(o), "stopped") {
		t.Fatalf("the restart must refuse the rename and leave the pipeline stopped:\n%s\nserver:\n%s", o, srv2.output())
	}
	if !strings.Contains(o, "kp:src") || strings.Contains(o, "kp:src2") {
		t.Fatalf("the refused change must leave the old connector in place:\n%s", o)
	}
	time.Sleep(8 * time.Second)
	wantSequence(t, delivered(t, out), 10)
	srv2.stop(t)

	// A flag that lists a different pipeline does not unlock this one.
	srvOther := e.startServerWith(t, "--pipelines.allow-position-reset=other")
	if o, _ := e.cli(t, "pipelines", "describe", "kp"); !strings.Contains(o, "provisioning.position_reset_refused") {
		t.Fatalf("a flag listing another pipeline must not unlock kp:\n%s", o)
	}
	srvOther.stop(t)

	// The operator flag applies the rename; 11..20 are skipped, as named.
	srv3 := e.startServerWith(t, "--pipelines.allow-position-reset=kp")
	settle()
	produce(t, addr, topic, 21, 25)
	waitDelivered(t, out, 15, srv3)
	got := delivered(t, out)
	if got[10] != "21" {
		t.Fatalf("with --pipelines.allow-position-reset the renamed source starts at the end: got %v", got)
	}
	srv3.stop(t)
}

// TestKafka_UpgradedDeploy_FileInPipelinesPath_RestartKeepsPosition is the
// second documented remedy of provisioning.pipeline_origin_unknown on real
// binaries: a Kafka pipeline deployed by v0.22.0 (connectors stored as
// kp:kp:src, delivered 1..10, source starts at the end), the server replaced by
// this tree's binary, 11..20 produced while it was down, and the pipeline's
// file put into pipelines.path. The restart must match the file's ids to the
// stored ones (no delete, no refusal): 11..20 arrive, then 21..30, so the
// output is exactly 1..30 and the stored connector id is still kp:kp:src.
// Without the alignment in importPipeline the restart is refused with
// position_reset_refused. Needs CONDUIT_DEPLOYPOSITION_OLD_BIN (v0.22.0).
func TestKafka_UpgradedDeploy_FileInPipelinesPath_RestartKeepsPosition(t *testing.T) {
	addr := kafkaAddr(t)
	oldBin := os.Getenv(oldBinEnvVar)
	if oldBin == "" {
		t.Skipf("set %s to a binary built from v0.22.0", oldBinEnvVar)
	}
	e := env{bin: oldBin, dir: t.TempDir(), grpc: freeAddr(t), http: freeAddr(t)}
	e.kafkaLayout(t)
	topic := "upgrade-" + fmt.Sprint(time.Now().UnixNano())
	out := filepath.Join(e.dir, "output.txt")
	spec := filepath.Join(e.dir, "deploy.yaml")
	if err := os.WriteFile(spec, []byte(kafkaPipelineYAML("kp", topic, addr, out, "stopped", "src")), 0o600); err != nil {
		t.Fatal(err)
	}

	createTopic(t, addr, topic)
	oldSrv := e.startServer(t)
	if o, err := e.cli(t, "pipelines", "deploy", spec, "--apply", "--yes"); err != nil {
		t.Fatalf("deploy with v0.22.0: %v\n%s", err, o)
	}
	if o, err := e.cli(t, "pipelines", "start", "kp"); err != nil {
		t.Fatalf("start: %v\n%s", err, o)
	}
	settle()
	produce(t, addr, topic, 1, 10)
	waitDelivered(t, out, 10, oldSrv)
	oldSrv.stop(t)
	produce(t, addr, topic, 11, 20)

	// The upgrade, and the file put back.
	file := filepath.Join(e.dir, "pipelines", "kp.yaml")
	if err := os.WriteFile(file, []byte(kafkaPipelineYAML("kp", topic, addr, out, "running", "src")), 0o600); err != nil {
		t.Fatal(err)
	}
	e.bin = binary(t)
	srv := e.startServer(t)
	defer srv.stop(t)

	waitDelivered(t, out, 20, srv)
	if o, err := e.cli(t, "pipelines", "describe", "kp"); err != nil || strings.Contains(o, "position_reset_refused") || !strings.Contains(o, "kp:kp:src") {
		t.Fatalf("the restart must keep the stored connector kp:kp:src and not refuse: err=%v\n%s\nserver:\n%s", err, o, srv.output())
	}
	produce(t, addr, topic, 21, 30)
	waitDelivered(t, out, 30, srv)
	time.Sleep(2 * time.Second) // give a replay time to show up
	wantSequence(t, delivered(t, out), 30)
}
