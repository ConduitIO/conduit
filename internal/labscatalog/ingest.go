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

package labscatalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/yaml/v3"
	"github.com/goccy/go-json"
)

// Outcomes a matrix row may carry, as named by labs-acceptance. Anything else is
// refused, so a new outcome cannot be listed by accident.
const (
	OutcomePass       = "pass"
	OutcomePassWaived = "pass-waived"
	OutcomeAtMostOnce = "at-most-once"
	OutcomeFail       = "fail"
	OutcomeSkipped    = "skipped"
	OutcomeNoTest     = "no-test"
	OutcomeFake       = "fake"
	OutcomeFlaky      = "flaky"
	OutcomeNeeds      = "needs-secrets"
	OutcomeBuildFail  = "build-failed"
	OutcomeTimeout    = "timeout"
	OutcomePending    = "pending"
	OutcomeInfraFail  = "infra-failed"
	// OutcomeUnlisted is a manifest decision (unlisted: <reason>), never read from a matrix.
	OutcomeUnlisted = "unlisted"
	// OutcomeIntegrity is assigned here, never read from a matrix: an open row of
	// the register overrides every other outcome, including pass.
	OutcomeIntegrity = "data-integrity-open"
)

// AllOutcomes is every outcome in display order.
var AllOutcomes = []string{
	OutcomePass, OutcomePassWaived, OutcomeAtMostOnce, OutcomeIntegrity, OutcomeFail, OutcomeFlaky,
	OutcomeSkipped, OutcomeNoTest, OutcomeFake, OutcomeTimeout, OutcomeBuildFail, OutcomeInfraFail, OutcomePending, OutcomeUnlisted, OutcomeNeeds,
}

// The two blockers labs-acceptance puts on every row until a consumer discharges
// them. This package discharges the first (integrity gate: Register and Publish)
// and the second (run-to-entry binding: Bind). A matrix carrying any other
// blocker is not listable, so a gate added upstream is never silently skipped.
// The strings are compared exactly: they are the upstream constants.
var dischargedBlockers = map[string]bool{
	"integrity gate (catalog/integrity-gaps.yaml) is not implemented; a pass is evidence of a run, not of safety":                     true,
	"run-to-entry binding is not verified by a consumer yet; results are not proven to come from the run dedicated to this connector": true,
}

const (
	eventDispatch   = "workflow_dispatch"
	eventSchedule   = "schedule"
	servicesSecrets = "secrets"
	labsRepo        = "ConduitIO/labs-acceptance"
	matrixSchemaVer = 1
	maxMatrixBytes  = 4 << 20
	maxField        = 500
	maxNote         = 2000
	// MaxAge is how old a bound run may be before the connector's row is stale.
	MaxAge = 72 * time.Hour
)

var (
	entryRepoRe = regexp.MustCompile(`^conduitio-labs/conduit-connector-[a-z0-9][a-z0-9-]*$`)
	commitRe    = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256Re    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	runURLRe    = regexp.MustCompile(`^https://github\.com/ConduitIO/labs-acceptance/actions/runs/([0-9]{1,20})$`)
	versionRe   = regexp.MustCompile(`^(none|v[0-9]+\.[0-9]+\.[0-9]+[0-9A-Za-z.+-]{0,60}|\(devel\))$`)
	revisionRe  = regexp.MustCompile(`^[A-Za-z0-9@.+_-]{1,80}$`)
)

// ManifestEntry is the part of a labs-acceptance manifest entry this package
// reads. The manifest is reviewed, but it is decoded without trust in its shape.
type ManifestEntry struct {
	Repo     string `yaml:"repo"`
	Commit   string `yaml:"commit"`
	Suite    string `yaml:"suite"`
	System   string `yaml:"system"`
	Services string `yaml:"services"`
	Delivery string `yaml:"delivery"`
	// Unlisted is the manifest's decision that the connector is not evaluated, with the reason.
	Unlisted string `yaml:"unlisted"`
}

// Name is the connector name without owner and prefix.
func (e ManifestEntry) Name() string {
	return strings.TrimPrefix(e.Repo[strings.LastIndex(e.Repo, "/")+1:], "conduit-connector-")
}

// ParseManifest reads the entries this package needs from manifest.yaml bytes.
func ParseManifest(data []byte) ([]ManifestEntry, error) {
	if len(data) > maxMatrixBytes {
		return nil, cerrors.New("manifest is larger than 4 MiB")
	}
	var es []ManifestEntry
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&es); err != nil && !cerrors.Is(err, io.EOF) {
		return nil, cerrors.Errorf("decode manifest: %w", err)
	}
	seen := map[string]bool{}
	for _, e := range es {
		switch {
		case !entryRepoRe.MatchString(e.Repo):
			return nil, cerrors.Errorf("manifest: repo %q is not a labs connector", Sanitize(e.Repo))
		case !commitRe.MatchString(e.Commit):
			return nil, cerrors.Errorf("manifest: %s: commit is not a 40-hex SHA", e.Repo)
		case seen[e.Repo]:
			return nil, cerrors.Errorf("manifest: %s listed twice", e.Repo)
		case e.Suite != "v1" && e.Suite != "v2":
			return nil, cerrors.Errorf("manifest: %s: suite %q", e.Repo, Sanitize(e.Suite))
		}
		seen[e.Repo] = true
	}
	return es, nil
}

