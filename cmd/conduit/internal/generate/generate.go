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

package generate

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/conduitio/conduit/cmd/conduit/internal/generate/provider"
	"github.com/conduitio/conduit/cmd/conduit/internal/validate"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	yamlparser "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
)

// DefaultMaxAttempts is the default generate budget: one attempt plus two
// corrective retries. Retries are real provider calls a user pays for and
// waits on, so the budget is small and always bounded — never "until it
// works".
const DefaultMaxAttempts = 3

// Input is one generation request.
type Input struct {
	// Prompt is the user's natural-language request. It is sent VERBATIM:
	// never rewritten, summarized, or "improved" before the call, so the
	// output is always attributable to what the user actually asked.
	Prompt string
	// Provider is the resolved LLM seam. Required.
	Provider provider.Provider
	// Model is the provider-specific model identifier, passed through
	// untouched (empty means the adapter's own default).
	Model string
	// MaxAttempts bounds total provider calls. Zero means DefaultMaxAttempts;
	// negative is treated as one attempt, never as unbounded.
	MaxAttempts int
	// Catalog grounds the prompt. Nil means BuiltinCatalog().
	Catalog []ConnectorInfo
	// AllowSensitivePassthrough waives the sensitive-noun floor
	// (sensitive.go): a request that mentions sensitive data is accepted
	// without a processor covering it. It is the caller's explicit statement
	// that those fields flow through unmodified; nothing else waives the
	// floor.
	AllowSensitivePassthrough bool
}

// Attempt records one provider call and how far its output got.
type Attempt struct {
	// N is the 1-based attempt number.
	N int
	// Candidate is the extracted YAML, empty when extraction failed.
	Candidate string
	// Report is the validate result for Candidate. Zero when the attempt
	// never reached validation.
	Report validate.Report
	// ParseErr is set when the reply held no usable pipeline YAML.
	ParseErr error
	// Semantic is the intent check's verdict for a candidate that passed
	// validate. Zero when the attempt never got that far.
	Semantic SemanticResult
	// Feedback is what was handed to the NEXT attempt, empty on the last one
	// and on success.
	Feedback RetryFeedback
	// TokensUsed is what the provider reported for this call, or 0 when it
	// reported nothing. Never estimated.
	TokensUsed int
}

// Generation is the outcome of a generation run.
//
// It is returned filled in even when Generate returns an error: on failure
// Candidate and Report carry the LAST attempt's artifact and findings, which
// are the only thing that tells a user or an agent what to change. Discarding
// them would turn a specific, fixable failure into "generation failed".
type Generation struct {
	// Candidate is the validated pipeline YAML on success, or the last
	// candidate produced on failure (empty if none ever parsed).
	Candidate string
	// Report is the validate report for Candidate.
	Report validate.Report
	// Attempts is every attempt made, in order.
	Attempts []Attempt
	// TokensUsed sums every attempt's reported usage.
	TokensUsed int
	// Intent is what extraction read from the request, which the final
	// candidate was judged against.
	Intent Intent
	// SensitiveRequest is true when the request mentions a sensitive noun
	// (sensitive.go). On success every noun was covered by a masking
	// processor or the caller opted in (SensitivePassthrough); otherwise the
	// error is generate.sensitive_intent_unverified.
	SensitiveRequest bool
	// SensitiveNouns are the canonical nouns the request mentioned.
	SensitiveNouns []string
	// SensitivePassthrough is true when AllowSensitivePassthrough was what
	// let the result through: at least one sensitive noun has no covering
	// processor and flows through unmodified.
	SensitivePassthrough bool
	// SensitiveUnmapped lists the protective terms no field could be mapped to
	// (only set when AllowSensitivePassthrough let the request through). The
	// intent is then unverified.
	SensitiveUnmapped []string
}

