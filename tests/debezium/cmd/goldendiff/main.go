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

// Command goldendiff checks that a fresh capture reproduces the committed
// golden files.
//
//	goldendiff <committed-dir> <fresh-dir>
//
// Both directories are testdata/golden roots (<version>/<converter>/...).
//
// JSON-converter messages are compared as bytes. Before comparing, the
// volatile values are masked in the original text with regular expressions
// (see volatileJSON); nothing is decoded and re-encoded, so a change in key
// order, escaping, number formatting or whitespace is a difference.
//
// Avro messages are compared by schema ID (the wire header, byte for byte)
// and by decoded value with the volatile fields blanked (see avro.go); the
// registry state (schemas.json) is compared byte for byte.
//
// What may differ between two captures, and why:
//   - ts_ms, ts_us, ts_ns (envelope and source): wall clock.
//   - lsn, sequence, txId, and the transaction id "<txId>:<lsn>": absolute
//     WAL positions and transaction IDs depend on what initdb and the image
//     wrote before the workload, which differs across hosts.
//   - the __debezium.context.runId header: generated per connector start.
//   - the partition of a null-key message: the sticky partitioner picks it.
//   - the partition and offset of a message whose key holds a volatile value
//     (the dbz.transaction topic is keyed by "<txId>:<lsn>", so its messages
//     hash to host-dependent partitions). Those topics are compared as a
//     multiset of masked messages.
//   - the identity hash Debezium prints for a logical message's data
//     collection in a transaction END event (LogicalDecodingMessageId@1d709497).
//
// Every other byte must match.
package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/goccy/go-json"
)

// streamOnly compares what the Conduit pipeline can produce today against the
// real Debezium goldens: the streaming events of the tables, not the snapshot,
// not the transaction topic and not logical messages (see streamOnlyDrop). It
// is for tests/debezium/diff.sh; the default mode compares a re-capture of
// Debezium itself and drops nothing.
var streamOnly bool

// volatileJSON masks volatile values in JsonConverter output. Each pattern
// matches a payload member only ("ts_ms":<digits>), never the schema's
// "field":"ts_ms".
var volatileJSON = []*regexp.Regexp{
	regexp.MustCompile(`"(ts_ms|ts_us|ts_ns|lsn|txId)":-?[0-9]+`),
	regexp.MustCompile(`"sequence":"\[[^\]]*\]"`),
	regexp.MustCompile(`"id":"[0-9]+:[0-9]+"`),
	// Debezium names a logical decoding message's "data collection" in the
	// transaction END event with Java's Object.toString, an identity hash
	// that changes every run.
	regexp.MustCompile(`"data_collection":"[A-Za-z0-9_.$]+@[0-9a-f]+"`),
}

// runIDHeader is generated per connector start and never compared.
const runIDHeader = "__debezium.context.runId"

func maskJSON(b []byte) []byte {
	for _, re := range volatileJSON {
		b = re.ReplaceAllFunc(b, func(m []byte) []byte {
			name, _, _ := bytes.Cut(m, []byte(":"))
			return append(append([]byte{}, name...), []byte(`:"<volatile>"`)...)
		})
	}
	return b
}

type blob struct {
	Text   *string `json:"text"`
	Base64 *string `json:"base64"`
}

func (b *blob) raw() ([]byte, error) {
	if b == nil {
		return nil, nil
	}
	if b.Text != nil {
		return []byte(*b.Text), nil
	}
	if b.Base64 != nil {
		return base64.StdEncoding.DecodeString(*b.Base64)
	}
	return []byte{}, nil
}

type event struct {
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
	Offset    int64  `json:"offset"`
	Key       *blob  `json:"key"`
	Value     *blob  `json:"value"`
	Headers   []struct {
		Key   string `json:"key"`
		Value *blob  `json:"value"`
	} `json:"headers"`
}

func (e event) id() string { return fmt.Sprintf("%s[%d]@%d", e.Topic, e.Partition, e.Offset) }

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "-stream-only" {
		streamOnly = true
		args = args[1:]
	}
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: goldendiff [-stream-only] <committed-dir> <fresh-dir>")
		os.Exit(2)
	}
	diffs, err := compareRoots(args[0], args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "goldendiff:", err)
		os.Exit(2)
	}
	for _, d := range diffs {
		fmt.Println(d)
	}
	if len(diffs) > 0 {
		os.Exit(1)
	}
	fmt.Println("goldens reproduced")
}

