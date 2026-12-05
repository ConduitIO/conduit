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
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/conduitio/conduit-connector-postgres/source/dbzoffset"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/connectrest"
	"github.com/conduitio/conduit/pkg/kcmigrate/offsets"
	"github.com/goccy/go-json"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
)

// Connector states and the stop method. The only stop method is "stop"
// (PUT /connectors/{name}/stop): a worker that cannot stop a connector and
// keep it is refused (checkStopSupported).
const (
	stateRunning   = "RUNNING"
	stateStopped   = "STOPPED"
	stopMethodStop = "stop"
)

// Defaults of the Debezium-side steps.
const (
	DefaultWaitTimeout = 30 * time.Minute
	DefaultStopTimeout = 2 * time.Minute
	defaultPoll        = time.Second
)

// DebeziumParams is what the Debezium-side steps need.
type DebeziumParams struct {
	// Connect is the worker's client; Server is Debezium's topic.prefix, which
	// names the source partition among the connector's offsets.
	Connect *connectrest.Client
	Server  string
	// StopConnector lets the cutover stop the connector (--stop-connector).
	// Without it the connector must already be stopped when the stop step is
	// reached, and the step refuses otherwise.
	StopConnector bool
	// WaitTimeout bounds the wait for Debezium to pass C (--cutover-wait-timeout)
	// and StopTimeout the wait for the stop to finish. Poll is the polling interval.
	WaitTimeout, StopTimeout, Poll time.Duration
	// ValidateConfig re-checks Debezium's settings on the config saved at
	// config_saved, before the stop. The command passes the preflight; nil
	// means no further check.
	ValidateConfig func(map[string]string) error
}

func (d *DebeziumParams) defaults() {
	if d.WaitTimeout == 0 {
		d.WaitTimeout = DefaultWaitTimeout
	}
	if d.StopTimeout == 0 {
		d.StopTimeout = DefaultStopTimeout
	}
	if d.Poll == 0 {
		d.Poll = defaultPoll
	}
}

// Observed is what the Debezium-side steps found out, for the next steps.
type Observed struct {
	// Offset is Debezium's final offset O, unchanged; Lc is its lsn_commit.
	Offset json.RawMessage
	Lc     pglogrepl.LSN
	// FlushAtWait is Debezium's slot's confirmed_flush_lsn when the wait ended.
	FlushAtWait pglogrepl.LSN
	// FStop and RStop are Debezium's slot's confirmed_flush_lsn and restart_lsn
	// after the stop.
	FStop, RStop pglogrepl.LSN
	// Warnings are conditions that do not block (identity_ahead).
	Warnings []string
}

// minStopVersion is the first Kafka version whose Connect REST API can stop a
// connector and keep it (PUT /connectors/{name}/stop, KIP-875).
const minStopMajor, minStopMinor = 3, 5

// apacheVersion is a plain Apache Kafka version, as GET / reports it.
// confluent7Version is Confluent Platform 7.y's Kafka build, which reports
// its own number with "-ccs": CP 7.y ships Apache Kafka 3.y. Observed on
// confluentinc/cp-kafka-connect (round 9 on #3591): 7.5.0 reports
// "7.5.0-ccs" and PUT /stop answers 204 and leaves the connector STOPPED with
// no tasks, its config still served; 7.4.0 reports "7.4.0-ccs" and PUT /stop
// answers 404. Anything else (another vendor suffix, CP 8 and later, which
// has not been checked, a snapshot, an empty answer) is not compared.
var (
	apacheVersion     = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)
	confluent7Version = regexp.MustCompile(`^7\.(\d+)\.(\d+)-ccs$`)
)

// kafkaVersionOf returns the Apache Kafka major and minor version a worker's
// reported version stands for, and false when it is not one this command
// compares. Pure.
func kafkaVersionOf(v string) (major, minor int, ok bool) {
	if m := apacheVersion.FindStringSubmatch(v); m != nil {
		maj, err1 := strconv.Atoi(m[1])
		mn, err2 := strconv.Atoi(m[2])
		return maj, mn, err1 == nil && err2 == nil
	}
	if m := confluent7Version.FindStringSubmatch(v); m != nil {
		mn, err := strconv.Atoi(m[1])
		return 3, mn, err == nil
	}
	return 0, 0, false
}

// checkStopSupported refuses a worker that cannot stop a connector and keep
// it. Pure.
//
// Before Kafka 3.5 the only stop is DELETE /connectors/{name}. A deleted
// connector has no config to read, so the check after the stop cannot compare
// it, and a config PUT between the check before the stop and the DELETE would
// go unseen: Debezium would have captured with another config, and the rows it
// skipped would be in neither Kafka nor Conduit's stream (round 8 on #3591).
// So such a worker is refused, before anything is created or stopped.
func checkStopSupported(kafkaVersion string) error {
	maj, minor, known := kafkaVersionOf(kafkaVersion)
	ok := known && (maj > minStopMajor || (maj == minStopMajor && minor >= minStopMinor))
	// Invariant 3: a worker that can only stop by DELETE leaves a window in
	// which a config change is not seen; refused, never run.
	// guard: cutover-stop-supported tests=^TestCheckStopSupported$
	if !ok {
		why := fmt.Sprintf("the Kafka Connect worker reports version %q", kafkaVersion)
		if known {
			why += fmt.Sprintf(", which is Kafka %d.%d, older than 3.5", maj, minor)
		} else {
			why += ", which is neither a plain Apache Kafka version nor a Confluent Platform 7.y build (7.y.z-ccs) this command can compare"
		}
		ce := conduiterr.New(kcmigrate.CodeStopUnsupported, why+
			": a safe cutover needs Kafka Connect 3.5 or later, which can stop a connector and keep its config (PUT /connectors/{name}/stop). "+
			"An older worker can only delete the connector, and then a config change made just before the delete cannot be detected, so rows Debezium skipped could be lost")
		ce.Suggestion = "Nothing was created or stopped. Upgrade the Kafka Connect worker to Apache Kafka 3.5 or later, or Confluent Platform 7.5 or later, then run the cutover"
		return ce
	}
	return nil
}

// Continue runs the steps after slot_created up to stopped: waiting, config_saved
// and stopping. It is resumable: a journal at any of them continues where the
// last run stopped, and one at stopped or later only re-reads what was observed.
//
// Invariant 3: Debezium is stopped only once Conduit's slot is proven to cover
// everything Debezium has not yet delivered: Debezium's committed lsn_commit
// and its slot have both passed C, so every change after C is in Conduit's slot
// and every change before the committed offset is in Kafka. What Debezium
// captures is checked again right before the stop and once it has stopped
// (recheckCaptured): Debezium follows its publication while it runs.
func (p *Prepared) Continue(ctx context.Context, d DebeziumParams) (*Observed, error) {
	d.defaults()
	j, pp := p.Journal, p.params
	if err := p.refuseRunning(ctx, d); err != nil {
		return nil, err
	}
	if !j.Step.Before(StepStopped) { // stopped or later: nothing to do but report
		return p.observedFromJournal()
	}

	if j.Step.Before(StepConfigSaved) {
		// No walsender was streaming Debezium's slot when Prepare recorded it:
		// the check before the stop would refuse, so refuse now, before the wait.
		if j.Debezium.WalsenderPID == 0 {
			return nil, connectorUnchecked(pp,
				"had no walsender streaming its slot when the cutover began, so a restart of its task cannot be detected")
		}
		if j.Step == StepSlotCreated {
			j.Step = StepWaiting
			if err := j.Write(pp.JournalDir); err != nil {
				return nil, err
			}
		}
		if err := p.waitForDebezium(ctx, d); err != nil {
			return nil, err
		}
		if err := p.saveConfig(ctx, d); err != nil {
			return nil, err
		}
	}
	return p.stopDebezium(ctx, d)
}

