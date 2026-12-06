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
// protocol v1 or v2, where a structured number is a double. The value would be
// rounded on the way to the plugin (a rounded key deletes or overwrites the
// wrong row downstream), so the record is refused instead. ConfigPath holds the
// field path from the record root, for example "payload.after.id"; the value
// itself is never in the error.
//
// The refusal is made per record and both engines treat it the same way. The
// protocol client refuses while it encodes the write request, before anything
// is sent. The engine then nacks the refused record, so the pipeline's DLQ
// policy decides: a DLQ that accepts it takes the record and the pipeline goes
// on, with the other records of the batch delivered in order; with the default
// DLQ, or one whose threshold is exceeded, the pipeline degrades with this code
// in its status, and the refused record is not acknowledged and is read again
// on restart. The code is on the engine-fatal list, so the default DLQ does not
// loop the pipeline in recovery on the same record. A refusal the engine cannot
// attribute to a record fails the write with this code as a fatal error. In
// every case the value is never rounded, dropped or acknowledged.
var CodeIntegerNotRepresentable = conduiterr.Register("plugin.integer_not_representable", codes.InvalidArgument)
