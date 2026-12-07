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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/conduitio/conduit-commons/database/badger"
	"github.com/conduitio/conduit/pkg/connector"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/goccy/go-json"
	"github.com/google/go-cmp/cmp"
	"github.com/rs/zerolog"
)

// Fan-out deep-clone case (ConduitIO/conduit#3151, conduit-commons#336):
// one source into three destinations, a custom.javascript processor on two of
// them editing the record's nested arrays, maps and bytes in place, none on
// the third, a SIGKILL while the branches are at different points, a restart
// on the same state.
//
// fanout_sigkill_test.go proves no record is lost between a fast and a slow
// branch across a kill, but its records carry no nested data and its branches
// no processors, so it cannot see a Record.Clone that shares nested data
// between branches. tests/valuecorrectness covers the clone, but with no
// crash. This case is the product: the same pipeline, killed mid-stream. It
// matters beyond the plain value check because a crash redelivers records
// through a different path than the first delivery (read from the persisted
// position, fanned out again, edited again), and the destinations are
// appended to across the two runs, so a corrupt value written before the kill
// stays in the durable output.
//
// The runtime is the real one (fanout_deepclone_child.go), on both engines.
// Each destination's file is judged record by record against the exact value
// that destination must hold; nothing is derived from the scripts' own logic.
const (
	// fanoutDeepTotal is the number of source records. The edit branch spins
	// fanoutDeepSpinMS per record (see fanoutDeepEdit), so the stream lasts at
	// least total*spin even on a fast machine: the kill cannot land after the
	// end of the run.
	fanoutDeepTotal  = 900
	fanoutDeepSpinMS = 5
	// fanoutDeepKillAfter is how many records destination A must hold before
	// the kill. At the spin rate that is about 2.5s of stream, longer than the
	// connector persister's 1s debounce (connector.DefaultPersisterDelayThreshold),
	// so a source position is persisted before the kill and the invariant 1
	// check below is not vacuous. The test asserts that it was.
	fanoutDeepKillAfter = 500
	// fanoutDeepLineLen is the length of one input line, "000042\n". The file
	// source's position is the byte offset after the line, so the record with
	// sequence number n carries position n*fanoutDeepLineLen.
	fanoutDeepLineLen = 7
)

// fanoutDeepBuild turns an input line ("000042") into the nested record every
// branch starts from. The array, map and bytes shapes are the ones a shallow
// Clone shares. Bytes are a Uint8Array, which the processor exports as a plain
// []byte inside the structured data.
const fanoutDeepBuild = `function process(rec) {
  var raw = rec.Payload.After;
  var line = "";
  for (var i = 0; i < raw.length; i++) { line += String.fromCharCode(raw[i]); }
  var sd = new StructuredData();
  sd["seq"] = parseInt(line, 10);
  sd["items"] = [{"sku": "A", "qty": 1, "tags": ["x", "y"]}, {"sku": "B", "qty": 2, "tags": ["z"]}];
  sd["nested"] = {"x": 1, "deeper": {"y": 2, "list": [1, 2, 3]}};
  sd["tags"] = ["a", "b"];
  sd["blob"] = new Uint8Array([1, 2, 3, 4]);
  rec.Payload.After = sd;
  return rec;
}`

// fanoutDeepEdit is the in-place edit of one mutating branch. It reaches
// into arrays (items, tags), arrays of maps (items[i]), a map (nested) and
// bytes (blob), but not through a map inside a map: a shallow Clone retypes
// nested map[string]any values, and a script that walks through one fails with
// a TypeError instead of showing the leak this case is about. mark and
// markByte differ per branch, so a branch that reads another branch's edit is
// visible and not only an unedited record. spinMS makes the edit take
// longer on every record, which widens the window in which the edit overlaps
// the other branches' reads and serialization. (The branches do not drift
// apart: fan-out is backpressured, so they stay within a batch of each other.)
func fanoutDeepEdit(mark string, markByte, spinMS int) string {
	return fmt.Sprintf(`function process(rec) {
  var a = rec.Payload.After;
  a.items[0].qty = "%[1]s";
  a.items[0].tags[0] = "%[1]s";
  a.items[1].sku = "%[1]s";
  a.nested.x = "%[1]s";
  a.tags[0] = "%[1]s";
  a.blob[0] = %[2]d;
  var t = Date.now();
  while (Date.now() - t < %[3]d) {}
  return rec;
}`, mark, markByte, spinMS)
}

