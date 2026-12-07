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

package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/opencdc"
	file "github.com/conduitio/conduit-connector-file"
	sdk "github.com/conduitio/conduit-connector-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
)

// The built-in file connector moved from v0.13.0 to v0.14.0, which changed the
// serialized `<path>.committed` marker from 8 bytes (the committed length L)
// to a 40-byte v2 marker (magic, L, batch end, device, inode). These tests are
// the upgrade test for that format change: they lay down an output and a
// marker exactly as v0.13.0 leaves them, open the built-in destination Conduit
// bundles now, and check that no record goes missing (invariant 3), and that a
// state v0.13.0 cannot vouch for fails closed without touching anything
// (invariants 3 and 6).
//
// v0.13.0 leaves two marker states behind:
//   - after a kill, or between batches while running: 8 bytes, L big-endian,
//     with the output exactly L bytes long when the kill fell between batches;
//   - after a clean stop: an empty marker (Teardown truncates it to 0 bytes).

const fileConnectorModule = "github.com/conduitio/conduit-connector-file"

// v013Output is what v0.13.0's destination wrote for n records: one
// opencdc/json line each. The destination never parses existing bytes, so the
// exact JSON does not matter, only that each line ends with a newline.
func v013Output(n int) []byte {
	var b bytes.Buffer
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `{"position":"djAxMy0lZA==","operation":"create","payload":{"after":"old-%d"}}`+"\n", i)
	}
	return b.Bytes()
}

func v013Marker(length int) []byte {
	m := make([]byte, 8)
	binary.BigEndian.PutUint64(m, uint64(length))
	return m
}

// openBuiltinFileDestination configures and opens the bundled file
// destination the way the plugin adapter does: defaults from the
// specification, then Open.
func openBuiltinFileDestination(ctx context.Context, t *testing.T, path string) (sdk.Destination, error) {
	t.Helper()
	conn, ok := DefaultBuiltinConnectors[fileConnectorModule]
	if !ok {
		t.Fatalf("%s is not a built-in connector", fileConnectorModule)
	}
	d := conn.NewDestination()
	params := conn.NewSpecification().DestinationParams
	if err := sdk.Util.ParseConfig(ctx, config.Config{"path": path}, d.Config(), params); err != nil {
		t.Fatalf("configure the built-in file destination: %v", err)
	}
	return d, d.Open(ctx)
}

func writeNewRecords(ctx context.Context, t *testing.T, d sdk.Destination, n int) {
	t.Helper()
	recs := make([]opencdc.Record, n)
	for i := range recs {
		recs[i] = opencdc.Record{
			Position:  opencdc.Position(fmt.Sprintf("new-%d", i)),
			Operation: opencdc.OperationCreate,
			Payload:   opencdc.Change{After: opencdc.RawData(fmt.Sprintf("new-%d", i))},
		}
	}
	written, err := d.Write(ctx, recs)
	if err != nil || written != n {
		t.Fatalf("write %d records: wrote %d, err %v", n, written, err)
	}
}

