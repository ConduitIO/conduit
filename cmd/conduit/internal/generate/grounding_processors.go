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
	"fmt"
	"sort"
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/log"
	procbuiltin "github.com/conduitio/conduit/pkg/plugin/processor/builtin"
)

// Processor grounding (drift section G2 of the generate design doc).
//
// Before this, the prompt listed connectors only and then told the model to
// "never invent a processor ... that is not listed". A model that obeyed had
// nothing it was allowed to use, which is the likeliest cause of #2937's
// 8/39 on requests that need a processor. Processors are now grounded the way
// connectors are: from the compiled-in specifications, never from a file read
// at run time, sorted, and clipped.

// Processor grounding caps. The processor section is part of every attempt's
// prompt; TestBuildSystemPrompt_ProcessorSectionStaysInBudget holds the total.
const (
	// MaxOptionalParamsPerProcessor caps the optional parameters listed per
	// processor. Required parameters are never dropped.
	MaxOptionalParamsPerProcessor = 3
	// MaxProcessorParamDescriptionLen truncates a processor parameter
	// description. Shorter than a connector's: the name and type carry most of
	// the grounding for a processor.
	MaxProcessorParamDescriptionLen = 100
)

// ProcessorInfo is one built-in processor as the grounded prompt sees it.
type ProcessorInfo struct {
	// Name is the REGISTERED name, the key of procbuiltin.DefaultBuiltinProcessors,
	// referenced in a config as "builtin:<name>". It is not always the name in
	// the processor's own specification ("openai.embed" is registered under
	// that name while its specification says "openai.embeddings"; "ollama.request"
	// against "ollama"), and the validate gate resolves the registered name, so
	// the prompt must use it.
	Name    string
	Summary string
	Params  []ParamInfo
}

// BuiltinProcessorCatalog reads every built-in processor's specification from
// procbuiltin.DefaultBuiltinProcessors, the same map BuiltinProcessorRefs
// validates against, so the set the model is grounded on and the set a
// candidate is checked against cannot drift apart. Sorted by registered name,
// so an identical binary produces an identical prompt.
func BuiltinProcessorCatalog() []ProcessorInfo {
	out := make([]ProcessorInfo, 0, len(procbuiltin.DefaultBuiltinProcessors))
	for name, construct := range procbuiltin.DefaultBuiltinProcessors {
		spec, err := construct(log.CtxLogger{}).Specification()
		if err != nil {
			continue // the registry itself panics on this at startup; never ground on a broken spec
		}
		out = append(out, ProcessorInfo{
			Name:    name,
			Summary: spec.Summary,
			Params:  boundedParams(spec.Parameters, MaxOptionalParamsPerProcessor, MaxProcessorParamDescriptionLen),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// writeProcessors renders the processor section, or nothing for an empty
// catalog.
func writeProcessors(b *strings.Builder, procs []ProcessorInfo) {
	if len(procs) == 0 {
		return
	}
	b.WriteString("\nAvailable processors (referenced as \"builtin:<name>\"):\n")
	for _, p := range procs {
		b.WriteString("\n- ")
		b.WriteString(p.Name)
		if p.Summary != "" {
			b.WriteString(": ")
			b.WriteString(clipDescription(p.Summary))
		}
		b.WriteString("\n")
		for _, param := range p.Params {
			fmt.Fprintf(b, "    - %s (%s", param.Key, param.Type)
			if param.Required {
				b.WriteString(", required")
			}
			b.WriteString(")")
			if param.Description != "" {
				b.WriteString(": ")
				b.WriteString(param.Description)
			}
			b.WriteString("\n")
		}
	}
}

// processorRules are the prompt lines that explain how processors attach to a
// pipeline. Each is a fact about the engine, checked against its source:
// condition is a ProcessorConfig field beside plugin (pkg/provisioning/config
// yaml v2 model), a processor runs only for records whose condition renders
// true (pkg/processor processor_condition.go), and filter acknowledges every
// record it runs on (its specification says so).
const processorRules = `- Add a processor only when the request asks to change, drop, rename, split, encode or decode records or fields. A request that only moves data needs none.
- Processors go in a "processors:" list, either on the pipeline (every record) or inside a connector (a source's run right after it reads, a destination's right before it writes). Each has an id, a plugin ("builtin:<name>") and "settings".
- A processor's optional "condition" is a Go template that renders true or false. It sits beside "plugin", not inside "settings", and the processor runs only on records where it renders true.
- The "filter" processor drops every record it runs on and takes no settings. To keep only some records, put a "condition" on it that is true for the records to DROP.
- Fields of a structured record are addressed as .Payload.After.<field> (for example field.exclude with fields ".Payload.After.ssn").
- To remove or mask a field, name it on BOTH images when the source can emit both: a CDC source (postgres, mysql, a kafka topic of change events) carries the previous row in .Payload.Before as well, so use fields ".Payload.After.<field>,.Payload.Before.<field>". A generator, file or s3 source has no .Payload.Before, so .Payload.After alone is enough there. Put the processor on the pipeline so it covers every destination, and never rename or set a removed field back afterwards.
`
