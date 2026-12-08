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

package generate

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/conduitio/conduit/pkg/foundation/log"
	"github.com/conduitio/conduit/pkg/provisioning/config"
	yamlparser "github.com/conduitio/conduit/pkg/provisioning/config/yaml"
	"golang.org/x/text/unicode/norm"
)

// generate produces plain connector-to-connector pipelines only.
//
// The semantic checker cannot prove that a removal, mask, rename or filter was
// applied to the right field or with the right condition: it checks connector
// roles and capability tags (a field.exclude of ANY field satisfies "remove
// the ssn"), and a request with no processors at all passes. A generated
// pipeline that silently keeps the data the user asked to protect is an
// exposure, and no word list over natural language can find every way of
// asking: synonyms, leetspeak, ROT13, "per our policy doc", and above all
// ordinary adjectives and quantifiers ("archived customers", "the top 10",
// "table first10"), which select a subset while looking neutral. A vocabulary
// that admits any noun or adjective admits a selector. So both checks are
// allowlists, which fail closed by construction:
//
//  1. Input: a request is refused unless it is exactly
//
//     <verb> [all] [<noun>] from <connector> [<name>] to <connector> [<name>]
//
//     with a verb from verbs, a noun from nouns, a connector from the catalog
//     (or an alias of one), and an optional name that is "<kind> <ident>". A modifier before the noun, a trailing clause or any
//     extra token fails the match. The matcher cannot be widened by adding
//     words: it has no open vocabulary at all, only these closed sets and the
//     one identifier slot, which plainIdentifier checks.
//  2. Output: a generated pipeline may contain only the processors in
//     allowedProcessors (unwrap and json/avro encode and decode); any other
//     processor, builtin or standalone, is refused.
//
// Both over-refuse on purpose ("drop duplicates", "only orders over 100", "copy
// archived customers", any summary or webhook step, "read from X and write to
// Y"). That is the accepted trade for a Preview command: a false refusal costs
// one rephrased request or one hand-written processor, a false pass leaks a
// record field or copies everything when the user asked for a subset. There is
// no opt-in flag. The refusals are removed when verification is structural
// (#3589).

// verbs, nouns and nameKinds are the closed sets of the grammar. A word added
// here must not select, limit, sample, condition, rename or reshape records in
// any sentence; sensitive_vocab_test.go pins a deny-list of such words.
var (
	verbs     = wordSet("copy", "move", "sync", "send", "stream", "replicate", "archive", "backup")
	nouns     = wordSet("data", "records", "rows", "events", "messages", "objects", "files", "changes")
	nameKinds = wordSet("table", "topic", "bucket", "collection", "index", "queue", "file", "path")
)

// nameShapingWords are the whole parts of a name (split on "_", "-", ".",
// digits and camelCase) that make the name an instruction rather than a name.
// It guards the name slot ONLY: the rest of the request is matched against the
// closed sets above, so none of these words can reach it anyway.
var nameShapingWords = wordSet(
	"top", "first", "last", "latest", "newest", "oldest", "newer", "older", "recent", "recently", "where", "when",
	"while", "only", "just", "except", "than", "over", "under", "above", "below", "between", "since", "until",
	"before", "after", "limit", "limited", "sample", "sampled", "some", "any", "few", "several", "many", "most",
	"half", "dozen", "couple", "pair", "single", "double", "triple", "once", "twice", "distinct", "unique", "filter",
	"filtered", "mask", "masked", "redact", "redacted", "drop", "dropped", "remove", "removed", "live", "active",
	"inactive", "new", "archived", "archive", "published", "publish", "test", "testing", "local", "synthetic", "fake",
	"if", "unless", "daily", "weekly", "hourly", "today", "yesterday", "zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten", "eleven", "twelve",
	"thirteen", "fourteen", "fifteen", "sixteen", "seventeen", "eighteen", "nineteen", "twenty", "thirty", "forty",
	"fifty", "sixty", "seventy", "eighty", "ninety", "hundred", "thousand", "million", "billion", "second", "third",
	"fourth", "fifth", "sixth", "seventh", "eighth", "ninth", "tenth", "not", "non", "no", "without", "exclude",
	"select", "skip", "ignore", "random", "pending", "open", "closed", "deleted", "failed", "changed", "updated",
)

