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
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Kill-and-upgrade cases for #3816. Each runs real child processes over one
// badger store, SIGKILLs the ones that read, and counts the "created" events
// the plugin recorded durably. "An older Conduit" is what it leaves in the
// store (provenance_child.go, seed-old): the cases are about what this
// version does with that state, and an older build writes nothing else for a
// source that never had a record acked. A source that "reads" is SIGKILLed
// before any ack, so it never holds a position.
//
// Run against main (no tracking, no recorded Unimplemented start), the
// pre-tracking, Unimplemented, recreate, confirm and downgrade cases fail: the
// plugin gets "created" for a source that already ran. The post-tracking case
// passes on both: a new pipeline's first start must still get "created".

const provenanceCode = "connector.lifecycle_provenance_unknown"

type provHarness struct {
	t       *testing.T
	cfg     childConfig
	logPath string
}

func newProvHarness(t *testing.T) *provHarness {
	dir := t.TempDir()
	return &provHarness{
		t: t,
		cfg: childConfig{
			dbDir:          dir + "/db",
			upstreamDir:    dir + "/upstream",
			total:          100,
			holdAt:         10,
			persistDelayMS: 600_000, // nothing reaches the store on the persister's timer
		},
		logPath: filepath.Join(dir, "oncreated.log"),
	}
}

func (h *provHarness) env(action string, extra ...string) []string {
	env := append(h.cfg.env(),
		envProvMode+"="+envValueTrue,
		envProvAction+"="+action,
		envOnCreatedLog+"="+h.logPath,
	)
	return append(env, extra...)
}

// run runs an action that exits on its own and returns its output.
func (h *provHarness) run(action string, extra ...string) *childProcess {
	h.t.Helper()
	c := spawnChildWithEnv(h.t, h.env(action, extra...))
	c.waitExit(h.t, parentWaitExit)
	return c
}

// startReadKill starts the source, waits until it read, and SIGKILLs it
// before anything is acked.
func (h *provHarness) startReadKill(extra ...string) {
	h.t.Helper()
	c := spawnChildWithEnv(h.t, h.env("start", extra...))
	c.waitForMarker(h.t, markerProvReading, 60*time.Second)
	c.sigkill(h.t)
}

