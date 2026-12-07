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

package plugin

// Resolve returns the candidate that a lookup of fn finds among candidates, or
// false when none does. Candidates are the full names a registry lists
// (type:name@version). It follows the registries' own rule: the plugin name
// must match, a named version must match exactly, and "latest" (or no version)
// picks the greatest version. The plugin type of fn is not consulted: a
// registry holds one type, so the caller passes that registry's names.
//
// It exists so code that must know what a plugin name refers to (its
// specification, whether it is standalone) can answer from the registries'
// cached lists without dispensing a plugin and starting a process.
func (fn FullName) Resolve(candidates []FullName) (FullName, bool) {
	var best FullName
	found := false
	for _, c := range candidates {
		if c.PluginName() != fn.PluginName() {
			continue
		}
		if v := fn.PluginVersion(); v != PluginVersionLatest && v != c.PluginVersion() {
			continue
		}
		if !found || c.PluginVersionGreaterThan(best) {
			best, found = c, true
		}
	}
	return best, found
}
