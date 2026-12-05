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
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/goccy/go-json"
	"github.com/jackc/pgx/v5"
)

// JournalFormat is the version of the journal file. A journal of another
// format is refused, never read as if it were this one.
const JournalFormat = 1

// Step is where a cutover is. The order is the order of the design's steps.
type Step string

const (
	StepPreflight       Step = "preflight"
	StepPublication     Step = "publication"
	StepCreatingSlot    Step = "creating_slot"
	StepSlotCreated     Step = "slot_created"
	StepWaiting         Step = "waiting"
	StepConfigSaved     Step = "config_saved"
	StepStopping        Step = "stopping"
	StepStopped         Step = "stopped"
	StepPipelineWritten Step = "pipeline_written"
	StepStarting        Step = "starting"
	StepStarted         Step = "started"
	StepComplete        Step = "complete"
)

var stepOrder = []Step{
	StepPreflight, StepPublication, StepCreatingSlot, StepSlotCreated, StepWaiting, StepConfigSaved,
	StepStopping, StepStopped, StepPipelineWritten, StepStarting, StepStarted, StepComplete,
}

// Index is the position of s in the order, or -1 for an unknown step.
func (s Step) Index() int { return slices.Index(stepOrder, s) }

// Before reports whether s comes strictly before other. An unknown step is
// before nothing and after nothing.
func (s Step) Before(other Step) bool {
	i, j := s.Index(), other.Index()
	return i >= 0 && j >= 0 && i < j
}

// Journal is <pipeline>.cutover.json.
type Journal struct {
	Format   int    `json:"format"`
	Pipeline string `json:"pipeline"`
	Step     Step   `json:"step"`
	// UpdatedAt is informational.
	UpdatedAt time.Time `json:"updatedAt"`

	Postgres    JournalPostgres    `json:"postgres"`
	Debezium    JournalDebezium    `json:"debezium"`
	Slot        JournalSlot        `json:"slot"`
	Publication JournalPublication `json:"publication"`
}

// JournalPostgres identifies the server. URL has no password.
type JournalPostgres struct {
	URL              string `json:"url"`
	Database         string `json:"database"`
	SystemIdentifier string `json:"systemIdentifier"`
	Timeline         int32  `json:"timeline"`
}

// JournalDebezium names the connector and its slot, and what the cutover
// observed of it. StopMethod is "stop" (PUT /stop, Kafka 3.5+), recorded at
// stopping; any other value is refused. FlushAtWait is Debezium's slot's confirmed_flush_lsn when the wait
// ended (the identity proof, at least C). Config is the connector's config as
// saved before the stop, secrets redacted. Stop is what was observed once it
// had stopped.
type JournalDebezium struct {
	Connector       string `json:"connector"`
	SlotName        string `json:"slotName"`
	PublicationName string `json:"publicationName"`
	// PublicationIdentity is dbzoffset.PublicationIdentity of Debezium's
	// publication as Prepare checked it, "" for decoderbufs.
	PublicationIdentity string `json:"publicationIdentity,omitempty"`
	ConnectURL          string `json:"connectUrl,omitempty"`
	StopMethod          string `json:"stopMethod,omitempty"`
	FlushAtWait         string `json:"flushAtWait,omitempty"`
	// WalsenderPID is the pid of the walsender streaming Debezium's slot,
	// recorded by Prepare right before Conduit's slot is created (with the
	// creating_slot step), never again. Each start of Debezium's task opens a
	// new replication connection, so a different pid at the check before the
	// stop means the task was restarted (most often by a config change)
	// during the cutover. 0 means none was streaming, which is refused.
	WalsenderPID int32 `json:"walsenderPid,omitempty"`
	// StopRequested says a run sent, or was about to send, the cutover's own
	// stop request after a passing check: it is journalled after the check
	// and before PUT /stop. It is not proof of anything: a later run that
	// finds the connector STOPPED refuses it either way, because after a
	// kill no run can tell what was done to the connector in between. It
	// only words that refusal (round 10 on #3591).
	StopRequested bool            `json:"stopRequested,omitempty"`
	Config        *JournalConfig  `json:"debeziumConfig,omitempty"`
	Stop          *JournalStopped `json:"stopped,omitempty"`
}

// JournalConfig is the saved Debezium connector config, the body POST
// /connectors takes. Redacted says secret-typed values were replaced by
// "<redacted>". The CLI never resubmits it: it is the runbook's record.
type JournalConfig struct {
	Name     string            `json:"name"`
	Config   map[string]string `json:"config"`
	Redacted bool              `json:"redacted"`
}

// JournalStopped is what was observed after Debezium stopped: the final
// offset O (unchanged), and Debezium's slot's confirmed_flush_lsn (F_stop) and
// restart_lsn (R_stop) at that point.
type JournalStopped struct {
	Offset json.RawMessage `json:"offset"`
	FStop  string          `json:"fStop"`
	RStop  string          `json:"rStop"`
}

// JournalSlot is Conduit's slot. CreatingPID and CreatingBackendStart are
// written before CREATE_REPLICATION_SLOT, so a re-run can recognize an
// orphaned walsender of a killed CLI. ConsistentPoint is C.
type JournalSlot struct {
	Name                 string `json:"name"`
	ConsistentPoint      string `json:"consistentPoint,omitempty"`
	CreatingPID          int32  `json:"creatingPid,omitempty"`
	CreatingBackendStart string `json:"creatingBackendStart,omitempty"`
}