// refuseRunning: past the stop, a connector that is RUNNING again was restarted
// by someone, most likely a manual rollback. Two writers are never allowed.
func (p *Prepared) refuseRunning(ctx context.Context, d DebeziumParams) error {
	if p.Journal.Step.Before(StepStopped) {
		return nil
	}
	st, found, err := d.Connect.Status(ctx, p.params.Connector)
	if err != nil {
		return err
	}
	return checkNoTwoWriters(p.params.Connector, st, found)
}

// checkNoTwoWriters refuses a connector that is running after the cutover
// stopped it. Pure.
func checkNoTwoWriters(name string, st connectrest.Status, found bool) error {
	// Invariant 3: never two writers.
	// guard: cutover-no-two-writers tests=^TestCheckNoTwoWriters$
	if found && (st.State == stateRunning || len(st.Tasks) > 0) {
		return connectorRunning(name, "was stopped by this cutover and is running again")
	}
	return nil
}

func connectorRunning(name, why string) error {
	ce := conduiterr.New(kcmigrate.CodeConnectorRunning, fmt.Sprintf("Debezium connector %q %s", name, why))
	ce.Suggestion = "Never two writers: stop it (or follow the manual rollback runbook if you meant to go back), then re-run"
	return ce
}

func (p *Prepared) observedFromJournal() (*Observed, error) {
	st := p.Journal.Debezium.Stop
	if st == nil {
		return nil, invalidJournal(p.params.JournalDir+"/"+p.params.Pipeline+".cutover.json", "is at stopped or later and has no observation of the stop")
	}
	o := &Observed{Offset: st.Offset}
	var err error
	if o.FStop, err = pglogrepl.ParseLSN(st.FStop); err != nil {
		return nil, invalidJournal(p.params.JournalDir+"/"+p.params.Pipeline+".cutover.json", "has no valid fStop")
	}
	if o.RStop, err = pglogrepl.ParseLSN(st.RStop); err != nil {
		return nil, invalidJournal(p.params.JournalDir+"/"+p.params.Pipeline+".cutover.json", "has no valid rStop")
	}
	if o.FlushAtWait, err = pglogrepl.ParseLSN(p.Journal.Debezium.FlushAtWait); err != nil {
		return nil, invalidJournal(p.params.JournalDir+"/"+p.params.Pipeline+".cutover.json", "has no valid flushAtWait")
	}
	off, err := dbzoffset.ParseOffset(st.Offset)
	if err != nil {
		return nil, cerrors.Errorf("journalled final offset: %w", err)
	}
	o.Lc = off.LSNCommit
	return o, nil
}

// passed decides whether Debezium has passed C: its committed lsn_commit and
// its slot's confirmed_flush_lsn are both at or above it. Pure.
func passed(lc, flush *pglogrepl.LSN, c pglogrepl.LSN) bool {
	if lc == nil || flush == nil {
		return false
	}
	// Invariant 3: stopping Debezium before both have passed C could leave
	// changes that are in neither Kafka (Debezium has not produced them) nor
	// Conduit's slot (it starts at C, after them).
	// guard: cutover-wait-passes-c tests=^TestPassed$
	if *lc < c || *flush < c {
		return false
	}
	return true
}

// waitForDebezium polls until Debezium's committed offset and its slot have
// both passed C, recording the slot's flush position as the identity proof.
func (p *Prepared) waitForDebezium(ctx context.Context, d DebeziumParams) error {
	pp, j := p.params, p.Journal
	wctx, cancel := context.WithTimeout(ctx, d.WaitTimeout)
	defer cancel()
	for {
		if err := p.Session.Verify(ctx, p.Q); err != nil {
			return err
		}
		lc, err := currentLc(wctx, d, pp.Connector)
		if err != nil && wctx.Err() == nil {
			return err
		}
		slot, serr := ReadSlot(ctx, p.Q, p.Server.VersionNum, pp.DebeziumSlot)
		if serr != nil {
			return serr
		}
		if slot == nil || slot.Lost() {
			return identityMismatch(fmt.Sprintf("Debezium's slot %q is missing or lost while waiting", pp.DebeziumSlot))
		}
		if passed(lc, slot.ConfirmedFlush, p.C) {
			j.Debezium.FlushAtWait = slot.ConfirmedFlush.String()
			j.Debezium.ConnectURL = d.Connect.Redacted()
			return j.Write(pp.JournalDir)
		}
		select {
		case <-wctx.Done():
			return cutoverTimeout(p.C, lc, slot.ConfirmedFlush, d.WaitTimeout)
		case <-time.After(d.Poll):
		}
	}
}

// currentLc reads Debezium's committed lsn_commit, or nil when the connector
// has committed no offset with one yet (the first transaction writes none).
func currentLc(ctx context.Context, d DebeziumParams, connector string) (*pglogrepl.LSN, error) {
	f, err := offsets.ReadREST(ctx, nil, d.Connect.URL(), connector, d.Server)
	if err != nil {
		if reasonOf(err) == kcmigrate.CodeOffsetNotFound.Reason() {
			return nil, nil //nolint:nilnil // no offset yet is "not passed"
		}
		return nil, err
	}
	off, err := dbzoffset.ParseOffset(f.Offset)
	if err != nil {
		var de *dbzoffset.Error
		if cerrors.As(err, &de) && de.Code == dbzoffset.CodeOffsetUnsupported {
			return nil, nil //nolint:nilnil // no lsn_commit yet is "not passed"
		}
		return nil, cerrors.Errorf("Debezium's committed offset cannot be imported: %w", err)
	}
	lc := off.LSNCommit
	return &lc, nil
}

func reasonOf(err error) string {
	if ce, ok := conduiterr.Get(err); ok {
		return ce.Code.Reason()
	}
	return ""
}