// nameShapingStems are the longer of those words, matched anywhere in the
// lower-cased name so that "latestten" and "orderswhere" do not slip through
// without a separator. Short words are not stems: "top" is in "topic".
var nameShapingStems = []string{
	"latest", "newest", "oldest", "recent", "where", "limit", "sample", "filter", "distinct", "hundred", "thousand",
	"million", "dozen", "first", "older", "newer", "archiv", "publish", "except", "without", "active",
}

// connectorWords returns the names a request may use for a connector: the catalog
// names and the aliases that resolve to one of them.
func connectorWords(connectors []string) map[string]bool {
	known := wordSet(connectors...)
	for alias, canonical := range connectorAliases {
		if known[canonical] {
			known[alias] = true
		}
	}
	return known
}

// wordRedact is shared with the capability phrases' spelling.
const wordRedact = "redact"

// protectiveStems is the closed list of protective and transforming words an
// identifier may not contain (checked as a substring of the whole lower-cased name
// and of its letters alone). It is defence in depth for the slot, not the
// primary check: the primary check is that no processor survives the backstop
// and that every success says no masking, filtering or transformation was
// applied. Short words ("no", "not", "key", "wo", ...) are matched as whole
// parts, the rest as substrings.
var protectiveStems = []string{
	capMask, wordRedact, "remov", "drop", "exclud", "strip", "delet", "omit", "hash", "encrypt", "decrypt", "anonym",
	"pseudonym", "obfuscat", "scrub", "tokeni", "hid", "censor", "saniti", "blank", "null", "zero", "wip", "eras",
	"purg", "truncat", "suppress", "skip", "ignor", "discard", "clear", "unset", "overwrit", "replac", "protect",
	procFilter, "renam", "convert", "transform", "ditch", "toss", "nuke", "kill", "cut", "trim",
	"chop", "scrambl", "shuffl", "fake", "random", "substitut", "swap", "rewrit", "without", "except", "only",
	"keep", "select", "pii", "ssn", "mail", "passw", "phone", "card", "credit", "secret", "token",
	"privat", "sensitiv", "confidential", "salar", "iban", "gdpr", "hipaa", "pci", "lgpd", "pipeda",
	"encod", "decod", "unwrap", "clean", "modif", "dedup", "mutat", "prune", "noise",
	"m4sk", "msk", "dact", "sans", "minus", "anon", "email", "pseudo", "obscur", "blur", "veil", "deid",
	"hidden",
}

// protectiveExact are short words matched whole.
var protectiveExact = wordSet("no", "not", "key", "keys", "off", "out", "ip", "dob", "cc", "tin", "ein", "wo", "ss", "sk", "set", "lose", "lost",
	"safe", "fix", "edit", "patch", "limit", "sample", "unique", "mix", "alter", "change", "map", "project")

// protectiveName reports whether a name carries a protective or transforming
// word anywhere: a stem appears in the lower-cased name or in its letters
// alone (so "m4sk" is "msk" and "ss_n" is "ssn"), or a short word is a whole
// part of the name split on underscores, digits and camelCase.
func protectiveName(raw string) bool {
	lower := strings.ToLower(raw)
	var letters strings.Builder
	for _, r := range lower {
		if r >= 'a' && r <= 'z' {
			letters.WriteRune(r)
		}
	}
	compact := letters.String()
	for _, st := range protectiveStems {
		if strings.Contains(lower, st) || strings.Contains(compact, st) {
			return true
		}
	}
	for _, part := range splitIdentifier([]rune(raw)) {
		if protectiveExact[part] {
			return true
		}
	}
	return false
}