func compareRoots(a, b string) ([]string, error) {
	var diffs []string
	matches, err := filepath.Glob(filepath.Join(a, "*", "*", "events.jsonl"))
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, cerrors.Errorf("no golden files under %s", a)
	}
	for _, m := range matches {
		rel, _ := filepath.Rel(a, filepath.Dir(m))
		d, err := compareDir(filepath.Join(a, rel), filepath.Join(b, rel), strings.HasSuffix(rel, "avro"))
		if err != nil {
			return nil, cerrors.Errorf("%s: %w", rel, err)
		}
		for _, x := range d {
			diffs = append(diffs, rel+": "+x)
		}
	}
	return diffs, nil
}

func compareDir(a, b string, avro bool) ([]string, error) {
	ea, err := readEvents(filepath.Join(a, "events.jsonl"))
	if err != nil {
		return nil, err
	}
	eb, err := readEvents(filepath.Join(b, "events.jsonl"))
	if err != nil {
		return nil, err
	}
	var diffs []string
	var regA, regB *registry
	if avro {
		var d []string
		if regA, regB, d, err = loadAvroRegistries(a, b); err != nil {
			return nil, err
		}
		diffs = append(diffs, d...)
	}
	if streamOnly {
		ea, _, err = streamOnlyDrop(ea, regA)
		if err != nil {
			return nil, err
		}
		renumber(ea)
		renumber(eb)
	}
	if len(ea) != len(eb) {
		diffs = append(diffs, fmt.Sprintf("event count %d != %d", len(ea), len(eb)))
	}
	if streamOnly && avro {
		d, err := compareAvroByKey(ea, eb, regA, regB)
		if err != nil {
			return nil, err
		}
		return append(diffs, d...), nil
	}
	oa, ua, err := splitVolatileKeys(ea)
	if err != nil {
		return nil, err
	}
	ob, ub, err := splitVolatileKeys(eb)
	if err != nil {
		return nil, err
	}
	if len(oa) != len(ob) {
		diffs = append(diffs, fmt.Sprintf("ordered event count %d != %d", len(oa), len(ob)))
	}
	for i := 0; i < min(len(oa), len(ob)); i++ {
		if d := compareEvent(oa[i], ob[i], regA, regB); d != "" {
			diffs = append(diffs, fmt.Sprintf("event %d (%s): %s", i, oa[i].id(), d))
		}
	}
	for topic, xs := range ua {
		ys := ub[topic]
		sort.Strings(xs)
		sort.Strings(ys)
		if strings.Join(xs, "\n") != strings.Join(ys, "\n") {
			diffs = append(diffs, fmt.Sprintf("%s: the multiset of masked messages differs (%d vs %d messages)", topic, len(xs), len(ys)))
		}
	}
	for topic := range ub {
		if _, ok := ua[topic]; !ok {
			diffs = append(diffs, fmt.Sprintf("%s: only in the fresh capture", topic))
		}
	}
	return diffs, nil
}

// splitVolatileKeys separates the messages whose key contains a volatile
// value. Their partition and offset depend on the host, so they are returned
// per topic as masked, position-free strings; every other message keeps its
// position.
func splitVolatileKeys(evs []event) ([]event, map[string][]string, error) {
	var ordered []event
	unordered := map[string][]string{}
	for _, ev := range evs {
		key, err := ev.Key.raw()
		if err != nil {
			return nil, nil, err
		}
		if key == nil || bytes.Equal(maskJSON(key), key) {
			ordered = append(ordered, ev)
			continue
		}
		val, err := ev.Value.raw()
		if err != nil {
			return nil, nil, err
		}
		var hs []string
		for _, h := range ev.Headers {
			hv, _ := h.Value.raw()
			if h.Key == runIDHeader {
				hv = nil
			}
			hs = append(hs, h.Key+"="+string(maskJSON(hv)))
		}
		unordered[ev.Topic] = append(unordered[ev.Topic], string(maskJSON(key))+"\x00"+string(maskJSON(val))+"\x00"+strings.Join(hs, "\x00"))
	}
	return ordered, unordered, nil
}

// compareEvent returns "" when the two events match, otherwise a description
// of the first difference. regA and regB are nil for JSON captures.
func compareEvent(x, y event, regA, regB *registry) string {
	if x.Topic != y.Topic || x.Offset != y.Offset {
		return fmt.Sprintf("position %s vs %s", x.id(), y.id())
	}
	if x.Key != nil && x.Partition != y.Partition {
		return fmt.Sprintf("partition %d vs %d", x.Partition, y.Partition)
	}
	if d := compareBlob("key", x.Key, y.Key, regA, regB); d != "" {
		return d
	}
	if d := compareBlob("value", x.Value, y.Value, regA, regB); d != "" {
		return d
	}
	if len(x.Headers) != len(y.Headers) {
		return fmt.Sprintf("%d headers vs %d", len(x.Headers), len(y.Headers))
	}
	for i := range x.Headers {
		hx, hy := x.Headers[i], y.Headers[i]
		if hx.Key != hy.Key {
			return fmt.Sprintf("header %d key %q vs %q", i, hx.Key, hy.Key)
		}
		if hx.Key == runIDHeader {
			continue
		}
		if d := compareBlob("header "+hx.Key, hx.Value, hy.Value, nil, nil); d != "" {
			return d
		}
	}
	return ""
}

