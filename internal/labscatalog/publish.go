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

// publishEntry decides one manifest entry: it returns the row, a de-listing
// record if the row was listed and no longer is, notes, and the time of the
// bound run it learned from (zero if none).
func publishEntry(in Input, e ManifestEntry, p Connector) (Connector, *DelistRecord, []string, time.Time) {
	var notes []string
	c := Connector{Repo: e.Repo, Name: e.Name(), Commit: e.Commit, Suite: e.Suite, Blockers: []string{}, OpenGaps: []GapRef{}, Observations: []Observation{}}
	hadPrev := p.Repo != ""
	if hadPrev {
		// Carry the evidence of the last bound run until a newer one replaces it.
		c.Outcome, c.Reason, c.Listed = p.Outcome, p.Reason, p.Listed
		c.RunURL, c.RanAt, c.SDKVersion, c.GoToolchain, c.SuiteRev, c.DeliveryNote = p.RunURL, p.RanAt, p.SDKVersion, p.GoToolchain, p.SuiteRev, p.DeliveryNote
		c.Observations = append(c.Observations, p.Observations...)
		c.Conformance = p.Conformance
	}
	// A listing is carried over only with the evidence block a pass produced: a previous row that claims
	// listed with no conformance block was never produced by this code and is not trusted.
	wasListed := hadPrev && p.Listed && p.Conformance != nil
	// A moved pin invalidates everything learned at the old commit: the streak, the
	// evidence and the conformance block name a commit the manifest no longer
	// pins. The connector is unlisted until a scheduled run at the new pin passes.
	pinMoved := hadPrev && p.Commit != e.Commit
	if pinMoved {
		c.Observations = []Observation{}
		c.Conformance = nil
		c.RunURL, c.RanAt, c.SDKVersion, c.GoToolchain, c.SuiteRev, c.DeliveryNote = "", "", "", "", "", ""
		c.Outcome, c.Reason = OutcomeInfraFail, "the manifest pin moved; no scheduled run at the new pin yet"
	}

	var fresh bool
	var seen time.Time
	if e.Runnable() {
		var n []string
		fresh, seen, n = ingestRun(in, e, &c)
		notes = append(notes, n...)
		switch {
		case !fresh && !hadPrev:
			c.Outcome, c.Reason = OutcomeInfraFail, "no bound result yet"
		case !fresh:
			notes = append(notes, e.Repo+": keeping the previous result, no bound run this time")
		}
		if t, err := time.Parse(time.RFC3339, c.RanAt); err != nil || in.Now.Sub(t) > MaxAge {
			c.Stale = true
		}
	} else {
		c.Outcome, c.Reason = e.Undecided()
		c.RunURL, c.RanAt, c.SDKVersion, c.GoToolchain, c.SuiteRev, c.DeliveryNote, c.Conformance = "", "", "", "", "", "", nil
	}
	c.NonPassStreak = trailingNonPass(c.Observations)

	// Integrity gate: an open row overrides every outcome, at once (design 1a).
	gapIDs := applyGate(&c, in.Register)

	c.Listed = decideListed(e, c, wasListed, fresh)
	var rec *DelistRecord
	switch {
	case wasListed && !c.Listed:
		rec = &DelistRecord{Connector: e.Repo, At: in.Now.UTC().Format(time.RFC3339)}
		switch {
		case len(gapIDs) > 0:
			rec.Reason, rec.GapIDs = DelistIntegrity, gapIDs
		case pinMoved:
			rec.Reason = DelistPinMoved
		default:
			rec.Reason = DelistRegressed
			rec.RunURLs = lastRunURLs(c.Observations, DelistAfter)
		}
		notes = append(notes, e.Repo+": de-listed ("+rec.Reason+")")
		c.Conformance = nil
	case c.Listed && fresh && c.Outcome == OutcomePass:
		c.Conformance = &Conformance{Suite: e.Suite, SuiteRevision: c.SuiteRev, Commit: e.Commit, CheckedAt: c.RanAt, RunURL: c.RunURL}
	case !c.Listed:
		c.Conformance = nil
	}
	c.Blockers = append(c.Blockers, blockersFor(e, c)...)
	return c, rec, notes, seen
}

