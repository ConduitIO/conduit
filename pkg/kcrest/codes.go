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
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Error codes of the Kafka Connect REST listener. They are public contracts
// from first release and are returned in the conduit_code field of the error
// body, beside Connect's own error_code and message.
var (
	// CodeInsecureBind is raised at startup when the Kafka Connect listener is
	// bound to an address reachable from the network and no API token is
	// configured. Fix: set api.token-file, or bind the listener to 127.0.0.1.
	CodeInsecureBind = conduiterr.Register("kc.rest.insecure_bind", codes.FailedPrecondition)
	// CodeNotImplemented is returned with HTTP 501 by a Kafka Connect endpoint
	// that exists in Kafka Connect and is deliberately not served yet: offsets,
	// plugin config validation, admin loggers, topic reset.
	CodeNotImplemented = conduiterr.Register("kc.rest.not_implemented", codes.Unimplemented)
	// CodeStoreUnavailable is returned with HTTP 503 when the Conduit database
	// cannot be read or written. No partial state is left behind: the record
	// write is the last step of a create.
	CodeStoreUnavailable = conduiterr.Register("kc.rest.store_unavailable", codes.Unavailable)
	// CodeStoreVersionUnsupported is returned when a connector's record was
	// written by a newer version than this one reads. The connector is not
	// served instead of being guessed at.
	CodeStoreVersionUnsupported = conduiterr.Register("kc.rest.store_version_unsupported", codes.FailedPrecondition)
)