// Generate runs the grounded generation loop: prompt the provider, extract a
// candidate, validate it, and on failure retry with bounded, structured
// feedback until the budget is spent.
//
// The validate gate is unconditional and has no bypass: this function returns
// a candidate only when validate.RunBytes reports no error-severity findings,
// which is the guarantee the whole feature rests on (design §3). A caller
// cannot ask for an unvalidated candidate, because there is no parameter that
// would let them.
//
// It never writes to disk, never applies anything, and never touches a
// pipeline store — generation's only side effect is the provider call.
func Generate(ctx context.Context, in Input) (Generation, error) {
	if in.Provider == nil {
		return Generation{}, conduiterr.New(CodeParseFailed, "no provider configured for generation")
	}

	cat := in.Catalog
	if cat == nil {
		cat = BuiltinCatalog()
	}
	names := CatalogNames(cat)
	system := BuildSystemPrompt(cat)

	// Pre-call refusal is deliberately narrow (design §9): only a prompt with
	// no content, or one that assigns a single role to two different
	// connectors, is refused before spending a call. A terse or informal
	// request goes to the model — which reads intent far better than a keyword
	// table — and is judged on what comes back.
	intent := ExtractIntent(in.Prompt, names)
	if strings.TrimSpace(in.Prompt) == "" {
		e := conduiterr.New(CodeAmbiguousPrompt, "the request is empty")
		e.Suggestion = `describe the pipeline you want, e.g. "read from postgres and write new rows to s3 as json"`
		return Generation{}, e
	}
	// Fail closed on a protective request the structural check cannot verify
	// (the blanket refusal of #3685, narrowed to what verification cannot
	// reach). A request whose protective verbs and sensitive words all name a
	// concrete field (a table noun, an identifier, a "<name> field" phrase) is
	// generated and then verified on every record path (sensitive_chain.go).
	// One that names nothing a processor could be checked against ("drop
	// duplicates", "de-identify customer rows") is refused here, before any
	// provider call, unless the caller passed --allow-sensitive-passthrough.
	// TestGenerate_UnmappedProtectiveRequestIsRefused fails if this branch is removed.
	unmapped := unmappedProtectiveTerms(in.Prompt)
	if len(unmapped) > 0 && !hasConcreteTarget(mentionedSensitiveNouns(in.Prompt)) && !in.AllowSensitivePassthrough {
		e := conduiterr.New(CodeSensitiveIntentUnsupported, fmt.Sprintf(
			"generate cannot verify this request to remove, mask or protect data: it names no field a processor could be checked against (matched: %s), so it refuses it rather than write a pipeline that may still carry that data",
			strings.Join(unmapped, ", ")))
		e.Suggestion = `name the fields to protect, for example "remove the ssn and the customer_email field", or generate the pipeline without that step and add a field.exclude on .Payload.After.<field> and .Payload.Before.<field> by hand; or pass --allow-sensitive-passthrough to accept that the data flows through unmodified`
		return Generation{}, e
	}
	if intent.Contradiction != "" {
		e := conduiterr.New(CodeAmbiguousPrompt, intent.Contradiction)
		e.Suggestion = "name one connector as the source and a different one as the destination"
		return Generation{}, e
	}

	attempts := in.MaxAttempts
	switch {
	case attempts == 0:
		attempts = DefaultMaxAttempts
	case attempts < 1:
		attempts = 1
	}

	var res Generation
	res.Intent = intent
	res.SensitiveNouns = mentionedSensitiveNouns(in.Prompt)
	res.SensitiveRequest = len(res.SensitiveNouns) > 0
	if len(unmapped) > 0 {
		// Part of the request names no field: it can never be verified, and
		// reaching here means a named target exists beside it or the caller
		// passed the opt-in. Either way it is reported, never "verified".
		res.SensitiveUnmapped = unmapped
	}
	var feedback RetryFeedback

	for n := 1; n <= attempts; n++ {
		completion, err := in.Provider.Complete(ctx, provider.CompletionRequest{
			System: system,
			Prompt: promptWithFeedback(in.Prompt, feedback),
			Model:  in.Model,
		})
		if err != nil {
			// A provider failure is not a candidate problem: it carries the
			// provider's own code (Unavailable/environment) and retrying it
			// here would burn the budget on an unreachable endpoint.
			return res, err
		}

		att := Attempt{N: n, TokensUsed: completion.TokensUsed}
		res.TokensUsed += completion.TokensUsed

		candidate, parseErr := extractCandidate(completion.Text)
		if parseErr != nil {
			att.ParseErr = parseErr
			feedback = FeedbackFromParseError(parseErr)
			att.Feedback = feedback
			res.Attempts = append(res.Attempts, att)
			continue
		}

		att.Candidate = candidate
		res.Candidate = candidate

		report := validate.RunBytes(ctx, InMemoryCandidateName, []byte(candidate), candidateValidateOptions())
		att.Report = report
		res.Report = report

		if report.OK() {
			sem := semanticVerdict(ctx, in.Prompt, intent, candidate, in.AllowSensitivePassthrough)
			att.Semantic = sem
			if sem.Match {
				res.SensitivePassthrough = sem.SensitivePassthrough
				res.Attempts = append(res.Attempts, att)
				return res, nil
			}

			// A candidate that validates but does the wrong thing gets the
			// same corrective treatment a schema failure does: the mismatch is
			// named in Conduit's own vocabulary and fed back inside the
			// budget, rather than surfaced as a failure the user has to
			// diagnose from a config that looks fine.
			feedback = FeedbackFromSemantic(sem)
			att.Feedback = feedback
			res.Attempts = append(res.Attempts, att)
			continue
		}

		feedback = FeedbackFromReport(report).
			WithConnectorSuggestions(unknownPlugins(ctx, candidate, names), names)
		att.Feedback = feedback
		res.Attempts = append(res.Attempts, att)
	}

	return res, exhaustedError(res)
}

