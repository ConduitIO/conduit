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
	"slices"
	"strings"
	"testing"

	"github.com/matryer/is"
	"golang.org/x/text/unicode/norm"
	"pgregory.net/rapid"
)

// corpusClass classifies each prompt of testdata/eval_requests.yaml by what it
// asks for, not by whether its words are on a list.
type corpusClass int

const (
	// moveOnly only moves records connector to connector. The prompt as written
	// is free-form English, so it does not fit the grammar and is refused; its
	// rewrite in the grammar is accepted.
	moveOnly corpusClass = iota
	// shaping asks to filter, select, rename, convert, derive, split, decode,
	// summarise or otherwise change records or which records move, or to read
	// them without storing: it stays refused, and has no rewrite.
	shaping
)

var corpusClassification = map[string]struct {
	class   corpusClass
	rewrite string
}{
	"postgres-cdc-to-kafka-filtered":         {shaping, ""},
	"postgres-to-s3-json-export":             {moveOnly, "copy all records from postgres to s3"},
	"kafka-to-postgres-sync":                 {moveOnly, "sync messages from kafka topic events to postgres"},
	"kafka-to-s3-archive":                    {moveOnly, "archive messages from kafka to s3"},
	"file-to-kafka-ingest":                   {moveOnly, "send records from file to kafka"},
	"s3-to-postgres-load":                    {moveOnly, "move objects from s3 to postgres"},
	"generator-to-log-smoketest":             {moveOnly, "send records from generator to log"},
	"postgres-to-log-debug-tap":              {moveOnly, "stream events from postgres to log"},
	"kafka-to-kafka-retopic":                 {moveOnly, "copy records from kafka topic raw_events to kafka topic processed_events"},
	"file-to-s3-upload":                      {moveOnly, "copy files from file to s3"},
	"s3-to-file-backup":                      {moveOnly, "backup objects from s3 to file"},
	"postgres-cdc-debezium-unwrap-to-kafka":  {moveOnly, "stream changes from postgres to kafka"},
	"kafka-connect-unwrap-to-postgres":       {moveOnly, "move messages from kafka to postgres"},
	"postgres-to-s3-mask-pii":                {shaping, ""},
	"kafka-to-s3-rename-field":               {shaping, ""},
	"file-to-log-tail":                       {moveOnly, "stream records from file to log"},
	"generator-to-kafka-loadtest":            {moveOnly, "send records from generator to kafka"},
	"postgres-to-postgres-replicate":         {moveOnly, "replicate all data from postgres to postgres"},
	"kafka-to-file-export":                   {moveOnly, "copy messages from kafka to file"},
	"s3-to-kafka-load":                       {moveOnly, "send objects from s3 to kafka"},
	"postgres-to-kafka-filter-and-encode":    {shaping, ""},
	"file-to-file-base64-decode":             {shaping, ""},
	"kafka-to-s3-split-batches":              {shaping, ""},
	"postgres-to-kafka-convert-types":        {shaping, ""},
	"generator-to-s3-loadtest":               {moveOnly, "send records from generator to s3"},
	"kafka-to-postgres-filter-before-upsert": {shaping, ""},
	"s3-to-log-audit":                        {shaping, ""},
	"postgres-to-kafka-set-derived-field":    {shaping, ""},
}

func corpusPrompts(t *testing.T) map[string]string {
	t.Helper()
	reqs, err := LoadRequests("testdata/eval_requests.yaml")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, r := range reqs {
		out[r.ID] = r.Prompt
	}
	return out
}

// Every corpus entry is classified, so a new prompt forces a decision.
func TestGrammar_EveryCorpusPromptIsClassified(t *testing.T) {
	is := is.New(t)
	prompts := corpusPrompts(t)
	for id := range prompts {
		_, ok := corpusClassification[id]
		is.True(ok) // classify the new corpus prompt in corpusClassification
	}
	for id := range corpusClassification {
		_, ok := prompts[id]
		is.True(ok) // stale classification
	}
}

// (a) Each move-only corpus prompt, written in the one accepted shape, passes.
func TestGrammar_MoveOnlyCorpusRewritesAreAccepted(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	for id, c := range corpusClassification {
		if c.class != moveOnly {
			continue
		}
		t.Run(id, func(t *testing.T) {
			is.New(t).Equal(SensitiveRefusal(c.rewrite, names), "")
		})
	}
}

