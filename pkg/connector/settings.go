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
	"strings"

	"github.com/conduitio/conduit-commons/config"
	"github.com/conduitio/conduit/pkg/foundation/env"
)

// SettingsResolver turns the settings stored on a connector instance into the
// settings handed to the plugin's Configure call. It is the single place where
// stored (and therefore API-influenced) setting text is vetted before it
// reaches a plugin: ${VAR} expansion is policed here (see package env), and the
// engine adds per-plugin checks such as the file connector's allowed
// directories.
//
// Tier 1: this is on the connector configure path. An implementation must
// fail closed, return a new map, and must not modify its input.
type SettingsResolver interface {
	// ResolveSettings returns the settings for the plugin named plugin (the
	// instance's Plugin field, for example "builtin:file@v0.10.9"). A refusal
	// must be a coded *conduiterr.ConduitError.
	ResolveSettings(plugin string, settings map[string]string) (map[string]string, error)
}

// ExpansionLister is implemented by resolvers that substitute environment
// variables into settings. The instance uses it to keep the substituted values
// out of every error it returns: a plugin error such as `connect to
// "postgres://u:<password>@..." failed` reaches the writer of the settings (the
// API response, the node log), who must not get to read an allowed variable
// that way.
type ExpansionLister interface {
	Expansions(settings map[string]string) []env.Expansion
}

// DefaultSettingsResolver is used when the Service is built without a
// SettingsResolver. It expands no environment variable at all, so a Service
// that was not wired by the runtime fails closed instead of exposing the whole
// process environment.
type DefaultSettingsResolver struct{}

// ResolveSettings implements SettingsResolver.
func (DefaultSettingsResolver) ResolveSettings(_ string, settings map[string]string) (map[string]string, error) {
	return env.ResolveSettings(nil, settings)
}

// Expansions implements ExpansionLister (nothing is expanded).
func (DefaultSettingsResolver) Expansions(map[string]string) []env.Expansion { return nil }

// EnvSettingsResolver expands ${VAR} references for the names in Allow only.
type EnvSettingsResolver struct {
	Allow *env.Allowlist
}

// Expansions implements ExpansionLister.
func (r EnvSettingsResolver) Expansions(settings map[string]string) []env.Expansion {
	return env.Expansions(r.Allow, settings)
}

// ResolveSettings implements SettingsResolver.
func (r EnvSettingsResolver) ResolveSettings(_ string, settings map[string]string) (map[string]string, error) {
	return env.ResolveSettings(r.Allow, settings)
}

// settingsUse says what the settings of pluginSettings are for.
type settingsUse int

const (
	// useConfigure: the settings the plugin is configured with.
	useConfigure settingsUse = iota
	// useEvent: lifecycle-event settings (the previous and the new settings of
	// an update, the last active settings of a delete). They are context for
	// the plugin, never what it is configured with.
	useEvent
)

// pluginSettings is the only place stored, user-supplied connector settings
// become what a plugin sees. Every path that hands settings to a plugin
// (configure of a source and of a destination, every lifecycle event, the
// delete-hook check) goes through it, and a test pins that
// (TestPluginSettings_IsTheOnlyRoute). It does, in this order, for every use:
//
//  1. refuse the engine's reserved namespace when configuring (Invariant 3: a
//     user value can never stand in for an engine-provided one), and drop it
//     from event settings, so a key stored by an earlier version cannot keep an
//     operator from updating, starting or deleting;
//  2. vet and expand ${VAR} references;
//  3. when configuring, add the engine-owned settings the plugin declares in
//     params (nil: none);
//  4. check the result: any reserved key in it is the engine's own value.
//
// Because the strip happens before the engine values are added, and the check
// at the end does not trust either, reordering the steps cannot let a user
// value through. nil settings stay nil for events: that is how the event kind
// (created, updated, deleted) is told apart.
func (i *Instance) pluginSettings(settings map[string]string, use settingsUse, params config.Parameters) (map[string]string, error) {
	if settings == nil && use == useEvent {
		return nil, nil
	}
	// guard: connector-reserved-setting-configure tests=^TestPluginSettings_(RefusesReservedWhenConfiguring|DropsReservedForEvents)$
	if use == useConfigure {
		if err := CheckReservedSettings(settings); err != nil {
			return nil, err
		}
	}
	out, err := i.expandSettings(stripReservedSettings(settings))
	if err != nil {
		return nil, err
	}
	if use == useConfigure {
		out = i.withEngineSettings(out, params)
	}
	for k, v := range out {
		if !strings.HasPrefix(strings.TrimSpace(k), ReservedSettingPrefix) {
			continue
		}
		// guard: connector-reserved-setting-result tests=^TestPluginSettings_ResultCarriesOnlyEngineValues$
		if want, ok := i.engineSettings[strings.TrimSpace(k)]; !ok || want != v || use != useConfigure {
			return nil, CheckReservedSettings(map[string]string{k: v})
		}
	}
	return out, nil
}

// expandSettings resolves the instance's settings through its resolver and
// remembers which values were substituted, for redactError. Use pluginSettings.
func (i *Instance) expandSettings(settings map[string]string) (map[string]string, error) {
	r := i.settingsResolver
	if r == nil {
		r = DefaultSettingsResolver{}
	}
	if l, ok := r.(ExpansionLister); ok {
		exps := l.Expansions(settings)
		i.redactMu.Lock()
		i.redactions = exps
		i.redactMu.Unlock()
	}
	return r.ResolveSettings(i.Plugin, settings)
}

// redactError returns err with every substituted environment value replaced by
// its reference. An error that does not contain one is returned unchanged. The
// code, config path and remediation of a coded error are kept; the original
// error is not reachable through the result's chain (its text must not leak
// through a log that walks the chain), but errors.Is on it still works.
func (i *Instance) redactError(err error) error {
	if err == nil {
		return nil
	}
	i.redactMu.Lock()
	exps := i.redactions
	i.redactMu.Unlock()
	return redactError(err, exps)
}

func redactError(err error, exps []env.Expansion) error { return env.RedactError(err, exps) }