// JournalPublication is Conduit's publication and its identity when the slot
// was created (dbzoffset.PublicationIdentity).
type JournalPublication struct {
	Name     string  `json:"name"`
	Tables   []Table `json:"tables"`
	Identity string  `json:"identity,omitempty"`
}

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// JournalPath returns the journal's path, refusing a pipeline name that is
// not a plain file name (it would let a name write outside --journal-dir).
func JournalPath(dir, pipeline string) (string, error) {
	if !safeName.MatchString(pipeline) || pipeline == "." || pipeline == ".." {
		ce := conduiterr.New(kcmigrate.CodeJournalInvalid, fmt.Sprintf("the pipeline name %q cannot name a journal file", pipeline))
		ce.Suggestion = "use a pipeline name of letters, digits, '.', '_' and '-'"
		return "", ce
	}
	if dir == "" {
		ce := conduiterr.New(kcmigrate.CodeJournalInvalid, "no --journal-dir")
		ce.Suggestion = "pass --journal-dir with a directory that persists between runs (a CI runner's workspace does not)"
		return "", ce
	}
	return filepath.Join(dir, pipeline+".cutover.json"), nil
}

// Write replaces the journal atomically: a temporary file in the same
// directory, fsync, rename, then fsync of the directory (invariant 5).
func (j *Journal) Write(dir string) error {
	path, err := JournalPath(dir, j.Pipeline)
	if err != nil {
		return err
	}
	j.Format = JournalFormat
	j.UpdatedAt = time.Now().UTC()
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return cerrors.Errorf("encode journal: %w", err)
	}
	b = append(b, '\n')
	// dir is the operator's --journal-dir; the file name is validated by JournalPath.
	if err := os.MkdirAll(dir, 0o700); err != nil { //nolint:gosec // see above
		return cerrors.Errorf("create journal dir: %w", err)
	}
	removeStaleTemps(dir, j.Pipeline)
	tmp, err := os.CreateTemp(dir, "."+j.Pipeline+".cutover.json.tmp-*")
	if err != nil {
		return cerrors.Errorf("create journal temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) } //nolint:gosec // tmpName is the file CreateTemp just made in the operator's --journal-dir
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return cerrors.Errorf("chmod journal: %w", err)
	}
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		cleanup()
		return cerrors.Errorf("write journal: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return cerrors.Errorf("fsync journal: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return cerrors.Errorf("close journal: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil { //nolint:gosec // both paths are in the operator's --journal-dir; the name is validated by JournalPath
		cleanup()
		return cerrors.Errorf("replace journal: %w", err)
	}
	return syncDir(dir)
}

// removeStaleTemps deletes the temporary files a killed write left behind. The
// lock keeps two cutovers of one pipeline from writing at once, so none of
// them is in use.
func removeStaleTemps(dir, pipeline string) {
	stale, _ := filepath.Glob(filepath.Join(dir, "."+pipeline+".cutover.json.tmp-*"))
	for _, f := range stale {
		_ = os.Remove(f) //nolint:gosec // f matched our own temp-file pattern in --journal-dir
	}
}

func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // the operator's --journal-dir
	if err != nil {
		return cerrors.Errorf("open journal dir: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return cerrors.Errorf("fsync journal dir: %w", err)
	}
	return nil
}

// ReadJournal reads the journal of a pipeline. A missing journal is (nil,
// nil). One that does not parse, has unknown fields or another format, an
// unknown step, or names another pipeline is journal_invalid.
func ReadJournal(dir, pipeline string) (*Journal, error) {
	path, err := JournalPath(dir, pipeline)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if cerrors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // absence is the answer
	}
	if err != nil {
		return nil, invalidJournal(path, "cannot be read: "+err.Error())
	}
	var j Journal
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&j); err != nil {
		return nil, invalidJournal(path, "does not parse: "+err.Error())
	}
	switch {
	case j.Format != JournalFormat:
		return nil, invalidJournal(path, fmt.Sprintf("has format %d, this version reads format %d", j.Format, JournalFormat))
	case j.Pipeline != pipeline:
		return nil, invalidJournal(path, fmt.Sprintf("is for pipeline %q", j.Pipeline))
	case j.Step.Index() < 0:
		return nil, invalidJournal(path, fmt.Sprintf("has unknown step %q", j.Step))
	}
	return &j, nil
}

func invalidJournal(path, why string) error {
	ce := conduiterr.New(kcmigrate.CodeJournalInvalid, fmt.Sprintf("the cutover journal %s %s", path, why))
	ce.Suggestion = "restore the journal from the earlier --journal-dir. Do not edit it by hand, and do not delete it while Conduit's slot exists: " +
		"a slot with no journal is refused as slot_unowned"
	return ce
}

// postgresScheme is the URL scheme RedactedURL writes.
const postgresScheme = "postgres"

// RedactedURL returns the connection string without its password, query
// parameters or options: user, host, port and database only.
func RedactedURL(cfg *pgx.ConnConfig) string {
	u := url.URL{Scheme: postgresScheme, Host: fmt.Sprintf("%s:%d", cfg.Host, cfg.Port), Path: "/" + cfg.Database}
	if cfg.User != "" {
		u.User = url.User(cfg.User)
	}
	return u.String()
}
