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
	"net/http"

	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/goccy/go-json"
)

// errorBody is the body of every error response. ErrorCode and Message are
// Kafka Connect's envelope, which clients parse; the remaining fields are
// Conduit's and are omitted when empty. Clients that ignore unknown fields
// (Strimzi, the Terraform client) read it as a plain Connect error.
type errorBody struct {
	ErrorCode   int             `json:"error_code"`
	Message     string          `json:"message"`
	ConduitCode string          `json:"conduit_code,omitempty"`
	ConfigPath  string          `json:"config_path,omitempty"`
	Suggestion  string          `json:"suggestion,omitempty"`
	Report      json.RawMessage `json:"report,omitempty"`
	// AcceptHeader and UnacceptableCodes are set by kc.rest.gap_acceptance_required:
	// the header that accepts every gap in report that a header can accept, and
	// the codes of the gaps that no header accepts.
	AcceptHeader      string   `json:"accept_header,omitempty"`
	UnacceptableCodes []string `json:"unacceptable_codes,omitempty"`
}

// writeJSON writes v as the response body with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeConnectError(w, http.StatusInternalServerError, "internal error: response could not be encoded")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

// writeConnectError writes an error that has exactly the shape Kafka Connect
// gives: error_code and message, no Conduit fields. It is for the answers
// whose wording was captured from a real worker.
func writeConnectError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorBody{ErrorCode: status, Message: msg})
}

// writeCoded writes a Conduit refusal: Connect's envelope plus the stable
// code, the failing config path and the suggested fix of err, which must
// carry a ConduitError (see codedError). One that does not is answered as an
// internal error rather than with an invented code.
func writeCoded(w http.ResponseWriter, status int, err error) {
	ce, ok := conduiterr.Get(err)
	if !ok {
		writeConnectError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, status, errorBody{
		ErrorCode:   status,
		Message:     ce.Message,
		ConduitCode: ce.Code.Reason(),
		ConfigPath:  ce.ConfigPath,
		Suggestion:  ce.Suggestion,
	})
}

// codedError builds a ConduitError with its config path and suggestion.
func codedError(code conduiterr.Code, msg, configPath, suggestion string) error {
	ce := conduiterr.New(code, msg)
	ce.ConfigPath = configPath
	ce.Suggestion = suggestion
	return error(ce)
}
