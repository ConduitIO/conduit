// Copyright © 2024 Meroxa, Inc.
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

//go:generate paramgen -output=error_paramgen.go errorConfig

package impl

import (
	"context"
	"strings"
	"text/template"

	"github.com/Masterminds/sprig/v3"
	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit-commons/lang"
	"github.com/conduitio/conduit-commons/opencdc"
	sdk "github.com/conduitio/conduit-processor-sdk"
	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/tplerr"
)

type errorConfig struct {
	// Error message to be returned. This can be a Go [template](https://pkg.go.dev/text/template)
	// executed on each [`Record`](https://pkg.go.dev/github.com/conduitio/conduit-commons/opencdc#Record)
	// being processed.
	Message string `json:"message" default:"error processor triggered"`
	// Code is an optional error code attached to the error. When it is not
	// set the error carries no code, as before. The only accepted value is
	// `smt.record_rejected`, which `conduit migrate kafka-connect` sets on the
	// processors it emits for a record Kafka Connect fails: a record that
	// reaches a processor with this code stops the pipeline (`Degraded`)
	// under the default dead-letter queue instead of being read again, and
	// goes to the dead-letter queue when one accepts it.
	Code string `json:"code" validate:"inclusion=smt.record_rejected"`
}

type ErrorProcessor struct {
	sdk.UnimplementedProcessor

	config           errorConfig
	errorMessageTmpl *template.Template
	// code is nil when the "code" setting is empty.
	code *conduiterr.Code
}

func NewErrorProcessor(log.CtxLogger) sdk.Processor {
	return &ErrorProcessor{}
}

func (p *ErrorProcessor) Specification() (sdk.Specification, error) {
	return sdk.Specification{
		Name:    "error",
		Summary: "Returns an error for all records that get passed to the processor.",
		Description: `Any time a record is passed to this processor it returns an error,
which results in the record being sent to the DLQ if it's configured, or the pipeline stopping.

The optional ` + "`code`" + ` setting attaches an error code to the error. The only value is
` + "`smt.record_rejected`" + `, which ` + "`conduit migrate kafka-connect`" + ` sets on the processors it emits for
a record Kafka Connect fails. Under the default DLQ that code stops the pipeline (` + "`Degraded`" + `) instead of
reading the record again; see docs/operations/smt-record-rejected.md.

**Important:** Make sure to add a [condition](https://conduitdata.io/docs/using/processors/conditions)
to this processor, otherwise all records will trigger an error.`,
		Version:    "v0.1.0",
		Author:     "Meroxa, Inc.",
		Parameters: p.config.Parameters(),
	}, nil
}

func (p *ErrorProcessor) Configure(ctx context.Context, cfg config.Config) error {
	err := sdk.ParseConfig(ctx, cfg, &p.config, p.config.Parameters())
	if err != nil {
		return cerrors.Errorf("failed parsing configuration: %w", err)
	}

	p.code = nil
	if p.config.Code != "" {
		code, ok := errorCodes[p.config.Code]
		if !ok {
			// unreachable while the inclusion validation above matches
			// errorCodes; kept so the two cannot drift apart silently
			return cerrors.Errorf("unknown error code %q", p.config.Code)
		}
		p.code = &code
	}

	if strings.Contains(p.config.Message, "{{") {
		// create URL template
		p.errorMessageTmpl, err = template.New("").Funcs(sprig.FuncMap()).Parse(p.config.Message)
		if err != nil {
			return cerrors.Errorf("error while parsing the error message template: %w", err)
		}
	}

	return nil
}

func (p *ErrorProcessor) Process(_ context.Context, records []opencdc.Record) []sdk.ProcessedRecord {
	out := make([]sdk.ProcessedRecord, len(records))
	for i := range records {
		msg := p.errorMessage(records[i])
		err := cerrors.New(msg)
		if p.code != nil {
			err = conduiterr.New(*p.code, msg)
		}
		out[i] = sdk.ErrorRecord{Error: err}
	}
	return out
}

func (p *ErrorProcessor) errorMessage(record opencdc.Record) string {
	if p.errorMessageTmpl == nil {
		return p.config.Message
	}

	var buf strings.Builder
	if err := p.errorMessageTmpl.Execute(&buf, record); err != nil {
		// the text of an execution error can quote a record value
		return tplerr.Exec(err).Error()
	}
	return buf.String()
}

func (*ErrorProcessor) MiddlewareOptions() []sdk.ProcessorMiddlewareOption {
	// disable schema middleware by default
	return []sdk.ProcessorMiddlewareOption{
		sdk.ProcessorWithSchemaEncodeConfig{
			PayloadEnabled: lang.Ptr(false),
			KeyEnabled:     lang.Ptr(false),
		},
		sdk.ProcessorWithSchemaDecodeConfig{
			PayloadEnabled: lang.Ptr(false),
			KeyEnabled:     lang.Ptr(false),
		},
	}
}
