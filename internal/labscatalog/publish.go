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
	"regexp"
	"sort"
	"strings"
	"time"
)

// ListingSchemaVersion is bumped on any incompatible change to Listing.
const ListingSchemaVersion = 1

// DelistAfter is how many consecutive observations that are not "pass" take a
// listed connector off the list (design section 5). An integrity row takes it
// off at once.
const DelistAfter = 3

// maxObservations bounds the history kept per connector.
const maxObservations = 10

// Reasons recorded with a de-listing.
const (
	DelistIntegrity = "data-integrity-open"
	DelistRegressed = "three-consecutive-non-pass"
	DelistRemoved   = "removed-from-matrix"
	DelistPinMoved  = "manifest-pin-moved"
	// DelistNoEvidence: no bound pass at the current pin is in the window, whatever the previous listing said.
	DelistNoEvidence = "no-bound-pass-in-window"
)

// Conformance is the optional, additive, display-only evidence block a listed
// connector's registry entry may carry (design section 4). It is not a trust
// input: nothing installs or verifies on it, and the registry's signing and
// identity rules stay the trust path.
type Conformance struct {
	// Suite is "v1" (SDK acceptance suite v1) or "v2". A v1 pass says nothing
	// about acks, crashes or ordering.
	Suite string `json:"suite"`
	// SuiteRevision names the suite as run: "sdk@<version>" for v1.
	SuiteRevision string `json:"suiteRevision"`
	// CaseSetHash is the v2 case-set hash; absent for v1, which has none.
	CaseSetHash string `json:"caseSetHash,omitempty"`
	// Commit is the connector commit the suite ran against.
	Commit string `json:"commit"`
	// CheckedAt is when the run produced its result (RFC 3339, UTC).
	CheckedAt string `json:"checkedAt"`
	// RunURL is the labs-acceptance workflow run that produced it.
	RunURL string `json:"runURL"`
}

// Observation is one bound run's outcome for a connector.
type Observation struct {
	RunURL  string `json:"runURL"`
	RanAt   string `json:"ranAt"`
	Outcome string `json:"outcome"`
	// Event is "schedule" or "workflow_dispatch". Only scheduled runs count toward
	// the consecutive non-pass rule: anyone who can dispatch a workflow could
	// otherwise push failing nights out of the window (or add failing ones).
	Event string `json:"event,omitempty"`
}

// GapRef is an open integrity row as shown with a connector.
type GapRef struct {
	ID      string `json:"id"`
	Class   string `json:"class"`
	Issue   string `json:"issue,omitempty"`
	Source  string `json:"source"`
	Summary string `json:"summary"`
}

// Connector is one row of the listing.
type Connector struct {
	Repo     string   `json:"repo"`
	Name     string   `json:"name"`
	Commit   string   `json:"commit"`
	Suite    string   `json:"suite"`
	Outcome  string   `json:"outcome"`
	Reason   string   `json:"reason"`
	Listed   bool     `json:"listed"`
	Stale    bool     `json:"stale"`
	Blockers []string `json:"blockers"`
	// OpenGaps are the open register rows for the connector. Any entry here makes
	// the outcome data-integrity-open.
	OpenGaps []GapRef `json:"openGaps"`
	// Evidence is the latest bound run; empty when none has been bound.
	RunURL       string `json:"runURL,omitempty"`
	RanAt        string `json:"ranAt,omitempty"`
	SDKVersion   string `json:"sdkVersion,omitempty"`
	GoToolchain  string `json:"goToolchain,omitempty"`
	SuiteRev     string `json:"suiteRevision,omitempty"`
	DeliveryNote string `json:"deliveryNote,omitempty"`
	// Observations are the last bound runs, oldest first; the streak that
	// de-lists a connector is read from their tail.
	Observations []Observation `json:"observations"`
	// NonPassStreak is the number of consecutive trailing observations that are not pass.
	NonPassStreak int `json:"nonPassStreak"`
	// Conformance is present exactly when Listed is true.
	Conformance *Conformance `json:"conformance,omitempty"`
}

// DelistRecord documents a de-listing. The ratchet accepts a fall in the listed
// count only with one of these, written by the de-listing automation.
type DelistRecord struct {
	Connector string   `json:"connector"`
	At        string   `json:"at"`
	Reason    string   `json:"reason"`
	GapIDs    []string `json:"gapIds,omitempty"`
	RunURLs   []string `json:"runURLs,omitempty"`
}

// Moved says where a connector went when it left conduitio-labs.
type Moved struct {
	Name  string `yaml:"name" json:"name"`
	Now   string `yaml:"now" json:"now"`
	Moved string `yaml:"moved" json:"moved"`
	Note  string `yaml:"note" json:"note"`
}