// ingestRun binds every run fetched for the entry (the latest in Bundles and the
// earlier ones in Earlier) and folds the ones that bind into c, oldest first. The
// observations behind "three consecutive non-pass" are therefore rebuilt every
// night from the runs API's own record of the scheduled runs, not read from any
// state a writer could push: the previous listing contributes only what a merged,
// reviewed pull request put on main. An unbound run adds blockers and nothing
// else: it is never evidence. It reports whether any run bound, the newest bound
// run's time, and notes.
func ingestRun(in Input, e ManifestEntry, c *Connector) (bool, time.Time, []string) {
	bs := append([]RunBundle(nil), in.Earlier[e.Repo]...)
	if b, ok := in.Bundles[e.Repo]; ok {
		bs = append(bs, b)
	}
	if len(bs) == 0 {
		c.Blockers = append(c.Blockers, "no run was fetched for this entry")
		return false, time.Time{}, []string{e.Repo + ": no run fetched"}
	}
	sort.SliceStable(bs, func(i, j int) bool { return runTime(bs[i]).Before(runTime(bs[j])) })
	var notes []string
	var newest time.Time
	bound := false
	for _, b := range bs {
		ok, t, n := ingestOne(in, e, c, b)
		notes = append(notes, n...)
		if ok {
			bound = true
			if t.After(newest) {
				newest = t
			}
		}
	}
	sort.SliceStable(c.Observations, func(i, j int) bool { return c.Observations[i].RanAt < c.Observations[j].RanAt })
	if len(c.Observations) > maxObservations {
		c.Observations = c.Observations[len(c.Observations)-maxObservations:]
	}
	return bound, newest, notes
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

// ingestOne binds one run and, if it binds, records it as an observation and, if
// it is not older than the evidence c already holds, as the current evidence.
func ingestOne(in Input, e ManifestEntry, c *Connector, b RunBundle) (bool, time.Time, []string) {
	if p := Bind(e, b.Matrix, b.Run); len(p) > 0 {
		for _, x := range p {
			c.Blockers = append(c.Blockers, "run not bound: "+x)
		}
		return false, time.Time{}, []string{e.Repo + ": run not bound: " + strings.Join(p, "; ")}
	}
	row := b.Matrix.Entries[0]
	ranAt := runTime(b)
	if ranAt.After(in.Now.Add(time.Hour)) {
		c.Blockers = append(c.Blockers, "run is dated in the future")
		return false, time.Time{}, []string{e.Repo + ": run is dated in the future"}
	}
	url := b.Matrix.RunURL
	if !hasObservation(c.Observations, url) {
		c.Observations = append(c.Observations, Observation{RunURL: url, RanAt: ranAt.UTC().Format(time.RFC3339), Outcome: row.Outcome})
	}
	if cur, err := time.Parse(time.RFC3339, c.RanAt); err == nil && ranAt.Before(cur) {
		return true, ranAt, nil // an older run than the evidence held: counted, not shown
	}
	c.Outcome, c.Reason = row.Outcome, Sanitize(row.Reason)
	c.DeliveryNote = sanitizeN(row.DeliveryNote, maxNote)
	c.RunURL = url
	c.RanAt = ranAt.UTC().Format(time.RFC3339)
	c.SDKVersion, c.GoToolchain, c.SuiteRev = "", "", ""
	if row.Result != nil {
		c.SDKVersion = cleanVersion(row.Result.SDKVersion)
		c.GoToolchain = cleanToolchain(row.Result.GoToolchain)
		c.SuiteRev = cleanRevision(row.Result.AcceptanceSuite.Revision)
	}
	return true, ranAt, nil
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

// decideListed is the whole listing rule. A connector is listed when its latest
// bound run is a pass against the real system with nothing blocking, or when it
// was listed and has not yet had DelistAfter consecutive non-pass observations
// (a regression is waited out; an integrity gap is not).
func decideListed(e ManifestEntry, c Connector, wasListed, fresh bool) bool {
	if len(c.OpenGaps) > 0 || c.Outcome == OutcomeIntegrity {
		return false
	}
	if e.System == "fake" || !e.Runnable() || (e.Suite != "v1" && e.Suite != "v2") {
		return false
	}
	// A matrix whose run could not be bound this time keeps the previous standing; it does not create one.
	if fresh && c.Outcome == OutcomePass && c.SuiteRev != "" && c.RunURL != "" && len(c.Observations) > 0 && c.Observations[len(c.Observations)-1].Outcome == OutcomePass {
		return true
	}
	if wasListed && c.NonPassStreak < DelistAfter && len(c.Observations) > 0 {
		return true
	}
	return false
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
	case c.Listed && c.Outcome != OutcomePass:
		b = append(b, "regressing: "+strconvI(c.NonPassStreak)+" of "+strconvI(DelistAfter)+" consecutive non-pass runs before de-listing")
	}
	if c.Stale && e.Runnable() {
		b = append(b, "result is older than 72 hours")
	}
	return b
}

func trailingNonPass(obs []Observation) int {
	n := 0
	for i := len(obs) - 1; i >= 0 && obs[i].Outcome != OutcomePass; i-- {
		n++
	}
	return n
}

func hasObservation(obs []Observation, runURL string) bool {
	for _, o := range obs {
		if o.RunURL == runURL {
			return true
		}
	}
	return false
}

func lastRunURLs(obs []Observation, n int) []string {
	if len(obs) > n {
		obs = obs[len(obs)-n:]
	}
	var u []string
	for _, o := range obs {
		u = append(u, o.RunURL)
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