// fanoutDeepWant is the structured payload of the record with sequence number
// seq that a destination must hold. mark == "" is the destination without a
// processor: exactly what the pipeline processor built. Written out by hand,
// not derived by running the scripts' logic, so the expectation cannot share a
// bug with them.
func fanoutDeepWant(seq int, mark string, markByte byte) map[string]any {
	blob := []byte{1, 2, 3, 4}
	items0Qty, items0Tag0, items1SKU := any(float64(1)), any("x"), any("B")
	nestedX, tags0 := any(float64(1)), any("a")
	if mark != "" {
		blob[0] = markByte
		items0Qty, items0Tag0, items1SKU = mark, mark, mark
		nestedX, tags0 = mark, mark
	}
	return map[string]any{
		"seq": float64(seq),
		"items": []any{
			map[string]any{"sku": "A", "qty": items0Qty, "tags": []any{items0Tag0, "y"}},
			map[string]any{"sku": items1SKU, "qty": float64(2), "tags": []any{"z"}},
		},
		"nested": map[string]any{"x": nestedX, "deeper": map[string]any{"y": float64(2), "list": []any{float64(1), float64(2), float64(3)}}},
		"tags":   []any{tags0, "b"},
		"blob":   base64.StdEncoding.EncodeToString(blob),
	}
}

// fanoutDeepDest is one destination: its output file and the exact record
// value it must hold.
type fanoutDeepDest struct {
	name     string
	path     string
	mark     string
	markByte byte
}

func (d fanoutDeepDest) want(seq int) map[string]any {
	return fanoutDeepWant(seq, d.mark, d.markByte)
}

// TestSIGKILL_MidFanout_DeepClone runs the case on the classic engine and on
// arch-v2 (cfg.Preview.PipelineArchV2).
func TestSIGKILL_MidFanout_DeepClone(t *testing.T) {
	for _, engine := range []struct {
		name   string
		archV2 bool
	}{{"classic", false}, {"arch-v2", true}} {
		t.Run(engine.name, func(t *testing.T) {
			// The case needs the kill to land while some record a destination
			// already holds is not yet covered by the persisted source position
			// (otherwise the restart has nothing to redeliver and the
			// at-least-once check below would be vacuous). The persister flushes
			// on a 1s debounce, so a stall of the child (a loaded runner) can put
			// a flush right before the kill. That is a property of the timing,
			// not a bug, and the position cannot be sampled while the child is
			// alive (badger's exclusive lock): so a run whose kill left no window
			// is discarded and repeated on a fresh directory, up to a bound. The
			// post-restart redelivery check still fails a run in which a window
			// existed and the restart did not redeliver.
			const maxAttempts = 6
			for attempt := 1; attempt <= maxAttempts; attempt++ {
				if !runFanoutDeepCase(t, engine.archV2) {
					return
				}
				t.Logf("attempt %d/%d: the kill left no record beyond the persisted position; repeating", attempt, maxAttempts)
			}
			t.Fatalf("%d consecutive runs were killed with every held record already persisted: no redelivery window", maxAttempts)
		})
	}
}

