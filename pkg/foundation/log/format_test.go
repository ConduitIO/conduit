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

package log

import (
	"bytes"
	"regexp"
	"testing"
	"time"
)

// TestConsoleWriter_TimestampOffsetIsTruthful pins #3743: the CLI format used
// to print local time with a literal "+00:00". The test forces a non-UTC
// time.Local so it does not depend on the host zone.
func TestConsoleWriter_TimestampOffsetIsTruthful(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}
	orig := time.Local
	time.Local = la
	t.Cleanup(func() { time.Local = orig })

	instant := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	cw := NewConsoleWriter(&buf)
	cw.NoColor = true
	if _, err := cw.Write([]byte(`{"time":1767225600000,"level":"info","message":"hi"}` + "\n")); err != nil {
		t.Fatal(err)
	}

	m := regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d[+-]\d\d:\d\d`).FindString(buf.String())
	if m == "" {
		t.Fatalf("no timestamp in %q", buf.String())
	}
	got, err := time.Parse(ConsoleTimeFormat, m)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(instant) {
		t.Fatalf("printed %q denotes %s, want instant %s", m, got.UTC(), instant)
	}
	if m != "2026-01-01T00:00:00+00:00" {
		t.Fatalf("printed %q, want 2026-01-01T00:00:00+00:00", m)
	}
}