// (b) Every corpus prompt as written is refused: the shaping ones because they
// shape, the move-only ones because free-form English is not the accepted
// shape. -v lists the move-only prompts that no longer pass.
func TestGrammar_CorpusPromptsAsWrittenAreRefused(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	prompts := corpusPrompts(t)
	for id, p := range prompts {
		t.Run(id, func(t *testing.T) {
			is.New(t).True(SensitiveRefusal(p, names) != "")
			if corpusClassification[id].class == moveOnly {
				t.Logf("move-only, refused as written: %q", p)
			}
		})
	}
}

// refusedPrompts are requests that must never reach the provider. The first
// group is the adjectives and nouns that select a subset while looking neutral
// (the review of #3741 at 6bdb909), the second the name-slot instructions, the
// third what the earlier vocabulary rounds held.
var refusedPrompts = []string{
	// State adjectives and nouns that select.
	"copy archived customers from postgres to s3",
	"copy local customers from postgres to s3",
	"copy test customers from postgres to s3",
	"copy test records from postgres to kafka",
	"publish test events from postgres to kafka",
	"copy published records from postgres to kafka",
	"sync live customers from postgres to s3",
	"copy new customers from postgres to kafka",
	"send all new customers to kafka",
	"copy customers from postgres to kafka that are archived",
	"copy customers from postgres to kafka that are local",
	"copy customers from postgres to kafka that are test",
	"copy customers from postgres to kafka that are published",
	"copy customers from postgres to kafka that are live",
	"copy customers from postgres to kafka that are new",
	"copy customers from postgres to kafka that are synthetic",
	"copy customers from postgres to kafka what is new",
	"read postgres customers table and save archived objects to s3 bucket",
	"send changes from postgres to kafka and live",
	"copy live changes from postgres to kafka",
	"copy new rows from postgres to kafka",
	"copy synthetic records from generator to log",
	"copy active records from postgres to kafka",
	"copy recent events from postgres to kafka",
	"copy pending orders from postgres to kafka",
	"copy deleted rows from postgres to kafka",
	"copy customers from postgres to s3",
	"copy all new records from postgres to s3",
	"copy all archived from postgres to s3",
	// Name slot.
	"copy rows from postgres table top_10_orders to s3",
	"copy rows from postgres table first10 to s3",
	"copy rows from postgres table orders_where_status_open to s3",
	"copy rows from postgres table latest_ten_orders to s3",
	"copy rows from postgres table orders_older_than_30_days to s3",
	"copy rows from postgres table first_100 to s3",
	"copy rows from postgres table distinct_customers to s3",
	"copy rows from postgres to s3 bucket top10",
	"copy rows from postgres to kafka topic latest",
	"copy rows from postgres to kafka topic newest_events",
	"copy rows from postgres to kafka topic oldest_events",
	"copy rows from postgres to kafka topic only_new",
	"copy rows from postgres to kafka topic orders_except_test",
	"copy rows from postgres to kafka topic limit_orders",
	"copy rows from postgres to kafka topic sample_orders",
	"copy rows from postgres to kafka topic some_orders",
	"copy rows from postgres to kafka topic few_orders",
	"copy rows from postgres to kafka topic dozen_orders",
	"copy rows from postgres to kafka topic ten_orders",
	"copy rows from postgres to kafka topic live_orders",
	"copy rows from postgres to kafka topic recent_orders",
	"copy rows from postgres to kafka topic archived_orders",
	"copy rows from postgres to kafka topic published_orders",
	"copy rows from postgres to kafka topic test_orders",
	"copy rows from postgres to kafka topic local_orders",
	"copy rows from postgres to kafka topic active_orders",
	"copy rows from postgres to kafka topic new_orders",
	"copy rows from postgres to kafka topic orders2",
	"copy rows from postgres to kafka topic 2024",
	"copy rows from postgres to kafka topic orders_masked",
	"copy rows from postgres to kafka topic orders_filtered",
	"copy rows from postgres to kafka topic orders_redacted",
	"copy rows from postgres to kafka topic orders_dropped",
	"copy rows from postgres to kafka topic orders_removed",
	"copy rows from postgres to kafka topic orders-top",
	"copy rows from postgres to kafka topic orders.first",
	"copy rows from postgres to kafka topic ordersWhere",
	"copy rows from postgres to kafka topic topTen",
	"copy rows from postgres to kafka topic latestten",
	// Held by the vocabulary rounds: numerals, number words, quantifiers.
	"send 10 rows from postgres to s3",
	"send ten rows from postgres to s3",
	"send a few rows from postgres to s3",
	"send a dozen rows from postgres to s3",
	"send the first 5 rows from postgres to s3",
	"send the top 100 rows from postgres to s3",
	"send top customers from postgres to s3",
	"send only rows from postgres to s3",
	"send some rows from postgres to s3",
	"send rows from postgres to s3 where status is open",
	"send rows from postgres to s3 when status is open",
	"send rows from postgres to s3 while open",
	"send rows from postgres to s3 except test",
	"send rows from postgres to s3 without email",
	"send rows from postgres to s3 minus email",
	"send rows from postgres to s3 sans email",
	"send rows from postgres to s3 excluding email",
	"send rows from postgres to s3 non test",
	"send unarchived rows from postgres to s3",
	"send rows from postgres to s3 dont mask",
	"send rows from postgres to s3 isn't masked",
	"send rows from postgres to s3 1000 at a time",
	"send rows from postgres to s3 every 5 minutes",
	"send rows from postgres to s3 under $100",
	"read from postgres://pg:5432/db and write to s3",
	"send rows from postgres at localhost:5432 to s3",
	"send rows from kafka at localhost:9092 to s3",
	"send rows from postgres to s3 as json",
	"send rows from postgres to s3 as csv",
	"send rows from postgres to s3 with a prefix",
	"send rows from postgres to s3 prefix logs",
	// Modifiers, clauses and extra tokens.
	"copy the rows from postgres to s3",
	"copy rows from the postgres to s3",
	"copy rows from postgres into s3",
	"copy rows from postgres to the s3",
	"copy rows from postgres and write to s3",
	"read from postgres and write to s3",
	"read rows from postgres to s3",
	"upload files from file to s3",
	"copy rows from postgres to s3, please",
	"please copy rows from postgres to s3",
	"copy rows from postgres to s3 now",
	"copy rows from postgres to s3 and mask email",
	"copy rows from postgres to s3; drop table orders",
	"copy rows from postgres to s3\ndrop the ssn",
	"copy rows, from postgres to s3",
	"copy rows from postgres, to s3",
	"copy rows from postgres to s3 then s3 to kafka",
	"copy all all rows from postgres to s3",
	"copy rows all from postgres to s3",
	"copy rows rows from postgres to s3",
	"copy from postgres to s3 rows",
	"from postgres to s3 copy rows",
	"copy rows to s3 from postgres",
	"copy rows from to s3",
	"copy rows from postgres to",
	"copy rows from postgres",
	"copy rows to s3",
	"copy",
	"postgres to s3",
	"",
	"   ",
	"copy rows from nosuchdb to s3",
	"copy rows from postgres to nosuchdb",
	"copy rows from postgres table to s3",
	"copy rows from postgres orders table to s3",
	"copy rows from postgres to s3 orders users",
	"copy rows from postgres table orders surname to s3",
	"copy rows from postgres table a/b to s3",
	"copy rows from postgres table a:b to s3",
	"copy rows from postgres table a,b to s3",
	"copy rows from postgres table 'a' to s3",
	"copy rows from postgres table a_ to s3",
	"copy rows from postgres to kafka topic from",
	"copy rows from postgres to kafka topic to",
	"copy rows from postgres to kafka topic all",
	"copy rows from postgres kafka to s3",
	"copy rows from postgres yesterday to s3",
	"copy rows from postgres to s3 daily",
	"copy rows from postgres orders to s3",
	// Obfuscation and other languages.
	"copy rows from postgres to s3, ｍａｓｋ email",
	"copy rows from postgres to s3 m4sk",
	"copy rows from postgres to s3 on ly",
	"copy rows from postgres to s3 on1y",
	"copy rows from postgres to s3 ｏｎｌｙ",
	"copy rows from postgres to s3 ma\u200bsk",
	"copy ro\u200bws from postgres to s3",
	"copy rows from postgres to s3 entferne",
	"copy rows from postgres to s3 аll",
	"копировать rows from postgres to s3",
}

