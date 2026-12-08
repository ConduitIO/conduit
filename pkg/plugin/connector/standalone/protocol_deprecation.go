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

package standalone

import (
	"context"
	"strconv"

	v3 "github.com/conduitio/conduit-connector-protocol/pconnector/v3"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/foundation/metrics/measure"
	"google.golang.org/grpc/codes"
)

// CodeProtocolDeprecated is logged as a warning (it is never returned) when a
// standalone connector plugin negotiates a connector protocol version older
// than the current one (protocol v2 or v1; the current one is v3). Protocol v1
// is first announced by this warning and is removed no earlier than v0.25. It is not
// an error: the plugin loads and runs exactly as before.
//
// Protocol v2 follows the announce, warn, remove policy: announced in the
// v0.21 notes, warned about from v0.23, removed no earlier than v0.24, after
// which such a plugin is refused at load. The warning names the plugin, its
// version, the negotiated protocol and the removal release. Rebuild the plugin
// with a conduit-connector-sdk release that supports protocol v3 (v0.17.0 or
// later; the Python SDK and the Kafka Connect wrapper have no v3 release yet,
// see #3512). See docs/operations/plugin-protocol-deprecated.md.
var CodeProtocolDeprecated = conduiterr.Register("connector.protocol_deprecated", codes.FailedPrecondition)

const (
	// ProtocolRemovalRelease is the earliest release that removes the
	// deprecated connector protocol versions (announce v0.21, warn v0.23,
	// remove v0.24; see ROADMAP.md).
	ProtocolRemovalRelease = "v0.24"

	// ProtocolV1RemovalRelease is the earliest release that can remove protocol
	// v1. Only v2's removal was announced in v0.21; v1 is first announced
	// with the v0.23 warning, so by the two-minor-release policy it cannot go
	// before v0.25.
	ProtocolV1RemovalRelease = "v0.25"

	// ProtocolMigrationDoc points at the migration note for plugin authors.
	ProtocolMigrationDoc = "docs/operations/plugin-protocol-deprecated.md"

	// currentProtocolVersion is the newest connector protocol this build
	// negotiates. Anything older is deprecated.
	currentProtocolVersion = v3.Version
)

// protocolDeprecated reports whether a negotiated protocol version is older
// than the current one. 0 means the version is unknown (the plugin was never
// dispensed) and is not deprecated.
func protocolDeprecated(negotiated int) bool {
	return negotiated > 0 && negotiated < currentProtocolVersion
}

// observeProtocol exports the protocol a plugin negotiated as the
// conduit_plugin_protocol_deprecated gauge and, for a deprecated version, logs
// a structured warning once per plugin (name and version) per process. It
// never changes what the plugin may do: a deprecated protocol keeps working
// until the removal release.
func (r *Registry) observeProtocol(ctx context.Context, name, version, pluginPath string, negotiated int) {
	if negotiated <= 0 {
		return
	}
	deprecated := protocolDeprecated(negotiated)
	value := 0.0
	if deprecated {
		value = 1
	}
	measure.PluginProtocolDeprecatedGauge.
		WithValues(name, version, strconv.Itoa(negotiated)).
		Set(value)

	if !deprecated {
		return
	}
	if _, warned := r.protocolWarned.LoadOrStore(name+"@"+version, struct{}{}); warned {
		return
	}
	removal := ProtocolRemovalRelease
	if negotiated < 2 {
		removal = ProtocolV1RemovalRelease
	}
	r.logger.Warn(ctx).
		Str("code", CodeProtocolDeprecated.Reason()).
		Str(log.PluginNameField, name).
		Str(log.PluginPathField, pluginPath).
		Str("plugin_version", version).
		Int("protocol_version", negotiated).
		Int("current_protocol_version", currentProtocolVersion).
		Str("removal_release", removal).
		Str("migration_doc", ProtocolMigrationDoc).
		Msgf("connector plugin negotiated deprecated protocol v%d; it still works and will stop loading no earlier than %s: move it to a connector SDK that supports protocol v%d (see %s)",
			negotiated, removal, currentProtocolVersion, ProtocolMigrationDoc)
}