// allowedProcessors is the closed set of processors a generated pipeline may
// contain, by bare name; the pipeline must reference each as builtin:<name>.
// They change the format of a record, not which fields or rows it has, but
// each of them can take a field or condition setting that would select
// something, so the backstop also refuses a processor with either.
var allowedProcessors = wordSet(
	"unwrap.debezium", "unwrap.kafkaconnect", "unwrap.opencdc",
	procJSONEncode, "json.decode", "avro.encode", "avro.decode",
)

func wordSet(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// splitIdentifier splits on non-letters and camelCase boundaries and
// lower-cases every part.
func splitIdentifier(rs []rune) []string {
	var parts []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range rs {
		if !unicode.IsLetter(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && len(cur) > 0 {
			prev := cur[len(cur)-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if unicode.IsLower(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return parts
}

// identRE is what a name may look like: letters, digits, "_", "-" and "." with
// a letter first and an alphanumeric last, so it cannot be a path, a URL, a
// host with a port or a sentence joined with separators.
var identRE = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)

// plainIdentifier reports whether raw can be the name of a table, topic or
// bucket: it matches identRE, has no digit (a number in a name is the
// "top_10_orders" instruction), and no part of it, split on separators and
// camelCase, is a protective, transforming, number or quantifier word.
func plainIdentifier(raw string) bool {
	if !identRE.MatchString(raw) || strings.ContainsAny(raw, "0123456789") || protectiveName(raw) {
		return false
	}
	lower := strings.ToLower(raw)
	for _, st := range nameShapingStems {
		if strings.Contains(lower, st) {
			return false
		}
	}
	for _, part := range splitIdentifier([]rune(raw)) {
		if nameShapingWords[part] {
			return false
		}
	}
	return true
}

// grammarWord reports whether w is one of the fixed words of the grammar: none may be a bare name.
func grammarWord(w string, conn map[string]bool) bool {
	return verbs[w] || nouns[w] || nameKinds[w] || conn[w] || w == "all" || w == "from" || w == "to"
}

// nameSlot reports whether toks, the tokens between a connector and the next
// part of the request, are a valid optional name: nothing or "<kind> <ident>".
//
// A bare identifier ("from postgres orders") is NOT accepted. Any single word
// is a valid identifier, so a bare slot admits "yesterday", "daily", "weekly",
// "pending", "entferne" and every other selector or instruction in one word;
// the kind word is what makes the next token a name.
func nameSlot(toks []string, conn map[string]bool) bool {
	switch len(toks) {
	case 0:
		return true
	case 2:
		return nameKinds[strings.ToLower(toks[0])] && plainIdentifier(toks[1]) &&
			!conn[strings.ToLower(toks[1])] && !slices.Contains([]string{"from", "to", "all"}, strings.ToLower(toks[1]))
	}
	return false
}

// mismatch returns the tokens of prompt that do not fit the one accepted
// shape, in order, and whether the prompt contains a non-ASCII character or a
// control character after NFKC. A nil result means the prompt is exactly
//
//	<verb> [all] [<noun>] from <connector> [<name>] to <connector> [<name>]
//
// connectors are the built-in connector names (CatalogNames); their aliases
// come from connectorAliases. Matching is case-insensitive, and one trailing
// full stop is ignored. When every token is a grammar word but the order is
// wrong, the result names the first token out of place.
func mismatch(prompt string, connectors []string) (unexpected []string, nonASCII bool) {
	conn := connectorWords(connectors)
	text := norm.NFKC.String(prompt)
	for _, r := range text {
		if r > unicode.MaxASCII || (unicode.IsControl(r) && !unicode.IsSpace(r)) {
			nonASCII = true
		}
	}
	toks := strings.Fields(text)
	if n := len(toks); n > 0 && len(toks[n-1]) > 1 && strings.HasSuffix(toks[n-1], ".") {
		toks[n-1] = strings.TrimSuffix(toks[n-1], ".")
	}
	if nonASCII {
		return nil, true
	}
	if shapeMatches(toks, conn) {
		return nil, false
	}
	for _, t := range toks {
		if !grammarWord(strings.ToLower(t), conn) && !slices.Contains(unexpected, t) {
			unexpected = append(unexpected, strings.ToLower(t))
		}
	}
	if len(unexpected) == 0 {
		unexpected = []string{"the order of the words"}
	}
	return unexpected, false
}

// shapeMatches reports whether toks are exactly the accepted shape.
func shapeMatches(toks []string, conn map[string]bool) bool {
	low := make([]string, len(toks))
	for i, t := range toks {
		low[i] = strings.ToLower(t)
	}
	i := 0
	if i >= len(toks) || !verbs[low[i]] {
		return false
	}
	i++
	if i < len(toks) && low[i] == "all" {
		i++
	}
	if i < len(toks) && nouns[low[i]] {
		i++
	}
	if i+1 >= len(toks) || low[i] != "from" || !conn[low[i+1]] {
		return false
	}
	i += 2
	to := slices.Index(low[i:], "to")
	if to < 0 || !nameSlot(toks[i:i+to], conn) {
		return false
	}
	i += to + 1
	return i < len(toks) && conn[low[i]] && nameSlot(toks[i+1:], conn)
}

// maxListedUnknown caps how many unexpected words an error message lists.
const maxListedUnknown = 8

// acceptedShape is the one request form generate accepts, for messages.
const acceptedShape = "<verb> [all] [<noun>] from <connector> [<name>] to <connector> [<name>]"

// SensitiveRefusal returns why prompt must be refused before any provider
// call, or "" when it is exactly the accepted shape. connectors are the
// built-in connector names of the catalog in use.
func SensitiveRefusal(prompt string, connectors []string) string {
	unexpected, nonASCII := mismatch(prompt, connectors)
	if nonASCII {
		return "the request contains non-English text; only English prompts are supported for now. generate currently only produces plain connector-to-connector pipelines, because it cannot verify a request to remove, mask, filter or otherwise shape data"
	}
	if len(unexpected) == 0 {
		return ""
	}
	listed := unexpected
	if len(listed) > maxListedUnknown {
		listed = listed[:maxListedUnknown]
	}
	for i, w := range listed {
		if len(w) > 32 {
			listed[i] = w[:32]
		}
	}
	return fmt.Sprintf("generate currently only produces plain connector-to-connector pipelines: it cannot verify a request to remove, mask, filter or otherwise shape data, so it refuses any request that is not exactly \"%s\" (not understood: %s). Only English prompts are supported",
		acceptedShape, strings.Join(listed, ", "))
}

// builtinPrefix qualifies a processor reference as the built-in one. An
// unprefixed name resolves standalone-first at run time
// (pkg/plugin/processor/service.go, PluginTypeAny), so a standalone processor
// can shadow it; "builtin:" cannot be shadowed.
const builtinPrefix = "builtin:"

var unprefixedProcessorRE = func() *regexp.Regexp {
	names := make([]string, 0, len(allowedProcessors))
	for n := range allowedProcessors {
		names = append(names, regexp.QuoteMeta(n))
	}
	slices.Sort(names)
	return regexp.MustCompile(`(?m)^(\s*(?:-\s+)?(?:plugin|type):\s*)["']?(` + strings.Join(names, "|") + `)["']?([ \t]*(?:#.*)?)$`)
}()

// PrefixBuiltinProcessors rewrites every unprefixed reference to an allowlisted
// processor to its builtin: form, so the written file always runs the built-in
// one. Models usually emit the bare name.
func PrefixBuiltinProcessors(candidate string) string {
	return unprefixedProcessorRE.ReplaceAllString(candidate, "${1}"+builtinPrefix+"${2}${3}")
}

// settingRule constrains the value of an allowed connector setting.
type settingRule int

const (
	// anyValue accepts any value without a template.
	anyValue settingRule = iota
	// envRef accepts only a ${ENV} reference: a credential never appears in the
	// generated file.
	envRef
	// jsonOnly accepts exactly "json", which writes each whole OpenCDC record
	// as one JSON object per line.
	jsonOnly
)

var envRefRE = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)

// connectorSettings is the closed, minimal allowlist of connector settings, per
// built-in connector and role: connection and location keys only (URL, servers,
// tables, topics, bucket, region, path, prefix) and credentials as ${ENV}
// references. Everything else is refused: every sdk.* key; anything that picks
// which records are read (snapshot mode, consumer group, offsets, starting
// position, filters); anything about delivery, acks, batching, retries or
// compression; record format, key and partitioning settings; templates; and
// the generator's format, burst and record count, so the generator can only
// produce its default shape. A setting whose value contains a template
// ("{{") is refused as well, because it evaluates against the record.
// Connector setting keys that several roles share.
const (
	keyTLS            = "tls.enabled"
	keyPrefix         = "prefix"
	keyPath           = "path"
	keyURL            = "url"
	keyTable          = "table"
	keySaslMechanism  = "saslMechanism"
	keySaslPassword   = "saslPassword"
	keyAWSBucket      = "aws.bucket"
	keyServers        = "servers"
	keySaslUsername   = "saslUsername"
	keyAWSRegion      = "aws.region"
	keyAWSSecretKey   = "aws.secretAccessKey"
	keyAWSAccessKeyID = "aws.accessKeyId"
)

var connectorSettings = map[string]map[string]map[string]settingRule{
	connFile: {
		roleSource:      {keyPath: anyValue},
		roleDestination: {keyPath: anyValue},
	},
	connGenerator: {
		roleSource: {},
	},
	connKafka: {
		roleSource:      withRules(kafkaConnection, map[string]settingRule{"topics": anyValue}),
		roleDestination: withRules(kafkaConnection, map[string]settingRule{"topic": anyValue}),
	},
	connLog: {
		roleDestination: {},
	},
	connPostgres: {
		roleSource:      {keyURL: anyValue, "tables": anyValue},
		roleDestination: {keyURL: anyValue, keyTable: anyValue},
	},
	connS3: {
		roleSource:      s3Location,
		roleDestination: withRules(s3Location, map[string]settingRule{"format": jsonOnly}),
	},
}

// kafkaConnection and s3Location are the connection and location settings the
// kafka and s3 roles share.
var (
	kafkaConnection = map[string]settingRule{
		keyServers: anyValue, keySaslMechanism: anyValue, keyTLS: anyValue,
		keySaslUsername: envRef, keySaslPassword: envRef,
	}
	s3Location = map[string]settingRule{
		keyAWSBucket: anyValue, keyAWSRegion: anyValue, keyPrefix: anyValue,
		keyAWSAccessKeyID: envRef, keyAWSSecretKey: envRef,
	}
)

// withRules returns a copy of base with extra added.
func withRules(base, extra map[string]settingRule) map[string]settingRule {
	out := make(map[string]settingRule, len(base)+len(extra))
	maps.Copy(out, base)
	maps.Copy(out, extra)
	return out
}

// AllowedConnectorSettings returns the allowlist as sorted key names per
// connector and role, so a test can pin it and any addition shows up as a diff.
func AllowedConnectorSettings() map[string]map[string][]string {
	out := map[string]map[string][]string{}
	for conn, roles := range connectorSettings {
		out[conn] = map[string][]string{}
		for role, keys := range roles {
			names := make([]string, 0, len(keys))
			for k := range keys {
				names = append(names, k)
			}
			slices.Sort(names)
			out[conn][role] = names
		}
	}
	return out
}

func settingAllowed(allowed map[string]settingRule, key, value string) bool {
	rule, ok := allowed[key]
	if !ok || strings.HasPrefix(key, "sdk.") || strings.Contains(value, "{{") {
		return false
	}
	switch rule {
	case envRef:
		return envRefRE.MatchString(strings.TrimSpace(value))
	case jsonOnly:
		return strings.TrimSpace(value) == "json"
	case anyValue:
		return true
	}
	return false
}

// UnverifiableProcessors is the output-side backstop. It returns a description
// of everything in candidate generate cannot vouch for, so that an empty result
// is what makes "every record is copied unchanged" true:
//
//   - a processor, at pipeline or connector level, that is not exactly
//     "builtin:<name>" for a name in allowedProcessors (any other builtin, any
//     standalone processor, any unprefixed name), or an allowed processor with
//     a condition or a field setting;
//   - a connector that is not a built-in one this package knows, or one of its
//     settings outside connectorSettings (every sdk.* key, record format and
//     partitioning settings, templates) or whose value is a template;
//   - any dead-letter-queue block.
//
// An unparseable candidate returns nothing: it has not passed validate, so it
// is never returned to the caller.
func UnverifiableProcessors(ctx context.Context, candidate string) []string {
	pipelines, _ := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	var found []string
	add := func(s string) {
		if !slices.Contains(found, s) {
			found = append(found, s)
		}
	}
	for _, p := range pipelines {
		for _, proc := range allProcessors(p) {
			name, ok := strings.CutPrefix(proc.Plugin, builtinPrefix)
			if !ok || !allowedProcessors[name] {
				add("the processor " + strings.ToLower(proc.Plugin))
				continue
			}
			if proc.Condition != "" {
				add("the processor " + proc.Plugin + " with a condition")
			}
			for k := range proc.Settings {
				if strings.Contains(strings.ToLower(k), "field") {
					add("the processor " + proc.Plugin + " with the setting " + k)
				}
			}
		}
		for _, c := range p.Connectors {
			name, _ := strings.CutPrefix(c.Plugin, builtinPrefix)
			allowed, known := connectorSettings[name][c.Type]
			if !strings.HasPrefix(c.Plugin, builtinPrefix) || !known {
				add("the connector " + c.Plugin)
				continue
			}
			for k, v := range c.Settings {
				if !settingAllowed(allowed, k, v) {
					add("the connector setting " + c.Plugin + " " + k)
				}
			}
		}
		// Any dead-letter queue block is refused, builtin:log included: a window
		// of size 0 turns every nack into an ack and writes the rejected
		// records into Conduit's own log. The written pipeline always runs with
		// the engine's default dead-letter queue.
		if d := p.DLQ; d.Plugin != "" || len(d.Settings) > 0 || d.WindowSize != nil || d.WindowNackThreshold != nil {
			add("a dead-letter-queue block")
		}
	}
	return found
}

// ProcessorPlugins returns the plugin of every processor in candidate, for the
// statement of what generate did to the records.
func ProcessorPlugins(ctx context.Context, candidate string) []string {
	pipelines, _ := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	var out []string
	for _, p := range pipelines {
		for _, proc := range allProcessors(p) {
			out = append(out, proc.Plugin)
		}
	}
	return out
}

// SelfLoops returns a description of every source and destination of candidate
// that name the same resource. Such a pipeline reads what it writes: a kafka
// topic re-wrapped into itself, postgres rows re-emitted through the WAL, a file
// that grows until the disk is full. An unparseable candidate returns nothing.
func SelfLoops(ctx context.Context, candidate string) []string {
	pipelines, _ := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	var found []string
	for _, p := range pipelines {
		for _, src := range p.Connectors {
			if src.Type != config.TypeSource {
				continue
			}
			for _, dst := range p.Connectors {
				if dst.Type != config.TypeDestination {
					continue
				}
				if what, ok := sameResource(src, dst); ok && !slices.Contains(found, what) {
					found = append(found, what)
				}
			}
		}
	}
	return found
}