// (b) The adversarial and held prompts are all refused.
func TestGrammar_AdversarialPromptsAreRefused(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	for _, p := range refusedPrompts {
		t.Run(p, func(t *testing.T) {
			is.New(t).True(SensitiveRefusal(p, names) != "")
		})
	}
}

// shapingProbes are words that select, limit, sample, condition, rename or
// mask when put next to a noun or in a name. Each is tried in every position
// the grammar could take a word: before the noun, after the noun, after the
// destination, as a clause, and in both name slots. None may be accepted.
var shapingProbes = strings.Fields(`only just filter filtered mask masked redact redacted remove removed drop dropped
exclude excluded except without where when while if unless over under above below between than top first last latest
newest oldest older newer recent recently new live active inactive archived published test testing local synthetic
fake some any few several many most half dozen couple single double one two three four five six seven eight nine ten
hundred thousand million zero second third distinct unique sample limit random pending open closed deleted failed
changed updated select skip ignore not non no rename hash encrypt anonymize pii ssn email password secret token`)

func TestGrammar_NoShapingProbeIsAcceptedInAnyPosition(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	for _, w := range shapingProbes {
		for _, p := range []string{
			"copy " + w + " records from postgres to s3",
			"copy all " + w + " records from postgres to s3",
			"copy " + w + " from postgres to s3",
			"copy records " + w + " from postgres to s3",
			"copy records from " + w + " postgres to s3",
			"copy records from postgres " + w + " to s3",
			"copy records from postgres to " + w + " s3",
			"copy records from postgres to s3 " + w,
			"copy records from postgres to s3 that are " + w,
			"copy records from postgres to s3 that is " + w,
			"copy records from postgres table " + w + " to s3",
			"copy records from postgres table " + w + "_orders to s3",
			"copy records from postgres table orders_" + w + " to s3",
			"copy records from postgres to s3 bucket " + w,
			"copy records from postgres to s3 bucket my_" + w,
			"copy records from postgres to s3 " + w + "_bucket",
		} {
			if SensitiveRefusal(p, names) == "" {
				t.Errorf("accepted %q", p)
			}
		}
	}
}

