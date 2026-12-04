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

// secretInValue matches a URL with userinfo (jdbc:postgresql://u:pw@host/db,
// https://u:pw@host); secretParam finds the name=value pairs of a query or a
// property list, whose names kcmigrate.IsSecretParamName judges
// (connection.url=jdbc:...?password=pw, ?token=..., ?api_key=...).
var (
	secretInValue = regexp.MustCompile(`://[^/@\s:]+:[^/@\s]+@`)
	secretParam   = regexp.MustCompile(`[?&;\s]([^=&;\s?]+)=`)
)

// LooksSecret reports whether a value that is not under a secret-typed key
// still carries a secret. It is conservative on purpose: a false positive
// hides a value from a diff, a false negative prints a credential.
func LooksSecret(value string) bool {
	if secretInValue.MatchString(value) {
		return true
	}
	for _, m := range secretParam.FindAllStringSubmatch(value, -1) {
		if kcmigrate.IsSecretParamName(m[1]) {
			return true
		}
	}
	return false
}

// safeName is the shape of a connector name that is shown as it is.
var safeName = regexp.MustCompile(`^[A-Za-z0-9._,*:-]{1,200}$`)

// DisplayName is the connector name as output shows it. A name is a
// user-chosen string and can carry anything (a URL with a password, a
// user/pw@host form), so a name outside a plain identifier shape is replaced
// by the label of the file it came from. Pairing and lookups use the real
// name; only output goes through here.
func DisplayName(name, file string) string {
	if plainName(name) {
		return name
	}
	return "connector in " + file
}

// classShape is a Java class name as Kafka Connect configs write it:
// lowercase package segments, then a CamelCase class name. Lowercase package
// segments exclude a JWT or a token, whose dotted parts mix case.
var classShape = regexp.MustCompile(`^(?:[a-z][a-z0-9_]{0,31}\.){1,10}[A-Z][A-Za-z0-9_$]{0,63}$`)

// ClassShape reports whether v is printable as a class name.
func ClassShape(v string) bool {
	if len(v) > 200 || !classShape.MatchString(v) {
		return false
	}
	for _, seg := range strings.Split(v, ".") {
		if digits(seg) > 3 {
			return false
		}
	}
	return true
}

// ShownClass returns v when it is shaped like a class name, else a
// placeholder. Messages that must name a class from the input go through it.
func ShownClass(v string) string {
	if ClassShape(v) {
		return v
	}
	return "<class not shown>"
}

// ShownSimpleName returns the simple name of the class v when v is shaped like
// a class name, else a placeholder.
func ShownSimpleName(v string) string {
	if !ClassShape(v) {
		return "<custom>"
	}
	return v[strings.LastIndex(v, ".")+1:]
}

// ShownAlias is what output calls a transform alias: aliases are names the
// input chose, so they are never printed.
func ShownAlias(string) string { return "<alias not shown>" }

// plainName is the shape check for names and class names that are printed: a
// plain identifier with no run of 32 or more letters and digits, which is
// what a pasted token or a base64 line looks like.
func plainName(v string) bool {
	if !safeName.MatchString(v) {
		return false
	}
	run := 0
	for _, c := range v {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			run++
			if run >= 32 {
				return false
			}
			continue
		}
		run = 0
	}
	for _, seg := range segmentSplit.Split(v, -1) {
		if len(seg) > maxSegmentLen+8 || (len(seg) >= 12 && digits(seg) >= 3) {
			return false
		}
	}
	return true
}
