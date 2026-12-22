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

package chaos

import "github.com/conduitio/conduit/pkg/connector"

// provConfirm is the operator's confirmation (Conduit config
// connectors.lifecycle.confirm-first-start) as the runtime passes it to the
// connector service. It is the only API of #3816 the provenance child uses,
// kept in its own file so the cases can be run against a build without it.
func provConfirm(ids []string) connector.ServiceOption {
	return connector.WithFirstStartConfirmations(ids)
}