func cutoverTimeout(c pglogrepl.LSN, lc, flush *pglogrepl.LSN, after time.Duration) error {
	show := func(l *pglogrepl.LSN) string {
		if l == nil {
			return "none"
		}
		return l.String()
	}
	ce := conduiterr.New(kcmigrate.CodeCutoverTimeout, fmt.Sprintf(
		"Debezium's committed lsn_commit (%s) and its slot's confirmed_flush_lsn (%s) did not both pass Conduit's slot's start %s within %s",
		show(lc), show(flush), c, after))
	ce.Suggestion = "Debezium is still running and nothing was stopped. On an idle database nothing commits: write to a captured table in two separate transactions " +
		"(one write is not enough, its record carries the commit before it), or set a heartbeat.action.query that writes to a captured table, then re-run; the cutover resumes"
	return ce
}

func identityMismatch(why string) error {
	ce := conduiterr.New(kcmigrate.CodeIdentityMismatch, why)
	ce.Suggestion = "The offset and Debezium's slot are not the stream Conduit's slot was proven against (a clone, a restore or a promoted standby has the same system identifier). " +
		"If Debezium is still running nothing is lost: start over. After the stop, `--cutover --without-import` starts Conduit from its slot with no skip rule"
	return ce
}

// secretRedacted replaces secret-typed values of a connector config with a
// placeholder.
const secretRedacted = "<redacted>"

// redactConfig redacts every secret-typed key whose value is not a Kafka Connect
// config-provider reference. An unrecognised value is redacted: a wrong guess
// that a literal is a reference writes the secret to disk (a password of
// ${actual-password} is a literal, to Kafka Connect too, because it names no
// provider).
func redactConfig(cfg map[string]string) map[string]string {
	out := make(map[string]string, len(cfg))
	for k, v := range cfg {
		// Exposure: a secret never reaches the journal (CLAUDE.md, October 2026 incidents).
		// guard: cutover-redact-unless-reference tests=^TestRedactConfig
		if kcmigrate.IsSecretKey(k) && v != "" && !isReference(v) {
			v = secretRedacted
		}
		out[k] = v
	}
	return out
}

// referencePattern is Kafka Connect's ${provider:[path:]key} and nothing wider:
// the whole value, one of the providers Kafka ships (FileConfigProvider,
// DirectoryConfigProvider, EnvVarConfigProvider), and path and key made of
// characters that name a file, a variable or a property. No whitespace, no
// second reference, no text around it, no further colons.
var referencePattern = regexp.MustCompile(`^\$\{(?:file|directory|env):(?:[A-Za-z0-9_./~@+-]+:)?[A-Za-z0-9_./~@+-]+\}$`)

func isReference(v string) bool { return referencePattern.MatchString(v) }

// saveConfig records the connector's config before anything is stopped, after
// the caller's check on it. The journal's copy is redacted; the CLI never
// resubmits it.
func (p *Prepared) saveConfig(ctx context.Context, d DebeziumParams) error {
	pp, j := p.params, p.Journal
	cfg, err := d.Connect.Config(ctx, pp.Connector)
	if err != nil {
		return err
	}
	if d.ValidateConfig != nil {
		if err := d.ValidateConfig(cfg); err != nil {
			return err
		}
	}
	j.Debezium.Config = &JournalConfig{Name: pp.Connector, Config: redactConfig(cfg), Redacted: true}
	j.Step = StepConfigSaved
	return j.Write(pp.JournalDir)
}

