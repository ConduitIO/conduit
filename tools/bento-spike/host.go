// Package spike is a feasibility spike for the Bento adapter design
// (docs/design-documents/20261203-bento-redpanda-connect-adapter.md, PR 1).
//
// It builds Bento inputs and outputs through service.OwnedInput and
// service.OwnedOutput only, with no Stream and no StreamBuilder, and has no
// shipped code depending on it.
package spike

import (
	"fmt"

	"github.com/warpstreamlabs/bento/public/service"

	// Component registration. Only what the spike needs.
	_ "github.com/warpstreamlabs/bento/public/components/io"
	_ "github.com/warpstreamlabs/bento/public/components/nats"
	_ "github.com/warpstreamlabs/bento/public/components/pure"
)

// NewInput builds one Bento input from its YAML, through a one-field spec and
// ParsedConfig.FieldInput (design section 1a).
func NewInput(inputYAML string) (*service.OwnedInput, error) {
	spec := service.NewConfigSpec().Field(service.NewInputField("input"))
	parsed, err := spec.ParseYAML("input:\n"+indent(inputYAML), nil)
	if err != nil {
		return nil, fmt.Errorf("parse input config: %w", err)
	}
	return parsed.FieldInput("input")
}

// NewOutput is NewInput for outputs, through FieldOutput.
func NewOutput(outputYAML string) (*service.OwnedOutput, error) {
	spec := service.NewConfigSpec().Field(service.NewOutputField("output"))
	parsed, err := spec.ParseYAML("output:\n"+indent(outputYAML), nil)
	if err != nil {
		return nil, fmt.Errorf("parse output config: %w", err)
	}
	return parsed.FieldOutput("output")
}

func indent(s string) string {
	out := ""
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '\n' {
			if i > start {
				out += "  " + s[start:i] + "\n"
			}
			start = i + 1
		}
	}
	return out
}
