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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit/pkg/plugin/connector/builtin"
	procbuiltin "github.com/conduitio/conduit/pkg/plugin/processor/builtin"
)

// Grounding size caps. A grounded prompt is sent on every attempt, so its
// size is a per-invocation cost the user pays in tokens; these bound it
// without hiding the part that matters.
const (
	// MaxOptionalParamsPerRole caps how many OPTIONAL parameters are listed
	// per connector role. Required parameters are never dropped: omitting one
	// would ground the model on a config it cannot legally produce.
	MaxOptionalParamsPerRole = 10
	// MaxParamDescriptionLen truncates a parameter description.
	MaxParamDescriptionLen = 140
)

// ConnectorInfo is one built-in connector as the grounded prompt sees it.
type ConnectorInfo struct {
	// Name is the bare plugin name ("postgres"), referenced in a config as
	// "builtin:postgres".
	Name    string
	Summary string
	// SourceParams/DestinationParams are empty when the connector does not
	// implement that role — which is itself the grounding fact that stops the
	// model proposing, say, a source that only exists as a destination.
	SourceParams      []ParamInfo
	DestinationParams []ParamInfo
}

// ParamInfo is one connector configuration parameter, flattened.
type ParamInfo struct {
	Key         string
	Type        string
	Default     string
	Required    bool
	Description string
}

