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

package kcmigrate

import (
	"net/url"
	"regexp"
	"strings"
)

// secretSuffixes and secretKeys implement the conservative secret list of
// the base design (Secrets, rule 1). A false positive only turns a value into
// a variable; a false negative leaks, so the list errs wide.
var (
	secretSuffixes = []string{"password", "secret", "token", "key", "credentials", "jaas.config", "user.info"}
	secretKeys     = map[string]bool{"aws.secret.access.key": true, "aws.access.key.id": true}
)

// IsSecretKey reports whether a key name marks its value as a secret.
func IsSecretKey(key string) bool {
	k := strings.ToLower(key)
	if secretKeys[k] {
		return true
	}
	for _, s := range secretSuffixes {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	return false
}

// SecretParamNames are the names of URL query parameters and similar
// name=value pairs inside a value that carry a secret. One list serves lint
// (LooksSecret) and the emitter (URLHasLiteralSecret), so the two cannot
// disagree about what is a credential. Names are compared lower-case with
// "_", "-" and "." removed, as a substring, so api_key, apiKey, X-Api-Key and secretId
// all match. It errs wide: a false positive costs a note or a hidden diff
// value, a miss leaks a secret.
var SecretParamNames = []string{
	"password", "passwd", "passphrase", "pwd", "pass", "secret", "token", "apikey", "accesskey",
	"secretkey", "privatekey", "pvtkey", "sig", "signature", "credential", "auth",
}

// IsSecretParamName reports whether a parameter name marks its value as a
// secret, by the rules of SecretParamNames.
func IsSecretParamName(name string) bool {
	n := strings.NewReplacer("_", "", "-", "", ".", "").Replace(strings.ToLower(name))
	for _, s := range SecretParamNames {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

var providerReference = regexp.MustCompile(`^\$\{[^}]*?:[^}]*\}$`)

// HoldsLiteralSecret is the one detector for a secret embedded in a value
// whose key is not secret-typed. Lint (LooksSecret) and the emitter
// (IsLiteralSecret, on every config value) both call it, so they cannot
// disagree. It reads leniently and never needs the value to be a valid or
// translatable URL or DSN. A value is split on commas (a host list), and each
// part is searched for
//   - userinfo: user:pw@host, :pw@host (empty user), and Oracle thin
//     user/pw@host (jdbc:oracle:thin:scott/tiger@//h:1521/svc), and
//   - name=value pairs separated by ? & ; ( ) or white space (query
//     parameters, SQL Server properties, MySQL address=(password=pw)),
//     whose name IsSecretParamName accepts.
//
// A config-provider reference is not a literal. It returns a bool only; the
// value is never returned or logged.
func HoldsLiteralSecret(value string) bool {
	for _, seg := range strings.Split(value, ",") {
		if segmentHoldsSecret(strings.TrimSpace(seg)) {
			return true
		}
	}
	return false
}

func literalValue(v string) bool {
	v = strings.TrimSpace(v)
	if u, err := url.QueryUnescape(v); err == nil {
		v = u
	}
	return v != "" && !providerReference.MatchString(v)
}

func segmentHoldsSecret(seg string) bool {
	if userinfoHoldsSecret(seg) {
		return true
	}
	pieces := strings.FieldsFunc(seg, func(r rune) bool {
		return strings.ContainsRune("?&;() \t\r\n", r)
	})
	for _, pc := range pieces {
		name, v, ok := strings.Cut(pc, "=")
		if !ok {
			continue
		}
		if n, err := url.QueryUnescape(name); err == nil {
			name = n
		}
		if IsSecretParamName(name) && literalValue(v) {
			return true
		}
	}
	return false
}

// userinfoHoldsSecret finds a password before the "@" that ends the credentials.
func userinfoHoldsSecret(seg string) bool {
	if i := strings.Index(seg, "://"); i >= 0 {
		rest := seg[i+3:]
		end := strings.IndexAny(rest, "/?#")
		if end < 0 {
			end = len(rest)
		}
		authority := rest[:end]
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			_, pw, ok := strings.Cut(authority[:at], ":")
			return ok && literalValue(pw)
		}
		return false
	}
	// No "://": Oracle thin, jdbc:oracle:thin:user/password@host.
	if !strings.HasPrefix(strings.ToLower(seg), "jdbc:") {
		return false
	}
	at := strings.Index(seg, "@")
	if at < 0 {
		return false
	}
	cred := seg[:at]
	if c := strings.LastIndex(cred, ":"); c >= 0 {
		cred = cred[c+1:]
	}
	_, pw, ok := strings.Cut(cred, "/")
	return ok && literalValue(pw)
}