// semanticVerdict judges a validated candidate against what the prompt asked
// for.
//
// Two cases, matching design §9:
//
//   - Extraction learned something: the candidate is checked against it
//     (scoreSemantic), and anything extraction left empty is not judged.
//   - Extraction learned nothing: the candidate is accepted as long as at
//     least one of its connectors is traceable to the user's own words. A
//     pipeline whose source and destination appear NOWHERE in the request is
//     the post-hoc ambiguous case — the model chose for the user rather than
//     from what they said.
//
// The second case is deliberately generous. A prompt can legitimately name
// only one side ("get my postgres data somewhere useful"), and failing that
// candidate would punish exactly the informal phrasing the pre-call rule went
// out of its way not to refuse.
func semanticVerdict(ctx context.Context, prompt string, intent Intent, candidate string, allowPassthrough bool) SemanticResult {
	res := baseSemanticVerdict(ctx, prompt, intent, candidate)

	// Fail closed (drift section G4): a request that mentions a sensitive
	// noun is never "matched" unless a masking processor covers that noun or
	// the caller opted in. The verb never enters into it.
	// TestGenerate_SensitiveFloor fails if this branch is removed.
	if nouns := mentionedSensitiveNouns(prompt); len(nouns) > 0 {
		if missing := uncoveredSensitiveNouns(ctx, prompt, nouns, candidate); len(missing) > 0 {
			if allowPassthrough {
				res.SensitivePassthrough = true
			} else {
				res.SensitiveIssue = sensitiveIssue(missing, suggestedSensitiveFix(prompt, missing))
				res.SensitiveFix = suggestedSensitiveFix(prompt, missing)
				res.Match = false
			}
		}
	}
	return res
}

func baseSemanticVerdict(ctx context.Context, prompt string, intent Intent, candidate string) SemanticResult {
	if !intent.IsEmpty() {
		return scoreSemantic(ctx, intent.Expect(), candidate)
	}

	source, destination := candidateCategories(ctx, candidate)
	if promptMentionsConnector(prompt, source) || promptMentionsConnector(prompt, destination) {
		return SemanticResult{Match: true}
	}

	return SemanticResult{
		Match: false,
		Issues: []string{
			"the request does not name a connector, and the candidate's connectors (" +
				orNone(source) + " -> " + orNone(destination) + ") do not appear in it",
		},
	}
}

// candidateCategories returns the builtin source and destination names of a
// candidate, or empty strings when it does not parse into exactly one
// judgeable pipeline.
func candidateCategories(ctx context.Context, candidate string) (source, destination string) {
	pipelines, err := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	if err != nil || len(pipelines) == 0 {
		return "", ""
	}
	return connectorCategories(pipelines[0])
}

// candidateValidateOptions is the gate every candidate passes through.
//
// ResolvePlugins is ON, unlike `pipelines validate`'s default. Plain schema
// validation accepts `plugin: "builtin:postgre"` — nothing in the zero
// Options checks that a referenced builtin plugin EXISTS. For a hand-written
// file that is a reasonable default (the run will fail loudly), but here the
// text was produced by a model, and a fabricated-but-plausible plugin name is
// the exact failure this feature must never ship to a user. Turning the check
// on is also what turns an invented name into a did-you-mean correction
// inside the retry budget rather than a runtime surprise.
//
// Warnings stay off: they do not gate, and feeding advisory findings back
// would spend retries on things that are not errors.
func candidateValidateOptions() validate.Options {
	return validate.Options{
		ResolvePlugins:    true,
		BuiltinPlugins:    BuiltinConnectorRefs(),
		BuiltinProcessors: BuiltinProcessorRefs(),
	}
}

