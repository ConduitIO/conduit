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

package plugin

import (
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// CodeIntegerNotRepresentable is raised when a record carries an integer
// outside +-(2^53-1) and the connector plugin it is written to only speaks
// protocol v2, where a structured number is a double. The value would be
// rounded on the way to the plugin (a rounded key deletes or overwrites the
// wrong row downstream), so the write is refused instead. ConfigPath holds the
// field path from the record root, for example "payload.after.id"; the value
// itself is never in the error.
//
// The refusal is pipeline-level, not a per-record nack: the protocol v2 client
// refuses while it encodes the destination request, so the whole write fails
// before anything leaves the process and nothing is acked (invariants 1, 3, 6).
// Conduit wraps it as fatal because it is deterministic: a restart reads the
// same record and refuses again. The pipeline becomes degraded with this code
// in its status, and the DLQ policy is not consulted.
var CodeIntegerNotRepresentable = conduiterr.Register("plugin.integer_not_representable", codes.InvalidArgument)