// stopDebezium checks the RUNNING connector, stops it and observes it: the
// final offset, Debezium's slot, the identity re-check. The stop method is
// journalled before the call. It never finishes a stop an earlier run began:
// a STOPPED connector is observed only in the call that stopped it, so a run
// killed between PUT /stop and the stopped journal write leaves a connector
// that every later run refuses (connector_unchecked) until it is resumed and
// the cutover is reset (round 10 on #3591).
func (p *Prepared) stopDebezium(ctx context.Context, d DebeziumParams) (*Observed, error) {
	pp, j := p.params, p.Journal
	// Prepare refused a worker that cannot stop a connector and keep it. The
	// worker is asked again here, on every path to the stop (it can have been
	// replaced since), before the connector is touched.
	v, err := d.Connect.Version(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkStopSupported(v); err != nil {
		return nil, err
	}
	if j.Step == StepConfigSaved {
		j.Debezium.StopMethod = stopMethodStop
		j.Step = StepStopping
		if err := j.Write(pp.JournalDir); err != nil {
			return nil, err
		}
	}
	// Invariant 3: a journal from an earlier build may record "delete", a stop
	// after which the connector's config cannot be checked. Never issued.
	// guard: cutover-stop-method-is-stop tests=^TestStopDebezium_RefusesAJournalledDelete$
	if j.Debezium.StopMethod != stopMethodStop {
		return nil, checkStopSupportedJournal(pp, j.Debezium.StopMethod)
	}
	st, found, err := d.Connect.Status(ctx, pp.Connector)
	if err != nil {
		return nil, err
	}
	// A run starts without having seen a stop of its own. What the journal
	// says about an earlier run's stop request is not proof that the
	// connector found now is that stop (round 10 on #3591).
	if _, err := decideStopAction(pp, st, found, j.Debezium.StopRequested, false); err != nil {
		return nil, err
	}
	// Invariant 3: Debezium follows its publication and its config while it
	// runs, and Prepare checked them before C. A change since then, or a
	// restart of its task, is refused while Debezium still runs, so nothing
	// is stopped for a cutover that cannot finish. observeStopped checks
	// again once it has stopped.
	// guard: cutover-recheck-before-stop tests=^TestStopDebezium_RechecksWhatDebeziumCaptures$
	if err := p.recheckCaptured(ctx, d, false); err != nil {
		return nil, err
	}
	if !d.StopConnector {
		ce := conduiterr.New(kcmigrate.CodeConnectorRunning, fmt.Sprintf("Debezium connector %q is running, and --stop-connector was not given", pp.Connector))
		ce.Suggestion = "Nothing was stopped. Re-run with --stop-connector: the cutover stops the connector itself, right after it checks it. " +
			"Do not stop it by hand: a connector this cutover did not stop cannot be checked, and is refused"
		return nil, ce
	}
	if err := p.Session.Verify(ctx, p.Q); err != nil {
		return nil, err
	}
	// Journalled after the check and before the request. It only words the
	// refusal of a later run that finds the connector STOPPED; it is never
	// taken as proof that the stop was this cutover's.
	j.Debezium.StopRequested = true
	if err := j.Write(pp.JournalDir); err != nil {
		return nil, err
	}
	w, err := p.newStopWatch(ctx)
	if err != nil {
		return nil, err
	}
	if err := d.Connect.Stop(ctx, pp.Connector); err != nil {
		return nil, err
	}
	if testHookAfterStopIssued != nil {
		testHookAfterStopIssued()
	}
	if err := p.waitOwnStop(ctx, d, w); err != nil {
		return nil, err
	}
	// This run sent PUT /stop and has now seen the connector STOPPED with no
	// task, its slot with no walsender, and nothing in between that only a
	// resume or another task does. That is held in this call only, never
	// journalled: a run killed from here on leaves a stop that no later run
	// can prove was this one.
	if st, found, err = d.Connect.Status(ctx, pp.Connector); err != nil {
		return nil, err
	}
	if _, err := decideStopAction(pp, st, found, true, true); err != nil {
		return nil, err
	}
	return p.observeStopped(ctx, d, w)
}

// stopPollMax caps the poll of the cutover's own stop wait, whatever
// DebeziumParams.Poll is. Each poll is one REST GET and one read of
// pg_replication_slots. What the wait cannot see is a sequence that starts
// and ends between two polls (design doc, "Accepted residual ... during this
// run's own stop wait").
const stopPollMax = 100 * time.Millisecond

// stopPhase is how far the cutover's own stop has been seen to go.
type stopPhase int

const (
	// phaseRequested: PUT /stop returned and no poll has seen the connector
	// leave RUNNING yet.
	phaseRequested stopPhase = iota
	// phaseStopping: a poll saw it STOPPED; its task may still be RUNNING.
	phaseStopping
	// phaseStopped: a poll saw it STOPPED with no task.
	phaseStopped
)

// stopWatch is what the cutover's own stop wait has seen since PUT /stop.
//
// Kafka Connect 4.0.0 with Debezium 3.2.4.Final, PG 16 (round 11 on #3591,
// status and slot read every 3 ms, 5 runs) goes through exactly this, in this
// order: RUNNING with its task RUNNING and the slot held by the walsender the
// check before the stop compared, until 8 to 14 ms after PUT /stop returns;
// then STOPPED with the task still RUNNING and the same walsender; the slot
// released (no walsender) 630 to 840 ms later; STOPPED with no task 9 to 14 ms
// after that. Nothing else is our own stop, so nothing else is accepted:
//
//   - the connector gone, or in any state but RUNNING (before it was seen
//     STOPPED) or STOPPED: PAUSED, UNASSIGNED, FAILED, RESTARTING;
//   - the connector in any state but STOPPED once a poll saw it STOPPED: a
//     resume;
//   - a task in any state but RUNNING, or a task once a poll saw none;
//   - Debezium's slot held by any walsender but the one the check before the
//     stop compared, or by any walsender once a poll saw it released: every
//     task a resume or a config change starts opens a new walsender;
//   - the slot released while the connector is still RUNNING: its task is
//     being restarted;
//   - the slot's confirmed_flush_lsn behind its value at PUT /stop, or moved
//     once a poll saw the slot released: only a walsender moves it.
type stopWatch struct {
	// walsender is the pid the check before the stop compared, Prepare's.
	walsender int32
	// flushAtPut is the slot's confirmed_flush_lsn right before PUT /stop.
	flushAtPut pglogrepl.LSN
	phase      stopPhase
	// released is the slot's confirmed_flush_lsn at the first poll that saw
	// it with no walsender, nil before.
	released *pglogrepl.LSN
}

// newStopWatch starts the watch of this run's own stop, right before PUT
// /stop: the walsender the check before the stop compared, and the slot's
// flush position now, which the stop wait never lets it fall behind (a slot
// dropped and recreated under the same name).
func (p *Prepared) newStopWatch(ctx context.Context) (*stopWatch, error) {
	pp := p.params
	slot, err := ReadSlot(ctx, p.querier(), p.Server.VersionNum, pp.DebeziumSlot)
	if err != nil {
		return nil, err
	}
	if slot == nil || slot.Lost() || slot.ConfirmedFlush == nil {
		return nil, identityMismatch(fmt.Sprintf("Debezium's slot %q is missing or lost before the stop", pp.DebeziumSlot))
	}
	return &stopWatch{walsender: p.Journal.Debezium.WalsenderPID, flushAtPut: *slot.ConfirmedFlush}, nil
}

// next takes one poll's status and slot, and reports whether the stop is
// complete: STOPPED with no task, and the slot released. It refuses whatever
// only someone else's action explains (stopWatch). Not pure: it advances w.
func (w *stopWatch) next(pp Params, st connectrest.Status, found bool, slot *SlotRow) (bool, error) {
	if err := w.nextConnector(pp, st, found); err != nil {
		return false, err
	}
	if err := w.nextSlot(pp, slot); err != nil {
		return false, err
	}
	return w.phase == phaseStopped && w.released != nil, nil
}

// nextConnector is next for the connector's status; it advances w.phase.
func (w *stopWatch) nextConnector(pp Params, st connectrest.Status, found bool) error {
	// Invariant 3: a connector gone during the stop cannot be checked.
	// guard: cutover-stop-wait-gone tests=^TestStopWatch$
	if !found {
		return uncheckedAfterStop(pp, "is gone (the worker does not know it) while this run waited for its own stop")
	}
	// Invariant 3: once seen STOPPED, a connector in any other state was
	// resumed or changed by someone, and ran a task the cutover did not check
	// (round 11 on #3591: a resume, a narrower config, the saved config back
	// and a manual stop inside this wait lost a row).
	// guard: cutover-stop-wait-no-resume tests=^TestStopWatch$
	if w.phase != phaseRequested && st.State != stateStopped {
		return uncheckedAfterStop(pp, fmt.Sprintf("is %s after this run saw it STOPPED, so someone resumed or changed it", st.State))
	}
	// Invariant 3: before it is seen STOPPED, only RUNNING with every task
	// RUNNING is our own stop not yet visible.
	// guard: cutover-stop-wait-states tests=^TestStopWatch$
	if w.phase == phaseRequested && st.State != stateStopped && (st.State != stateRunning || !allTasksRunning(st.Tasks)) {
		return uncheckedAfterStop(pp, fmt.Sprintf("is %s (tasks: %s) while this run waited for its own stop", st.State, taskStates(st.Tasks)))
	}
	// Invariant 3: a task once a poll saw none is a task someone started.
	// guard: cutover-stop-wait-no-task-again tests=^TestStopWatch$
	if w.phase == phaseStopped && len(st.Tasks) > 0 {
		return uncheckedAfterStop(pp, fmt.Sprintf("has a task again (tasks: %s) after this run saw it STOPPED with none", taskStates(st.Tasks)))
	}
	// Invariant 3: while STOPPED, only the old task winding down is ours,
	// and it is RUNNING until it is gone.
	// guard: cutover-stop-wait-task-states tests=^TestStopWatch$
	if st.State == stateStopped && !allTasksRunning(st.Tasks) && len(st.Tasks) > 0 {
		return uncheckedAfterStop(pp, fmt.Sprintf("is STOPPED with a task that is not RUNNING (tasks: %s) while this run waited for its own stop", taskStates(st.Tasks)))
	}
	if st.State == stateStopped && w.phase == phaseRequested {
		w.phase = phaseStopping
	}
	if st.State == stateStopped && len(st.Tasks) == 0 {
		w.phase = phaseStopped
	}
	return nil
}

// nextSlot is next for Debezium's slot; it records the release.
func (w *stopWatch) nextSlot(pp Params, slot *SlotRow) error {
	if slot == nil || slot.Lost() || slot.ConfirmedFlush == nil {
		return identityMismatch(fmt.Sprintf("Debezium's slot %q is missing or lost while the cutover waited for its stop", pp.DebeziumSlot))
	}
	// Invariant 3: every task a resume or a config change starts opens a new
	// walsender on Debezium's slot.
	// guard: cutover-stop-wait-foreign-walsender tests=^TestStopWatch$
	if slot.Active && (slot.ActivePID == nil || *slot.ActivePID != w.walsender) {
		return uncheckedAfterStop(pp, fmt.Sprintf("has its slot %q streamed by %s while this run waited for its own stop, and the cutover checked walsender pid %d: another task ran",
			pp.DebeziumSlot, pidText(slot.ActivePID), w.walsender))
	}
	// Invariant 3: a walsender on the slot after it was released is not the
	// one that was stopped, whatever its pid.
	// guard: cutover-stop-wait-walsender-back tests=^TestStopWatch$
	if slot.Active && w.released != nil {
		return uncheckedAfterStop(pp, fmt.Sprintf("has its slot %q streamed again by %s after this run saw it released: another task ran", pp.DebeziumSlot, pidText(slot.ActivePID)))
	}
	// Invariant 3: our own stop releases the slot only after the connector
	// is STOPPED; released while RUNNING, its task is being restarted.
	// guard: cutover-stop-wait-released-while-running tests=^TestStopWatch$
	if !slot.Active && w.phase == phaseRequested {
		return uncheckedAfterStop(pp, fmt.Sprintf("is RUNNING and its slot %q has no walsender while this run waited for its own stop: its task is being restarted", pp.DebeziumSlot))
	}
	// Invariant 3: confirmed_flush_lsn only moves forward on the same slot.
	// guard: cutover-stop-wait-flush-not-behind tests=^TestStopWatch$
	if *slot.ConfirmedFlush < w.flushAtPut {
		return identityMismatch(fmt.Sprintf("Debezium's slot %q is at %s, behind %s where it was when the cutover stopped the connector: it is not the same slot", pp.DebeziumSlot, slot.ConfirmedFlush, w.flushAtPut))
	}
	// Invariant 3: only a walsender moves confirmed_flush_lsn. Once the
	// slot is released, a move means a task streamed it between two polls.
	// guard: cutover-stop-wait-flush-frozen tests=^TestStopWatch$
	if !slot.Active && w.released != nil && *slot.ConfirmedFlush != *w.released {
		return uncheckedAfterStop(pp, fmt.Sprintf("has its slot %q moved from %s to %s with no walsender seen, after this run saw it released: another task streamed it between two polls",
			pp.DebeziumSlot, w.released, slot.ConfirmedFlush))
	}
	if !slot.Active && w.released == nil {
		f := *slot.ConfirmedFlush
		w.released = &f
	}
	return nil
}

func pidText(pid *int32) string {
	if pid == nil {
		return "a walsender with no pid"
	}
	return fmt.Sprintf("walsender pid %d", *pid)
}

// waitOwnStop polls the connector's status and Debezium's slot after this
// run's PUT /stop, every min(Poll, stopPollMax), until the stop is complete
// (stopWatch.next) or StopTimeout passes.
func (p *Prepared) waitOwnStop(ctx context.Context, d DebeziumParams, w *stopWatch) error {
	pp := p.params
	every := min(d.Poll, stopPollMax)
	deadline := time.Now().Add(d.StopTimeout)
	for {
		st, found, err := d.Connect.Status(ctx, pp.Connector)
		if err != nil {
			return err
		}
		slot, err := ReadSlot(ctx, p.querier(), p.Server.VersionNum, pp.DebeziumSlot)
		if err != nil {
			return err
		}
		done, err := w.next(pp, st, found, slot)
		if err != nil || done {
			return err
		}
		if time.Now().After(deadline) {
			ce := conduiterr.New(kcmigrate.CodeStopTimeout, fmt.Sprintf("Kafka Connect did not finish stopping %q within %s (state %s, tasks: %s, slot %s)",
				pp.Connector, d.StopTimeout, st.State, taskStates(st.Tasks), slotText(slot)))
			ce.Suggestion = "Debezium may still be writing. Check the worker's log and pg_stat_activity, and never terminate Debezium's walsender from here. This run did not see the stop finish, " +
				"so a re-run refuses the STOPPED connector with migrate.kafka_connect.connector_unchecked; follow that refusal's recovery (resume, reset, start over)"
			return ce
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

func slotText(s *SlotRow) string {
	if s == nil || !s.Active {
		return "released"
	}
	return "held by " + pidText(s.ActivePID)
}

// stopAction is what stopDebezium does with the connector it finds.
type stopAction int

const (
	// actionCheckAndStop: RUNNING; check it, then stop it.
	actionCheckAndStop stopAction = iota + 1
	// actionObserve: STOPPED with no task, after this run's own stop request,
	// in the same run; observe it.
	actionObserve
)

// decideStopAction decides what to do with the connector found at the stop
// step. Only two states can be acted on: RUNNING with every task RUNNING,
// which the check before the stop can examine (its walsender is compared with
// the one Prepare recorded), and STOPPED with no task once this run has sent
// its own stop request and seen the connector stop (stoppedByThisRun, held in
// memory by the caller, never read from the journal). Anything else could
// hide a task restart, a config changed and changed back, that no check can
// see any more: a connector stopped by hand, PAUSED, UNASSIGNED, FAILED, a
// task that is not RUNNING (round 9 on #3591: a manual stop and a pause each
// lost a row on a real Debezium), and a STOPPED connector an earlier, killed
// run asked to stop (round 10: after the kill, a resume, a config changed and
// changed back and a manual stop lost a row). stopRequested, from the
// journal, only words that refusal. Pure.
func decideStopAction(pp Params, st connectrest.Status, found, stopRequested, stoppedByThisRun bool) (stopAction, error) {
	if !found {
		return 0, connectorUnchecked(pp, "is gone (the worker does not know it), so it cannot be checked")
	}
	if st.State == stateStopped {
		// Invariant 3: a STOPPED connector this run did not see stop may
		// have run with another config between the last check and its stop,
		// whatever the journal says about an earlier run's stop request.
		// guard: cutover-stopped-only-seen-by-this-run tests=^Test(DecideStopAction|StopDebezium_RefusesAConnectorItCannotCheck)$
		if !stoppedByThisRun {
			return 0, connectorUnchecked(pp, stoppedNotSeen(stopRequested))
		}
		if len(st.Tasks) > 0 {
			return 0, connectorUnchecked(pp, fmt.Sprintf("is STOPPED with a task again (tasks: %s) after this run saw it stop with none", taskStates(st.Tasks)))
		}
		return actionObserve, nil
	}
	if stoppedByThisRun {
		return 0, connectorUnchecked(pp, fmt.Sprintf("is %s after this run saw it stop, so someone resumed or changed it", st.State))
	}
	// Invariant 3: only a RUNNING connector with every task RUNNING can be
	// checked for a restart; a PAUSED one keeps no walsender to compare.
	// guard: cutover-check-only-running tests=^TestDecideStopAction$
	if st.State != stateRunning || !allTasksRunning(st.Tasks) {
		return 0, connectorUnchecked(pp, fmt.Sprintf("is %s (tasks: %s), and only a RUNNING connector can be checked for a restart of its task", st.State, taskStates(st.Tasks)))
	}
	return actionCheckAndStop, nil
}

// stoppedNotSeen is why a STOPPED connector this run did not see stop is
// refused.
func stoppedNotSeen(stopRequested bool) string {
	if stopRequested {
		return "is STOPPED, and this run did not see it stop: an earlier run of this cutover asked it to stop and ended before it saw the stop, " +
			"and what was done to the connector since (a resume, a config changed and changed back, a stop by hand) cannot be checked"
	}
	return "is STOPPED, and this cutover did not stop it, so whether its task was restarted before the stop cannot be checked"
}

func allTasksRunning(tasks []connectrest.Task) bool {
	if len(tasks) == 0 {
		return false
	}
	for _, t := range tasks {
		if t.State != stateRunning {
			return false
		}
	}
	return true
}

func taskStates(tasks []connectrest.Task) string {
	if len(tasks) == 0 {
		return "none"
	}
	out := make([]string, len(tasks))
	for i, t := range tasks {
		out[i] = fmt.Sprintf("%d %s", t.ID, t.State)
	}
	return strings.Join(out, ", ")
}

// connectorUnchecked is the refusal for a connector the cutover cannot check
// before the stop, or a stop it did not see. This run has stopped nothing
// when it is returned, though an earlier, killed run may have. The suggestion
// is the recovery, with the names filled in: resume the connector, reset the
// cutover, run it again from Prepare.
func connectorUnchecked(pp Params, why string) error {
	return uncheckedWith(pp, why, "Nothing was stopped by this run. ")
}

// uncheckedAfterStop is connectorUnchecked for what this run saw after its
// own PUT /stop: the connector was asked to stop, and something else acted
// on it or its slot before the stop was complete.
func uncheckedAfterStop(pp Params, why string) error {
	return uncheckedWith(pp, why, "This run asked the connector to stop (PUT /stop), and before the stop was complete it saw what only a resume, a config change or another task does. ")
}

func uncheckedWith(pp Params, why, lead string) error {
	ce := conduiterr.New(kcmigrate.CodeConnectorUnchecked, fmt.Sprintf("Debezium connector %q %s", pp.Connector, why))
	journal, _ := JournalPath(pp.JournalDir, pp.Pipeline)
	ce.Suggestion = lead + "Do not continue this cutover: its proof covers only a connector that kept running with the task it began with, until this run stopped it. " +
		"Start it over: " +
		fmt.Sprintf("(1) if the connector is STOPPED or PAUSED, resume it (PUT /connectors/%s/resume) and wait until it and its task are RUNNING; ", url.PathEscape(pp.Connector)) +
		fmt.Sprintf("(2) reset the cutover (runbook \"Going back to Debezium\", reset before the stop): drop Conduit's slot and publication, never Debezium's (SELECT pg_drop_replication_slot(%s); DROP PUBLICATION IF EXISTS %s;), and archive the journal %s; ",
			sqlLiteral(pp.ConduitSlot), pgx.Identifier{pp.ConduitPublication}.Sanitize(), journal) +
		"(3) run --cutover --stop-connector again: it starts from Prepare with a new consistent point, and the cutover stops the connector itself. " +
		"Debezium resumes from its committed offset and delivers again what followed it (at-least-once)"
	return ce
}

// sqlLiteral quotes s as an SQL string literal, for SQL printed for an
// operator to paste. Postgres limits slot names to lower-case letters,
// digits and underscores, so a real slot name never needs it; a name that
// reached the error text anyway must not break the statement.
func sqlLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// testHookAfterStopIssued runs right after the stop request
// returns, before the cutover waits for the connector to stop. Set only by
// tests.
var testHookAfterStopIssued func()

// recheckCaptured refuses when what Debezium captures is no longer what the
// cutover began with. First the connector itself (checkConnectorUnchanged):
// its live config must be the config saved at config_saved, and, while it
// runs, its task must be the one the wait began with. Then the tables its filters select in the config saved at
// config_saved, the tables its publication holds (CheckCapturedTables) and the
// publication's identity (dbzoffset.PublicationIdentity), which changes when a
// table is dropped from it and added back, though its tables look the same
// afterwards: Debezium captured nothing from that table in between. stopped
// says whether Debezium has stopped, which decides what the operator does.
//
// Debezium reads its publication while it runs (round 7 on #3591: after
// ALTER PUBLICATION ... DROP TABLE on a RUNNING Debezium 3.2.4.Final, the
// dropped table's topic received nothing more), so a check made only at
// Prepare does not cover the wait. Before the stop (stopped false), the
// connector is RUNNING (decideStopAction) and its walsender is compared with
// the one Prepare recorded.
func (p *Prepared) recheckCaptured(ctx context.Context, d DebeziumParams, stopped bool) error {
	pp, j, q := p.params, p.Journal, p.querier()
	if j.Debezium.Config == nil {
		return invalidJournal(pp.JournalDir+"/"+pp.Pipeline+".cutover.json", "is past config_saved and has no saved Debezium config")
	}
	slot, err := ReadSlot(ctx, q, p.Server.VersionNum, pp.DebeziumSlot)
	if err != nil {
		return err
	}
	if slot == nil || slot.Lost() {
		return identityMismatch(fmt.Sprintf("Debezium's slot %q is missing or lost", pp.DebeziumSlot))
	}
	// Invariant 3: the tables below are computed from the saved config; a
	// config changed since (round 8 on #3591) passes them all.
	// guard: cutover-recheck-connector tests=^Test(StopDebezium_RechecksWhatDebeziumCaptures|ObserveStopped_RechecksWhatDebeziumCaptured)$
	if err := p.checkConnectorUnchanged(ctx, d, stopped, slot); err != nil {
		return err
	}
	pub := debeziumPublicationName(pp.DebeziumPublication)
	var pubID string
	if slot.Plugin != pluginDecoderbufs {
		// Read before the tables, as in Prepare.
		var idErr error
		pubID, idErr = dbzoffset.PublicationIdentity(ctx, q, pub)
		if err := CheckCapturedTables(ctx, q, pp.DebeziumPublication, pp.DebeziumPublicationMode, j.Publication.Tables); err != nil {
			return capturedChanged(stopped, err)
		}
		if idErr != nil {
			return publicationIdentityErr(stopped, idErr)
		}
	}
	computed, err := ResolveTables(ctx, q, tableFilterOf(j.Debezium.Config.Config))
	if err != nil {
		return capturedChanged(stopped, err)
	}
	return decideCapturedUnchanged(stopped, pub, j.Publication.Tables, computed, j.Debezium.PublicationIdentity, pubID)
}

// checkConnectorUnchanged reads the connector's live config and compares it
// with the config saved at config_saved, and, before the stop, compares its
// slot's walsender with the one Prepare recorded. After the cutover's own
// stop there is no walsender to compare: the config compare still applies.
//
// Kafka Connect restarts the task on PUT /connectors/{name}/config, and the
// task captures with the new config from then on: with Debezium 3.2.4.Final on
// PG 16, a narrower table.include.list PUT after the save left the rows of the
// dropped table between the restart and Lc in neither Kafka nor Conduit's
// stream, and every check on the saved config passed (round 8 on #3591). The
// whole config is compared, not a list of keys: what Prepare reads (slot.name,
// plugin.name, publication.name, publication.autocreate.mode, topic.prefix,
// the schema, table and database include and exclude lists,
// table.ignore.builtin) is a subset, and other keys change what is captured
// as well (column lists, snapshot.mode, skipped.operations, transforms).
//
// Kafka Connect serves a STOPPED connector's config, so the check after the
// stop reads it too; a worker that could only DELETE the connector is refused
// at Prepare (checkStopSupported).
func (p *Prepared) checkConnectorUnchanged(ctx context.Context, d DebeziumParams, stopped bool, slot *SlotRow) error {
	pp, j := p.params, p.Journal
	live, err := d.Connect.Config(ctx, pp.Connector)
	if err != nil {
		return err
	}
	changed := changedConfigKeys(j.Debezium.Config.Config, live)
	var livePID *int32
	if slot.Active {
		livePID = slot.ActivePID
	}
	return decideConnectorUnchanged(stopped, pp.Connector, changed, j.Debezium.WalsenderPID, livePID)
}

// changedConfigKeys returns, sorted, the keys whose values differ between the
// saved config and the live one, after the live one is redacted as the saved
// one was. A key in only one of them is changed. A secret changed from one
// literal to another compares equal (both are redacted); a secret does not
// select what is captured. Pure.
func changedConfigKeys(saved, live map[string]string) []string {
	live = redactConfig(live)
	var out []string
	for k, v := range saved {
		if lv, ok := live[k]; !ok || lv != v {
			out = append(out, k)
		}
	}
	for k := range live {
		if _, ok := saved[k]; !ok {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// decideConnectorUnchanged is checkConnectorUnchanged's decision. changed are
// the config keys that differ from the saved config. Before the stop, livePID
// is the walsender streaming Debezium's slot now (nil when none) and
// recordedPID the one Prepare recorded (0 when none). Pure.
//
// The walsender pid is the restart signal because Kafka Connect exposes none
// over REST. On a real stack (round 9 on #3591) a task restart, a connector
// restart and a stop and resume each changed the pid, and an identical config
// PUT did not (no restart). A new task cannot take the slot while the old
// walsender holds it, so an unchanged pid is the same connection and the same
// task. A walsender that reconnects with the connector still RUNNING (a
// network blip, pg_terminate_backend) also gets a new pid and is refused: a
// false refusal, accepted because it fails closed.
func decideConnectorUnchanged(stopped bool, connector string, changed []string, recordedPID int32, livePID *int32) error {
	// Invariant 3: a config changed since config_saved restarted the task with
	// it; what that task captured is not what the cutover proved.
	// guard: cutover-connector-config-unchanged tests=^TestDecideConnectorUnchanged$
	if len(changed) > 0 {
		return connectorChanged(stopped, fmt.Sprintf(
			"the config of Debezium connector %q differs from the config saved at config_saved in %s (Kafka Connect restarts the task with a changed config)",
			connector, strings.Join(changed, ", ")))
	}
	// Invariant 3: a task restarted during the wait may have run with another
	// config, changed and changed back, which the comparison above cannot see.
	// guard: cutover-debezium-task-not-restarted tests=^TestDecideConnectorUnchanged$
	if !stopped && (recordedPID == 0 || livePID == nil || *livePID != recordedPID) {
		now, was := "no walsender", "none recorded"
		if livePID != nil {
			now = fmt.Sprintf("walsender pid %d", *livePID)
		}
		if recordedPID != 0 {
			was = fmt.Sprintf("pid %d", recordedPID)
		}
		return connectorChanged(stopped, fmt.Sprintf(
			"the task of Debezium connector %q was restarted during the cutover, or its replication connection was: its slot has %s, and the cutover began with %s. "+
				"A config changed and changed back restarts the task twice, which no config compare can see. A walsender that only reconnected (a network blip) is refused too: the cutover cannot tell the two apart, so it fails closed",
			connector, now, was))
	}
	return nil
}

// connectorChanged is the refusal for a connector changed during the cutover.
func connectorChanged(stopped bool, msg string) error {
	ce := conduiterr.New(kcmigrate.CodeConnectorChanged, msg)
	if stopped {
		ce.Suggestion = "Debezium is stopped; do not start Conduit from this cutover. Go back to Debezium with the manual runbook " +
			"(`conduit migrate kafka-connect --check-rollback` first), find what the change made Debezium skip (a table it stopped capturing needs a new snapshot in Debezium), " +
			"then run the cutover again from the start with the connector config left as it is"
	} else {
		ce.Suggestion = "Nothing was stopped, and Debezium is still running. A changed config may have made Debezium skip rows (a table it stopped capturing needs a new snapshot in Debezium). " +
			"Start the cutover over with the connector config left as it is: the manual reset (\"Going back to Debezium\"), then --cutover again. Do not change the connector until the cutover has stopped it"
	}
	return ce
}

// decideCapturedUnchanged is recheckCaptured's decision: the tables the
// connector's filters select now (computed) must be the journalled ones, and
// Debezium's publication identity must be the one Prepare recorded. Pure.
func decideCapturedUnchanged(stopped bool, pub string, journalled, computed []Table, recordedID, nowID string) error {
	have, want := slices.Clone(computed), slices.Clone(journalled)
	slices.SortFunc(have, compareTables)
	slices.SortFunc(want, compareTables)
	// Invariant 3: a table the filters select now and did not at Prepare
	// (created since, matched by a pattern) is in Kafka up to Lc and in no
	// slot after it; one they no longer select was captured until the change.
	// guard: cutover-captured-tables-unchanged tests=^TestDecideCapturedUnchanged$
	if !slices.Equal(have, want) {
		return capturedChanged(stopped, conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf(
			"the connector's filters select [%s] now, and the cutover began with [%s]", quotedList(have), quotedList(want))))
	}
	// Invariant 3: a publication changed since Prepare may have stopped
	// Debezium capturing a table for a while, even if it lists the same
	// tables again now.
	// guard: cutover-debezium-publication-unchanged tests=^TestDecideCapturedUnchanged$
	if nowID != recordedID {
		return capturedChanged(stopped, conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf(
			"Debezium's publication %q changed since the cutover began (identity %s, recorded %s): a table dropped from it was not captured from then on, even if it was added back",
			pub, display(nowID), display(recordedID))))
	}
	return nil
}

// publicationIdentityErr is a failure to read Debezium's publication identity
// after its tables were read: a coded one (the publication was missing at the
// first read and is there at the second) is a change; anything else is a
// failure to read Postgres.
func publicationIdentityErr(stopped bool, err error) error {
	if dbzoffset.CodeOf(err) != "" {
		return capturedChanged(stopped, err)
	}
	return pgErr("cannot read Debezium's publication", err)
}

// capturedChanged is the refusal for a change in what Debezium captures during
// the cutover. A failure to reach Postgres is returned as it is.
func capturedChanged(stopped bool, cause error) error {
	if reasonOf(cause) == kcmigrate.CodePostgresUnreachable.Reason() {
		return cause
	}
	msg := cause.Error()
	if ce, ok := conduiterr.Get(cause); ok {
		msg = ce.Message
	}
	ce := conduiterr.Wrap(kcmigrate.CodeTablesNotCapturedPG, "what Debezium captures changed during the cutover: "+msg, cause)
	if stopped {
		ce.Suggestion = "Debezium is stopped; do not start Conduit from this cutover. Go back to Debezium with the manual runbook " +
			"(`conduit migrate kafka-connect --check-rollback` first), restore its publication and filters to the tables the cutover began with " +
			"(a table that Debezium stopped capturing needs a new snapshot in Debezium), then run the cutover again from the start"
	} else {
		ce.Suggestion = "Nothing was stopped, and Debezium is still running. Restore Debezium's publication and filters to the tables the cutover began with " +
			"(a table that Debezium stopped capturing needs a new snapshot in Debezium), or keep the change; either way, start the cutover over: " +
			"the manual reset (\"Going back to Debezium\"), then --cutover again"
	}
	return ce
}

// checkStopSupportedJournal is the refusal for a journal whose stop method is
// not "stop". Nothing is stopped when it is returned.
func checkStopSupportedJournal(pp Params, method string) error {
	ce := conduiterr.New(kcmigrate.CodeStopUnsupported, fmt.Sprintf(
		"the cutover journal %s/%s.cutover.json records the stop method %q; only \"stop\" (PUT /connectors/{name}/stop, Kafka Connect 3.5+) is safe: "+
			"after a delete the connector's config cannot be checked", pp.JournalDir, pp.Pipeline, method))
	ce.Suggestion = "Nothing was stopped by this run. If Debezium is still running, start the cutover over (the manual reset, \"Going back to Debezium\") on a Kafka Connect 3.5+ worker. " +
		"If it was deleted, go back to Debezium with the manual runbook (`--check-rollback` first)"
	return ce
}

// observeStopped reads the final offset once this run's own stop is
// complete (w), checks the identity and what Debezium captured again, and
// journals stopped. Right before the journal write it takes one more poll
// through w: still STOPPED with no task, the slot still released and not
// moved, so nothing ran between the end of the wait and the observation.
func (p *Prepared) observeStopped(ctx context.Context, d DebeziumParams, w *stopWatch) (*Observed, error) {
	pp, j := p.params, p.Journal
	found, err := offsets.ReadREST(ctx, nil, d.Connect.URL(), pp.Connector, d.Server)
	if err != nil {
		return nil, err
	}
	off, err := dbzoffset.ParseOffset(found.Offset)
	if err != nil {
		ce := conduiterr.Wrap(kcmigrate.CodeOffsetNotImportable, "Debezium's final offset cannot be imported: "+err.Error(), err)
		ce.Suggestion = "Debezium is stopped. Resume it with the manual runbook (`--check-rollback` first), or start Conduit from its slot with `--cutover --without-import`"
		return nil, ce
	}
	// Invariant 3: the state Debezium finished with. A change between the
	// check before the stop and the walsender's exit is seen only here; one
	// after the exit cannot change what Debezium captured, but cannot be
	// told apart, so it is refused too.
	// guard: cutover-recheck-after-stop tests=^TestObserveStopped_RechecksWhatDebeziumCaptured$
	if err := p.recheckCaptured(ctx, d, true); err != nil {
		return nil, err
	}
	st, present, err := d.Connect.Status(ctx, pp.Connector)
	if err != nil {
		return nil, err
	}
	slot, err := ReadSlot(ctx, p.querier(), p.Server.VersionNum, pp.DebeziumSlot)
	if err != nil {
		return nil, err
	}
	// Invariant 3: nothing ran between the end of the stop wait and the
	// offset read: still stopped, the slot still released where it was.
	// guard: cutover-observe-still-stopped tests=^TestObserveStopped_RefusesWhatRanAfterTheWait$
	if done, err := w.next(pp, st, present, slot); err != nil || !done {
		if err == nil {
			err = uncheckedAfterStop(pp, "was not still stopped with its slot released when the final offset was read")
		}
		return nil, err
	}
	obs, err := checkStopped(off.LSNCommit, slot, p.C)
	if err != nil {
		return nil, err
	}
	obs.Offset = found.Offset
	if obs.FlushAtWait, err = pglogrepl.ParseLSN(j.Debezium.FlushAtWait); err != nil {
		return nil, invalidJournal(pp.JournalDir+"/"+pp.Pipeline+".cutover.json", "has no valid flushAtWait")
	}
	j.Debezium.Stop = &JournalStopped{Offset: found.Offset, FStop: obs.FStop.String(), RStop: obs.RStop.String()}
	j.Step = StepStopped
	if err := j.Write(pp.JournalDir); err != nil {
		return nil, err
	}
	return obs, nil
}

// checkStopped is the identity re-check after the stop, the only two checks that
// can still fail once Debezium is stopped: Lc has not fallen behind C, and
// Debezium's slot still exists with F at or above C. F above Lc is a warning:
// the import re-delivers (Lc, F] and loses nothing, and a rollback must wait
// until Conduit has durably passed it. Pure.
func checkStopped(lc pglogrepl.LSN, slot *SlotRow, c pglogrepl.LSN) (*Observed, error) {
	if slot == nil || slot.Lost() || slot.ConfirmedFlush == nil || slot.RestartLSN == nil {
		return nil, identityMismatch("Debezium's slot is gone or unusable after the stop")
	}
	// Invariant 3: an offset or a slot behind C is not the stream the proof was
	// made against.
	// guard: cutover-identity-recheck tests=^TestCheckStopped_
	if lc < c || *slot.ConfirmedFlush < c {
		return nil, identityMismatch(fmt.Sprintf("after the stop Debezium's lsn_commit is %s and its slot is at %s, behind Conduit's slot's start %s", lc, slot.ConfirmedFlush, c))
	}
	obs := &Observed{Lc: lc, FStop: *slot.ConfirmedFlush, RStop: *slot.RestartLSN}
	if obs.FStop > lc {
		obs.Warnings = append(obs.Warnings, fmt.Sprintf("identity_ahead: Debezium's slot is at %s, past its committed offset %s: the import re-delivers (%s, %s] and loses nothing, and going back to Debezium must wait until Conduit has durably delivered past %s", obs.FStop, lc, lc, obs.FStop, obs.FStop))
	}
	return obs, nil
}
