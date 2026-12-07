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

package kcrest

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/migrate"
	"github.com/goccy/go-json"
)

// AcceptGapCodesHeader is the request header that accepts named gaps on a
// create (POST /connectors, PUT /connectors/{name}/config): a comma-separated
// list of codes, each from migrate.AcceptableCodes. A stock Kafka Connect
// client does not send it, so no existing client accepts a gap by accident.
//
// It is the REST form of `conduit migrate kafka-connect --accept-gaps
// --accept-gap-code <code>`, with one difference that is the point: there is
// no blanket accept. A blocking finding that no code accepts keeps the create
// refused whatever the header says. Both decide in migrate.Run (see
// translate), so the two surfaces cannot disagree on what a code accepts.
const AcceptGapCodesHeader = "Conduit-Accept-Gap-Codes"

// maxAcceptHeaderBytes bounds the header value. AcceptableCodes has a dozen
// codes of under 30 bytes each; a longer header is not a list of codes.
const maxAcceptHeaderBytes = 1024

// acceptedGapsMarker introduces the audit text appended to the description of
// a pipeline created with accepted gaps, so its accepted codes show in
// the pipeline itself (GET /v1/pipelines/{id}) and not only in the connector's
// report.
const acceptedGapsMarker = "Gaps accepted over REST by "

// acceptRequest is the codes a request names. present is true when the header
// was sent at all, an empty list or not.
type acceptRequest struct {
	codes   []string
	present bool
}

// parseAcceptCodes reads and validates AcceptGapCodesHeader. A header that is
// sent but holds no code, an empty item, an unknown code, or more than
// maxAcceptCodes is refused with kc.rest.accept_gap_code_invalid: a typo must
// not turn into "accept nothing" or "accept something else" without a word.
// The codes are returned sorted and without duplicates.
func parseAcceptCodes(r *http.Request) (acceptRequest, *refusal) {
	values := r.Header.Values(AcceptGapCodesHeader)
	if len(values) == 0 {
		return acceptRequest{}, nil
	}
	known := migrate.AcceptableCodes()
	invalid := func(msg string) (acceptRequest, *refusal) {
		return acceptRequest{}, refuse(http.StatusBadRequest, CodeAcceptGapCodeInvalid, msg, "header "+AcceptGapCodesHeader,
			"send "+AcceptGapCodesHeader+": with codes from this list, separated by commas: "+strings.Join(known, ", "))
	}
	joined := strings.Join(values, ",")
	if len(joined) > maxAcceptHeaderBytes {
		return invalid(fmt.Sprintf("the %s header is longer than %d bytes", AcceptGapCodesHeader, maxAcceptHeaderBytes))
	}
	var out, unknown []string
	for _, item := range strings.Split(joined, ",") {
		code := strings.TrimSpace(item)
		switch {
		case code == "":
			return invalid("the " + AcceptGapCodesHeader + " header has an empty code")
		case !slices.Contains(known, code):
			unknown = append(unknown, code)
		case !slices.Contains(out, code):
			out = append(out, code)
		}
	}
	// guard: kc-rest-accept-codes-known tests=TestParseAcceptCodes|TestCreate_UnknownCodeIs400
	if len(unknown) > 0 {
		// The codes are echoed: they are not secrets, and the client sent
		// them, but a long one is cut so the message stays bounded.
		for i, u := range unknown {
			if len(u) > 64 {
				unknown[i] = u[:64] + "..."
			}
		}
		return invalid(fmt.Sprintf("the %s header names %s, which no gap accepts", AcceptGapCodesHeader, strings.Join(unknown, ", ")))
	}
	slices.Sort(out)
	return acceptRequest{codes: out, present: true}, nil
}

// acceptHeaderLine is the exact header that carries codes.
func acceptHeaderLine(codes []string) string {
	return AcceptGapCodesHeader + ": " + strings.Join(codes, ",")
}

// gapRefusal answers a translation that is blocked once the request's codes
// are applied. The unaccepted findings come from migrate.UnacceptedGaps, the
// test Run itself applied, and each is in report with whether a code accepts
// it (acceptable) and the exact header that would.
//
// The status says whether the header is enough. When every unaccepted finding
// can be accepted by name, the answer is 400 kc.rest.gap_acceptance_required
// and accept_header is the header that makes the create succeed (the codes
// already accepted included, so it can be resent as it is). When any finding
// cannot, no header makes the create succeed: the answer stays the 400
// kc.rest.translation_blocked of a config that has to change, with the codes
// no header accepts in unacceptable_codes and the acceptable findings still
// flagged, so the caller sees what the header would cover once the config is
// fixed.
func gapRefusal(name string, left []migrate.Gap, accepted []string) *refusal {
	findings := make([]blockingFinding, 0, len(left))
	var namable, never []string
	for _, g := range left {
		f := blockingFinding{Code: g.Code, Reason: g.Reason, Fix: g.Fix, Acceptable: g.Acceptable}
		if g.Key != "" {
			f.ConfigPath = "config." + g.Key
		}
		if g.Acceptable {
			f.AcceptHeader = acceptHeaderLine([]string{g.Code})
			if !slices.Contains(namable, g.Code) {
				namable = append(namable, g.Code)
			}
		} else if !slices.Contains(never, g.Code) {
			never = append(never, g.Code)
		}
		findings = append(findings, f)
	}
	slices.Sort(namable)
	slices.Sort(never)
	report, _ := json.Marshal(findings)
	msg := blockedMessage(name, findings)
	all := slices.Clone(accepted)
	for _, c := range namable {
		if !slices.Contains(all, c) {
			all = append(all, c)
		}
	}
	slices.Sort(all)
	// kc.rest.gap_acceptance_required says that resending with the header
	// creates the connector. With a finding no header accepts that would be
	// false, so the answer is kc.rest.translation_blocked instead.
	// guard: kc-rest-gap-code-only-when-header-suffices tests=TestCreate_GapAcceptanceByClass
	if len(never) > 0 {
		suggestion := "change the config to remove the findings in unacceptable_codes (" + strings.Join(never, ", ") +
			"), which no header accepts: only `conduit migrate kafka-connect --accept-gaps` accepts them, and then the result is provisioned by hand"
		if len(namable) > 0 {
			suggestion += ". The findings marked acceptable can be accepted with " + acceptHeaderLine(all) + " once those are gone, after reading what each one changes"
		}
		return &refusal{
			status: http.StatusBadRequest, report: report, never: never,
			err: codedError(CodeTranslationBlocked, msg, keyConnectorClass, suggestion),
		}
	}
	return &refusal{
		status: http.StatusBadRequest, report: report, acceptHeader: acceptHeaderLine(all),
		err: codedError(CodeGapAcceptanceRequired, msg, keyConnectorClass,
			"read each finding, then resend the request with the header "+acceptHeaderLine(all)+
				" to accept the gaps it names (each one changes what the pipeline does, see its reason)"),
	}
}

// acceptedCodes returns the sorted distinct codes of the gaps a run accepted.
func acceptedCodes(rep *kcmigrate.Report) []string {
	var out []string
	for _, g := range rep.AcceptedGaps {
		if !slices.Contains(out, g.Code) {
			out = append(out, g.Code)
		}
	}
	slices.Sort(out)
	return out
}

// auditDescription is the text appended to the description of a pipeline
// created with accepted gaps.
func auditDescription(codes []string) string {
	return " " + acceptedGapsMarker + AcceptGapCodesHeader + ": " + strings.Join(codes, ",") + "."
}