// runFanoutDeepCase runs one kill-and-restart round. It returns true, without
// restarting, when the kill left no redelivery window (see TestSIGKILL_MidFanout_DeepClone).
func runFanoutDeepCase(t *testing.T, archV2 bool) (noWindow bool) {
	dir := t.TempDir()
	dests := writeFanoutDeepPipeline(t, dir)
	a, b, c := dests[0], dests[1], dests[2]

	// First run: SIGKILL once the edit branch has delivered fanoutDeepKillAfter
	// records, which is long before the stream ends.
	cp := spawnChildWithEnv(t, fanoutDeepChildEnv(dir, archV2))
	exited := make(chan struct{})
	go func() { _ = cp.reap(); close(exited) }()
	waitFanoutDeep(t, cp, exited, 90*time.Second, "destination A to hold enough records", func() bool {
		recs, _ := readFanoutDeepDest(t, a)
		return len(recs) >= fanoutDeepKillAfter
	})
	cp.sigkill(t)

	// What each destination made durable before the kill is judged now,
	// before the restart: a leak written then stays in the file. builtin:file
	// records the length it last made durable in <path>.committed and its Open
	// cuts the file back to that length, so bytes after it (whole lines of a
	// batch that was never acknowledged, or a half-written last line) are gone
	// after the restart and redelivered. Judge exactly the committed prefix,
	// which is what the restarted run appends after.
	pre := make(map[string]map[int]bool, len(dests))
	preLines := make(map[string]int, len(dests))
	for _, d := range dests {
		recs := readFanoutDeepCommitted(t, d)
		preLines[d.name] = len(recs)
		checkFanoutDeepRecords(t, "before restart", d, recs)
		pre[d.name] = seqSet(recs)
	}
	t.Logf("before restart: A holds %d records, B %d, C %d (of %d)", len(pre["A"]), len(pre["B"]), len(pre["C"]), fanoutDeepTotal)
	if len(pre["A"]) >= fanoutDeepTotal {
		t.Fatalf("the kill landed after destination A had every record: not a mid-stream kill")
	}

	// Invariant 1: a position is acknowledged upstream only after every
	// destination durably wrote the record. The persisted source position is
	// the last acknowledged one, so every record up to it must already be in
	// every destination's file. A shorter prefix in any destination would be a
	// record the source will never redeliver after the restart.
	//
	// The check is coarse: the persisted position is the connector persister's
	// last flush, which trails the real acknowledgements by up to its 1s
	// debounce (connector.DefaultPersisterDelayThreshold), so it only covers
	// records acknowledged before the last flush. An early ack of a more recent
	// record is caught by the gap check after the restart instead (invariant 3).
	persisted := persistedFanoutDeepPosition(t, dir)
	acked := int(persisted / fanoutDeepLineLen)
	t.Logf("persisted source position %d: %d records acknowledged", persisted, acked)
	if acked == 0 {
		t.Fatalf("no source position was persisted before the kill: the invariant 1 check would be vacuous (raise fanoutDeepKillAfter)")
	}
	if acked >= fanoutDeepTotal {
		t.Fatalf("every record was acknowledged before the kill: not a mid-stream kill")
	}
	for _, d := range []fanoutDeepDest{a, b, c} {
		for seq := 1; seq <= acked; seq++ {
			if !pre[d.name][seq] {
				t.Fatalf("invariant 1: record %d is acknowledged by the source (persisted position %d) but destination %s did not durably hold it before the kill", seq, persisted, d.name)
			}
		}
	}

	// Invariant 1 was judged above for every destination, so pre[d] holds
	// 1..acked. A destination whose length equals acked holds nothing beyond
	// the persisted position, so there is nothing to redeliver after the
	// restart: discard this run and let the caller repeat. Equality, not <=:
	// a shorter pre[d] is an early ack and has already failed above.
	for _, d := range dests {
		if len(pre[d.name]) == acked {
			t.Logf("destination %s holds %d records, all within the persisted position (%d): no redelivery window", d.name, len(pre[d.name]), acked)
			return true
		}
	}

	// Restart on the same state; stop it with SIGTERM once the parent sees every
	// record in every destination.
	cp2 := spawnChildWithEnv(t, fanoutDeepChildEnv(dir, archV2))
	exited2 := make(chan struct{})
	go func() { _ = cp2.reap(); close(exited2) }()
	waitFanoutDeep(t, cp2, exited2, 90*time.Second, "every destination to hold every record", func() bool {
		for _, d := range dests {
			recs, _ := readFanoutDeepDest(t, d)
			if len(seqSet(recs)) < fanoutDeepTotal {
				return false
			}
		}
		return true
	})
	cp2.sigterm(t, 30*time.Second) // invariant 7: the restarted run stops cleanly
	if _, ok := cp2.line(markerFanoutDeepDone); !ok {
		t.Fatalf("restarted run did not report a clean shutdown\n%s", cp2.diagnostics())
	}
	// Invariant 7 means checkpointed, not only exited: the drained shutdown must
	// have persisted the position of the last record.
	if got, want := persistedFanoutDeepPosition(t, dir), uint64(fanoutDeepTotal*fanoutDeepLineLen); got != want {
		t.Errorf("invariant 7: persisted source position after SIGTERM is %d, want %d (every record acknowledged and checkpointed)", got, want)
	}

	// Invariant 3 (at-least-once): after the restart every destination holds
	// every record, duplicates allowed, gaps not. And the value check again over
	// the whole file, both runs.
	for _, d := range dests {
		recs, torn := readFanoutDeepDest(t, d)
		if torn {
			t.Errorf("destination %s: half-written last line after a clean shutdown", d.name)
		}
		checkFanoutDeepRecords(t, "after restart", d, recs)

		checkFanoutDeepResume(t, d, recs, preLines[d.name], pre[d.name], acked)
		seen := seqSet(recs)
		var missing []int
		for seq := 1; seq <= fanoutDeepTotal; seq++ {
			if !seen[seq] {
				missing = append(missing, seq)
			}
		}
		if len(missing) > 0 {
			t.Errorf("invariant 3: destination %s never received records %v (of 1..%d)", d.name, missing, fanoutDeepTotal)
		}
		t.Logf("destination %s: %d lines, %d distinct records (%d redelivered after the kill)", d.name, len(recs), len(seen), len(recs)-len(seen))
	}
	return false
}

