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
	"slices"
	"strings"
	"unicode"

	"github.com/conduitio/conduit/pkg/foundation/log"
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
var settingNouns = wordSet(
	"table", "tables", "topic", "topics", "collection", "collections", "bucket", "buckets", "index", "path",
	"prefix", "database", "db", "schema", "directory", "folder", "queue", "file", "url", "named", "called",
)

// identifierLeaders may precede an identifier that sits before a setting noun
// ("replicate orders table", "the orders table").
var identifierLeaders = wordSet(
	"read", "replicate", "copy", "sync", "stream", "move", "send", "load", "ingest", "export", "import",
	"write", "the", "a", "an", "every", "each", "all", "new", "my", "our", "this", "that",
)

// allowedProcessors is the closed set of processors a generated pipeline may
// contain. None of them selects fields or rows or reaches outside the
// pipeline, so there is nothing for generate to verify.
var allowedProcessors = wordSet(
	"unwrap.debezium", "unwrap.kafkaconnect", "unwrap.opencdc",
	"json.encode", "json.decode", "avro.encode", "avro.decode",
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
		core := strings.ToLower(strings.Trim(string(clean), `"'.,;:!?()[]{}`))
		last := clean[len(clean)-1:]
		c.trailing = len(clean) > 0 && strings.ContainsRune(`.,;:!?)]}`, last[0])
		c.core = core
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

// identifierShaped reports whether core can be the name of a table, topic,
// bucket or path: letters, digits and the separators in names and paths.
func identifierShaped(core string) bool {
	if core == "" {
		return false
	}
	for _, r := range core {
		ascii := r <= unicode.MaxASCII
		if (unicode.IsLetter(r) && ascii) || unicode.IsDigit(r) || strings.ContainsRune("_-./:~@", r) {
			continue
		}
		return false
	}
	return true
}

// isIdentifierAt reports whether chunks[i] is the one name of a table, topic,
// bucket or path: directly after a setting noun ("table orders"), or directly
// before one ("orders table") when a leader word precedes it. A clause
// boundary (trailing punctuation) breaks both.
func isIdentifierAt(chunks []chunk, i int) bool {
	c := chunks[i]
	if !identifierShaped(c.core) || c.trailing || i == 0 {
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
func UnknownWords(prompt string, connectors []string) (unknown []string, nonASCII bool) {
	known := wordSet(connectors...)
	for alias := range connectorAliases {
		known[alias] = true
	}
	allowed := func(w string) bool {
		return stopwords[w] || vocabulary[w] || known[w]
	}

	chunks := splitPrompt(prompt)
	for i, c := range chunks {
		nonASCII = nonASCII || c.nonASCII
		if known[c.core] || !slices.ContainsFunc(c.parts, func(p string) bool { return !allowed(p) }) || isIdentifierAt(chunks, i) {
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

// UnverifiableProcessors is the output-side backstop. It returns the plugin of
// every processor in candidate, at pipeline or connector level, that is not in
// allowedProcessors (any other builtin, and any standalone processor). An
// unparseable candidate returns nothing: it has not passed validate, so it is
// never returned to the caller.
func UnverifiableProcessors(ctx context.Context, candidate string) []string {
	pipelines, _ := yamlparser.NewParser(log.Nop()).Parse(ctx, strings.NewReader(candidate))
	var found []string
	for _, p := range pipelines {
		for _, proc := range allProcessors(p) {
			name := strings.ToLower(strings.TrimPrefix(proc.Plugin, "builtin:"))
			if !allowedProcessors[name] && !slices.Contains(found, name) {
				found = append(found, name)
			}
		}
	}
	return found
}
