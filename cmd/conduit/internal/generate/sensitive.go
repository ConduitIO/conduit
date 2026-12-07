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
	"path/filepath"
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
// asking (synonyms, leetspeak, ROT13, "per our policy doc"). So both checks are
// allowlists, which fail closed by construction:
//
//  1. Input: a request is refused unless every normalised word is a
//     stopword, a built-in connector name or alias, a word from a closed
//     routing and format vocabulary, or one identifier placed next to a
//     setting noun ("table orders"). Unknown verbs, field names, policy
//     references, obfuscation and other languages are all unknown words.
//  2. Output: a generated pipeline may contain only the processors in
//     allowedProcessors (unwrap and json/avro encode and decode); any other
//     processor, builtin or standalone, is refused.
//
// Both over-refuse on purpose ("drop duplicates", "only orders over 100", any
// summary or webhook step). That is the accepted trade for a Preview command:
// a false refusal costs one hand-written processor, a false pass leaks a record
// field. There is no opt-in flag. The refusals are removed when verification is
// structural (#3589).

// stopwords carry no meaning for the pipeline. Negations and subtraction words
// (not, no, without, except, but, only, other, keep) are deliberately absent.
var stopwords = wordSet(
	"a", "an", "the", "and", "or", "of", "in", "on", "at", "by", "for", "with", "it", "its", "them", "they",
	"their", "this", "that", "my", "our", "me", "i", "we", "us", "please", "want", "wants", "need", "needs",
	"would", "like", "can", "could", "will", "using", "use", "uses", "via", "then", "also", "so", "is", "are",
	"be", "been", "being", "am", "there", "here", "some", "all", "every", "each", "both", "new", "latest", "now",
	"up", "into", "onto", "what", "when", "where", "while",
)

// vocabulary is the closed routing and format vocabulary: how a source is
// read, where it goes, and the formats the allowed processors handle.
var vocabulary = wordSet(
	"read", "reads", "reading", "write", "writes", "writing", "wrote", "from", "to", "stream", "streams",
	"streaming", "streamed", "replicate", "replicates", "replicating", "replication", "sync", "syncs", "syncing",
	"synchronize", "synchronise", "copy", "copies", "copying", "move", "moves", "moving", "send", "sends", "sending",
	"load", "loads", "loading", "ingest", "ingests", "export", "exports", "import", "imports", "push", "pull",
	"fetch", "generate", "generates", "generating", "create", "creates", "build", "builds", "make", "makes",
	"pipeline", "pipelines", "connector", "connectors", "source", "sources", "destination", "destinations", "sink",
	"sinks", "data", "record", "records", "row", "rows", "event", "events", "message", "messages", "change",
	"changes", "cdc", "snapshot", "snapshots", "incremental", "incrementally", "continuously", "continuous",
	"batch", "live", "table", "tables", "topic", "topics", "collection", "collections", "bucket", "buckets",
	"index", "indices", "path", "paths", "file", "files", "database", "databases", "db", "schema", "schemas",
	"prefix", "directory", "folder", "queue", "queues", "url", "urls", "named", "called", "as", "json", "avro",
	"debezium", "opencdc", "structured", "raw", "text", "format", "formatted", "encode", "encoded", "encoding",
	"decode", "decoded", "decoding", "unwrap", "unwrapped", "envelope", "connect", "kafkaconnect",
	// Names of data systems. generate cannot build a pipeline for most of these
	// (the catalog is the built-in connectors), but a request that names one is
	// a plain connector request and the provider and validate judge it.
	"snowflake", "bigquery", "redshift", "databricks", "clickhouse", "mysql", "mariadb", "mssql", "sqlserver",
	"oracle", "sqlite", "mongodb", "mongo", "cassandra", "dynamodb", "bigtable", "elasticsearch", "opensearch",
	"redis", "kinesis", "pubsub", "sqs", "sns", "rabbitmq", "pulsar", "nats", "gcs", "azure", "blob", "http",
	"webhook", "snowpipe", "iceberg", "delta", "parquet", "csv", "avro", "protobuf",
)