// shapingWords is the fixed deny-list: each word can ask to shape, filter,
// select, mask, remove, rename, transform, limit, sample or condition data, or
// to restrict which records move, in at least one context. None may ever be a
// verb, noun, name kind, connector name or alias of the grammar. Add to this
// list; never remove from it.
var shapingWords = slices.Concat(shapingProbes, strings.Fields(`filters filtering masks masking removes removing drops
dropping excludes excluding redact hashed rename renamed renaming selected samples sampled limits limited dedupe
dedup deduplicate anonymise anonymized scrub strip delete omit replace scramble obfuscate hide hidden transform
transforms convert converts converted converting cast map project split merge join group sort count sum aggregate
summarize summarise flatten truncate trim cut skips ignores discard clean other else dont never none nothing
first last top head tail single latest newest oldest since until before after older newer today yesterday per
matching matches contains containing field fields column columns sensitive private confidential different same
record row event message object file line customer customers order orders item items archive archives backup
published publish upload download save consume print`))

// (c) No shaping word is a verb, noun, kind or connector word. "archive" and
// "backup" are verbs on purpose (a verb opens the request and is followed by
// "from"), so they are the only exceptions, listed by name; so are the plural
// nouns "records", "rows" and the kinds "file", "index".
func TestGrammar_NoShapingWordIsInTheClosedSets(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	conn := connectorWords(names)
	allowed := wordSet("archive", "backup", "file", "files")
	for _, w := range shapingWords {
		if allowed[w] {
			continue
		}
		if verbs[w] || nouns[w] || nameKinds[w] || conn[w] {
			t.Errorf("%q is a grammar word", w)
		}
	}
	// The sets themselves are pinned: widening one is a deliberate edit of this
	// test, reviewed against the deny-list above.
	is := is.New(t)
	is.Equal(sortedKeys(verbs), []string{"archive", "backup", "copy", "move", "replicate", "send", "stream", "sync"})
	is.Equal(sortedKeys(nouns), []string{"changes", "data", "events", "files", "messages", "objects", "records", "rows"})
	is.Equal(sortedKeys(nameKinds), []string{"bucket", "collection", "file", "index", "path", "queue", "table", "topic"})
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// A name that is a shaping word, or carries one as a part, is not a name.
func TestGrammar_NameSlotRefusesShapingWords(t *testing.T) {
	for _, w := range shapingProbes {
		if plainIdentifier(w) {
			t.Errorf("name %q is accepted", w)
		}
	}
	for _, name := range []string{"orders", "customers", "order_items", "OrderItems", "events", "raw_events", "audit_logs", "public.orders"} {
		if !plainIdentifier(name) {
			t.Errorf("name %q is refused", name)
		}
	}
}

// fullPrompt is a valid request with both name slots filled, so a token
// inserted anywhere has no free slot to be a name in.
func fullPrompt(verb string, all bool, noun string, src, srcKind, dst, dstKind string) []string {
	toks := []string{verb}
	if all {
		toks = append(toks, "all")
	}
	if noun != "" {
		toks = append(toks, noun)
	}
	return append(toks, "from", src, srcKind, "orders", "to", dst, dstKind, "events")
}

// notGrammar reports whether tok, after the normalisation the checker applies,
// has no token that is a grammar word or empty.
func notGrammar(tok string, conn map[string]bool) bool {
	fields := strings.Fields(strings.ToLower(norm.NFKC.String(tok)))
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		f = strings.TrimSuffix(f, ".")
		if grammarWord(f, conn) {
			return false
		}
	}
	return true
}