func readOrFail(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// TestFileDestination_UpgradeFromV013Marker opens outputs that v0.13.0 left
// after a kill between batches (8-byte marker, output exactly L long) and after
// a clean stop (empty marker), appends records with the bundled version and
// checks every record is present exactly once and in order.
func TestFileDestination_UpgradeFromV013Marker(t *testing.T) {
	const oldRecords, newRecords = 25, 10
	old := v013Output(oldRecords)

	testCases := []struct {
		name   string
		marker []byte
		// wantV2AfterOpen: the 8-byte marker is rewritten as v2 on the first
		// Open, carrying the same committed length.
		wantV2AfterOpen bool
	}{
		{name: "8-byte marker left by a kill between batches", marker: v013Marker(len(old)), wantV2AfterOpen: true},
		{name: "empty marker left by a clean stop", marker: []byte{}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "out.jsonl")
			if err := os.WriteFile(path, old, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path+".committed", tc.marker, 0o600); err != nil {
				t.Fatal(err)
			}

			d, err := openBuiltinFileDestination(ctx, t, path)
			if err != nil {
				t.Fatalf("Open refused an output v0.13.0 left in a resumable state: %v", err)
			}
			tornDown := false
			t.Cleanup(func() {
				if !tornDown {
					_ = d.Teardown(ctx)
				}
			})

			if tc.wantV2AfterOpen {
				m := readOrFail(t, path+".committed")
				if len(m) != 40 || string(m[:8]) != "FILECMT2" {
					t.Fatalf("marker after the first Open is %d bytes (%q...), want a 40-byte FILECMT2 marker", len(m), m[:min(8, len(m))])
				}
				if l := binary.BigEndian.Uint64(m[8:16]); l != uint64(len(old)) {
					t.Fatalf("v2 marker carries committed length %d, want %d (the v0.13.0 length)", l, len(old))
				}
			}

			writeNewRecords(ctx, t, d, newRecords)
			if err := d.Teardown(ctx); err != nil {
				t.Fatalf("teardown: %v", err)
			}
			tornDown = true

			out := readOrFail(t, path)
			if !bytes.HasPrefix(out, old) {
				t.Fatalf("the v0.13.0 records were changed or cut: output starts %q", out[:min(len(out), 200)])
			}
			lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
			if len(lines) != oldRecords+newRecords {
				t.Fatalf("output holds %d lines, want %d (%d from v0.13.0 + %d new): a record is missing or duplicated",
					len(lines), oldRecords+newRecords, oldRecords, newRecords)
			}
			for i := 0; i < newRecords; i++ {
				want := fmt.Sprintf(`"position":"%s"`, encodePosition(fmt.Sprintf("new-%d", i)))
				if got := lines[oldRecords+i]; !strings.Contains(got, want) {
					t.Fatalf("line %d = %q, want the new record %d (%s)", oldRecords+i, got, i, want)
				}
			}
		})
	}
}

// TestFileDestination_V013MarkerWithTornTail_FailsClosed: v0.13.0 killed in
// the middle of a batch leaves bytes past L. The 8-byte marker cannot say
// whether they are that unacknowledged batch or records written since, so the
// bundled version must refuse with FILE_COMMITTED_LENGTH_MISMATCH and change
// neither the output nor the marker.
func TestFileDestination_V013MarkerWithTornTail_FailsClosed(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "out.jsonl")
	committed := v013Output(12)
	output := append(append([]byte{}, committed...), []byte(`{"position":"dG9ybg==","operation":"cre`)...)
	marker := v013Marker(len(committed))
	if err := os.WriteFile(path, output, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".committed", marker, 0o600); err != nil {
		t.Fatal(err)
	}

	d, err := openBuiltinFileDestination(ctx, t, path)
	t.Cleanup(func() { _ = d.Teardown(ctx) })
	if err == nil {
		t.Fatal("Open accepted a v0.13.0 marker with bytes past the committed length; want FILE_COMMITTED_LENGTH_MISMATCH")
	}
	var coded *file.CodedError
	if !cerrors.As(err, &coded) || coded.Code != file.ErrCodeCommittedLengthMismatch {
		t.Fatalf("Open error = %v, want code %s", err, file.ErrCodeCommittedLengthMismatch)
	}
	if got := readOrFail(t, path); !bytes.Equal(got, output) {
		t.Fatalf("the refused Open changed the output: %d bytes, want %d unchanged", len(got), len(output))
	}
	if got := readOrFail(t, path+".committed"); !bytes.Equal(got, marker) {
		t.Fatalf("the refused Open changed the marker: %x, want %x", got, marker)
	}
}

// encodePosition is how opencdc/json writes a position: base64 of its bytes.
func encodePosition(p string) string {
	return base64.StdEncoding.EncodeToString([]byte(p))
}