// checkFanoutDeepResume checks what the restarted run appended to d's file
// (recs[preLines:]) against the persisted position (acked records).
func checkFanoutDeepResume(t *testing.T, d fanoutDeepDest, recs []fanoutDeepRecord, preLines int, pre map[int]bool, acked int) {
	t.Helper()
	// Invariant 2: the restart resumes from the persisted position. What the
	// restarted run appended starts right after the last acknowledged record
	// and never goes behind it, and at least one record was redelivered (the
	// persisted position trails what the destinations already hold). A restart
	// that replayed from the beginning would fail the first two checks.
	appended := recs
	if preLines <= len(recs) {
		appended = recs[preLines:]
	}
	if len(appended) == 0 {
		t.Errorf("invariant 2: destination %s received nothing after the restart", d.name)
	}
	redelivered := 0
	for i, r := range appended {
		seq, _ := r.seq()
		if i == 0 && seq != acked+1 {
			t.Errorf("invariant 2: destination %s: the restarted run began with record %d, want %d (the record after the persisted position)", d.name, seq, acked+1)
		}
		if seq <= acked {
			t.Errorf("invariant 2: destination %s: the restarted run redelivered record %d, at or behind the persisted position (%d)", d.name, seq, acked)
		}
		if pre[seq] {
			redelivered++
		}
	}
	if redelivered == 0 {
		t.Errorf("destination %s: no record was redelivered after the kill, so the restart did not exercise at-least-once redelivery", d.name)
	}
}

// checkFanoutDeepRecords fails the test for every record of d that differs
// from the value d must hold, and for a record whose position is not the one
// its sequence number was read from.
func checkFanoutDeepRecords(t *testing.T, phase string, d fanoutDeepDest, recs []fanoutDeepRecord) {
	t.Helper()
	bad := 0
	for i, r := range recs {
		seq, ok := r.seq()
		if !ok {
			bad++
			if bad <= 3 {
				t.Errorf("%s: destination %s line %d has no sequence number: %v", phase, d.name, i, r.After)
			}
			continue
		}
		if off, err := fileSourceOffset(r.Position); err != nil || off != uint64(seq*fanoutDeepLineLen) {
			bad++
			if bad <= 3 {
				t.Errorf("%s: destination %s record %d has position %q, want offset %d (err %v)", phase, d.name, seq, r.Position, seq*fanoutDeepLineLen, err)
			}
		}
		if diff := cmp.Diff(d.want(seq), r.After); diff != "" {
			bad++
			if bad <= 3 {
				t.Errorf("%s: destination %s record %d differs from what it must hold (-want +got):\n%s", phase, d.name, seq, diff)
			}
		}
	}
	if bad > 0 {
		t.Errorf("%s: %d of %d records of destination %s are wrong", phase, bad, len(recs), d.name)
	}
}

// fanoutDeepRecord is one line of a file destination: the record as JSON.
type fanoutDeepRecord struct {
	Position string         // decimal, decoded from the record's base64 position
	After    map[string]any // payload.after
}

func (r fanoutDeepRecord) seq() (int, bool) {
	f, ok := r.After["seq"].(float64)
	return int(f), ok
}