// startRefused starts the source and requires the coded refusal. A source
// that starts reading instead is killed and fails the test with the number
// of "created" events its plugin got.
func (h *provHarness) startRefused(extra ...string) {
	h.t.Helper()
	c := spawnChildWithEnv(h.t, h.env("start", extra...))
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if line, ok := c.line(markerProvRefused); ok {
			c.waitExit(h.t, parentWaitExit)
			if got := strings.TrimSpace(strings.TrimPrefix(line, markerProvRefused)); got != provenanceCode {
				h.t.Fatalf("refused with %q, want %q\n%s", got, provenanceCode, c.diagnostics())
			}
			return
		}
		if _, ok := c.line(markerProvReading); ok {
			c.sigkill(h.t)
			h.t.Fatalf("the source started and read (the plugin got \"created\" %d times); want it refused with %s (#3816)\n%s",
				countCreated(h.t, h.logPath), provenanceCode, c.diagnostics())
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.sigkill(h.t)
	h.t.Fatalf("the source neither started nor was refused\n%s", c.diagnostics())
}

// oldStartKill runs v0.23.0's start decision on the stored source and
// SIGKILLs it before it writes anything, if it started at all. It returns
// whether v0.23.0 refused the start.
func (h *provHarness) oldStartKill() (refused bool) {
	h.t.Helper()
	c := spawnChildWithEnv(h.t, h.env("old-start"))
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := c.line(markerProvRefused); ok {
			c.waitExit(h.t, parentWaitExit)
			return true
		}
		if _, ok := c.line(markerProvReading); ok {
			c.sigkill(h.t)
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.sigkill(h.t)
	h.t.Fatalf("v0.23.0's start neither read nor was refused\n%s", c.diagnostics())
	return false
}

func (h *provHarness) wantCreated(want int, when string) {
	h.t.Helper()
	if got := countCreated(h.t, h.logPath); got != want {
		h.t.Fatalf("%s: the plugin got \"created\" %d times, want %d (#3816)", when, got, want)
	}
}

// TestUpgrade_PreTrackingSourceNoAck_RefusedNotCreated: an older Conduit ran
// the source and acked nothing. This version's first boot must not send
// "created"; it refuses with the coded error, on that boot and on the next
// one.
func TestUpgrade_PreTrackingSourceNoAck_RefusedNotCreated(t *testing.T) {
	h := newProvHarness(t)
	h.run("seed-old")
	h.startRefused()
	h.wantCreated(0, "first boot after the upgrade")
	h.startRefused()
	h.wantCreated(0, "second boot")
}

// TestUpgrade_UnimplementedPluginNoAck_NoSecondCreated: this version runs a
// new source whose plugin answers Unimplemented, reads, and is killed before
// any ack. The plugin is then upgraded to one that implements "created": it
// must not get it, because the start was recorded.
func TestUpgrade_UnimplementedPluginNoAck_NoSecondCreated(t *testing.T) {
	h := newProvHarness(t)
	h.startReadKill(envProvUnimplemented + "=" + envValueTrue)
	h.wantCreated(0, "Unimplemented plugin")
	h.startReadKill()
	h.wantCreated(0, "after the plugin upgrade")
}

// TestUpgrade_PostTrackingNewSource_CreatedOnce: a source this version
// creates gets "created" on its first start, as every new
// pipeline must (a Postgres or Kinesis source sets up on it), and not again
// after a kill.
func TestUpgrade_PostTrackingNewSource_CreatedOnce(t *testing.T) {
	h := newProvHarness(t)
	h.run("boot")
	h.startReadKill()
	h.wantCreated(1, "first start of a new source")
	h.startReadKill()
	h.wantCreated(1, "restart after a kill")
}

// TestUpgrade_PreTrackingSource_RecreateRemedy: the refused source, deleted
// and created again, gets a genuine first start: "created" once.
func TestUpgrade_PreTrackingSource_RecreateRemedy(t *testing.T) {
	h := newProvHarness(t)
	h.run("seed-old")
	h.startRefused()
	h.run("recreate")
	h.startReadKill()
	h.wantCreated(1, "first start after the recreate")
	h.startReadKill()
	h.wantCreated(1, "restart after a kill")
}

// TestUpgrade_PreTrackingSource_ConfirmRemedy: the operator confirms the
// refused source never started. It gets "created" once; the start is
// recorded, so a restart with the confirmation still configured, and one
// without it, get nothing.
func TestUpgrade_PreTrackingSource_ConfirmRemedy(t *testing.T) {
	h := newProvHarness(t)
	confirm := envProvConfirm + "=" + instanceID
	h.run("seed-old")
	h.startRefused()
	h.wantCreated(0, "before the confirmation")
	h.startReadKill(confirm)
	h.wantCreated(1, "confirmed first start")
	h.startReadKill(confirm)
	h.wantCreated(1, "restart, confirmation still set")
	h.startReadKill()
	h.wantCreated(1, "restart, confirmation removed")
}

// TestUpgrade_DowngradeThenReupgrade_Refused: this version booted, then an
// older one ran on the store and created and started a source without
// recording it. Back on this version, the source has no FirstStartPending
// (this version did not create it), so it may have run: it must be refused,
// not sent "created".
func TestUpgrade_DowngradeThenReupgrade_Refused(t *testing.T) {
	h := newProvHarness(t)
	h.run("boot")
	h.run("seed-downgraded")
	h.startRefused()
	h.wantCreated(0, "after the re-upgrade")
}

// TestUpgrade_DowngradeStartKilledThenReupgrade_CreatedOnce: this version
// creates a source and does not start it. Conduit is downgraded to v0.23.0,
// which opens the source (sending "created" if its view of the record says
// the source never started), reads, and is SIGKILLed before its asynchronous
// LastActiveConfig write. Back on this version, the source must not get
// "created" a second time: in total the plugin gets it at most once. With the
// pending key, v0.23.0 refuses the start before any event (#3818).
func TestUpgrade_DowngradeStartKilledThenReupgrade_CreatedOnce(t *testing.T) {
	h := newProvHarness(t)
	h.run("create")
	if !h.oldStartKill() {
		t.Error("v0.23.0 started a source this version created and never started; want its start refused (#3818)")
	}
	h.wantCreated(0, "after v0.23.0's start")
	h.startReadKill()
	h.wantCreated(1, "v0.23.0 start killed, then this version's start")
	h.startReadKill()
	h.wantCreated(1, "restart after a kill")
}
