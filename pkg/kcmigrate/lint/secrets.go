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

package lint

import (
	"regexp"
	"strings"

	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// IsSecret reports whether a config key holds a secret: its rule says so, or
// its name does (kcmigrate.IsSecretKey, with the producer.override. family of
// prefixes stripped). A known key whose rule does not say it is a secret
// stays not a secret when only a trailing "key" made the name look like one
// (message.key.columns), because kc.lint.plaintext_secret is an error and
// `kc diff` hides values on it.
func IsSecret(info rules.KeyInfo, key string) bool {
	if info.Secret {
		return true
	}
	k := strings.ToLower(overrideName(key))
	if !kcmigrate.IsSecretKey(k) {
		return hasExtraSecretSuffix(k)
	}
	if info.Known && strings.HasSuffix(k, "key") && !isCredentialName(k) {
		return false
	}
	return true
}

// extraSecretSuffixes are secret-looking names kcmigrate.IsSecretKey does not
// list. They are not added there: that list decides which values `migrate`
// turns into variables, and changing it changes migration output. Lint and
// diff only need to be at least as wide.
var extraSecretSuffixes = []string{"passphrase", "passwd", "pwd", "apikey", "api_key"}

func hasExtraSecretSuffix(k string) bool {
	for _, s := range extraSecretSuffixes {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	return false
}

// secretInValue matches a secret embedded in a value whose key is not
// secret-typed: a URL with userinfo (jdbc:postgresql://u:pw@host/db,
// https://u:pw@host) or a password=, secret= or token= parameter
// (connection.url=jdbc:...?password=pw).
var secretInValue = regexp.MustCompile(`(?i)(://[^/@\s:]+:[^/@\s]+@|[?&;\s](password|passwd|pwd|secret|token|apikey|api_key|accesskey)=)`)

// LooksSecret reports whether a value that is not under a secret-typed key
// still carries a secret. It is conservative on purpose: a false positive
// hides a value from a diff, a false negative prints a credential.
func LooksSecret(value string) bool {
	return secretInValue.MatchString(value)
}