// Runnable reports whether the matrix runs the entry itself. It mirrors
// labs-acceptance: entries that need credentials, suite v2 entries and
// service-container entries are decided from the manifest alone, and no
// workflow of their own exists for them.
func (e ManifestEntry) Runnable() bool {
	return e.Unlisted == "" && e.Services != servicesSecrets && e.Services != "service-container" && e.Suite == "v1"
}

// Undecided returns the outcome and reason of an entry the matrix does not run.
func (e ManifestEntry) Undecided() (string, string) {
	if e.Unlisted != "" {
		return OutcomeUnlisted, Sanitize(e.Unlisted)
	}
	if e.Services == servicesSecrets {
		return OutcomeNeeds, "needs credentials; the matrix holds none and never will"
	}
	return OutcomePending, "the runner does not support this entry's suite or service type yet"
}

// ManifestSHA is the digest labs-acceptance records in matrix.json.
func ManifestSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// MatrixRow is the part of one matrix.json row this package reads.
type MatrixRow struct {
	Repo         string `json:"repo"`
	Commit       string `json:"commit"`
	Suite        string `json:"suite"`
	Outcome      string `json:"outcome"`
	Reason       string `json:"reason"`
	Delivery     string `json:"delivery"`
	DeliveryNote string `json:"delivery_note"`
	Result       *struct {
		RunURL          string `json:"run_url"`
		RanAt           string `json:"ran_at"`
		SDKVersion      string `json:"sdk_version"`
		GoToolchain     string `json:"go_toolchain"`
		AcceptanceSuite struct {
			Level    string `json:"level"`
			Revision string `json:"revision"`
		} `json:"acceptance_suite"`
	} `json:"result"`
}

// MatrixFile is one entry-<name> run's matrix.json, untrusted.
type MatrixFile struct {
	SchemaVersion   int         `json:"schema_version"`
	ManifestSHA256  string      `json:"manifest_sha256"`
	RunURL          string      `json:"run_url"`
	Entry           string      `json:"entry"`
	PublishBlockers []string    `json:"publish_blockers"`
	Entries         []MatrixRow `json:"entries"`
}

// DecodeMatrix decodes a matrix.json with a size cap. Fields this package does
// not read are ignored, and every field it does read is validated by Bind.
func DecodeMatrix(r io.Reader) (MatrixFile, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxMatrixBytes+1))
	if err != nil {
		return MatrixFile{}, cerrors.Errorf("read matrix: %w", err)
	}
	if len(data) > maxMatrixBytes {
		return MatrixFile{}, cerrors.New("matrix is larger than 4 MiB")
	}
	var m MatrixFile
	if err := json.Unmarshal(data, &m); err != nil {
		return MatrixFile{}, cerrors.Errorf("decode matrix: %w", err)
	}
	return m, nil
}

// RunInfo is the GitHub API's description of a workflow run of
// ConduitIO/labs-acceptance (GET /repos/{owner}/{repo}/actions/runs/{id}). It
// comes from the API, not from the artifact, which is the point: the artifact is
// written by untrusted code, the run's identity is not.
type RunInfo struct {
	ID             int64     `json:"id"`
	Path           string    `json:"path"`
	Event          string    `json:"event"`
	HeadBranch     string    `json:"head_branch"`
	HeadSHA        string    `json:"head_sha"`
	Status         string    `json:"status"`
	Conclusion     string    `json:"conclusion"`
	HTMLURL        string    `json:"html_url"`
	CreatedAt      time.Time `json:"created_at"`
	HeadRepository struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
	// ManifestSHA256 is added by the pull job, not the API: the sha256 of
	// manifest.yaml read from git at HeadSHA. It is the trusted side of the
	// comparison with the digest the artifact claims.
	ManifestSHA256 string `json:"manifest_sha256"`
	// OnMain is added by the pull job, not the API: true only when the run's
	// head_sha is reachable from refs/heads/main (the compare API reports main as
	// ahead of, or identical to, head_sha). A workflow_dispatch run counts only
	// with it: head_branch is a name, and a tag named main on an unreviewed
	// commit reports the same name.
	OnMain bool `json:"on_main"`
}

