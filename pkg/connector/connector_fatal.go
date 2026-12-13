// Copyright © 2022 Meroxa, Inc.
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

package connector

import (
	"strings"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
)

// connectorFatalCode is a code a connector writes into an error it returns,
// which Conduit treats as fatal: the pipeline degrades instead of being
// restarted by the error recovery. Argument is the written reason, as for the
// engine's own list in pkg/lifecycle/enginefatal.
type connectorFatalCode struct {
	Code     string
	Argument string
}

// connectorFatalCodes is the closed list of connector-declared fatal codes
// (#3789). The connector protocol carries no error type or code: the plugin's
// error arrives as its message text (pconnector/internal.UnwrapGRPCError), and
// the SDK has no way to mark an error fatal (phase 2 of
// docs/design-documents/20240812-recover-from-pipeline-errors.md was never
// built). Until it is, a connector whose error must stop the pipeline for an
// operator is listed here, by the code it writes as "<code>: " in its text.
//
// How a code gets added: the connector's design says an operator, not a
// restart by the engine, must decide what happens next, and the PR writes
// that down in Argument. The list only ever turns a restart into a degraded
// pipeline, the fail-closed direction, so a match in text the connector did
// not mean as this code costs an operator restart, never a record.
var connectorFatalCodes = []connectorFatalCode{
	{
		Code: "postgres.schema_drift.halt",
		Argument: "conduit-connector-postgres B1 (docs/design-documents/20260829-dbz3-b1-schema-drift-escape-hatch.md, D1): " +
			"\"Restart is the operator's acknowledgment\" of a schema change. The error recovery restarted the " +
			"pipeline about 2 s after the halt and so approved the change with no operator (#3785, " +
			"conduit-connector-postgres#524). Degraded, the pipeline waits for an operator's start, which approves.",
	},
}

// classifySourceError returns err as a fatal error when the plugin's text
// carries a code on connectorFatalCodes, and err unchanged otherwise. It is
// applied to errors a source plugin returned from its stream. Invariant 3:
// nothing is acked or dropped here; the pipeline only stops being restarted.
func classifySourceError(err error) error {
	if err == nil || cerrors.IsFatalError(err) {
		return err
	}
	msg := err.Error()
	for _, c := range connectorFatalCodes {
		// guard: connector-fatal-code-classified tests=^TestClassifySourceError$
		if strings.Contains(msg, c.Code+": ") {
			return cerrors.FatalError(err)
		}
	}
	return err
}
