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
	"sort"
	"strings"

	"github.com/conduitio/conduit/pkg/kcmigrate"
)

// Client override rules.
//
// KIP-458 added connector.client.config.override.policy with None, All and
// Principal. KIP-1188 ("New ConnectorClientConfigOverridePolicy with
// allowlist of configurations", https://cwiki.apache.org/confluence/x/2IkvFg,
// verified against the live page on 2026-12-03, last updated 2025-10-24)
// adds the Allowlist policy and its connector.client.config.override.allowlist
// list (default empty: no override allowed), proposes Allowlist as the
// default from the next major release (Kafka 5.0), and deprecates Principal
// with the exact equivalent allowlist
// "sasl.jaas.config,sasl.mechanism,security.protocol". The KIP cites four
// CVEs that rely on client overrides: CVE-2023-25194, CVE-2024-31141,
// CVE-2025-27818 and CVE-2025-27819.
//
// What is not verified: Kafka 5.0 has not shipped, so "Allowlist becomes the
// default" is the KIP's statement, not observed behavior; the rules say "the
// KIP makes Allowlist the default from Kafka 5.0" and never "Kafka 5.0 does".

const (
	policyKey    = "connector.client.config.override.policy"
	allowlistKey = "connector.client.config.override.allowlist"
)

type policy int

const (
	policyUnset policy = iota // no worker file, or the worker does not set it
	policyNone
	policyAll
	policyPrincipal
	policyAllowlist
	policyCustom // a class name that is none of the four built-ins
)

// principalKeys is what the Principal policy allows, and so what the
// equivalent allowlist is, per KIP-1188.
var principalKeys = map[string]bool{"sasl.jaas.config": true, "sasl.mechanism": true, "security.protocol": true}

// overridePrefixes are the connector config prefixes that override a client
// config.
var overridePrefixes = []string{"producer.override.", "consumer.override.", "admin.override."}

// overrideName returns key without its override prefix, or key itself.
func overrideName(key string) string {
	if n, ok := overrideOf(key); ok {
		return n
	}
	return key
}

func overrideOf(key string) (string, bool) {
	for _, p := range overridePrefixes {
		if n, ok := strings.CutPrefix(key, p); ok && n != "" {
			return n, true
		}
	}
	return "", false
}

// workerCtx is what the worker file says about overrides, plus the override
// names every connector of the run uses (the value an allowlist would need).
type workerCtx struct {
	policy    policy
	kv        kcmigrate.KV
	hasKV     bool
	allowlist map[string]bool
	// needed is the sorted union of the allowlist and every override name of
	// every connector in the run.
	needed []string
}

func newWorkerCtx(w *kcmigrate.Worker, connectors []kcmigrate.Connector) *workerCtx {
	ctx := &workerCtx{allowlist: map[string]bool{}}
	if w != nil {
		props := effective(w.Props)
		if kv, ok := props[policyKey]; ok {
			ctx.kv, ctx.hasKV = kv, true
			ctx.policy = parsePolicy(kv.Value.Reveal())
		}
		if kv, ok := props[allowlistKey]; ok {
			for _, n := range strings.Split(kv.Value.Reveal(), ",") {
				if n = strings.TrimSpace(n); n != "" {
					ctx.allowlist[n] = true
				}
			}
		}
	}
	union := map[string]bool{}
	for n := range ctx.allowlist {
		union[n] = true
	}
	for _, c := range connectors {
		for k := range effective(c.Config) {
			if n, ok := overrideOf(k); ok {
				union[n] = true
			}
		}
	}
	for n := range union {
		if KeyShape(n) { // the value is printed in suggestions
			ctx.needed = append(ctx.needed, n)
		}
	}
	sort.Strings(ctx.needed)
	return ctx
}

func (w *workerCtx) policyKV() (kcmigrate.KV, bool) { return w.kv, w.hasKV }

