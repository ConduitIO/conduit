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
	"maps"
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

// Connector states.
const (
	stateRunning = "RUNNING"
	stateStopped = "STOPPED"
)

// Who stopped Debezium for the handoff, as the journal records it.
const (
	stoppedByCLI      = "cli"
	stoppedByOperator = "operator"
)

// Defaults of the Debezium-side steps.
const (
	DefaultWaitTimeout = 30 * time.Minute
	DefaultStopTimeout = 2 * time.Minute
	defaultPoll        = time.Second
)

// MarkerPrefix is the prefix of the logical messages --emit-cutover-marker
// writes (design doc 20261204, "Cutover markers"). In Debezium's
// message.prefix.exclude.list, a list of regular expressions, it is written
// conduit\.migrate\.cutover.
const MarkerPrefix = "conduit.migrate.cutover"

// DebeziumParams is what the Debezium-side steps need.
type DebeziumParams struct {
	// Connect is the worker's client; Server is Debezium's topic.prefix, which
	// names the source partition among the connector's offsets.
	Connect *connectrest.Client
	Server  string
	// StopConnector lets the cutover stop the connector (--stop-connector)
	// once the wait has passed. Without it the handoff waits for the operator
	// to stop it. Either way any STOPPED connector with no task is accepted:
	// the stop is not evidence of anything (design doc 20261204).
	StopConnector bool
	// WaitTimeout bounds the wait for Debezium to pass C (--cutover-wait-timeout)
	// and StopTimeout the wait for the stop. Poll is the polling interval.
	WaitTimeout, StopTimeout, Poll time.Duration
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

// Observed is what the Debezium-side steps found out, for the next steps and
// the report.
type Observed struct {
	// C is Conduit's slot's consistent point, where the pipeline starts.
	C pglogrepl.LSN
	// Offset is Debezium's final offset O, unchanged; Lc, LSN and TxID are
	// its lsn_commit, lsn and txId (TxID valid when HasTxID). Changes
	// committed in [C, commit of transaction TxID] can be in both Debezium's
	// topics and Conduit's output (the duplicate range).
	Offset  json.RawMessage
	Lc, LSN pglogrepl.LSN
	TxID    uint32
	HasTxID bool
	// FStop and RStop are Debezium's slot's confirmed_flush_lsn and
	// restart_lsn after the stop, nil when the slot is gone (rollback is
	// then impossible; going forward is not affected).
	FStop, RStop *pglogrepl.LSN
	// StoppedBy is "cli" or "operator".
	StoppedBy string
	// MarkersSent counts the cutover markers this run wrote.
	MarkersSent int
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
// connector has no config to read, so the scope check after the stop cannot
// compare it with Prepare's, and the CLI's own stop (--stop-connector) has no
// call to make. Such a worker is refused before anything is created.
func checkStopSupported(kafkaVersion string) error {
	maj, minor, known := kafkaVersionOf(kafkaVersion)
	ok := known && (maj > minStopMajor || (maj == minStopMajor && minor >= minStopMinor))
	// Invariant 3: a worker that can only stop by DELETE leaves no config for
	// the scope check after the stop; refused, never run.
	// guard: cutover-stop-supported tests=^TestCheckStopSupported$
	if !ok {
		why := fmt.Sprintf("the Kafka Connect worker reports version %q", kafkaVersion)
		if known {
			why += fmt.Sprintf(", which is Kafka %d.%d, older than 3.5", maj, minor)
		} else {
			why += ", which is neither a plain Apache Kafka version nor a Confluent Platform 7.y build (7.y.z-ccs) this command can compare"
		}
		ce := conduiterr.New(kcmigrate.CodeStopUnsupported, why+
			": the cutover needs Kafka Connect 3.5 or later, which can stop a connector and keep its config (PUT /connectors/{name}/stop). "+
			"An older worker can only delete the connector, and then the check of what Debezium captured at the handoff has no config to read")
		ce.Suggestion = "Nothing was created or stopped. Upgrade the Kafka Connect worker to Apache Kafka 3.5 or later, or Confluent Platform 7.5 or later, then run the cutover"
		return ce
	}
	return nil
}

// Continue runs the steps after slot_created up to handed_off: waiting (until
// Debezium's committed offset and its slot have both passed C), waited,
// handing_off (Debezium stopped by the CLI or by the operator) and
// handed_off. It is resumable: a journal at any of them continues where the
// last run stopped, and one at handed_off or later only re-reads what was
// observed, after refusing a connector that runs again.
//
// Invariant 3: once the wait has passed, every change committed before C is
// in Kafka (Debezium's committed offset proves delivery, given the checks of
// checkFailureModes and the walsender identity), and every change committed
// at or after C is in Conduit's slot, whatever Debezium does later. Changes
// between C and Debezium's last write are delivered twice: at-least-once.
func (p *Prepared) Continue(ctx context.Context, d DebeziumParams) (*Observed, error) {
	d.defaults()
	j, pp := p.Journal, p.params
	if err := p.refuseRunning(ctx, d); err != nil {
		return nil, err
	}
	if !j.Step.Before(StepHandedOff) {
		return p.observedFromJournal()
	}
	if j.Step.Before(StepWaited) {
		if j.Step == StepSlotCreated {
			j.Step = StepWaiting
			if err := j.Write(pp.JournalDir); err != nil {
				return nil, err
			}
		}
		if err := p.waitForDebezium(ctx, d); err != nil {
			return nil, err
		}
	}
	return p.handOff(ctx, d)
}

// refuseRunning: past the handoff, a connector that runs again was resumed by
// someone, most likely a manual rollback. Two writers are never allowed.
func (p *Prepared) refuseRunning(ctx context.Context, d DebeziumParams) error {
	if p.Journal.Step.Before(StepHandedOff) {
		return nil
	}
	st, found, err := d.Connect.Status(ctx, p.params.Connector)
	if err != nil {
		return err
	}
	return checkNoTwoWriters(p.params.Connector, st, found)
}

// checkNoTwoWriters refuses a connector that runs, or has a task, after the
// handoff. Pure.
func checkNoTwoWriters(name string, st connectrest.Status, found bool) error {
	// Invariant 4: never two writers; a consumer could read Conduit's newer
	// value of a key and then Debezium's older one.
	// guard: cutover-no-two-writers tests=^TestCheckNoTwoWriters$
	if found && (st.State != stateStopped || len(st.Tasks) > 0) {
		return connectorRunning(name, fmt.Sprintf("was stopped for the handoff and is %s again (tasks: %s)", st.State, taskStates(st.Tasks)))
	}
	return nil
}

func connectorRunning(name, why string) error {
	ce := conduiterr.New(kcmigrate.CodeConnectorRunning, fmt.Sprintf("Debezium connector %q %s", name, why))
	ce.Suggestion = "Never two writers: stop it (PUT /connectors/<name>/stop), or follow the manual rollback runbook if you meant to go back, then re-run"
	return ce
}

func (p *Prepared) journalPath() string {
	path, _ := JournalPath(p.params.JournalDir, p.params.Pipeline)
	return path
}

func (p *Prepared) observedFromJournal() (*Observed, error) {
	h := p.Journal.Debezium.HandedOff
	if h == nil {
		return nil, invalidJournal(p.journalPath(), "is at handed_off or later and has no observation of the handoff")
	}
	off, err := dbzoffset.ParseOffset(h.Offset)
	if err != nil {
		return nil, invalidJournal(p.journalPath(), "has a final offset that does not parse: "+err.Error())
	}
	o := &Observed{C: p.C, Offset: h.Offset, Lc: off.LSNCommit, LSN: off.LSN, TxID: off.TxID, HasTxID: off.HasTxID, StoppedBy: h.StoppedBy}
	for _, f := range []struct {
		s   string
		dst **pglogrepl.LSN
	}{{h.FStop, &o.FStop}, {h.RStop, &o.RStop}} {
		if f.s == "" {
			continue
		}
		l, err := pglogrepl.ParseLSN(f.s)
		if err != nil {
			return nil, invalidJournal(p.journalPath(), "has an LSN of Debezium's slot that does not parse")
		}
		*f.dst = &l
	}
	return o, nil
}

// passed decides whether Debezium has passed C: its committed lsn_commit and
// its slot's confirmed_flush_lsn are both at or above it. Pure.
func passed(lc, flush *pglogrepl.LSN, c pglogrepl.LSN) bool {
	if lc == nil || flush == nil {
		return false
	}
	// Invariant 3: before both have passed C, a change committed before C may
	// be in neither Kafka (Debezium has not delivered it) nor Conduit's slot
	// (it starts at C, after it).
	// guard: cutover-wait-passes-c tests=^TestPassed$
	if *lc < c || *flush < c {
		return false
	}
	return true
}

// waitForDebezium polls until Debezium's committed offset and its slot have
// both passed C, writing a cutover marker on every poll when asked to, then
// checks the pass (checkPass) and journals waited.
func (p *Prepared) waitForDebezium(ctx context.Context, d DebeziumParams) error {
	pp, j := p.params, p.Journal
	wctx, cancel := context.WithTimeout(ctx, d.WaitTimeout)
	defer cancel()
	for {
		if err := p.Session.Verify(ctx, p.Q); err != nil {
			return err
		}
		if pp.EmitCutoverMarker {
			if err := p.emitMarker(ctx); err != nil {
				return err
			}
		}
		lc, err := currentLc(wctx, d, pp.Connector)
		if err != nil && wctx.Err() == nil {
			return err
		}
		slot, serr := ReadSlot(ctx, p.querier(), p.Server.VersionNum, pp.DebeziumSlot)
		if serr != nil {
			return serr
		}
		if slot == nil || slot.Lost() {
			return identityMismatch(fmt.Sprintf("Debezium's slot %q is missing or lost while waiting", pp.DebeziumSlot))
		}
		if passed(lc, slot.ConfirmedFlush, p.C) {
			if err := p.checkPass(ctx, d); err != nil {
				return err
			}
			j.Debezium.Waited = &JournalWaited{LSNCommit: lc.String(), Flush: slot.ConfirmedFlush.String(), At: time.Now().UTC()}
			j.Debezium.ConnectURL = d.Connect.Redacted()
			j.Step = StepWaited
			if testHookBeforeWaited != nil {
				testHookBeforeWaited()
			}
			return j.Write(pp.JournalDir)
		}
		select {
		case <-wctx.Done():
			return cutoverTimeout(p.C, lc, slot.ConfirmedFlush, d.WaitTimeout, pp.EmitCutoverMarker)
		case <-time.After(d.Poll):
		}
	}
}

// testHookBeforeWaited runs once the wait has passed and the pass has been
// checked, right before waited is journalled; testHookBeforeStop runs once
// handing_off is journalled, before the CLI's PUT /stop; testHookAfterStop
// right after it returns. testHookBetweenIdentityAndConfig runs between the
// first walsender identity read and the config read, at Prepare and at the
// pass. Set only by tests (the named kill -9 tests and the change-and-revert
// cases).
var (
	testHookBeforeWaited             func()
	testHookBeforeStop               func()
	testHookAfterStop                func()
	testHookBetweenIdentityAndConfig func()
)

// checkPass is the restart check at the pass (design doc 20261204, "A
// setting changed and reverted before the pass"): read the walsender
// identity, then the live config, then the identity again. The pass is
// accepted only if both are the identity Prepare read, and the config passes
// checkFailureModes and equals Prepare's.
//
// Kafka Connect restarts the task on every config update and each task start
// opens a new replication connection, so an unchanged identity from Prepare
// to here proves that the task ran without a break: no setting was changed
// and reverted in between (verified on Kafka 4.0.0 and Debezium 3.2.4 in the
// review of 14aa40ae: a PUT and an immediate revert PUT changed active_pid).
// A restart for any other reason (a rebalance, a network blip) is refused
// too: fail closed.
func (p *Prepared) checkPass(ctx context.Context, d DebeziumParams) error {
	pp, j := p.params, p.Journal
	if j.Debezium.Config == nil || j.Debezium.Walsender == nil {
		return invalidJournal(p.journalPath(), "is past slot_created and has no Debezium config or walsender identity from Prepare")
	}
	first, err := readWalsender(ctx, p.querier(), pp.DebeziumSlot)
	if err != nil {
		return err
	}
	if testHookBetweenIdentityAndConfig != nil {
		testHookBetweenIdentityAndConfig()
	}
	live, err := d.Connect.Config(ctx, pp.Connector)
	if err != nil {
		return err
	}
	second, err := readWalsender(ctx, p.querier(), pp.DebeziumSlot)
	if err != nil {
		return err
	}
	// Invariant 3: a setting that lets Debezium skip a record, in place at
	// the pass, is refused under its own code rather than as a change.
	// guard: cutover-failure-modes-at-pass tests=^TestCheckPass$
	if err := checkFailureModes(live); err != nil {
		return err
	}
	// Invariant 3: the identity read around the config read, compared with
	// Prepare's: a task that restarted in between may have skipped rows
	// committed before C.
	// guard: cutover-restart-check-at-pass tests=^TestCheckPass$
	if err := decideWalsender(pp.Connector, "between Prepare and the pass", j.Debezium.Walsender, first, second); err != nil {
		return err
	}
	// Invariant 3: a config changed since Prepare and left in place.
	// guard: cutover-config-check-at-pass tests=^TestCheckPass$
	if err := decideConfigUnchanged(false, pp.Connector, changedConfigKeys(j.Debezium.Config.Config, live)); err != nil {
		return err
	}
	return nil
}

// emitMarker writes one cutover marker: a transactional logical message with
// the marker prefix and the pipeline's name. pg_logical_emit_message is
// executable by PUBLIC on PG 16.16 (proacl NULL); a managed provider can
// revoke it, so a failure is coded, never a timeout.
func (p *Prepared) emitMarker(ctx context.Context) error {
	if _, err := p.querier().Exec(ctx, "SELECT pg_logical_emit_message(true, $1, $2)", MarkerPrefix, p.params.Pipeline); err != nil {
		ce := conduiterr.Wrap(kcmigrate.CodeCutoverMarkerFailed, "writing a cutover marker failed: "+redactErr(err), err)
		ce.Suggestion = "Debezium is still running and nothing was stopped. Grant EXECUTE on pg_logical_emit_message(boolean, text, text) to the cutover's role, " +
			"or re-run without --emit-cutover-marker and commit two separate transactions to a captured table after the cutover starts"
		return ce
	}
	p.markers++
	return nil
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
		return nil, cerrors.Errorf("Debezium's committed offset cannot be read: %w", err)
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

func cutoverTimeout(c pglogrepl.LSN, lc, flush *pglogrepl.LSN, after time.Duration, markers bool) error {
	show := func(l *pglogrepl.LSN) string {
		if l == nil {
			return valueNone
		}
		return l.String()
	}
	ce := conduiterr.New(kcmigrate.CodeCutoverTimeout, fmt.Sprintf(
		"Debezium's committed lsn_commit (%s) and its slot's confirmed_flush_lsn (%s) did not both pass Conduit's slot's start %s within %s",
		show(lc), show(flush), c, after))
	ce.Suggestion = "Debezium is still running and nothing was stopped; re-run and the cutover resumes the wait. If Debezium is stopped, paused or failed, resume it: nothing is lost meanwhile. " +
		"On an idle database nothing commits: re-run with --emit-cutover-marker (with a Debezium heartbeat.interval.ms above 0 one marker is enough, without one the marker prefix " + MarkerPrefix + " must not be excluded), " +
		"or set a heartbeat.action.query that writes to a captured table, or commit two separate transactions to a captured table (one is not enough: its offset carries the commit before it)"
	if markers {
		ce.Suggestion = "Markers were written and the wait still did not pass: check that Debezium is RUNNING and that the worker commits offsets (offset.flush.interval.ms). " + ce.Suggestion
	}
	return ce
}

func identityMismatch(why string) error {
	ce := conduiterr.New(kcmigrate.CodeIdentityMismatch, why)
	ce.Suggestion = "Debezium's offset cannot be proven to belong to the stream Conduit's slot was created on (its slot was dropped, invalidated, or the server was restored or promoted). " +
		"Nothing was stopped by this run. Reset the cutover (drop Conduit's slot and publication, archive the journal) and start over once Debezium's slot is healthy"
	return ce
}

// WalsenderIdentity identifies the walsender streaming Debezium's slot:
// (pid, backend_start). backend_start makes it unique across OS pid reuse: a
// reused pid belongs to a backend that started later.
type WalsenderIdentity struct {
	PID          int32  `json:"pid"`
	BackendStart string `json:"backendStart"`
}

func (w *WalsenderIdentity) String() string {
	if w == nil {
		return "no walsender"
	}
	return fmt.Sprintf("walsender pid %d started %s", w.PID, w.BackendStart)
}

// readWalsender reads the identity of the walsender streaming slot, or nil
// when none does. Postgres hides backend_start of another role's backend
// from a role without the privileges of pg_read_all_stats (PG 16.16: a LOGIN
// REPLICATION role saw active_pid and a NULL backend_start for Debezium's
// walsender, and the value once granted pg_read_all_stats), so a NULL
// backend_start is told apart from a walsender that exited between the two
// views: with the privilege it is the latter (no walsender), without it the
// identity cannot be read and is refused.
func readWalsender(ctx context.Context, q Querier, slot string) (*WalsenderIdentity, error) {
	var pid *int32
	var start *string
	var canSee bool
	err := q.QueryRow(ctx, `SELECT s.active_pid, a.backend_start::text,
		pg_has_role(current_user, 'pg_read_all_stats', 'USAGE') OR (SELECT rolsuper FROM pg_roles WHERE rolname = current_user)
		FROM pg_replication_slots s LEFT JOIN pg_stat_activity a ON a.pid = s.active_pid
		WHERE s.slot_name = $1`, slot).Scan(&pid, &start, &canSee)
	if cerrors.Is(err, pgx.ErrNoRows) {
		return nil, identityMismatch(fmt.Sprintf("Debezium's slot %q does not exist", slot))
	}
	if err != nil {
		return nil, pgErr(fmt.Sprintf("cannot read the walsender of slot %q", slot), err)
	}
	if pid == nil {
		return nil, nil //nolint:nilnil // no walsender is an answer
	}
	if start == nil {
		if canSee {
			return nil, nil //nolint:nilnil // it exited between the two views
		}
		ce := conduiterr.New(kcmigrate.CodeWalsenderIdentityUnreadable, fmt.Sprintf(
			"walsender pid %d streams Debezium's slot %q, and its backend_start is not visible to this role, so whether Debezium's task restarted during the cutover cannot be checked", *pid, slot))
		ce.Suggestion = "Nothing was created or stopped. GRANT pg_read_all_stats TO the cutover's role (or run it as the role Debezium connects with), then re-run"
		return nil, ce
	}
	return &WalsenderIdentity{PID: *pid, BackendStart: *start}, nil
}

// decideWalsender is the restart check of one step: first and second are the
// identities read before and after the step's config read, recorded is the
// one Prepare journalled (nil at Prepare itself). Pure.
func decideWalsender(connector, at string, recorded, first, second *WalsenderIdentity) error {
	// Invariant 3: with no walsender there is no identity to prove that the
	// task ran without a break; a STOPPED or FAILED connector, or a task
	// between restarts. (A PAUSED task keeps its walsender.)
	// guard: cutover-connector-streaming tests=^TestDecideWalsender$
	if first == nil || second == nil {
		ce := conduiterr.New(kcmigrate.CodeConnectorNotStreaming, fmt.Sprintf(
			"no walsender streams the slot of Debezium connector %q %s, so a restart of its task cannot be detected", connector, at))
		ce.Suggestion = "Nothing was stopped. Resume Debezium (its task must be RUNNING and streaming its slot), then re-run"
		return ce
	}
	// Invariant 3: a task restarted between Prepare and the pass may have run
	// with a setting that skips records, changed and changed back, which no
	// config compare can see; the rows it skipped before C would be in
	// neither stream.
	// guard: cutover-no-restart-before-pass tests=^TestDecideWalsender$
	if *first != *second || (recorded != nil && *first != *recorded) {
		was := "the first read"
		if recorded != nil {
			was = "Prepare's read (" + recorded.String() + ")"
		}
		ce := conduiterr.New(kcmigrate.CodeConnectorChanged, fmt.Sprintf(
			"the task of Debezium connector %q restarted %s: its slot is streamed by %s then %s, not by the walsender of %s. "+
				"Kafka Connect restarts the task on every config change, so a setting changed and changed back shows only this way. "+
				"A restart for another reason (a rebalance, a network blip) is refused too: the cutover cannot tell them apart",
			connector, at, first, second, was))
		ce.Suggestion = "Nothing was stopped, and Debezium is still running; nothing is lost. Do not change the connector during the cutover. " +
			"Start over: reset the cutover (drop Conduit's slot and publication, archive the journal), then run it again"
		return ce
	}
	return nil
}

// Values checkFailureModes compares with, lower-cased.
const (
	valueNone = "none"
	valueAll  = "all"
	valueFail = "fail"
)

// Debezium and Kafka Connect settings checkFailureModes reads.
const (
	keyErrorsTolerance      = "errors.tolerance"
	keyFailureMode          = "event.processing.failure.handling.mode"
	keyFailureModeLegacy    = "event.deserialization.failure.handling.mode"
	keyProducerOverrideAcks = "producer.override.acks"
	keyHeartbeatInterval    = "heartbeat.interval.ms"
	keyMessagePrefixInclude = "message.prefix.include.list"
	keyMessagePrefixExclude = "message.prefix.exclude.list"
)

// checkFailureModes refuses a connector config under which Debezium can skip
// a record and still move its committed offset past it, so that the wait
// would pass over a row committed before C that is in neither Kafka nor
// Conduit's slot (design doc 20261204, "Preflight refusals"):
//
//   - errors.tolerance other than none: Kafka Connect acks a record whose
//     send, conversion or transform failed (reproduced in the review of
//     def34727);
//   - event.processing.failure.handling.mode, or its legacy name, other than
//     fail: Debezium skips the event and advances the offset;
//   - producer.override.acks other than all or -1: the producer reports a
//     record sent before Kafka holds it (reproduced for 0 in the review of
//     14aa40ae);
//   - no producer.override.acks: the worker's producer.acks applies, and
//     Kafka Connect REST does not show it (Decision 5 (a)). The override is
//     applied after the worker's producer settings, so it wins.
//
// Values are compared trimmed and case-insensitively, as Kafka Connect and
// Debezium parse them. Pure.
func checkFailureModes(cfg map[string]string) error {
	norm := func(k string) (string, bool) {
		v, ok := cfg[k]
		return strings.ToLower(strings.TrimSpace(v)), ok
	}
	var bad []string
	// Invariant 3: a failed produce, conversion or transform is acked and
	// skipped under any tolerance but none.
	// guard: cutover-refuse-errors-tolerance tests=^TestCheckFailureModes$
	if v, ok := norm(keyErrorsTolerance); ok && v != valueNone {
		bad = append(bad, fmt.Sprintf("%s=%q (must be none, the default)", keyErrorsTolerance, cfg[keyErrorsTolerance]))
	}
	for _, k := range []string{keyFailureMode, keyFailureModeLegacy} {
		// Invariant 3: warn and skip drop the event and advance the offset.
		// guard: cutover-refuse-failure-mode tests=^TestCheckFailureModes$
		if v, ok := norm(k); ok && v != valueFail {
			bad = append(bad, fmt.Sprintf("%s=%q (must be fail, the default)", k, cfg[k]))
		}
	}
	acks, hasAcks := norm(keyProducerOverrideAcks)
	// Invariant 3: the worker's producer.acks is invisible over REST; only
	// the connector override can be checked (Decision 5 (a)).
	// guard: cutover-require-acks-override tests=^TestCheckFailureModes$
	if !hasAcks {
		bad = append(bad, keyProducerOverrideAcks+" is not set (it must be all: the worker's producer.acks applies otherwise, and Kafka Connect does not show it)")
	}
	// Invariant 3: acks 0 or 1 report a record sent before Kafka holds it
	// durably.
	// guard: cutover-refuse-producer-acks tests=^TestCheckFailureModes$
	if hasAcks && acks != valueAll && acks != "-1" {
		bad = append(bad, fmt.Sprintf("%s=%q (must be all or -1)", keyProducerOverrideAcks, cfg[keyProducerOverrideAcks]))
	}
	if len(bad) == 0 {
		return nil
	}
	ce := conduiterr.New(kcmigrate.CodeFailureSkipsRecords, "Debezium can skip a record and still move its committed offset past it: "+strings.Join(bad, "; ")+
		". The cutover proves that every change committed before Conduit's slot's start is in Kafka from Debezium's committed offset, and that proves nothing about records Debezium is allowed to skip")
	ce.Suggestion = "Nothing was created or stopped. Set errors.tolerance=none, event.processing.failure.handling.mode=fail (and remove event.deserialization.failure.handling.mode, or set it to fail) " +
		"and producer.override.acks=all in the connector config (PUT /connectors/<name>/config with the whole config), wait until its task is RUNNING, then run the cutover. " +
		"The worker's connector.client.config.override.policy must allow acks: None allows no override, and Principal allows only sasl.jaas.config, sasl.mechanism and security.protocol. There is no opt-in"
	return ce
}

// refuseFailureModes is checkFailureModes at Prepare. When the acks override
// is missing or wrong it also asks the worker whether it would accept
// producer.override.acks=all (PUT /connector-plugins/<class>/config/validate,
// read-only), so a worker whose override policy rejects acks is refused with
// the worker's own words, which name the policy. The refusal never depends
// on that answer: a failed validation call keeps the refusal and its fix
// text, which names both policies.
func refuseFailureModes(ctx context.Context, cl *connectrest.Client, name string, cfg map[string]string) error {
	err := checkFailureModes(cfg)
	if err == nil || cl == nil {
		return err
	}
	if acks := strings.ToLower(strings.TrimSpace(cfg[keyProducerOverrideAcks])); acks == valueAll || acks == "-1" {
		return err
	}
	ce, _ := conduiterr.Get(err)
	probe := maps.Clone(cfg)
	probe[keyProducerOverrideAcks] = valueAll
	probe["name"] = name
	errs, verr := cl.Validate(ctx, cfg["connector.class"], probe)
	switch {
	case verr != nil:
		ce.Message += fmt.Sprintf(". Whether the worker accepts producer.override.acks=all could not be checked (%v)", verr)
	case len(errs[keyProducerOverrideAcks]) > 0:
		ce.Message += ". The worker rejects producer.override.acks=all: " + strings.Join(errs[keyProducerOverrideAcks], "; ")
		ce.Suggestion = "Nothing was created or stopped. The worker's connector.client.config.override.policy does not allow acks, so the connector cannot carry producer.override.acks=all. " +
			"Set connector.client.config.override.policy=All (the default) on every worker of the cluster and restart them, add producer.override.acks=all to the connector, then run the cutover. There is no opt-in: " +
			"a worker-level producer.acks cannot be read over Kafka Connect REST"
	}
	return ce
}

// checkMarkerSupported refuses --emit-cutover-marker when markers cannot end
// the wait (design doc 20261204, premise (c)): decoderbufs has no logical
// messages; with no heartbeat, Debezium's lsn_commit moves only with records,
// so the marker prefix must not be excluded. Pure.
//
// The prefix lists are matched as Debezium's table lists are (whole name,
// case-insensitive). A pattern this package cannot translate counts as
// excluding the prefix; a wrong guess here costs a cutover_timeout, never a
// record.
func checkMarkerSupported(cfg map[string]string, plugin string) error {
	refuse := func(why string) error {
		ce := conduiterr.New(kcmigrate.CodeCutoverMarkerUnsupported, "--emit-cutover-marker cannot end the wait: "+why)
		ce.Suggestion = "Nothing was created or stopped. Run without --emit-cutover-marker and set a heartbeat.action.query that writes to a captured table, " +
			"or commit two separate transactions to a captured table once the cutover is waiting; or set heartbeat.interval.ms above 0, " +
			"or remove " + MarkerPrefix + " from message.prefix.exclude.list"
		return ce
	}
	// Invariant: liveness only. A marker that cannot reach Debezium leaves
	// the wait to time out, so the flag is refused before anything changes.
	// guard: cutover-marker-can-end-wait tests=^TestCheckMarkerSupported$
	if plugin == pluginDecoderbufs {
		return refuse("Debezium's slot uses decoderbufs, which has no logical messages")
	}
	hb, err := strconv.ParseInt(strings.TrimSpace(cfg[keyHeartbeatInterval]), 10, 64)
	if err == nil && hb > 0 {
		return nil
	}
	if markerExcluded(cfg) {
		return refuse(fmt.Sprintf("the prefix %s is excluded by %s or not in %s, and Debezium has no heartbeat (%s is 0 or unset)",
			MarkerPrefix, keyMessagePrefixExclude, keyMessagePrefixInclude, keyHeartbeatInterval))
	}
	return nil
}

// markerExcluded reports whether Debezium's message prefix lists keep the
// marker prefix out of its records. Pure.
func markerExcluded(cfg map[string]string) bool {
	if inc := javaTrim(cfg[keyMessagePrefixInclude]); inc != "" {
		res, err := compilePatterns(inc)
		if err != nil || !matchAny(res, MarkerPrefix) {
			return true
		}
	}
	if exc := javaTrim(cfg[keyMessagePrefixExclude]); exc != "" {
		res, err := compilePatterns(exc)
		if err != nil || matchAny(res, MarkerPrefix) {
			return true
		}
	}
	return false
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

// decideConfigUnchanged refuses a connector whose config differs from the
// config read at Prepare. The whole config is compared, not a list of keys:
// column lists, snapshot.mode, skipped.operations, transforms and converters
// change what is captured or where it goes as well as the filters do. Pure.
func decideConfigUnchanged(stopped bool, connector string, changed []string) error {
	// Invariant 3 (at the pass): a config changed and left in place since
	// Prepare restarted the task with it. After the stop: the pipeline would
	// be translated from a stale config (the scope check).
	// guard: cutover-connector-config-unchanged tests=^TestDecideConfigUnchanged$
	if len(changed) > 0 {
		return connectorChanged(stopped, fmt.Sprintf(
			"the config of Debezium connector %q differs from the config read when the cutover began in %s",
			connector, strings.Join(changed, ", ")))
	}
	return nil
}

// connectorChanged is the refusal for a connector changed during the
// cutover. Nothing is lost either way: before the stop Debezium still runs;
// after it, Conduit's slot holds everything after C and Debezium's slot
// everything after its final offset.
func connectorChanged(stopped bool, msg string) error {
	ce := conduiterr.New(kcmigrate.CodeConnectorChanged, msg)
	if stopped {
		ce.Suggestion = "Debezium is stopped and no pipeline was written; nothing is lost. Resume Debezium (PUT /connectors/<name>/resume), reset the cutover " +
			"(drop Conduit's slot and publication, archive the journal), and run the cutover again with the connector config you mean to keep"
	} else {
		ce.Suggestion = "Nothing was stopped, and Debezium is still running; nothing is lost. Do not change the connector during the cutover. " +
			"Start over: reset the cutover (drop Conduit's slot and publication, archive the journal), then run it again"
	}
	return ce
}

// handoffState is what the handoff makes of one poll.
type handoffState int

const (
	// handoffWait: not stopped yet; wait (and stop it when it is RUNNING and
	// the CLI may).
	handoffWait handoffState = iota
	// handoffDone: STOPPED with no task, and its slot has no walsender.
	handoffDone
	// handoffGone: the worker does not know the connector; its config cannot
	// be checked.
	handoffGone
)

// decideHandoff decides whether Debezium has stopped for the handoff:
// STOPPED with no task, and its slot has no walsender (or is gone). Who
// stopped it does not matter. A PAUSED connector is not stopped: its task
// still exists and can resume. Pure.
func decideHandoff(st connectrest.Status, found bool, slot *SlotRow) handoffState {
	if !found {
		return handoffGone
	}
	// Invariant 4: once Debezium's task is gone, Kafka Connect has closed its
	// producer; before that, Conduit's writes could interleave with it.
	// guard: cutover-handoff-no-task tests=^TestDecideHandoff$
	if st.State != stateStopped || len(st.Tasks) > 0 {
		return handoffWait
	}
	// Invariant 4: a walsender on Debezium's slot is a task still reading.
	// guard: cutover-handoff-slot-released tests=^TestDecideHandoff$
	if slot != nil && slot.Active {
		return handoffWait
	}
	return handoffDone
}

// handOff journals handing_off, stops Debezium when the CLI may and it is
// RUNNING, waits until it is stopped (decideHandoff), runs the scope check
// and journals handed_off with the final offset.
func (p *Prepared) handOff(ctx context.Context, d DebeziumParams) (*Observed, error) {
	pp, j := p.params, p.Journal
	if d.StopConnector {
		// Prepare refused a worker that cannot stop a connector and keep it.
		// It is asked again here (it can have been replaced since), before
		// the connector is touched.
		v, err := d.Connect.Version(ctx)
		if err != nil {
			return nil, err
		}
		if err := checkStopSupported(v); err != nil {
			return nil, err
		}
	}
	if j.Step == StepWaited {
		j.Step = StepHandingOff
		if err := j.Write(pp.JournalDir); err != nil {
			return nil, err
		}
	}
	stoppedBy := stoppedByOperator
	deadline := time.Now().Add(d.StopTimeout)
	for {
		st, found, err := d.Connect.Status(ctx, pp.Connector)
		if err != nil {
			return nil, err
		}
		slot, err := ReadSlot(ctx, p.querier(), p.Server.VersionNum, pp.DebeziumSlot)
		if err != nil {
			return nil, err
		}
		state := decideHandoff(st, found, slot)
		if state == handoffDone {
			break
		}
		if state == handoffGone {
			ce := conduiterr.New(kcmigrate.CodeConnectorChanged, fmt.Sprintf("Debezium connector %q is gone (the worker does not know it), so what it captured cannot be compared with the config the cutover began with", pp.Connector))
			ce.Suggestion = "No pipeline was written; nothing is lost: Conduit's slot holds everything after its start, and Debezium's slot everything after Debezium's last offset. " +
				"Recreate the connector with its config (the journal holds it, secrets redacted), reset the cutover (drop Conduit's slot and publication, archive the journal), and run it again"
			return nil, ce
		}
		if d.StopConnector && st.State == stateRunning {
			if testHookBeforeStop != nil {
				testHookBeforeStop()
			}
			if err := d.Connect.Stop(ctx, pp.Connector); err != nil {
				return nil, err
			}
			stoppedBy = stoppedByCLI
			if testHookAfterStop != nil {
				testHookAfterStop()
			}
		}
		if time.Now().After(deadline) {
			return nil, stopTimeout(pp, d, st, slot)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(d.Poll):
		}
	}
	if err := p.scopeCheck(ctx, d); err != nil {
		return nil, err
	}
	return p.recordHandedOff(ctx, d, stoppedBy)
}

func stopTimeout(pp Params, d DebeziumParams, st connectrest.Status, slot *SlotRow) error {
	held := "released"
	if slot != nil && slot.Active {
		held = "held by a walsender"
	}
	ce := conduiterr.New(kcmigrate.CodeStopTimeout, fmt.Sprintf("Debezium connector %q was not STOPPED with no task and its slot released within %s (state %s, tasks: %s, slot %s)",
		pp.Connector, d.StopTimeout, st.State, taskStates(st.Tasks), held))
	if d.StopConnector {
		ce.Suggestion = "Debezium may still be writing; no pipeline was written. A PAUSED or FAILED connector is not stopped by the cutover: stop it (PUT /connectors/<name>/stop) or resume it, " +
			"check the worker's log, then re-run: the cutover continues the handoff"
	} else {
		ce.Suggestion = "Debezium may still be writing; no pipeline was written. Stop the connector (PUT /connectors/<name>/stop), or re-run with --stop-connector and the cutover stops it; " +
			"the cutover continues the handoff"
	}
	return ce
}

// scopeCheck runs once Debezium is stopped, before handed_off (design doc
// 20261204, "The scope check"): the live config equals the config read at
// Prepare and passes checkFailureModes, Debezium's publication still holds
// exactly the journalled tables, and its filters still select them. A
// difference is refused and the pipeline is not written. This check is about
// scope, not loss: Conduit's slot holds everything after C and Debezium's
// slot everything after its final offset.
func (p *Prepared) scopeCheck(ctx context.Context, d DebeziumParams) error {
	pp, j, q := p.params, p.Journal, p.querier()
	if j.Debezium.Config == nil {
		return invalidJournal(p.journalPath(), "is past slot_created and has no Debezium config from Prepare")
	}
	live, err := d.Connect.Config(ctx, pp.Connector)
	if err != nil {
		return err
	}
	// Invariant 3: a skipping setting left in place is refused under its own
	// code, not only as a change.
	// guard: cutover-failure-modes-after-stop tests=^TestScopeCheck$
	if err := checkFailureModes(live); err != nil {
		return err
	}
	// Invariant 3: a config changed and left in place: the pipeline would be
	// translated from a stale config.
	// guard: cutover-scope-config-unchanged tests=^TestScopeCheck$
	if err := decideConfigUnchanged(true, pp.Connector, changedConfigKeys(j.Debezium.Config.Config, live)); err != nil {
		return err
	}
	if j.Debezium.Plugin != pluginDecoderbufs {
		// Invariant 3: Conduit's publication was made from Debezium's; a
		// table added to Debezium's would stop being captured at the
		// handoff, one removed would be exported by Conduit.
		// guard: cutover-scope-publication tests=^TestScopeCheck$
		if err := CheckCapturedTables(ctx, q, pp.DebeziumPublication, pp.DebeziumPublicationMode, j.Publication.Tables); err != nil {
			return capturedChanged(err)
		}
	}
	computed, err := ResolveTables(ctx, q, tableFilterOf(j.Debezium.Config.Config))
	if err != nil {
		return capturedChanged(err)
	}
	return decideCapturedUnchanged(j.Publication.Tables, computed)
}

// decideCapturedUnchanged is the scope check's table decision: the tables the
// connector's filters select now (computed) must be the journalled ones. Pure.
func decideCapturedUnchanged(journalled, computed []Table) error {
	have, want := slices.Clone(computed), slices.Clone(journalled)
	slices.SortFunc(have, compareTables)
	slices.SortFunc(want, compareTables)
	// Invariant 3: a table the filters select now and did not at Prepare
	// (created since, matched by a pattern) would stop being captured at the
	// handoff; one they no longer select would be exported by Conduit.
	// guard: cutover-captured-tables-unchanged tests=^TestDecideCapturedUnchanged$
	if !slices.Equal(have, want) {
		return capturedChanged(conduiterr.New(kcmigrate.CodeTablesNotCapturedPG, fmt.Sprintf(
			"the connector's filters select [%s] now, and the cutover began with [%s]", quotedList(have), quotedList(want))))
	}
	return nil
}

// capturedChanged is the refusal for a change in what Debezium captures,
// found by the scope check after the stop. A failure to reach Postgres is
// returned as it is.
func capturedChanged(cause error) error {
	if reasonOf(cause) == kcmigrate.CodePostgresUnreachable.Reason() {
		return cause
	}
	msg := cause.Error()
	if ce, ok := conduiterr.Get(cause); ok {
		msg = ce.Message
	}
	ce := conduiterr.Wrap(kcmigrate.CodeTablesNotCapturedPG, "what Debezium captures changed during the cutover: "+msg, cause)
	ce.Suggestion = "Debezium is stopped and no pipeline was written; nothing is lost. Resume Debezium (PUT /connectors/<name>/resume), restore its publication and filters or keep the change, " +
		"reset the cutover (drop Conduit's slot and publication, archive the journal), and run the cutover again"
	return ce
}

// recordHandedOff reads Debezium's final offset O and its slot, and journals
// handed_off. O is reported (the duplicate range ends at the commit of O's
// transaction) and kept for going back to Debezium; nothing is skipped by it.
func (p *Prepared) recordHandedOff(ctx context.Context, d DebeziumParams, stoppedBy string) (*Observed, error) {
	pp, j := p.params, p.Journal
	found, err := offsets.ReadREST(ctx, nil, d.Connect.URL(), pp.Connector, d.Server)
	if err != nil {
		return nil, err
	}
	off, err := dbzoffset.ParseOffset(found.Offset)
	if err != nil {
		ce := conduiterr.Wrap(kcmigrate.CodeIdentityMismatch, "Debezium's final offset does not parse after the stop: "+err.Error(), err)
		ce.Suggestion = "Debezium is stopped and no pipeline was written; nothing is lost. Resume Debezium (PUT /connectors/<name>/resume), reset the cutover " +
			"(drop Conduit's slot and publication, archive the journal), and check the connector's offsets (GET /connectors/<name>/offsets) before running it again"
		return nil, ce
	}
	slot, err := ReadSlot(ctx, p.querier(), p.Server.VersionNum, pp.DebeziumSlot)
	if err != nil {
		return nil, err
	}
	h := &JournalHandedOff{Offset: found.Offset, StoppedBy: stoppedBy}
	if slot != nil && slot.ConfirmedFlush != nil {
		h.FStop = slot.ConfirmedFlush.String()
	}
	if slot != nil && slot.RestartLSN != nil {
		h.RStop = slot.RestartLSN.String()
	}
	j.Debezium.HandedOff = h
	j.Step = StepHandedOff
	if err := j.Write(pp.JournalDir); err != nil {
		return nil, err
	}
	o, err := p.observedFromJournal()
	if err != nil {
		return nil, err
	}
	o.Lc, o.LSN, o.TxID, o.HasTxID = off.LSNCommit, off.LSN, off.TxID, off.HasTxID
	o.MarkersSent = p.markers
	return o, nil
}

func taskStates(tasks []connectrest.Task) string {
	if len(tasks) == 0 {
		return valueNone
	}
	out := make([]string, len(tasks))
	for i, t := range tasks {
		out[i] = fmt.Sprintf("%d %s", t.ID, t.State)
	}
	return strings.Join(out, ", ")
}

// debeziumAtPrepare is what Prepare reads of Debezium before the lock: the
// walsender identity, the connector config, the identity again (design doc
// 20261204, "A setting changed and reverted before the pass"). err is the
// first read error; it is reported only when the journal says these reads
// are needed (before the pass).
type debeziumAtPrepare struct {
	first, second *WalsenderIdentity
	config        map[string]string
	err           error
}

func readDebeziumAtPrepare(ctx context.Context, q Querier, cl *connectrest.Client, p Params) debeziumAtPrepare {
	var r debeziumAtPrepare
	if r.first, r.err = readWalsender(ctx, q, p.DebeziumSlot); r.err != nil {
		return r
	}
	if testHookBetweenIdentityAndConfig != nil {
		testHookBetweenIdentityAndConfig()
	}
	if r.config, r.err = cl.Config(ctx, p.Connector); r.err != nil {
		return r
	}
	r.second, r.err = readWalsender(ctx, q, p.DebeziumSlot)
	return r
}

// acceptDebeziumAtPrepare decides on Prepare's reads of Debezium, once the
// journal has been read under the lock and before anything is written. A
// cutover past the pass ignores them: its proof is complete. A fresh
// cutover, or one that has not begun creating Conduit's slot, records them;
// one past that compares them with the journalled ones, so a change is
// refused before the wait rather than at the pass.
func (p *Prepared) acceptDebeziumAtPrepare(ctx context.Context, cl *connectrest.Client, r debeziumAtPrepare, plugin string) error {
	pp, j := p.params, p.Journal
	if !j.Step.Before(StepWaited) {
		return nil
	}
	if r.err != nil {
		return r.err
	}
	// Invariant 3: refused before the publication or the slot exist.
	// guard: cutover-failure-modes-at-prepare tests=^TestAcceptDebeziumAtPrepare$
	if err := refuseFailureModes(ctx, cl, pp.Connector, r.config); err != nil {
		return err
	}
	// Liveness: markers that cannot end the wait are refused before anything
	// is created.
	// guard: cutover-marker-check-at-prepare tests=^TestAcceptDebeziumAtPrepare$
	if pp.EmitCutoverMarker && checkMarkerSupported(r.config, plugin) != nil {
		return checkMarkerSupported(r.config, plugin)
	}
	if j.Step.Before(StepCreatingSlot) {
		// Invariant 3: the task restarted while its config was read, or no
		// walsender streams: no identity for the pass to compare with.
		// guard: cutover-restart-check-at-prepare tests=^TestAcceptDebeziumAtPrepare$
		if err := decideWalsender(pp.Connector, "at Prepare", nil, r.first, r.second); err != nil {
			return err
		}
		j.Debezium.Walsender = r.first
		j.Debezium.Plugin = plugin
		j.Debezium.Config = &JournalConfig{Name: pp.Connector, Config: redactConfig(r.config), Redacted: true}
		return nil
	}
	if j.Debezium.Walsender == nil || j.Debezium.Config == nil {
		return invalidJournal(p.journalPath(), "is past creating_slot and has no Debezium config or walsender identity from Prepare")
	}
	// Invariant 3: on a re-run after C exists, the journalled reads stand;
	// a restart or a config change since is refused now, before the wait.
	// guard: cutover-recheck-at-rerun tests=^TestAcceptDebeziumAtPrepare$
	if err := decideWalsender(pp.Connector, "since the cutover began", j.Debezium.Walsender, r.first, r.second); err != nil {
		return err
	}
	// guard: cutover-config-recheck-at-rerun tests=^TestAcceptDebeziumAtPrepare$
	if err := decideConfigUnchanged(false, pp.Connector, changedConfigKeys(j.Debezium.Config.Config, r.config)); err != nil {
		return err
	}
	return nil
}