// Listing is docs/catalog/labs-acceptance.json. The Markdown page is rendered
// from it.
type Listing struct {
	SchemaVersion  int            `json:"schemaVersion"`
	GeneratedAt    string         `json:"generatedAt"`
	ManifestSHA256 string         `json:"manifestSha256"`
	Counts         map[string]int `json:"counts"`
	Listed         int            `json:"listed"`
	Connectors     []Connector    `json:"connectors"`
	Delisted       []DelistRecord `json:"delisted"`
	Moved          []Moved        `json:"moved"`
}

// RunBundle is what the pull job fetched for one runnable entry: the untrusted
// matrix and the API's description of the run it names.
type RunBundle struct {
	Matrix MatrixFile
	Run    RunInfo
}

// Input is everything Publish decides from.
type Input struct {
	Manifest      []ManifestEntry
	ManifestBytes []byte
	Bundles       map[string]RunBundle // by repo: the latest run
	// Earlier holds older runs of an entry, newest not first: the pull job fetches the last few
	// scheduled runs so three nights are counted from the runs API, not from stored state.
	Earlier  map[string][]RunBundle
	Register Register
	Prev     *Listing
	Moved    []Moved
	Now      time.Time
}

// Publish builds the listing. It never lists a connector it cannot justify:
// every row is decided from the manifest, the bound run, the register and the
// previous listing, and a missing or unbound run is a reason, not a pass.
// Notes carries what an operator should read (unbound runs, stale rows).
func Publish(in Input) (Listing, []string) {
	var notes []string
	mSHA := ManifestSHA(in.ManifestBytes)
	prev := map[string]Connector{}
	if in.Prev != nil {
		for _, c := range in.Prev.Connectors {
			prev[c.Repo] = c
		}
	}
	out := Listing{
		SchemaVersion: ListingSchemaVersion, ManifestSHA256: mSHA, Counts: map[string]int{}, Connectors: []Connector{},
		Delisted: []DelistRecord{}, Moved: in.Moved,
	}
	if in.Prev != nil {
		out.Delisted = append(out.Delisted, in.Prev.Delisted...)
	}
	if out.Moved == nil {
		out.Moved = []Moved{}
	}
	entries := append([]ManifestEntry(nil), in.Manifest...)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Repo < entries[j].Repo })
	inManifest := map[string]bool{}
	var newest time.Time
	for _, e := range entries {
		inManifest[e.Repo] = true
		c, rec, n, seen := publishEntry(in, e, prev[e.Repo])
		notes = append(notes, n...)
		if rec != nil {
			out.Delisted = append(out.Delisted, *rec)
		}
		if seen.After(newest) {
			newest = seen
		}
		out.Connectors = append(out.Connectors, c)
		out.Counts[c.Outcome]++
		if c.Listed {
			out.Listed++
		}
		if c.Stale && c.RanAt != "" {
			notes = append(notes, c.Repo+": result is stale (last run "+c.RanAt+")")
		}
	}
	// A connector that was listed and has left the manifest is de-listed with a record.
	var gone []string
	for repo, p := range prev {
		if !inManifest[repo] && p.Listed {
			gone = append(gone, repo)
		}
	}
	sort.Strings(gone)
	for _, repo := range gone {
		out.Delisted = append(out.Delisted, DelistRecord{Connector: repo, At: in.Now.UTC().Format(time.RFC3339), Reason: DelistRemoved})
		notes = append(notes, repo+": de-listed (removed from the manifest)")
	}
	// The listing is dated by its newest evidence, so regenerating from the same inputs gives the same bytes.
	switch {
	case !newest.IsZero():
		out.GeneratedAt = newest.UTC().Format(time.RFC3339)
	case in.Prev != nil:
		out.GeneratedAt = in.Prev.GeneratedAt
	}
	sort.Strings(notes)
	return out, notes
}

// boundRun is one run that bound to its entry: the evidence a night's listing is
// decided from. Nothing else is evidence, in particular not the previous listing.
type boundRun struct {
	url, event, outcome, reason, note, sdk, goTool, suiteRev string
	ranAt                                                    time.Time
}