// Bind ties a matrix to the one workflow run dedicated to its entry. Each entry
// runs in a workflow of its own whose runtime token can write only that run's
// artifacts; Bind is the consuming side's check that the artifact it holds came
// from that run and that the run is the scheduled or manual run of the entry's
// own workflow on the default branch, not a pull request's. It returns the
// reasons binding fails; empty means bound.
//
// This is the "run-to-entry binding" blocker labs-acceptance reports: until a
// consumer does this, a result from a shared or foreign run could forge a
// neighbour's row.
func Bind(e ManifestEntry, m MatrixFile, run RunInfo) []string {
	p := bindMatrix(e, m, run)
	p = append(p, bindRun(e, m, run)...)
	return append(p, bindRow(e, m)...)
}

// bindMatrix checks the matrix file itself: schema, entry, manifest and blockers.
func bindMatrix(e ManifestEntry, m MatrixFile, run RunInfo) []string {
	var p []string
	if m.SchemaVersion != matrixSchemaVer {
		p = append(p, "matrix schema_version is not 1")
	}
	if m.Entry != e.Repo {
		p = append(p, "matrix was produced for another entry")
	}
	if !sha256Re.MatchString(run.ManifestSHA256) || m.ManifestSHA256 != run.ManifestSHA256 {
		p = append(p, "matrix names a different manifest than the one at the run's head")
	}
	for _, b := range m.PublishBlockers {
		if !dischargedBlockers[b] {
			p = append(p, "matrix carries a publish blocker this consumer does not discharge: "+Sanitize(b))
		}
	}
	return p
}

// bindRun checks the API's description of the run against the matrix's claim.
func bindRun(e ManifestEntry, m MatrixFile, run RunInfo) []string {
	var p []string
	mm := runURLRe.FindStringSubmatch(m.RunURL)
	switch {
	case mm == nil:
		p = append(p, "matrix run_url is not a run of "+labsRepo)
	case run.HTMLURL != m.RunURL || mm[1] != itoa64(run.ID):
		p = append(p, "matrix run_url is not the run the API described")
	}
	if want := ".github/workflows/entry-" + e.Name() + ".yml"; run.Path != want {
		p = append(p, "run is of workflow "+Sanitize(run.Path)+", not "+want)
	}
	if run.HeadRepository.FullName != labsRepo {
		p = append(p, "run is not from "+labsRepo+" itself")
	}
	if run.Event != eventSchedule && run.Event != eventDispatch {
		p = append(p, "run was triggered by "+Sanitize(run.Event)+"; only schedule and workflow_dispatch count")
	}
	if run.HeadBranch != "main" {
		p = append(p, "run is of branch "+Sanitize(run.HeadBranch)+", not main")
	}
	if run.Event == eventDispatch && !run.OnMain {
		p = append(p, "a manual run counts only when its head commit is reachable from refs/heads/main, and this one's is not (a tag or a branch off main)")
	}
	if run.Status != "completed" || (run.Conclusion != "success" && run.Conclusion != "failure") {
		p = append(p, "run did not complete (status "+Sanitize(run.Status)+", conclusion "+Sanitize(run.Conclusion)+")")
	}
	if !commitRe.MatchString(run.HeadSHA) {
		p = append(p, "run head sha is malformed")
	}
	return p
}

// bindRow checks the one row the matrix carries against the manifest entry.
func bindRow(e ManifestEntry, m MatrixFile) []string {
	if len(m.Entries) != 1 {
		return []string{"matrix must carry exactly one row"}
	}
	var p []string
	row := m.Entries[0]
	switch {
	case row.Repo != e.Repo:
		p = append(p, "row is for another connector")
	case row.Commit != e.Commit:
		p = append(p, "row was run at a commit other than the manifest pin")
	case row.Suite != e.Suite:
		p = append(p, "row suite differs from the manifest")
	}
	if !knownOutcome(row.Outcome) {
		p = append(p, "row outcome "+Sanitize(row.Outcome)+" is not a known outcome")
	}
	if row.Result != nil && row.Result.RunURL != m.RunURL {
		p = append(p, "result run_url differs from the matrix run_url")
	}
	return p
}

// knownOutcome reports whether a runnable entry's row may carry the outcome.
// data-integrity-open is assigned here and needs-secrets is decided from the
// manifest, so neither is accepted from a matrix.
func knownOutcome(o string) bool {
	for _, k := range AllOutcomes {
		if k == o && o != OutcomeIntegrity && o != OutcomeNeeds && o != OutcomeUnlisted {
			return true
		}
	}
	return false
}

// Sanitize makes an untrusted string safe for Markdown tables and bounded.
func Sanitize(s string) string { return sanitizeN(s, maxField) }

func sanitizeN(s string, limit int) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '|' || r == '`' || r == '<' || r == '>' || r == '\\' || r == '[' || r == ']' || r == '*':
			b.WriteByte('_')
		case r >= 0x20 && r < 0x7f:
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
		if b.Len() >= limit {
			break
		}
	}
	return b.String()
}

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