// settingNouns take one identifier: the name of the table, topic or bucket.
// Words like named, called, path, url, file and schema are deliberately not
// here: they open a free-form slot that can carry a whole instruction.
var settingNouns = wordSet(
	"table", "tables", "topic", "topics", "collection", "collections", "bucket", "buckets", "index", "stream", "streams",
)

// identifierRE is what a name in a slot may look like: no dots, slashes or
// hyphens, so it cannot be a path, a URL or a sentence joined with separators.
var identifierRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,62}$`)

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

// identifierLeaders may precede an identifier that sits before a setting noun
// ("replicate orders table", "the orders table").
var identifierLeaders = wordSet(
	"read", "replicate", "copy", "sync", "stream", "move", "send", "load", "ingest", "export", "import",
	"write", "the", "a", "an", "every", "each", "all", "new", "my", "our", "this", "that",
)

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

// chunk is one whitespace-delimited word of the prompt.
type chunk struct {
	core     string   // lower-case, surrounding punctuation trimmed
	raw      string   // like core, case preserved
	parts    []string // identifier parts, lower-case letters only
	trailing bool     // ends with punctuation (a clause boundary)
	nonASCII bool
}

// splitPrompt normalises prompt into chunks: NFKC (fullwidth "Ｍａｓｋ" becomes
// "Mask"), Unicode format characters and apostrophes dropped, each chunk split
// on every non-letter (underscore, hyphen, dot, digit, slash) and on camelCase
// boundaries.
func splitPrompt(prompt string) []chunk {
	var out []chunk
	for _, raw := range strings.FieldsFunc(norm.NFKC.String(prompt), unicode.IsSpace) {
		var clean []rune
		var c chunk
		for _, r := range raw {
			switch {
			case unicode.Is(unicode.Cf, r), r == '\'', r == '\u2019', r == '\u2018', r == '`':
				continue
			case unicode.IsLetter(r) && r > unicode.MaxASCII:
				c.nonASCII = true
			}
			clean = append(clean, r)
		}
		if len(clean) == 0 {
			continue // only dropped characters (a lone apostrophe, a zero-width space)
		}
		trimmed := strings.Trim(string(clean), `"'.,;:!?()[]{}`)
		c.raw = trimmed
		c.core = strings.ToLower(trimmed)
		c.trailing = strings.ContainsRune(`.,;:!?)]}`, clean[len(clean)-1])
		c.parts = splitIdentifier(clean)
		out = append(out, c)
	}
	return out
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

// plainIdentifier reports whether raw can be the name of a table, topic or
// bucket: it matches identifierRE, and no part of it (split on underscores,
// digits and camelCase) is a protective or transforming word.
func plainIdentifier(raw string) bool {
	if !identifierRE.MatchString(raw) {
		return false
	}
	return !protectiveName(raw)
}

// slotAt reports whether chunks[i] fills the one name slot of a setting noun:
// directly after it ("table orders"), or directly before it ("orders table")
// when a leader word precedes it. A clause boundary (trailing punctuation)
// breaks both.
func slotAt(chunks []chunk, i int) bool {
	c := chunks[i]
	if c.trailing || i == 0 || !plainIdentifier(c.raw) {
		return false
	}
	prev := chunks[i-1]
	if settingNouns[prev.core] && !prev.trailing {
		return true
	}
	return i+1 < len(chunks) && settingNouns[chunks[i+1].core] && identifierLeaders[prev.core] && !prev.trailing
}