// BuiltinCatalog reads every built-in connector's specification directly
// (conn.NewSpecification()), the same source cmd/conduit/internal/llmsgen
// reads for llms-full.txt — never a second hand-maintained list, per design
// §9. Reading the specifications rather than the llms-full.txt rendering of
// them keeps the catalog a compiled-in fact: it cannot drift from the binary
// the generated pipeline will actually run on, and it needs no file at
// runtime.
//
// Unlike llmsgen this deliberately does NOT report versions: a grounded
// prompt names connectors, and a version string read outside a build-info
// context is the placeholder "(devel)" (see llmsgen's gatherConnectors) —
// grounding the model on that would teach it to emit a fake version.
//
// The result is sorted by name, so an identical binary always produces an
// identical prompt. A nondeterministic prompt would make every eval number
// unreproducible.
func BuiltinCatalog() []ConnectorInfo {
	out := make([]ConnectorInfo, 0, len(builtin.DefaultBuiltinConnectors))

	for _, conn := range builtin.DefaultBuiltinConnectors {
		if conn.NewSpecification == nil {
			continue
		}
		spec := conn.NewSpecification()
		out = append(out, ConnectorInfo{
			Name:              spec.Name,
			Summary:           spec.Summary,
			SourceParams:      groundedParams(spec.SourceParams),
			DestinationParams: groundedParams(spec.DestinationParams),
		})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// CatalogFingerprint returns a stable hash over BuiltinCatalog()'s SEMANTIC
// grounding identity: the sorted (connector, role, paramKey, required)
// tuples only — deliberately blind to descriptions and defaults, which can
// be reworded or retuned without changing what a candidate must satisfy to
// be grounded correctly.
//
// It hashes BuiltinCatalog()'s own output rather than re-reading
// builtin.DefaultBuiltinConnectors a second time, so it can never drift from
// the prompt it fingerprints: whatever catalog BuildSystemPrompt actually
// grounded the model on (including MaxOptionalParamsPerRole's cap — an
// optional parameter beyond the cap was never in the prompt, so it has no
// business moving this fingerprint) is exactly the catalog fingerprinted
// here.
//
// Purpose: a committed provider transcript records this fingerprint
// alongside its prompt and output. A later build recomputes
// CatalogFingerprint() and compares: unequal means a connector's
// required/optional PARAMETER SET has actually moved and the transcript's
// grounding is semantically stale against this binary — distinct from a
// changed description or default, which leaves the fingerprint (and the
// transcript's validity) untouched.
func CatalogFingerprint() string {
	return fingerprintCatalog(BuiltinCatalog())
}

// fingerprintCatalog is CatalogFingerprint's pure core, taking a catalog
// directly rather than reading BuiltinCatalog() itself, so it can be
// exercised in tests against a synthetic catalog without depending on (or
// being broken by changes to) the real builtin connector registry.
func fingerprintCatalog(cat []ConnectorInfo) string {
	type tuple struct {
		connector string
		role      string
		paramKey  string
		required  bool
	}

	var tuples []tuple
	for _, c := range cat {
		for _, p := range c.SourceParams {
			tuples = append(tuples, tuple{c.Name, "source", p.Key, p.Required})
		}
		for _, p := range c.DestinationParams {
			tuples = append(tuples, tuple{c.Name, "destination", p.Key, p.Required})
		}
	}

	// Deterministic order independent of the catalog's own (already-sorted,
	// but not a contract this function should rely on) input ordering — the
	// fingerprint must be stable no matter what order the caller's slice
	// happens to be in.
	sort.Slice(tuples, func(i, j int) bool {
		if tuples[i].connector != tuples[j].connector {
			return tuples[i].connector < tuples[j].connector
		}
		if tuples[i].role != tuples[j].role {
			return tuples[i].role < tuples[j].role
		}
		return tuples[i].paramKey < tuples[j].paramKey
	})

	h := sha256.New()
	for _, t := range tuples {
		fmt.Fprintf(h, "%s|%s|%s|%t\n", t.connector, t.role, t.paramKey, t.required)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// BuiltinConnectorRefs returns every resolvable builtin connector reference —
// full module path AND short name — for validate.Options.BuiltinPlugins.
//
// Derived from the same builtin.DefaultBuiltinConnectors map BuiltinCatalog
// reads, so the set a candidate is CHECKED against can never drift from the
// set the model was GROUNDED on. Grounding on one list and validating against
// another is how a fabricated plugin name reaches a user.
func BuiltinConnectorRefs() map[string]struct{} {
	set := make(map[string]struct{}, len(builtin.DefaultBuiltinConnectors)*2)
	for fullPath := range builtin.DefaultBuiltinConnectors {
		set[fullPath] = struct{}{}
		set[strings.TrimPrefix(path.Base(fullPath), "conduit-connector-")] = struct{}{}
	}
	return set
}

// BuiltinProcessorRefs returns the resolvable builtin processor plugin names
// (e.g. "json.decode", "field.set") for validate.Options.BuiltinProcessors.
// Unlike connectors, these map keys are already the names a config references.
func BuiltinProcessorRefs() map[string]struct{} {
	set := make(map[string]struct{}, len(procbuiltin.DefaultBuiltinProcessors))
	for name := range procbuiltin.DefaultBuiltinProcessors {
		set[name] = struct{}{}
	}
	return set
}

// CatalogNames returns the bare plugin names in the catalog, sorted — the
// allowlist a candidate's plugin references are checked against, and the
// suggestion pool RetryFeedback.WithConnectorSuggestions draws from.
func CatalogNames(cat []ConnectorInfo) []string {
	out := make([]string, 0, len(cat))
	for _, c := range cat {
		out = append(out, c.Name)
	}
	sort.Strings(out)
	return out
}

// groundedParams flattens a config.Parameters map, required parameters first,
// then optional ones capped at MaxOptionalParamsPerRole.
//
// config.Parameters is a Go map, so it is sorted by key before anything else
// touches it: an unsorted iteration would make the prompt — and therefore
// every eval run — nondeterministic.
func groundedParams(params config.Parameters) []ParamInfo {
	return boundedParams(params, MaxOptionalParamsPerRole, MaxParamDescriptionLen)
}

// boundedParams is groundedParams with explicit caps: every required
// parameter, then at most maxOptional optional ones, descriptions clipped to
// maxDesc.
func boundedParams(params config.Parameters, maxOptional, maxDesc int) []ParamInfo {
	if len(params) == 0 {
		return nil
	}

	all := make([]ParamInfo, 0, len(params))
	for key, p := range params {
		all = append(all, ParamInfo{
			Key:         key,
			Type:        p.Type.String(),
			Default:     p.Default,
			Required:    paramRequired(p),
			Description: clipTo(p.Description, maxDesc),
		})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Key < all[j].Key })

	out := make([]ParamInfo, 0, len(all))
	for _, p := range all {
		if p.Required {
			out = append(out, p)
		}
	}
	optional := 0
	for _, p := range all {
		if p.Required {
			continue
		}
		if optional == maxOptional {
			break
		}
		out = append(out, p)
		optional++
	}
	return out
}

// paramRequired reports whether p carries a required validation.
func paramRequired(p config.Parameter) bool {
	for _, v := range p.Validations {
		if v.Type() == config.ValidationTypeRequired {
			return true
		}
	}
	return false
}

// clipDescription flattens a parameter description to one line and truncates
// it. Descriptions are authored prose with newlines and examples; unclipped
// they dominate the prompt without adding grounding value.
func clipDescription(s string) string { return clipTo(s, MaxParamDescriptionLen) }

// clipTo is clipDescription with an explicit length.
func clipTo(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// BuildSystemPrompt renders the grounding: the config version the parser
// accepts, the rules the output must satisfy, and the connector catalog.
//
// Everything in here is derived from the compiled-in catalog or written
// literally in this function. No part of it is model-influenced and no part
// is read from a file at runtime, so the same binary always grounds the same
// way.
func BuildSystemPrompt(cat []ConnectorInfo) string {
	return buildSystemPrompt(cat, BuiltinProcessorCatalog())
}

// buildSystemPrompt is BuildSystemPrompt over an explicit processor catalog,
// so a test can render a synthetic one.
func buildSystemPrompt(cat []ConnectorInfo, procs []ProcessorInfo) string {
	var b strings.Builder

	b.WriteString("You generate Conduit pipeline configuration files.\n\n")
	b.WriteString("Rules:\n")
	fmt.Fprintf(&b, "- Output ONLY a pipeline config YAML document with version %q. No prose, no explanation.\n", GroundedConfigVersion)
	b.WriteString("- Use ONLY the connectors listed below, referenced as \"builtin:<name>\" (e.g. \"builtin:postgres\").\n")
	b.WriteString("- Never invent a connector, a processor, or a configuration parameter that is not listed.\n")
	b.WriteString("- Set every required parameter of every connector and processor you use.\n")
	b.WriteString(processorRules)
	b.WriteString("- Never put a real credential in the output. Where a secret is needed, emit the literal placeholder TODO.\n")
	b.WriteString("- A pipeline needs an id, at least one source connector, and at least one destination connector.\n\n")

	b.WriteString("Shape:\n\n")
	b.WriteString(groundingExample)
	b.WriteString("\nShape with processors (this one drops records whose kind is test, then removes the ssn field):\n\n")
	b.WriteString(groundingProcessorExample)
	b.WriteString("\nAvailable connectors:\n")

	for _, c := range cat {
		b.WriteString("\n- ")
		b.WriteString(c.Name)
		if c.Summary != "" {
			b.WriteString(": ")
			b.WriteString(clipDescription(c.Summary))
		}
		b.WriteString("\n")
		writeRole(&b, "source", c.SourceParams)
		writeRole(&b, "destination", c.DestinationParams)
	}

	writeProcessors(&b, procs)
	return b.String()
}

// writeRole renders one role's parameters, or states plainly that the
// connector does not implement the role — an absence the model must know
// about, since "postgres as a destination" and "log as a source" are exactly
// the kind of plausible-but-wrong pipeline this grounding exists to prevent.
//
// "Not supported" is an INFERENCE from an empty parameter map, not a declared
// fact: pconnector.Specification carries no capability flag, so emptiness is
// the only signal available. It is the same inference the eval corpus header
// documents ("generator is source-only", "log is destination-only"), and it
// holds for all six built-ins today. A connector with a supported but
// parameter-less role would be described wrongly here — if one ever ships, the
// specification needs the flag, not this function a heuristic.
func writeRole(b *strings.Builder, role string, params []ParamInfo) {
	if len(params) == 0 {
		fmt.Fprintf(b, "  %s: not supported\n", role)
		return
	}

	fmt.Fprintf(b, "  %s parameters:\n", role)
	for _, p := range params {
		fmt.Fprintf(b, "    - %s (%s", p.Key, p.Type)
		if p.Required {
			b.WriteString(", required")
		}
		if p.Default != "" {
			fmt.Fprintf(b, ", default %s", p.Default)
		}
		b.WriteString(")")
		if p.Description != "" {
			b.WriteString(": ")
			b.WriteString(p.Description)
		}
		b.WriteString("\n")
	}
}

// GroundedConfigVersion is the pipeline-config version generated candidates
// are told to emit.
const GroundedConfigVersion = "2.2"

// groundingExample is the one worked example in the prompt. It uses only
// built-in connectors that exist in every build (generator, log), so the
// example itself can never reference something the catalog does not offer.
const groundingExample = `version: "2.2"
pipelines:
  - id: example-pipeline
    status: running
    connectors:
      - id: source
        type: source
        plugin: "builtin:generator"
        settings:
          format.type: structured
      - id: destination
        type: destination
        plugin: "builtin:log"
        settings:
          level: info
`

// groundingProcessorExample shows a processor in each place it can sit, with a
// condition. Its field.exclude names both .Payload.After and .Payload.Before:
// the generator source here has no before image, but the example is copied
// onto CDC sources too, where a lone .Payload.After path leaves the previous
// row exposed (the sensitive floor, sensitive.go, rejects it). It uses only processors every build has, and the same
// generator and log connectors as groundingExample.
const groundingProcessorExample = `version: "2.2"
pipelines:
  - id: example-with-processors
    status: running
    connectors:
      - id: source
        type: source
        plugin: "builtin:generator"
        settings:
          format.type: structured
      - id: destination
        type: destination
        plugin: "builtin:log"
        settings:
          level: info
    processors:
      - id: drop-test-records
        plugin: "builtin:filter"
        condition: '{{ eq .Payload.After.kind "test" }}'
      - id: remove-ssn
        plugin: "builtin:field.exclude"
        settings:
          fields: ".Payload.After.ssn,.Payload.Before.ssn"
`