// readFanoutDeepDest parses a destination's file. torn reports a last line
// that is not terminated by a newline (a write cut short by SIGKILL). A line
// that does not parse as a record fails the test, except the torn one.
func readFanoutDeepDest(t *testing.T, d fanoutDeepDest) (recs []fanoutDeepRecord, torn bool) {
	t.Helper()
	raw, err := os.ReadFile(d.path)
	if os.IsNotExist(err) {
		return nil, false
	}
	if err != nil {
		t.Fatalf("read %s: %v", d.path, err)
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		torn = true
		raw = raw[:bytes.LastIndexByte(raw, '\n')+1]
	}
	return parseFanoutDeepLines(t, d, raw), torn
}

// parseFanoutDeepLines parses newline-terminated records; a line that does
// not parse fails the test.
func parseFanoutDeepLines(t *testing.T, d fanoutDeepDest, raw []byte) (recs []fanoutDeepRecord) {
	t.Helper()
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec struct {
			Position []byte `json:"position"`
			Payload  struct {
				After map[string]any `json:"after"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("destination %s: line is not a record: %v\n%s", d.name, err, line)
		}
		recs = append(recs, fanoutDeepRecord{Position: string(rec.Position), After: rec.Payload.After})
	}
	return recs
}

// readFanoutDeepCommitted parses the prefix of a destination's file that
// builtin:file recorded as durable in <path>.committed (an 8-byte big-endian
// length). Records are acknowledged only after that length is synced, so the
// prefix holds every acknowledged record. A prefix that does not end on a
// record boundary is a torn durable write and fails the test.
func readFanoutDeepCommitted(t *testing.T, d fanoutDeepDest) []fanoutDeepRecord {
	t.Helper()
	sidecar, err := os.ReadFile(d.path + ".committed")
	if os.IsNotExist(err) {
		return nil // nothing was committed before the kill
	}
	if err != nil {
		t.Fatalf("read %s.committed: %v", d.path, err)
	}
	// builtin:file v0.14.0 writes the v2 marker: the magic "FILECMT2", then the
	// committed length L, the end E of the batch in flight, the device and the
	// inode, each a big-endian uint64. Open cuts back to L, so L is the prefix
	// to judge. The 8-byte form (L alone) is what v0.13.0 wrote.
	var n uint64
	switch {
	case len(sidecar) == 40 && string(sidecar[:8]) == "FILECMT2":
		n = binary.BigEndian.Uint64(sidecar[8:16])
	case len(sidecar) == 8:
		n = binary.BigEndian.Uint64(sidecar)
	default:
		t.Fatalf("destination %s: %s.committed holds %d bytes, want a 40-byte FILECMT2 marker (or 8 bytes)", d.name, d.path, len(sidecar))
	}
	raw, err := os.ReadFile(d.path)
	if err != nil {
		t.Fatalf("read %s: %v", d.path, err)
	}
	if n > uint64(len(raw)) {
		t.Fatalf("destination %s: committed length %d is past the end of the file (%d bytes): an acknowledged write was lost", d.name, n, len(raw))
	}
	raw = raw[:n]
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		t.Fatalf("destination %s: the committed prefix (%d bytes) ends inside a record: a durable write was torn", d.name, n)
	}
	return parseFanoutDeepLines(t, d, raw)
}

func seqSet(recs []fanoutDeepRecord) map[int]bool {
	s := make(map[int]bool, len(recs))
	for _, r := range recs {
		if seq, ok := r.seq(); ok {
			s[seq] = true
		}
	}
	return s
}

// waitFanoutDeep polls cond until it holds. It fails the test early, with the
// child's output, if the child exits first: under a shallow Clone the engine
// can die on "concurrent map iteration and map write", and that should read as
// the failure it is and not as a timeout.
func waitFanoutDeep(t *testing.T, cp *childProcess, exited <-chan struct{}, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		select {
		case <-exited:
			t.Fatalf("child exited while waiting for %s\n%s", what, cp.diagnostics())
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s\n%s", timeout, what, cp.diagnostics())
}

// persistedFanoutDeepPosition reads the source connector's persisted position
// from the child's badger database. The child must be dead (badger takes an
// exclusive lock).
func persistedFanoutDeepPosition(t *testing.T, dir string) uint64 {
	t.Helper()
	db, err := badger.New(zerolog.Nop(), filepath.Join(dir, "conduit.db"))
	if err != nil {
		t.Fatalf("open the child's database: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("close the child's database: %v", err)
		}
	}()
	all, err := connector.NewStore(db, log.New(zerolog.Nop())).GetAll(context.Background())
	if err != nil {
		t.Fatalf("read connectors: %v", err)
	}
	for id, inst := range all {
		if inst.Type != connector.TypeSource {
			continue
		}
		state, ok := inst.State.(connector.SourceState)
		if !ok || len(state.Position) == 0 {
			return 0
		}
		pos, err := fileSourceOffset(string(state.Position))
		if err != nil {
			t.Fatalf("source %s: position %q is not a file offset: %v", id, state.Position, err)
		}
		return pos
	}
	t.Fatalf("no source connector in the child's database")
	return 0
}

// writeFanoutDeepPipeline writes the input file and the pipeline YAML under
// dir and returns the three destinations: A and C edit their record in place,
// B has no processor.
func writeFanoutDeepPipeline(t *testing.T, dir string) []fanoutDeepDest {
	t.Helper()
	pipelinesDir := filepath.Join(dir, "pipelines")
	if err := os.MkdirAll(pipelinesDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var in strings.Builder
	for i := 1; i <= fanoutDeepTotal; i++ {
		fmt.Fprintf(&in, "%06d\n", i)
	}
	inPath := filepath.Join(dir, "fanout-deep.in")
	if err := os.WriteFile(inPath, []byte(in.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	dests := []fanoutDeepDest{
		{name: "A", path: filepath.Join(dir, "a.out.jsonl"), mark: "A", markByte: 'A'},
		{name: "B", path: filepath.Join(dir, "b.out.jsonl")},
		{name: "C", path: filepath.Join(dir, "c.out.jsonl"), mark: "C", markByte: 'C'},
	}
	// Only A is held back (spin); C edits at full speed, so the two edit
	// branches also overlap each other.
	y := fmt.Sprintf(`version: 2.2
pipelines:
  - id: %[1]s
    status: running
    connectors:
      - id: src
        type: source
        plugin: builtin:file
        settings:
          path: %[2]s
      - id: dst-a
        type: destination
        plugin: builtin:file
        settings:
          path: %[3]s
        processors:
          - id: edit-a
            plugin: custom.javascript
            settings:
              script: |
%[6]s
      - id: dst-b
        type: destination
        plugin: builtin:file
        settings:
          path: %[4]s
      - id: dst-c
        type: destination
        plugin: builtin:file
        settings:
          path: %[5]s
        processors:
          - id: edit-c
            plugin: custom.javascript
            settings:
              script: |
%[7]s
    processors:
      - id: build
        plugin: custom.javascript
        settings:
          script: |
%[8]s
`, fanoutDeepPipelineID, inPath, dests[0].path, dests[1].path, dests[2].path,
		indentYAML(fanoutDeepEdit("A", 'A', fanoutDeepSpinMS), 16),
		indentYAML(fanoutDeepEdit("C", 'C', 0), 16),
		indentYAML(fanoutDeepBuild, 12))
	if err := os.WriteFile(filepath.Join(pipelinesDir, "fanout-deep.yaml"), []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}
	return dests
}

// indentYAML prefixes every line of s with n spaces, for embedding in a YAML
// block scalar.
func indentYAML(s string, n int) string {
	pad := strings.Repeat(" ", n)
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = pad + l
	}
	return strings.Join(lines, "\n")
}

// fileSourceOffset returns the byte offset in a builtin:file source position.
// Up to conduit-connector-file v0.10.x a position is the decimal offset; from
// v0.11.0 it is "v1:<offset>:<dev>:<inode>:<n>:<fingerprint>" with the same
// offset semantics (the connector's position.go). The invariant checks here
// only need the offset; the identity fields are the connector's business and
// are covered by its own restart and rotation tests.
func fileSourceOffset(pos string) (uint64, error) {
	if rest, ok := strings.CutPrefix(pos, "v1:"); ok {
		f := strings.Split(rest, ":")
		if len(f) != 5 {
			return 0, fmt.Errorf("v1 position %q: want 5 fields after the prefix, got %d", pos, len(f))
		}
		pos = f[0]
	}
	return strconv.ParseUint(pos, 10, 64)
}