// publishEntry decides one manifest entry from this night's bound runs, the
// manifest and the register. The previous listing (main's committed file) is
// used for exactly one thing: noticing that a connector which was listed no
// longer is, so the de-listing is recorded. It is never read for status, a streak
// or evidence, so a hand-written pull request that marks a connector listed
// changes nothing the next night decides.
func publishEntry(in Input, e ManifestEntry, p Connector) (Connector, *DelistRecord, []string, time.Time) {
	var notes []string
	c := Connector{Repo: e.Repo, Name: e.Name(), Commit: e.Commit, Suite: e.Suite, Blockers: []string{}, OpenGaps: []GapRef{}, Observations: []Observation{}}
	wasListed := p.Repo != "" && p.Listed
	pinMoved := p.Repo != "" && p.Commit != e.Commit

	var runs []boundRun
	var newest time.Time
	if e.Runnable() {
		var n []string
		runs, n = ingestRuns(in, e, &c)
		notes = append(notes, n...)
		if len(runs) == 0 {
			c.Outcome, c.Reason = OutcomeInfraFail, "no bound result in the window"
			notes = append(notes, e.Repo+": no bound run in the window")
		} else {
			last := runs[len(runs)-1]
			newest = last.ranAt
			c.Outcome, c.Reason, c.DeliveryNote = last.outcome, last.reason, last.note
			c.RunURL, c.RanAt = last.url, last.ranAt.UTC().Format(time.RFC3339)
			c.SDKVersion, c.GoToolchain, c.SuiteRev = last.sdk, last.goTool, last.suiteRev
			for _, r := range runs {
				c.Observations = append(c.Observations, Observation{RunURL: r.url, RanAt: r.ranAt.UTC().Format(time.RFC3339), Outcome: r.outcome, Event: r.event})
			}
		}
		if t, err := time.Parse(time.RFC3339, c.RanAt); err != nil || in.Now.Sub(t) > MaxAge {
			c.Stale = true
		}
	} else {
		c.Outcome, c.Reason = e.Undecided()
	}
	c.NonPassStreak = scheduledNonPassStreak(c.Observations)

	// Integrity gate: an open row overrides every outcome, at once (design 1a).
	gapIDs := applyGate(&c, in.Register)

	pass := newestPass(runs)
	c.Listed = decideListed(e, c, pass != nil)
	if c.Listed {
		c.Conformance = &Conformance{Suite: e.Suite, SuiteRevision: pass.suiteRev, Commit: e.Commit, CheckedAt: pass.ranAt.UTC().Format(time.RFC3339), RunURL: pass.url}
	}
	var rec *DelistRecord
	if wasListed && !c.Listed {
		rec = &DelistRecord{Connector: e.Repo, At: in.Now.UTC().Format(time.RFC3339)}
		switch {
		case len(gapIDs) > 0:
			rec.Reason, rec.GapIDs = DelistIntegrity, gapIDs
		case pinMoved:
			rec.Reason = DelistPinMoved
		case c.NonPassStreak >= DelistAfter:
			rec.Reason = DelistRegressed
			rec.RunURLs = lastRunURLs(c.Observations, DelistAfter)
		default:
			rec.Reason = DelistNoEvidence
		}
		notes = append(notes, e.Repo+": de-listed ("+rec.Reason+")")
	}
	c.Blockers = append(c.Blockers, blockersFor(e, c)...)
	return c, rec, notes, newest
}

// newestPass is the newest bound pass in the window, or nil.
func newestPass(runs []boundRun) *boundRun {
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].outcome == OutcomePass {
			return &runs[i]
		}
	}
	return nil
}

// ingestRuns binds every run fetched for the entry (the latest in Bundles and the
// earlier ones in Earlier) and returns the ones that bind, oldest first. A run
// that does not bind adds a blocker and is nothing else: it is never evidence.
func ingestRuns(in Input, e ManifestEntry, c *Connector) ([]boundRun, []string) {
	bs := append([]RunBundle(nil), in.Earlier[e.Repo]...)
	if b, ok := in.Bundles[e.Repo]; ok {
		bs = append(bs, b)
	}
	if len(bs) == 0 {
		c.Blockers = append(c.Blockers, "no run was fetched for this entry")
		return nil, []string{e.Repo + ": no run fetched"}
	}
	var notes []string
	var runs []boundRun
	seen := map[string]bool{}
	for _, b := range bs {
		if p := Bind(e, b.Matrix, b.Run); len(p) > 0 {
			for _, x := range p {
				c.Blockers = append(c.Blockers, "run not bound: "+x)
			}
			notes = append(notes, e.Repo+": run not bound: "+strings.Join(p, "; "))
			continue
		}
		ranAt := runTime(b)
		if ranAt.After(in.Now.Add(time.Hour)) {
			c.Blockers = append(c.Blockers, "run is dated in the future")
			notes = append(notes, e.Repo+": run is dated in the future")
			continue
		}
		row := b.Matrix.Entries[0]
		r := boundRun{
			url: b.Matrix.RunURL, event: b.Run.Event, outcome: row.Outcome, reason: Sanitize(row.Reason),
			note: sanitizeN(row.DeliveryNote, maxNote), ranAt: ranAt,
		}
		if row.Result != nil {
			r.sdk, r.goTool, r.suiteRev = cleanVersion(row.Result.SDKVersion), cleanToolchain(row.Result.GoToolchain), cleanRevision(row.Result.AcceptanceSuite.Revision)
		}
		if seen[r.url] {
			continue // the same run fetched twice counts once
		}
		seen[r.url] = true
		runs = append(runs, r)
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].ranAt.Before(runs[j].ranAt) })
	if len(runs) > maxObservations {
		runs = runs[len(runs)-maxObservations:]
	}
	return runs, notes
}

