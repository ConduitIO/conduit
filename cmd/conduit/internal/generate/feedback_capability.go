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
)

// Specific retry feedback for a missing capability (#2937 step 2).
//
// The generic issue ("missing required capability \"split\" (no matching
// processor present)") names a tag from this package's own vocabulary. The
// model has never seen it. The feedback the model gets instead says what the
// request asks for and which processor does it, using the registered names
// the prompt lists, so the retry is a correction and not a guess.

// missingCapabilityIssuePrefix starts every issue scoreSemantic raises for a
// missing capability. FeedbackFromSemantic replaces those with the specific
// hint below, so the same finding is never fed back twice.
const missingCapabilityIssuePrefix = "missing required capability "

// capabilityRequests is what a request that carries the capability is asking for,
// in the words the correction uses. A test requires an entry for every tag in
// capabilityProcessors.
var capabilityRequests = map[string]string{ //nolint:gosec // G101 false positive: request wording, not credentials
	capFilter:             "drop some records",
	capMask:               "remove or mask a field",
	capRename:             "rename a field",
	capSet:                "set a field's value",
	capConvert:            "convert a field's type",
	capJSONEncode:         "encode a field as JSON",
	capJSONDecode:         "decode a JSON field",
	capAvroEncode:         "encode a field as Avro",
	capAvroDecode:         "decode an Avro field",
	capBase64Encode:       "encode a field as base64",
	capBase64Decode:       "decode a base64 field",
	capUnwrapDebezium:     "unwrap the Debezium envelope",
	capUnwrapKafkaconnect: "unwrap the Kafka Connect envelope",
	capUnwrapOpencdc:      "unwrap the OpenCDC envelope",
	capSplit:              "split batched records",
	capClone:              "clone records",
	capWebhook:            "call a webhook",
	capEmbed:              "generate embeddings",
	capTextgen:            "generate text with a model",
	capFlatten:            "flatten nested data",
	capHoist:              "wrap a record part under one field name",
}

// capabilityHints is a hint beyond the processor name, for the capabilities
// where the name alone leads to the failure seen in captured transcripts.
var capabilityHints = map[string]string{
	capFilter: `; put a "condition" beside "plugin" that is true for the records to drop`,
	// Names both images, as the sensitive floor requires (sensitive.go): a CDC
	// source carries the previous row in .Payload.Before, and a path on
	// .Payload.After alone leaves it exposed. The same form as
	// suggestedSensitiveFix, so one retry message never contradicts another.
	capMask: `; "fields" names the field on both images, e.g. ".Payload.After.ssn,.Payload.Before.ssn" (a generator, file or s3 source has no .Payload.Before, so .Payload.After alone is enough there)`,
	capSet:    `; give "field" and "value"`,
}

// missingCapabilityHint is the corrective sentence for one missing tag: what
// the request asks and the processor that does it, by registered name. An
// unknown tag falls back to the generic wording.
func missingCapabilityHint(tag string) string {
	ask, ok := capabilityRequests[tag]
	plugins := capabilityProcessors[tag]
	if !ok || len(plugins) == 0 {
		return fmt.Sprintf("%s%q (no matching processor present)", missingCapabilityIssuePrefix, tag)
	}
	names := make([]string, 0, len(plugins))
	for p := range plugins {
		names = append(names, `"builtin:`+p+`"`)
	}
	for p := range capabilityStandalone[tag] {
		names = append(names, `"standalone:`+p+`" (installed separately)`)
	}
	sort.Strings(names)
	return fmt.Sprintf("the request asks to %s; add a processor: %s%s", ask, strings.Join(names, " or "), capabilityHints[tag])
}
