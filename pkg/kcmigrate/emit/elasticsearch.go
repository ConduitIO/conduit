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

package emit

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/conduitio/conduit/pkg/foundation/cerrors"
	"github.com/conduitio/conduit/pkg/kcmigrate"
	"github.com/conduitio/conduit/pkg/kcmigrate/rules"
)

// Emit kinds and the finisher of the Elasticsearch sink family. The target is
// ConduitIO/conduit-connector-elasticsearch (plugin "elasticsearch", v0.6.1
// when these rules were written), whose destination takes the cluster as one
// host setting, the credentials as the separate username and password
// settings (they are client options, never part of the host URL:
// internal/elasticsearch/v*/client.go sets Addresses and Username apart), and a
// version setting that has no Kafka Connect counterpart.
const (
	// KindESHost writes connection.url as the destination's host, after the
	// central check of RefuseESConnectionPart. A list of URLs, a URL carrying
	// credentials, a query, a fragment or a path is refused, never passed
	// through.
	KindESHost = "es-host"
	// KindESLogin writes connection.username (part username) or
	// connection.password (part password) as the destination's setting of the
	// same name, after the central check. The password becomes a ${VAR}
	// reference.
	KindESLogin = "es-login"
	// KindDurationMS writes a number of milliseconds as a duration setting
	// ("5" as "5ms"). Arguments: side and name. Rule data restricts the value
	// to digits.
	KindDurationMS = "duration-ms"

	// FinishESSink writes the destination's version setting as a variable and
	// returns the blocking kc.setting_required note that says why.
	FinishESSink = "elasticsearch-sink"
)

// Connection parts RefuseESConnectionPart knows.
const (
	ESPartURL      = "url"
	ESPartUsername = "username"
	ESPartPassword = "password"
)

var (
	// esHostname is a DNS name or an IPv4 address: no character that can end
	// a host early or start userinfo, a path, a query or a port.
	esHostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)
	// esIPv6 is a bracketed IPv6 literal without a zone.
	esIPv6 = regexp.MustCompile(`^\[[0-9A-Fa-f:.]+\]$`)
	// esPort is a port number (range checked in code).
	esPort = regexp.MustCompile(`^[0-9]{1,5}$`)
)

// RefuseESConnectionPart is the one place a credential-derived or
// URL-derived value of the Elasticsearch sink is checked, for the parts url,
// username and password. It returns the reason the value is refused, or ""
// and, for ESPartURL, the URL to write: rebuilt with net/url from the parsed
// scheme and host only, so what is written is exactly what was checked. The
// value is trimmed of surrounding whitespace first, as Kafka Connect trims it.
//
// url: a connection.url is one URL, http or https (a URL with no scheme is
// http, as the Confluent connector reads it), whose host is a DNS name, an
// IPv4 address or a bracketed IPv6 literal, with an optional port and no path
// but "/". Refused: a list, whitespace or control characters, userinfo (the
// Confluent connector drops it and never authenticates with it, so
// translating it would invent a login; a literal credential in the URL is
// also a secret in the input), a query, a fragment (an empty one too), a
// backslash, a percent escape, or any other path.
//
// username: whitespace and control characters, and the colon that Basic
// authentication cannot carry, are refused. The username is written as its own
// setting, never joined into a URL, so characters such as @ and % are
// legitimate in it and cannot change the host.
//
// password: control characters are refused. The value is replaced by a
// variable reference and never joined into a URL either.
func RefuseESConnectionPart(part, value string) (rebuilt, reason string) {
	value = strings.TrimSpace(value)
	switch part {
	case ESPartPassword:
		if i := strings.IndexFunc(value, unicode.IsControl); i >= 0 {
			return "", "the password contains a control character, which no login carries"
		}
		return value, ""
	case ESPartUsername:
		if strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
			return "", "the username contains whitespace or a control character"
		}
		if strings.Contains(value, ":") {
			return "", "the username contains a colon, which HTTP Basic authentication cannot carry"
		}
		return value, ""
	case ESPartURL:
		return refuseESURL(value)
	}
	return "", "unknown connection part " + part
}

