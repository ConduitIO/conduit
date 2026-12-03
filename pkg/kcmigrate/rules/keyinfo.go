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

package rules

// KeyInfo is what the rule data knows about one config key, for the readers
// of rule data that are not the migration: `kc lint` and `kc diff`. It
// carries no outcome; classification stays in [Engine.Classify].
type KeyInfo struct {
	// Known is true when a rule claims the key (the class file or the shared
	// file for a connector, the worker file for a worker).
	Known bool
	// Diff is the `kc diff` class of a change to the key: one of the Diff*
	// constants. Empty when the key is not known, which readers treat as
	// [DiffBehavior], so a missing classification can only over-report.
	Diff string
	// Secret is the rule's secret flag. A key can be a secret by name
	// without it, see kcmigrate.IsSecretKey.
	Secret bool
	// AliasOf is the current name of a legacy key, empty otherwise.
	AliasOf string
}

// KnownClass reports whether the engine has a rule file for the connector
// class, and the file's scope ("source" or "sink").
func (e *Engine) KnownClass(class string) (scope string, ok bool) {
	f, ok := e.classes[class]
	if !ok {
		return "", false
	}
	return f.Scope, true
}

// KeyInfo describes key of a connector of the given class, resolved the way
// [Engine.Classify] resolves it: the more specific of the class's and the
// shared rule wins, the class on a tie. An unknown class resolves against
// the shared rules only.
func (e *Engine) KeyInfo(class, key string) KeyInfo {
	home := e.classes[class]
	r := home.match(key)
	if fr := e.shared.match(key); fr != nil && specificity(fr) > specificity(r) {
		home, r = e.shared, fr
	}
	return keyInfo(home, r)
}

// WorkerKeyInfo describes a worker properties key.
func (e *Engine) WorkerKeyInfo(key string) KeyInfo {
	return keyInfo(e.worker, e.worker.match(key))
}

func keyInfo(home *File, r *Rule) KeyInfo {
	if r == nil {
		return KeyInfo{}
	}
	info := KeyInfo{Known: true, Diff: r.Diff, Secret: r.Secret, AliasOf: r.AliasOf}
	if r.AliasOf != "" && home != nil {
		if target := home.exact[r.AliasOf]; target != nil {
			info.Diff, info.Secret = target.Diff, info.Secret || target.Secret
		}
	}
	return info
}

// ExactKey reports whether key is, by exact name, a key the rule data lists
// for a connector of the given class: in the class's file or in the shared
// file. Prefix and regex rules never count, so a name that only a prefix rule
// claims (anything after producer.override., transforms.) is not exact. It is
// what decides that a key name from the input is safe to print: a name that
// is in the rule data came from the rule data, not from the input.
func (e *Engine) ExactKey(class, key string) bool {
	if f := e.classes[class]; f != nil {
		if _, ok := f.exact[key]; ok {
			return true
		}
	}
	return e.shared != nil && hasExact(e.shared, key)
}

// ExactWorkerKey is ExactKey for a worker properties file: the worker file or
// the shared file, exact names only.
func (e *Engine) ExactWorkerKey(key string) bool {
	return e.worker != nil && hasExact(e.worker, key) || e.shared != nil && hasExact(e.shared, key)
}

func hasExact(f *File, key string) bool {
	_, ok := f.exact[key]
	return ok
}
