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

// SecretParamNames are the long, unambiguous words that mark a parameter name
// as a secret wherever they appear in it: they are matched as a substring of
// the name lower-cased with "_", "-" and "." removed, so api_key, apiKey,
// X-Api-Key, secretId and OAuthPvtKey all match.
//
// ShortSecretParamNames are too short to match inside other words ("authSource"
// is not a credential, nor are "signal" or "passive"): they match only as the
// whole name after the same normalization, or as a suffix delimited by "_",
// "-" or "." (x_sig, db.auth). One pair of lists serves lint (LooksSecret)
// and the emitter (IsLiteralSecret), so the two cannot disagree. Gaps in this
// heuristic are tracked in the follow-up issue linked from #3587.
var (
	SecretParamNames = []string{
		"password", "passwd", "passphrase", "secret", "token", "apikey", "accesskey",
		"privatekey", "pvtkey", "credential", "authorization", "signature",
	}
	ShortSecretParamNames = []string{"pw", "pwd", "pass", "auth", "sig"}
)

// IsSecretParamName reports whether a parameter name marks its value as a
// secret, by the rules of SecretParamNames and ShortSecretParamNames.
func IsSecretParamName(name string) bool {
	lower := strings.ToLower(name)
	n := strings.NewReplacer("_", "", "-", "", ".", "").Replace(lower)
	for _, s := range SecretParamNames {
		if strings.Contains(n, s) {
			return true
		}
	}
	for _, s := range ShortSecretParamNames {
		if n == s || strings.HasSuffix(lower, "_"+s) || strings.HasSuffix(lower, "-"+s) || strings.HasSuffix(lower, "."+s) {
			return true
		}
	}
	return false
}

var (
	providerReference = regexp.MustCompile(`^\$\{[^}]*?:[^}]*\}$`)
	// pairPattern reads name=value, name = value, name: value, "name": "value"
	// and 'name':'value'. The value is quoted, brace-quoted (SQL Server) or runs
	// to a delimiter of URLs and property lists.
	pairPattern  = regexp.MustCompile(`["']?([A-Za-z0-9_.%-]+)["']?\s*[:=]\s*("[^"]*"|'[^']*'|\{[^}]*\}|[^\s&;,()?"'{}][^\s&;,()?"']*)`)
	oraclePrefix = regexp.MustCompile(`(?i)^jdbc:oracle:[a-z0-9]+:`)
)

// HoldsLiteralSecret is the one detector for a secret embedded in a value
// whose key is not secret-typed. Lint (LooksSecret) and the emitter
// (IsLiteralSecret, on every config value) both call it. It reads leniently and
// never needs the value to be a valid or translatable URL, DSN or document. It
// looks for
//   - userinfo in every comma-separated part: user:pw@host, :pw@host, a raw
//     / ? # inside the password (the last @ before the host wins), Go MySQL
//     user:pw@tcp(host)/db, and Oracle thin user/pw@host;
//   - name/value pairs in any of the forms of pairPattern (query parameters,
//     SQL Server and DB2 properties, MySQL address=(password=pw), YAML, JSON
//     key files such as a GCP service account) whose name IsSecretParamName
//     accepts.
//
// A config-provider reference is not a literal. It returns a bool only; the
// value is never returned or logged.
func HoldsLiteralSecret(value string) bool {
	for _, seg := range strings.Split(value, ",") {
		if userinfoHoldsSecret(strings.TrimSpace(seg)) {
			return true
		}
	}
	for _, m := range pairPattern.FindAllStringSubmatch(value, -1) {
		name := m[1]
		if n, err := url.QueryUnescape(name); err == nil {
			name = n
		}
		if IsSecretParamName(name) && literalValue(m[2]) {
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
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		v = strings.TrimSpace(v[1 : len(v)-1])
	}
	return v != "" && !providerReference.MatchString(v)
}

// userinfoHoldsSecret finds a password before the "@" that ends the credentials.
func userinfoHoldsSecret(seg string) bool {
	if i := strings.Index(seg, "://"); i >= 0 {
		rest := seg[i+3:]
		at := strings.LastIndex(rest, "@")
		if at < 0 {
			return false
		}
		cred := rest[:at]
		if strings.ContainsAny(cred, "=&") {
			// The @ sits in a query or path (?email=a@b): only the authority counts.
			end := strings.IndexAny(rest, "/?#")
			if end < 0 {
				end = len(rest)
			}
			at = strings.LastIndex(rest[:end], "@")
			if at < 0 {
				return false
			}
			cred = rest[:at]
		}
		user, pw, ok := strings.Cut(cred, ":")
		return ok && !strings.ContainsAny(user, "/?#@") && literalValue(pw)
	}
	// Go MySQL driver: user:pw@tcp(host:3306)/db, user:pw@unix(/path)/db.
	for _, proto := range []string{"@tcp(", "@unix("} {
		if at := strings.LastIndex(seg, proto); at >= 0 {
			user, pw, ok := strings.Cut(seg[:at], ":")
			return ok && !strings.ContainsAny(user, "/?#@ ") && literalValue(pw)
		}
	}
	// Oracle thin: jdbc:oracle:thin:user/password@host. The password may hold
	// : or /, so the credentials run to the last @ (or the @// of an easy-connect url).
	if loc := oraclePrefix.FindStringIndex(seg); loc != nil {
		rest := seg[loc[1]:]
		at := strings.Index(rest, "@//")
		if at < 0 {
			at = strings.LastIndex(rest, "@")
		}
		if at < 0 {
			return false
		}
		_, pw, ok := strings.Cut(rest[:at], "/")
		return ok && literalValue(pw)
	}
	return false
}