// refuseESRawURL checks the raw text of a URL before it is parsed: url.Parse
// drops an empty fragment and splits userinfo off, and the point is that none
// of them reaches the host. It returns the reason, or "".
func refuseESRawURL(value string) string {
	switch {
	case value == "":
		return "connection.url is empty"
	case strings.Contains(value, ","):
		return "connection.url lists several URLs; the elasticsearch destination takes one host"
	case strings.IndexFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0:
		return "the URL contains whitespace or a control character"
	case strings.Contains(value, "@"):
		return "the URL carries credentials (user:password@host); the Confluent connector ignores them and authenticates only with connection.username and connection.password"
	case strings.ContainsAny(value, "?#"):
		return "the URL carries a query or a fragment"
	case strings.Contains(value, `\`):
		return "the URL contains a backslash"
	case strings.Contains(value, "%"):
		return "the URL contains a percent escape"
	}
	return ""
}

// validESHost: a DNS name, an IPv4 address or a bracket-less IPv6 literal.
func validESHost(host string) bool {
	if esHostname.MatchString(host) {
		return true
	}
	return strings.Contains(host, ":") && esIPv6.MatchString("["+host+"]")
}

func validESPort(port string) bool {
	n, err := strconv.Atoi(port)
	return esPort.MatchString(port) && err == nil && n >= 1 && n <= 65535
}

func refuseESURL(value string) (rebuilt, reason string) {
	if reason := refuseESRawURL(value); reason != "" {
		return "", reason
	}
	raw := value
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw // a URL with no protocol is treated as http
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "the URL does not parse"
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "the URL scheme is " + strconv.Quote(u.Scheme) + ", not http or https"
	}
	if u.User != nil || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return "", "the URL has userinfo, an opaque part or a path; the destination takes a scheme, host and port"
	}
	host, port := u.Hostname(), u.Port()
	if !validESHost(host) {
		return "", "the URL host is not a DNS name, an IPv4 address or an IPv6 literal"
	}
	if port != "" && !validESPort(port) {
		return "", "the URL port is not a number from 1 to 65535"
	}
	// Rebuilt from the checked parts: what is written is what was checked.
	hostPort := host
	if strings.Contains(host, ":") {
		hostPort = "[" + host + "]"
	}
	if port != "" {
		hostPort += ":" + port
	}
	out := url.URL{Scheme: scheme, Host: hostPort}
	return out.String(), ""
}

// esHost writes connection.url as the destination's host. A whole
// config-provider reference becomes a variable (its content cannot be checked
// offline); one embedded in other text is refused.
func esHost(p *Plan, d *rules.Decision) error {
	raw := strings.TrimSpace(d.KV.Value.Reveal())
	if rules.IsReference(raw) {
		if !wholeReference.MatchString(raw) {
			blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(),
				"connection.url mixes a config-provider reference with other text, so the host it names cannot be checked.",
				"Make the whole value one reference, or write the URL literally, then re-run.")
			return nil
		}
		ref, env := p.secretRef(d)
		return set(p, d, SideDestination, "host", ref, env)
	}
	rebuilt, reason := RefuseESConnectionPart(ESPartURL, raw)
	if reason != "" {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(), "connection.url is not written: "+reason+".",
			"Set connection.url to one http or https URL with a host and an optional port, put credentials in connection.username and connection.password, then re-run.")
		return nil
	}
	return set(p, d, SideDestination, "host", Literal(rebuilt), "")
}

// esLogin writes the username or the password.
func esLogin(p *Plan, d *rules.Decision) error {
	part := d.Emit.Args["part"]
	if part != ESPartUsername && part != ESPartPassword {
		return cerrors.Errorf("key %s: es-login part %q is not username or password", d.KV.Key, part)
	}
	raw := strings.TrimSpace(d.KV.Value.Reveal())
	if raw == "" {
		return nil // Kafka Connect authenticates only when both are set; nothing to write
	}
	if part == ESPartPassword || rules.IsReference(raw) {
		if !rules.IsReference(raw) {
			if _, reason := RefuseESConnectionPart(part, raw); reason != "" {
				blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(), d.KV.Key+" is not written: "+reason+".", "Change the value, or keep this connector on Kafka Connect, then re-run.")
				return nil
			}
		}
		ref, env := p.secretRef(d)
		return set(p, d, SideDestination, part, ref, env)
	}
	rebuilt, reason := RefuseESConnectionPart(part, raw)
	if reason != "" {
		blockEntry(d, kcmigrate.CodeKeyUnsupported.Reason(), d.KV.Key+" is not written: "+reason+".", "Change the username, or keep this connector on Kafka Connect, then re-run.")
		return nil
	}
	return set(p, d, SideDestination, part, Literal(rebuilt), "")
}

// durationMS writes the value, milliseconds, as a Go duration.
func durationMS(p *Plan, d *rules.Decision) error {
	side, name := d.Emit.Args["side"], d.Emit.Args["name"]
	if name == "" {
		return cerrors.Errorf("key %s: emit kind %s needs a name", d.KV.Key, KindDurationMS)
	}
	v := strings.TrimSpace(d.KV.Value.Reveal())
	if _, err := strconv.ParseUint(v, 10, 63); err != nil {
		return cerrors.Errorf("key %s: rule data let a value that is not a number reach %s: %w", d.KV.Key, KindDurationMS, err)
	}
	return set(p, d, side, name, Literal(v+"ms"), "")
}

// esSink writes the destination's required version setting as a variable:
// the Confluent connector reads the server's version from the cluster, the
// elasticsearch destination must be told it (5, 6, 7 or 8), and migrate never
// probes the cluster.
func esSink(p *Plan, _ rules.Action) ([]kcmigrate.Note, error) {
	var notes []kcmigrate.Note
	// Invariant 6 (no silent change): elastic.security.protocol=SSL makes the
	// Confluent connector use TLS whatever the scheme, so an http host would
	// be a downgrade to plaintext. The host is taken back (the finisher runs
	// after every key, when the whole config is known) and a variable stands
	// in for it.
	if v := strings.TrimSpace(p.config["elastic.security.protocol"]); strings.EqualFold(v, "SSL") {
		if host, ok := p.Setting(SideDestination, "host"); ok && strings.HasPrefix(host, "http://") {
			p.claim(SideDestination, "host", "connection.url")
			notes = append(notes, kcmigrate.Note{
				Code: kcmigrate.CodeKeyConflict.Reason(), Blocking: true, Rule: FinishESSink + "/ssl-scheme",
				Reason: "elastic.security.protocol is SSL, so Kafka Connect connects over TLS, but connection.url is not https: the pipeline would send in plaintext what Kafka Connect sent over TLS. The host is not written.",
				Fix:    "Use an https URL in connection.url (or fill the host variable with one), then re-run.",
			})
		}
	}
	name := strings.Trim(envUnsafe.ReplaceAllString("KC_"+strings.ToUpper(p.ID+"_ES_VERSION"), "_"), "_")
	env := p.envs.claim(name, p.ID+"\x00es version")
	if _, _, err := p.Set(SideDestination, "version", Ref(env), "(elasticsearch version)"); err != nil && !isConflict(err) {
		return nil, cerrors.Errorf(FinishESSink+": %w", err)
	}
	p.secrets = append(p.secrets, Secret{Env: env, Connector: p.ID, Key: "version", Origin: "required by the elasticsearch destination: the major version of the Elasticsearch cluster (5, 6, 7 or 8)"})
	return append(notes, kcmigrate.Note{
		Code: kcmigrate.CodeSettingRequired.Reason(), Blocking: true, Rule: FinishESSink + "/version",
		Reason: "The elasticsearch destination requires version (5, 6, 7 or 8), and no Kafka Connect key says it: the Confluent connector asks the cluster. migrate never connects to the cluster, so the pipeline references ${" + env + "}.",
		Fix:    "Set " + env + " to the major version of the Elasticsearch cluster (see secrets.env.template).",
	}), nil
}
