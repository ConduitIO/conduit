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
	"strings"
	"testing"

	"github.com/conduitio/conduit/cmd/conduit/internal/validate"
	"github.com/matryer/is"
)

// maxProcessorSectionBytes bounds what the processor catalog adds to every
// attempt's prompt: the section, the rules and the worked example. It was
// 10.4 KB when set (about 2.6k tokens); the cap leaves room for a few new
// processors and fails when the section grows without a decision.
const maxProcessorSectionBytes = 12 * 1024

// Drift G2: the prompt must list the processors it tells the model to use.
func TestBuildSystemPrompt_ListsEveryRegisteredProcessor(t *testing.T) {
	is := is.New(t)
	prompt := BuildSystemPrompt(BuiltinCatalog())
	refs := BuiltinProcessorRefs()

	cat := BuiltinProcessorCatalog()
	is.Equal(len(cat), len(refs)) // one entry per registered processor, none dropped
	for _, p := range cat {
		_, registered := refs[p.Name]
		is.True(registered) // grounded names are exactly the names validate resolves
		is.True(strings.Contains(prompt, "\n- "+p.Name+":"))
	}
}

// The registered name is not always the specification name. Grounding on the
// specification name would hand the model a name ResolvePlugins rejects.
func TestBuiltinProcessorCatalog_UsesRegisteredNames(t *testing.T) {
	is := is.New(t)
	prompt := BuildSystemPrompt(BuiltinCatalog())

	is.True(strings.Contains(prompt, "\n- openai.embed:"))
	is.True(!strings.Contains(prompt, "\n- openai.embeddings:"))
	is.True(strings.Contains(prompt, "\n- ollama.request:"))
	is.True(!strings.Contains(prompt, "\n- ollama:"))
}

// Required parameters are never dropped by the optional cap; optional ones are
// capped.
func TestBuiltinProcessorCatalog_CapsOptionalButNeverRequired(t *testing.T) {
	for _, p := range BuiltinProcessorCatalog() {
		optional := 0
		for _, param := range p.Params {
			if !param.Required {
				optional++
			}
			if len(param.Description) > MaxProcessorParamDescriptionLen+len("…") {
				t.Errorf("%s.%s description is %d bytes", p.Name, param.Key, len(param.Description))
			}
		}
		if optional > MaxOptionalParamsPerProcessor {
			t.Errorf("%s lists %d optional params, cap is %d", p.Name, optional, MaxOptionalParamsPerProcessor)
		}
	}

	// avro.encode has one required parameter and several optional ones.
	for _, p := range BuiltinProcessorCatalog() {
		if p.Name != "avro.encode" {
			continue
		}
		required := 0
		for _, param := range p.Params {
			if param.Required {
				required++
			}
		}
		if required == 0 {
			t.Error("avro.encode lost its required parameter")
		}
	}
}

func TestBuildSystemPrompt_ProcessorSectionStaysInBudget(t *testing.T) {
	var b strings.Builder
	writeProcessors(&b, BuiltinProcessorCatalog())
	size := b.Len() + len(processorRules) + len(groundingProcessorExample)
	if size > maxProcessorSectionBytes {
		t.Errorf("processor grounding is %d bytes, budget %d; raise it deliberately or trim the section", size, maxProcessorSectionBytes)
	}
}

// Both worked examples must themselves pass the gate every candidate passes,
// or the prompt teaches a config validate refuses.
func TestGroundingExamples_PassValidate(t *testing.T) {
	for name, ex := range map[string]string{
		"plain":      groundingExample,
		"processors": groundingProcessorExample,
	} {
		report := validate.RunBytes(context.Background(), InMemoryCandidateName, []byte(ex), candidateValidateOptions())
		if !report.OK() {
			t.Errorf("%s example does not validate: %+v", name, report)
		}
	}
}

// The processor example must use the grounded shape: a filter whose
// condition sits beside plugin, and a processor the catalog lists.
func TestGroundingProcessorExample_UsesListedProcessors(t *testing.T) {
	is := is.New(t)
	names := map[string]bool{}
	for _, p := range BuiltinProcessorCatalog() {
		names[p.Name] = true
	}
	for _, used := range []string{"filter", "field.exclude"} {
		is.True(names[used])
		is.True(strings.Contains(groundingProcessorExample, `"builtin:`+used+`"`))
	}
	is.True(strings.Contains(groundingProcessorExample, "        condition: "))
	is.True(!strings.Contains(groundingProcessorExample, "settings:\n          condition:"))
}

// Request-to-capability end to end for the example in the prompt: a candidate
// shaped like it satisfies the judge for the request it illustrates.
func TestGroundingProcessorExample_SatisfiesTheJudgeForItsRequest(t *testing.T) {
	is := is.New(t)
	prompt := "read from the generator and write to the log, drop test records, and remove the ssn field"
	res := semanticVerdict(context.Background(), prompt, ExtractIntent(prompt, CatalogNames(BuiltinCatalog())), groundingProcessorExample, false)
	is.True(res.Match)
}

// The processor rules reach the prompt.
func TestBuildSystemPrompt_CarriesTheProcessorRules(t *testing.T) {
	prompt := BuildSystemPrompt(BuiltinCatalog())
	for _, want := range []string{
		"Available processors",
		"Shape with processors",
		`"condition" is a Go template`,
		"true for the records to DROP",
		".Payload.After.<field>",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}