// runTime is when a bundle's run produced its result, falling back to the API's
// creation time.
func runTime(b RunBundle) time.Time {
	if len(b.Matrix.Entries) == 1 && b.Matrix.Entries[0].Result != nil {
		if t, err := time.Parse(time.RFC3339, b.Matrix.Entries[0].Result.RanAt); err == nil {
			return t
		}
	}
	return b.Run.CreatedAt
}

// applyGate marks the connector data-integrity-open when the register has an
// open row for it, and returns the ids.
func applyGate(c *Connector, reg Register) []string {
	var ids []string
	for _, g := range reg.Open(c.Repo) {
		c.OpenGaps = append(c.OpenGaps, GapRef{ID: g.ID, Class: g.Class, Issue: g.Issue, Source: Sanitize(g.Source), Summary: Sanitize(g.Summary)})
		ids = append(ids, g.ID)
	}
	if len(ids) > 0 {
		c.Outcome = OutcomeIntegrity
		c.Reason = "an open data-integrity gap blocks listing whatever the acceptance run says: " + strings.Join(ids, ", ")
	}
	return ids
}

// decideListed is the whole listing rule, applied afresh every night to this
// night's evidence: a connector is listed only when a bound pass at its current
// pin is in the window, no open integrity row exists, and fewer than DelistAfter
// scheduled runs in a row (the newest ones) were not a pass. A regression is
// waited out (listed with a flag) because the pass is still in the window; an
// integrity gap is not. No bound run at all is no evidence and no listing.
func decideListed(e ManifestEntry, c Connector, hasPass bool) bool {
	if len(c.OpenGaps) > 0 || c.Outcome == OutcomeIntegrity {
		return false
	}
	if e.System == "fake" || !e.Runnable() || e.Suite != "v1" {
		return false
	}
	return hasPass && c.NonPassStreak < DelistAfter
}

func blockersFor(e ManifestEntry, c Connector) []string {
	var b []string
	switch {
	case !e.Runnable():
		b = append(b, c.Reason)
	case c.Outcome == OutcomeIntegrity:
		for _, g := range c.OpenGaps {
			b = append(b, "open "+g.Class+" gap "+g.ID+": "+g.Summary)
		}
	case c.Outcome == OutcomeInfraFail && len(c.Blockers) > 0:
		// The blockers already say why there is no bound result.
	case c.Outcome != OutcomePass && !c.Listed:
		b = append(b, "outcome is "+c.Outcome+": "+c.Reason)
	case c.Listed && c.NonPassStreak > 0:
		b = append(b, "regressing: "+strconvI(c.NonPassStreak)+" of "+strconvI(DelistAfter)+" consecutive scheduled non-pass runs before de-listing")
	}
	if c.Stale && e.Runnable() {
		b = append(b, "result is older than 72 hours")
	}
	return b
}

// scheduledNonPassStreak counts the newest consecutive scheduled runs that are
// not a pass. Manual runs are skipped, not counted: a dispatch can neither add a
// failing night nor push one out of the count.
func scheduledNonPassStreak(obs []Observation) int {
	n := 0
	for i := len(obs) - 1; i >= 0; i-- {
		if obs[i].Event != eventSchedule {
			continue
		}
		if obs[i].Outcome == OutcomePass {
			break
		}
		n++
	}
	return n
}

func lastRunURLs(obs []Observation, n int) []string {
	var u []string
	for i := len(obs) - 1; i >= 0 && len(u) < n; i-- {
		if obs[i].Event == eventSchedule {
			u = append([]string{obs[i].RunURL}, u...)
		}
	}
	return u
}

func strconvI(n int) string { return itoa64(int64(n)) }

func cleanVersion(v string) string {
	if versionRe.MatchString(v) {
		return v
	}
	return ""
}

func cleanRevision(v string) string {
	if revisionRe.MatchString(v) {
		return v
	}
	return ""
}

var toolchainRe = regexp.MustCompile(`^go[0-9][0-9A-Za-z.+_-]{0,40}$`)

func cleanToolchain(v string) string {
	if toolchainRe.MatchString(v) {
		return v
	}
	return ""
}
