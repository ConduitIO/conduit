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

package cutover

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/matryer/is"
	"pgregory.net/rapid"
)

// bigJournal has enough tables that a write is not instantaneous, so a kill
// lands inside it often.
func bigJournal(step Step, n int) *Journal {
	j := sampleJournal()
	j.Step = step
	j.Publication.Tables = nil
	for i := 0; i < n; i++ {
		j.Publication.Tables = append(j.Publication.Tables, Table{"public", fmt.Sprintf("table_%05d_%s", i, strings.Repeat("x", 40))})
	}
	return j
}

// journalChildReady is the line TestHelperJournalWriter prints on stdout once
// its first journal write is complete. TestJournal_KillMidWrite waits for it
// before it starts the kill timer, so the kill lands in the rewrite loop and not
// in the child's process start-up.
const journalChildReady = "CUTOVER_JOURNAL_CHILD_READY"

// TestHelperJournalWriter is the child of TestJournal_KillMidWrite: it rewrites
// the journal in a loop until it is killed. It does nothing in a normal run.
func TestHelperJournalWriter(t *testing.T) {
	dir := os.Getenv("CUTOVER_JOURNAL_CHILD_DIR")
	if dir == "" {
		t.Skip("helper process")
	}
	steps := []Step{StepPreflight, StepPublication, StepCreatingSlot, StepSlotCreated}
	for i := 0; ; i++ {
		j := bigJournal(steps[i%len(steps)], 3000)
		if err := j.Write(dir); err != nil {
			fmt.Fprintln(os.Stderr, "write:", err)
			os.Exit(2)
		}
		if i == 0 {
			fmt.Println(journalChildReady)
		}
	}
}

// Invariant 5: SIGKILL at any instant of a journal write leaves the previous
// complete journal or the new complete one, never a torn file. A leftover
// temporary file is not read, and the next write succeeds.
//
// The kill timer starts when the child reports its first complete write, not
// when the process starts: a fixed delay from process start measured start-up
// latency on a loaded CI runner as much as it measured the write, and every
// kill could land before the first write (#3702). From the ready line on, the
// child only rewrites the journal, so a random delay puts the kill at a random
// point of a rewrite, and because a complete journal already exists, a kill
// that leaves no journal at all is a failure too.
func TestJournal_KillMidWrite(t *testing.T) {
	is := is.New(t)
	rounds := 40
	if testing.Short() {
		rounds = 10
	}
	rng := rand.New(rand.NewPCG(1, 2))
	sawTemp := false
	for i := 0; i < rounds; i++ {
		dir := t.TempDir()
		cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestHelperJournalWriter$", "-test.v")
		cmd.Env = append(os.Environ(), "CUTOVER_JOURNAL_CHILD_DIR="+dir)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		is.NoErr(err)
		is.NoErr(cmd.Start())

		// Read stdout to EOF: Wait must not run before the reads are done.
		ready, drained := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(drained)
			sc := bufio.NewScanner(stdout)
			seen := false
			for sc.Scan() {
				if !seen && strings.TrimSpace(sc.Text()) == journalChildReady {
					seen = true
					close(ready)
				}
			}
			_, _ = io.Copy(io.Discard, stdout)
		}()
		select {
		case <-ready:
		case <-drained:
			_ = cmd.Wait()
			t.Fatalf("round %d: child exited before its first journal write: %s", i, stderr.String())
		case <-time.After(time.Minute):
			_ = cmd.Process.Kill()
			<-drained
			_ = cmd.Wait()
			t.Fatalf("round %d: child did not finish its first journal write within a minute: %s", i, stderr.String())
		}
		time.Sleep(time.Duration(rng.IntN(40000)) * time.Microsecond)
		is.NoErr(cmd.Process.Signal(syscall.SIGKILL))
		<-drained
		_ = cmd.Wait()

		j, err := ReadJournal(dir, "orders")
		is.NoErr(err)     // a kill never leaves a journal that fails to parse
		is.True(j != nil) // a complete journal existed before the kill, so one exists after it
		is.True(j.Step.Index() >= 0)
		for _, tbl := range j.Publication.Tables { // every table of a complete write
			is.True(tbl.Schema == "public" && strings.HasPrefix(tbl.Name, "table_"))
		}
		is.Equal(len(j.Publication.Tables), 3000)
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if strings.Contains(e.Name(), ".tmp-") {
				sawTemp = true
			}
		}
		// The next run writes over whatever the kill left.
		next := bigJournal(StepComplete, 3)
		is.NoErr(next.Write(dir))
		got, err := ReadJournal(dir, "orders")
		is.NoErr(err)
		is.Equal(got.Step, StepComplete)
		_, statErr := os.Stat(filepath.Join(dir, "orders.cutover.json"))
		is.NoErr(statErr)
	}
	t.Logf("rounds=%d, a killed write left a temporary file in at least one: %v", rounds, sawTemp)
}

// TestJournal_RoundTrip_Property: any journal Write writes, ReadJournal returns
// unchanged (apart from the stamped format and time), and a later step never
// compares as before an earlier one.
func TestJournal_RoundTrip_Property(t *testing.T) {
	root := t.TempDir()
	str := rapid.StringMatching(`[A-Za-z0-9_./:@-]{0,40}`)
	rapid.Check(t, func(t *rapid.T) {
		j := &Journal{
			Pipeline: rapid.StringMatching(`[A-Za-z0-9][A-Za-z0-9._-]{0,30}`).Draw(t, "pipeline"),
			Step:     rapid.SampledFrom(stepOrder).Draw(t, "step"),
			Postgres: JournalPostgres{URL: str.Draw(t, "url"), Database: str.Draw(t, "db"), SystemIdentifier: str.Draw(t, "sysid"), Timeline: rapid.Int32().Draw(t, "tl")},
			Debezium: JournalDebezium{Connector: str.Draw(t, "conn"), SlotName: str.Draw(t, "dslot"), PublicationName: str.Draw(t, "dpub")},
			Slot: JournalSlot{
				Name: str.Draw(t, "slot"), ConsistentPoint: str.Draw(t, "c"), CreatingPID: rapid.Int32().Draw(t, "pid"),
				CreatingBackendStart: str.Draw(t, "bs"),
			},
			Publication: JournalPublication{Name: str.Draw(t, "pub"), Tables: rapid.SliceOf(rapid.Custom(func(t *rapid.T) Table { return Table{str.Draw(t, "schema"), str.Draw(t, "name")} })).Draw(t, "tables"), Identity: str.Draw(t, "id")},
		}
		if j.Publication.Tables == nil {
			j.Publication.Tables = []Table{}
		}
		dir, err := os.MkdirTemp(root, "j")
		if err != nil {
			t.Fatal(err)
		}
		if err := j.Write(dir); err != nil {
			t.Fatal(err)
		}
		got, err := ReadJournal(dir, j.Pipeline)
		if err != nil || got == nil {
			t.Fatalf("read back: %v %v", got, err)
		}
		got.Format, j.Format, got.UpdatedAt = 0, 0, j.UpdatedAt
		if fmt.Sprintf("%+v", *got) != fmt.Sprintf("%+v", *j) {
			t.Fatalf("round trip differs:\n got %+v\nwant %+v", *got, *j)
		}
		a := rapid.SampledFrom(stepOrder).Draw(t, "a")
		b := rapid.SampledFrom(stepOrder).Draw(t, "b")
		if a.Before(b) && b.Before(a) {
			t.Fatalf("%s and %s are each before the other", a, b)
		}
		if (a.Index() < b.Index()) != a.Before(b) {
			t.Fatalf("Before disagrees with the order for %s, %s", a, b)
		}
	})
}