func compareBlob(what string, x, y *blob, regA, regB *registry) string {
	if (x == nil) != (y == nil) {
		return fmt.Sprintf("%s: null in one capture only", what)
	}
	bx, err := x.raw()
	if err != nil {
		return fmt.Sprintf("%s: %v", what, err)
	}
	by, err := y.raw()
	if err != nil {
		return fmt.Sprintf("%s: %v", what, err)
	}
	if regA != nil && len(bx) >= 5 && bx[0] == 0 {
		return compareAvro(what, bx, by, regA, regB)
	}
	mx, my := maskJSON(bx), maskJSON(by)
	if !bytes.Equal(mx, my) {
		return fmt.Sprintf("%s differs\n  committed: %s\n  fresh:     %s", what, excerpt(mx, my), excerpt(my, mx))
	}
	return ""
}

func compareAvro(what string, bx, by []byte, regA, regB *registry) string {
	// In stream-only mode the two registries registered the same schemas in a
	// different order, so the IDs differ; the subjects' schema text is compared
	// separately (compareSubjects) and the decoded values here. Otherwise the
	// header (magic byte and schema ID) must match byte for byte.
	if len(by) < 5 || by[0] != 0 || (!streamOnly && !bytes.Equal(bx[:5], by[:5])) {
		return fmt.Sprintf("%s: Avro wire header (schema ID) differs", what)
	}
	vx, err := regA.decode(bx)
	if err != nil {
		return fmt.Sprintf("%s: committed: %v", what, err)
	}
	vy, err := regB.decode(by)
	if err != nil {
		return fmt.Sprintf("%s: fresh: %v", what, err)
	}
	if !bytes.Equal(vx, vy) {
		return fmt.Sprintf("%s differs (decoded, volatile fields blanked)\n  committed: %s\n  fresh:     %s", what, excerpt(vx, vy), excerpt(vy, vx))
	}
	return ""
}

// excerpt returns a window of a around its first difference with b.
func excerpt(a, b []byte) string {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	lo, hi := max(0, i-80), min(len(a), i+80)
	return "..." + string(a[lo:hi]) + "..."
}

func readEvents(path string) ([]event, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied paths
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var ev event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, sc.Err()
}

// loadAvroRegistries loads the two captures' registries and compares their
// schemas.json: byte for byte, or by subject in stream-only mode.
func loadAvroRegistries(a, b string) (regA, regB *registry, diffs []string, err error) {
	if regA, err = loadRegistry(filepath.Join(a, "schemas.json")); err != nil {
		return nil, nil, nil, err
	}
	if regB, err = loadRegistry(filepath.Join(b, "schemas.json")); err != nil {
		return nil, nil, nil, err
	}
	sa, _ := os.ReadFile(filepath.Join(a, "schemas.json")) //nolint:gosec // operator-supplied paths
	sb, _ := os.ReadFile(filepath.Join(b, "schemas.json")) //nolint:gosec // operator-supplied paths
	if streamOnly {
		diffs, err = compareSubjects(sa, sb)
		return regA, regB, diffs, err
	}
	if !bytes.Equal(sa, sb) {
		diffs = append(diffs, "schemas.json differs")
	}
	return regA, regB, diffs, nil
}

// streamOnlyDrop removes from the committed events what the Conduit pipeline
// does not produce yet, and says what it removed (never silently):
//
//   - snapshot reads (op r): the source's snapshot is a separate PR (6c);
//   - the <prefix>.transaction topic: not produced in v0.23 (design decision 3);
//   - logical decoding messages (<prefix>.message): the source's message branch is
//     a separate PR (6b).
//
// Every other committed event stays and must be reproduced.
func streamOnlyDrop(evs []event, reg *registry) (kept []event, notes []string, err error) {
	dropped := map[string]int{}
	for _, ev := range evs {
		switch {
		case strings.HasPrefix(ev.Topic, "dbz.transaction"):
			dropped["the transaction topic"]++
			continue
		case ev.Topic == "dbz.message":
			dropped["logical messages"]++
			continue
		}
		val, err := ev.Value.raw()
		if err != nil {
			return nil, nil, err
		}
		if val != nil {
			text := val
			if reg != nil && len(val) >= 5 && val[0] == 0 {
				if text, err = reg.decode(val); err != nil {
					return nil, nil, err
				}
			}
			if bytes.Contains(text, []byte(`"op":"r"`)) {
				dropped["snapshot reads"]++
				continue
			}
		}
		kept = append(kept, ev)
	}
	for what, n := range dropped {
		notes = append(notes, fmt.Sprintf("not compared: %d %s of the committed capture", n, what))
	}
	sort.Strings(notes)
	for _, n := range notes {
		fmt.Fprintln(os.Stderr, "goldendiff:", n)
	}
	return kept, notes, nil
}