// InMemoryCandidateName labels findings for a candidate that has no file yet.
// It is what a user sees in a validate finding's location, so it says what the
// thing is rather than naming a path that does not exist.
const InMemoryCandidateName = "generated pipeline"

// promptWithFeedback appends the previous attempt's correction to the user's
// prompt.
//
// The user's own text always comes first and verbatim; feedback is appended
// below it, rendered exclusively from RetryFeedback's typed fields (never raw
// report prose or raw candidate text — see feedback.go).
func promptWithFeedback(prompt string, fb RetryFeedback) string {
	rendered := fb.Render()
	if rendered == "" {
		return prompt
	}
	return prompt + "\n\n" + rendered
}

// exhaustedError classifies a run that never produced a passing candidate.
//
// The distinction is the user's next action: parse_failed means the boundary
// never returned anything readable (retry, or try another provider/model),
// while validate_failed means there IS an artifact with specific findings to
// look at — so the two carry different codes and different exit buckets.
func exhaustedError(res Generation) error {
	if res.Candidate == "" {
		e := conduiterr.New(CodeParseFailed,
			"the provider never returned a usable pipeline configuration")
		e.Suggestion = "retry, or select a different model with --model"
		return e
	}

	// A candidate that cleared validate but not the intent check is a
	// different failure with a different fix: the config is usable, it just
	// isn't what was asked for, so the user's next move is to say what they
	// meant more precisely — not to debug findings.
	if last := lastAttempt(res); last != nil && last.Report.OK() && last.Semantic.SensitiveIssue != "" {
		// The more specific failure wins: other issues are listed, but the
		// code and the fix are about the unverified protective step.
		msg := "the generated pipeline did not match the request: " + last.Semantic.SensitiveIssue
		if len(last.Semantic.Issues) > 0 {
			msg += "; " + strings.Join(last.Semantic.Issues, "; ")
		}
		e := conduiterr.New(CodeSensitiveIntentUnverified, msg)
		e.ConfigPath = "/pipelines/0/processors"
		e.Suggestion = last.Semantic.SensitiveFix
		return e
	}
	if last := lastAttempt(res); last != nil && last.Report.OK() && !last.Semantic.Match {
		msg := "the generated pipeline did not match the request"
		if len(last.Semantic.Issues) > 0 {
			msg += ": " + strings.Join(last.Semantic.Issues, "; ")
		}
		e := conduiterr.New(CodeSemanticMismatch, msg)
		e.Suggestion = "name the source and destination explicitly, e.g. \"from postgres into kafka\""
		return e
	}

	e := conduiterr.New(CodeValidateFailed,
		"the generated pipeline did not pass validation within the attempt budget")
	e.Suggestion = "see the validation findings, adjust the request, or edit the generated configuration directly"
	return e
}

// lastAttempt returns the final attempt, or nil when there were none.
func lastAttempt(res Generation) *Attempt {
	if len(res.Attempts) == 0 {
		return nil
	}
	return &res.Attempts[len(res.Attempts)-1]
}

// unknownPlugins returns every builtin plugin reference in candidate whose
// name is not in the catalog, sorted and deduplicated.
//
// Only builtin references are judged. A "standalone:" reference names a
// plugin installed separately, which this catalog cannot know about and must
// not call unknown — reporting it would teach the retry to replace a
// perfectly legal reference with a built-in one.
//
// A candidate that does not parse yields no unknowns: the parse failure is
// already the feedback, and guessing at plugin names inside unparseable text
// would be inventing findings.
func unknownPlugins(ctx context.Context, candidate string, names []string) []string {
	pipelines, err := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	if err != nil {
		return nil
	}

	known := make(map[string]bool, len(names))
	for _, n := range names {
		known[n] = true
	}

	seen := make(map[string]bool)
	var out []string
	for _, p := range pipelines {
		for _, c := range p.Connectors {
			name := builtinCategory(c.Plugin)
			if name == "" || known[name] || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
