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

package connector

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit/pkg/foundation/cerrors/conduiterr"
	"google.golang.org/grpc/codes"
)

// Reserved settings: connector settings under the "conduit." prefix belong to
// the engine. The engine writes them when it configures a connector; a user
// never can. This is what makes a value like RecoveryBoundSetting mean "the
// engine said so": if a pipeline file, the API or provisioning could set it,
// an operator could assert a bound the engine does not enforce and make a
// connector's fail-closed refusal pass (Invariant 3).
const (
	// ReservedSettingPrefix is the namespace the engine owns.
	ReservedSettingPrefix = "conduit."
	// RecoveryBoundSetting carries the effective
	// pipelines.error-recovery.max-same-record-retries to a connector whose
	// specification declares it (-1 is off). A destination such as Kafka mirror
	// mode refuses to open when it is below 1.
	RecoveryBoundSetting = "conduit.pipeline.maxSameRecordRetries"
)

// CodeConnectorReservedSetting is raised when a connector's settings contain a
// key in the engine's reserved namespace. It is refused at create, update and
// provisioning, and again at configure for settings stored by an older version.
var CodeConnectorReservedSetting = conduiterr.Register("connector.reserved_setting", codes.InvalidArgument)

// isReservedSetting reports whether k (compared trimmed, as the connector SDK
// trims keys) is in the reserved namespace or is FirstStartPendingSettingKey.
// The pending key lies outside the namespace for older versions' sake (see
// its doc), but a user who set it would make a started connector read as
// pending and get "created" again (#3816), so it is refused the same way;
// and stripReservedSettings removes it from lifecycle-event settings, so the
// LastActiveConfig of a pending connector never reaches a plugin.
func isReservedSetting(k string) bool {
	k = strings.TrimSpace(k)
	return strings.HasPrefix(k, ReservedSettingPrefix) || k == FirstStartPendingSettingKey
}

// CheckReservedSettings returns a CodeConnectorReservedSetting error naming
// every reserved key of settings (isReservedSetting), and nil if there is
// none.
func CheckReservedSettings(settings map[string]string) error {
	var keys []string
	for k := range settings {
		// guard: connector-reserved-setting-refuses-first-start-pending-key tests=^(TestCheckReservedSettings_RefusesFirstStartPendingKey|TestPluginSettings_StripsFirstStartPendingKey)$
		if isReservedSetting(k) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Strings(keys)
	ce := conduiterr.New(CodeConnectorReservedSetting, fmt.Sprintf(
		"connector settings %q are reserved: the %q namespace is set by Conduit, not by pipeline configuration",
		keys, ReservedSettingPrefix))
	ce.ConfigPath = "/settings/" + strings.TrimSpace(keys[0])
	ce.Suggestion = "remove the setting. For a connector created through the API or CLI, update it without the key: " +
		"PUT /v1/connectors/{id} with the settings minus the reserved key (an update that drops it is accepted even " +
		"though the stored settings still contain it). For a connector provisioned from a pipeline file, delete the " +
		"key from the file and restart Conduit. Conduit passes the value itself to connectors that declare it; to bound " +
		"recovery for a mirror pipeline set pipelines.error-recovery.max-same-record-retries in Conduit's own configuration"
	return ce
}

// stripReservedSettings returns settings without the reserved keys. It is used
// only for lifecycle-event settings (the "old" side of an update event in
// particular), which are context for the plugin, never what it is configured
// with: a stored reserved key must not keep an operator from replacing it.
// Configure never strips; it refuses (see pluginSettings).
func stripReservedSettings(settings map[string]string) map[string]string {
	if CheckReservedSettings(settings) == nil {
		return settings
	}
	out := make(map[string]string, len(settings))
	for k, v := range settings {
		if !isReservedSetting(k) {
			out[k] = v
		}
	}
	return out
}

// withEngineSettings adds the engine-owned settings to settings, the resolved
// copy handed to Configure, for the keys the plugin's specification declares.
// A key the plugin does not declare is never added: the connector SDK rejects
// unrecognised settings, so adding it would break every connector that does
// not know it. A plugin that does not declare it sees the key as absent. Where
// no specification is available nothing is added, which a connector that
// requires the key treats as "not provided" and refuses.
func (i *Instance) withEngineSettings(settings map[string]string, params config.Parameters) map[string]string {
	if len(i.engineSettings) == 0 {
		return settings
	}
	if settings == nil {
		settings = make(map[string]string, len(i.engineSettings))
	}
	for k, v := range i.engineSettings {
		if _, declared := params[k]; declared {
			settings[k] = v
		}
	}
	return settings
}

// recoveryBoundSettings is the engine settings map for a recovery bound.
func recoveryBoundSettings(bound int64) map[string]string {
	return map[string]string{RecoveryBoundSetting: strconv.FormatInt(bound, 10)}
}