// parsePolicy accepts the short names Kafka documents and the full class
// names (org.apache.kafka.connect.connector.policy.AllConnectorClientConfigOverridePolicy).
func parsePolicy(v string) policy {
	v = strings.ToLower(strings.TrimSpace(v))
	if i := strings.LastIndex(v, "."); i >= 0 {
		v = v[i+1:]
	}
	v = strings.TrimSuffix(v, "connectorclientconfigoverridepolicy")
	switch v {
	case "none":
		return policyNone
	case "all":
		return policyAll
	case "principal":
		return policyPrincipal
	case "allowlist":
		return policyAllowlist
	default:
		return policyCustom
	}
}

// overrides emits at most one policy finding per override key, so one key
// under one worker setting gets the single most specific finding.
func (r *run) overrides(w who, eff cfg) {
	wk := r.worker
	var keys []string
	for k := range eff {
		if _, ok := overrideOf(k); ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	needed := strings.Join(wk.needed, ",")
	for _, k := range keys {
		kv := eff[k]
		n, _ := overrideOf(k)
		kl, nl := r.k(kv), n
		if !KeyShape(k) {
			nl = kl // an unprintable key has no printable name to strip
		}
		add := func(code string, sev Severity, msg, suggestion string) {
			r.addAt(w, code, sev, kv, "/config/", msg, suggestion)
		}
		sensitive := principalKeys[n]
		switch wk.policy {
		case policyNone:
			add(CodeClientOverridePolicy.Reason(), SeverityWarning,
				"the worker's override policy is None, which rejects every client override, so connector validation fails on "+kl,
				"remove "+kl+", or set the worker's connector.client.config.override.policy=Allowlist with connector.client.config.override.allowlist="+needed+" (KIP-1188)")
		case policyPrincipal:
			if !sensitive {
				add(CodeClientOverridePolicy.Reason(), SeverityWarning,
					"the worker's override policy is Principal, which only allows sasl.jaas.config, sasl.mechanism and security.protocol, so connector validation fails on "+kl,
					"remove "+kl+", or set the worker's connector.client.config.override.policy=Allowlist with connector.client.config.override.allowlist="+needed+" (KIP-1188)")
				continue
			}
			add(CodeKIP1188OverrideRisk.Reason(), SeverityWarning,
				kl+" is a security-sensitive client override, the class of override behind the CVEs KIP-1188 cites",
				"keep it in a config provider reference rather than the connector config, and allow it explicitly with the Allowlist policy")
		case policyAllowlist:
			if !wk.allowlist[n] {
				add(CodeKIP1188OverrideRisk.Reason(), SeverityWarning,
					"the worker's Allowlist override policy does not list "+nl+", so connector validation rejects "+kl,
					"add "+nl+" to connector.client.config.override.allowlist (the value needed for the connectors in this run is "+needed+"), or remove "+kl)
				continue
			}
			if sensitive {
				add(CodeKIP1188OverrideRisk.Reason(), SeverityWarning,
					kl+" is a security-sensitive client override, the class of override behind the CVEs KIP-1188 cites",
					"keep the credential in a config provider reference rather than the connector config")
			}
		case policyAll, policyUnset:
			basis := "the worker's override policy is All"
			if wk.policy == policyUnset {
				basis = "no worker file sets the override policy (Apache Kafka's default is All)"
			}
			if sensitive {
				add(CodeKIP1188OverrideRisk.Reason(), SeverityWarning,
					kl+" is a security-sensitive client override, the class of override behind the CVEs KIP-1188 cites, and "+basis+", so anything can override anything; KIP-1188 makes Allowlist the default from Kafka 5.0",
					"set connector.client.config.override.policy=Allowlist with connector.client.config.override.allowlist="+needed+" now; when migrating to Conduit the override is translated and the risk is gone")
				continue
			}
			add(CodeKIP1188OverrideRisk.Reason(), SeverityInfo,
				"works today because "+basis+", but KIP-1188 makes Allowlist the default from Kafka 5.0, where "+kl+" fails validation unless it is allowlisted",
				"set connector.client.config.override.policy=Allowlist with connector.client.config.override.allowlist="+needed+" before upgrading; when migrating to Conduit the override is translated and the risk is gone")
		case policyCustom:
			// A custom policy class decides for itself; nothing to say.
		}
	}
}