// renumber gives the events of each topic partition consecutive offsets from 0,
// in their existing order: removing events from one capture and not the other
// would otherwise shift every later offset.
func renumber(evs []event) {
	next := map[string]int64{}
	for i := range evs {
		k := fmt.Sprintf("%s/%d", evs[i].Topic, evs[i].Partition)
		evs[i].Offset = next[k]
		next[k]++
	}
}

// compareSubjects compares two schemas.json files by subject: every subject the
// fresh capture registered must carry the committed capture's latest schema
// text for that subject. IDs are not compared. Subjects only the committed
// capture has (the ones for what streamOnlyDrop removed) are not reported.
func compareSubjects(committed, fresh []byte) ([]string, error) {
	type file struct {
		Subjects map[string][]struct {
			Schema string `json:"schema"`
		} `json:"subjects"`
	}
	var a, b file
	if err := json.Unmarshal(committed, &a); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(fresh, &b); err != nil {
		return nil, err
	}
	var diffs []string
	for subject, vers := range b.Subjects {
		want, ok := a.Subjects[subject]
		if !ok || len(want) == 0 || len(vers) == 0 {
			diffs = append(diffs, "subject "+subject+" is not in the committed capture")
			continue
		}
		if got := vers[len(vers)-1].Schema; got != want[len(want)-1].Schema {
			diffs = append(diffs, fmt.Sprintf("subject %s: the registered schema differs\n  committed: %s\n  fresh:     %s", subject, want[len(want)-1].Schema, got))
		}
	}
	sort.Strings(diffs)
	return diffs, nil
}

// compareAvroByKey compares two Avro captures per topic and decoded key: the
// events of one key, in order, and the multiset of the key-less ones. Partitions
// and offsets are not compared. The Confluent wire format starts with the
// schema ID, and the key bytes are hashed to pick the partition, so two runs
// that registered the same schemas in a different order (a Conduit pipeline and
// Debezium against empty registries) put the same key on different partitions;
// order is a per-key property, which is what this keeps. With a shared registry
// (a cutover) the IDs match and the positional comparison applies.
func compareAvroByKey(a, b []event, regA, regB *registry) ([]string, error) {
	group := func(evs []event, reg *registry) (map[string][]event, []string, error) {
		by := map[string][]event{}
		var keyless []string
		for _, ev := range evs {
			key, err := ev.Key.raw()
			if err != nil {
				return nil, nil, err
			}
			if key == nil {
				val, err := ev.Value.raw()
				if err != nil {
					return nil, nil, err
				}
				dv := ""
				if val != nil {
					d, err := reg.decode(val)
					if err != nil {
						return nil, nil, err
					}
					dv = string(d)
				}
				keyless = append(keyless, ev.Topic+"\x00"+dv)
				continue
			}
			dk, err := reg.decode(key)
			if err != nil {
				return nil, nil, err
			}
			k := ev.Topic + "\x00" + string(dk)
			by[k] = append(by[k], ev)
		}
		sort.Strings(keyless)
		return by, keyless, nil
	}
	ga, ka, err := group(a, regA)
	if err != nil {
		return nil, err
	}
	gb, kb, err := group(b, regB)
	if err != nil {
		return nil, err
	}
	var diffs []string
	keys := make([]string, 0, len(ga))
	for k := range ga {
		keys = append(keys, k)
	}
	for k := range gb {
		if _, ok := ga[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		xs, ys := ga[k], gb[k]
		label := strings.ReplaceAll(k, "\x00", " key=")
		if len(xs) != len(ys) {
			diffs = append(diffs, fmt.Sprintf("%s: %d events vs %d", label, len(xs), len(ys)))
			continue
		}
		for i := range xs {
			if d := compareEventByKey(xs[i], ys[i], regA, regB); d != "" {
				diffs = append(diffs, fmt.Sprintf("%s event %d: %s", label, i, d))
			}
		}
	}
	if strings.Join(ka, "\n") != strings.Join(kb, "\n") {
		diffs = append(diffs, fmt.Sprintf("the key-less events differ (%d vs %d)", len(ka), len(kb)))
	}
	return diffs, nil
}

// compareEventByKey is compareEvent without the position checks.
func compareEventByKey(x, y event, regA, regB *registry) string {
	x.Offset, y.Offset, x.Partition, y.Partition = 0, 0, 0, 0
	return compareEvent(x, y, regA, regB)
}