// UnknownWords returns the words of prompt that are not in the allowlist, in
// order of appearance, and whether the prompt contains a non-ASCII letter.
// connectors are the built-in connector names (CatalogNames); their aliases
// come from connectorAliases.
//
// A name slot (see slotAt) is accepted at most once on each side of the
// prompt: before and after the first destination cue (to, into, onto). A
// second slot on the same side is an unknown word, so slots cannot be chained.
func UnknownWords(prompt string, connectors []string) (unknown []string, nonASCII bool) {
	known := wordSet(connectors...)
	for alias := range connectorAliases {
		known[alias] = true
	}
	allowed := func(w string) bool {
		return stopwords[w] || vocabulary[w] || known[w]
	}

	chunks := splitPrompt(prompt)
	var slots [2]int // name slots used before and after the first destination cue
	side := 0
	for i, c := range chunks {
		nonASCII = nonASCII || c.nonASCII
		if side == 0 && (c.core == "to" || c.core == "into" || c.core == "onto") {
			side = 1
		}
		if known[c.core] || !slices.ContainsFunc(c.parts, func(p string) bool { return !allowed(p) }) {
			continue
		}
		if slotAt(chunks, i) && slots[side] == 0 {
			slots[side]++
			continue
		}
		for _, p := range c.parts {
			if !allowed(p) && !slices.Contains(unknown, p) {
				unknown = append(unknown, p)
			}
		}
	}
	return unknown, nonASCII
}

// maxListedUnknown caps how many unknown words an error message lists.
const maxListedUnknown = 8

// SensitiveRefusal returns why prompt must be refused before any provider
// call, or "" when every word is on the allowlist. connectors are the
// built-in connector names of the catalog in use.
func SensitiveRefusal(prompt string, connectors []string) string {
	unknown, nonASCII := UnknownWords(prompt, connectors)
	if nonASCII {
		return "the request contains non-English text; only English prompts are supported for now. generate currently only produces plain connector-to-connector pipelines, because it cannot verify a request to remove, mask, filter or otherwise shape data"
	}
	if len(unknown) == 0 {
		return ""
	}
	listed := unknown
	if len(listed) > maxListedUnknown {
		listed = listed[:maxListedUnknown]
	}
	for i, w := range listed {
		if len(w) > 32 {
			listed[i] = w[:32]
		}
	}
	return fmt.Sprintf("generate currently only produces plain connector-to-connector pipelines: it cannot verify a request to remove, mask, filter or otherwise shape data, so it refuses a request with words it does not know (%s). Only English prompts are supported",
		strings.Join(listed, ", "))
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

// splitList splits a comma-separated setting ("tables: a,b") into trimmed names.
func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if t := strings.TrimSpace(part); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// sameResource reports whether a source and a destination connector of the
// built-in set name the same thing, so the pipeline would read what it writes:
// the same kafka topic on the same servers, the same postgres url and table,
// the same file path, the same s3 bucket with one prefix inside the other.
func sameResource(src, dst config.Connector) (string, bool) {
	srcName, _ := strings.CutPrefix(src.Plugin, builtinPrefix)
	dstName, _ := strings.CutPrefix(dst.Plugin, builtinPrefix)
	if srcName != dstName {
		return "", false
	}
	ss, ds := src.Settings, dst.Settings
	switch srcName {
	case connKafka:
		if strings.TrimSpace(ss[keyServers]) != strings.TrimSpace(ds[keyServers]) {
			return "", false
		}
		for _, t := range splitList(ss["topics"]) {
			if t == strings.TrimSpace(ds["topic"]) {
				return "kafka topic " + t, true
			}
		}
	case connPostgres:
		if strings.TrimSpace(ss[keyURL]) != strings.TrimSpace(ds[keyURL]) {
			return "", false
		}
		for _, t := range splitList(ss["tables"]) {
			if t == strings.TrimSpace(ds[keyTable]) {
				return "postgres table " + t, true
			}
		}
	case connFile:
		if p := strings.TrimSpace(ss[keyPath]); p != "" && filepath.Clean(p) == filepath.Clean(strings.TrimSpace(ds[keyPath])) {
			return "file " + p, true
		}
	case connS3:
		if strings.TrimSpace(ss[keyAWSBucket]) != strings.TrimSpace(ds[keyAWSBucket]) {
			return "", false
		}
		sp, dp := ss[keyPrefix], ds[keyPrefix]
		if strings.HasPrefix(sp, dp) || strings.HasPrefix(dp, sp) {
			return "s3 bucket " + ss[keyAWSBucket] + " with prefix " + sp, true
		}
	}
	return "", false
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