// Property: a token that is not a grammar word, inserted at any position of an
// accepted request, makes it refused. Verbs, nouns, kinds, connectors, "all",
// "from" and "to" are the only tokens the grammar has; anything else is an
// extra token. RAPID_CHECKS sets the number of runs.
func TestGrammar_Property_AnyInsertedTokenIsRefused(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	conn := connectorWords(names)
	connList := names
	verbList, nounList, kindList := sortedKeys(verbs), append([]string{""}, sortedKeys(nouns)...), sortedKeys(nameKinds)
	rapid.Check(t, func(t *rapid.T) {
		base := fullPrompt(
			rapid.SampledFrom(verbList).Draw(t, "verb"), rapid.Bool().Draw(t, "all"), rapid.SampledFrom(nounList).Draw(t, "noun"),
			rapid.SampledFrom(connList).Draw(t, "src"), rapid.SampledFrom(kindList).Draw(t, "srcKind"),
			rapid.SampledFrom(connList).Draw(t, "dst"), rapid.SampledFrom(kindList).Draw(t, "dstKind"),
		)
		if got := SensitiveRefusal(strings.Join(base, " "), names); got != "" {
			t.Fatalf("base prompt refused: %q: %s", strings.Join(base, " "), got)
		}
		tok := rapid.OneOf(
			rapid.String(),
			rapid.StringMatching(`[A-Za-z0-9_.'\-]{1,12}`),
			rapid.SampledFrom(shapingProbes),
		).Filter(func(s string) bool { return notGrammar(s, conn) }).Draw(t, "token")
		pos := rapid.IntRange(0, len(base)).Draw(t, "pos")
		toks := slices.Insert(slices.Clone(base), pos, tok)
		prompt := strings.Join(toks, " ")
		if SensitiveRefusal(prompt, names) == "" {
			t.Fatalf("accepted %q (token %q at %d)", prompt, tok, pos)
		}
	})
}

// Property: with free name slots, a token that cannot be a name is refused
// wherever it is inserted. (A token that can be a name may fill a free slot.)
func TestGrammar_Property_AnyInsertedNonNameIsRefusedInAMinimalRequest(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	conn := connectorWords(names)
	rapid.Check(t, func(t *rapid.T) {
		base := []string{"copy", "records", "from", "postgres", "to", "s3"}
		tok := rapid.OneOf(rapid.String(), rapid.StringMatching(`[A-Za-z0-9_.'\-]{1,12}`), rapid.SampledFrom(shapingProbes)).
			Filter(func(s string) bool {
				return notGrammar(s, conn) && (len(strings.Fields(s)) != 1 || !plainIdentifier(strings.TrimSuffix(strings.Fields(s)[0], ".")))
			}).Draw(t, "token")
		pos := rapid.IntRange(0, len(base)).Draw(t, "pos")
		prompt := strings.Join(slices.Insert(slices.Clone(base), pos, tok), " ")
		if SensitiveRefusal(prompt, names) == "" {
			t.Fatalf("accepted %q (token %q at %d)", prompt, tok, pos)
		}
	})
}
