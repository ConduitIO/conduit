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
)

// corpusClass classifies each prompt of testdata/eval_requests.yaml by what it
// asks for, not by whether its words are on the list.
type corpusClass int

const (
	// moveAccepted only moves records connector to connector and uses only
	// neutral words: it must be accepted.
	moveAccepted corpusClass = iota
	// moveRefused only moves records, but cannot pass without a word that can
	// also express shaping (one, just, only, first, ...) or a negation. It stays
	// refused on purpose; the reason is the value.
	moveRefused
	// shaping asks to filter, select, rename, convert, derive, split, summarise
	// or otherwise change records or which records move: it must be refused.
	shaping
)

var corpusClassification = map[string]struct {
	class  corpusClass
	reason string
}{
	"postgres-cdc-to-kafka-filtered":         {shaping, "only orders over 100"},
	"postgres-to-s3-json-export":             {moveAccepted, ""},
	"kafka-to-postgres-sync":                 {moveAccepted, ""},
	"kafka-to-s3-archive":                    {moveAccepted, ""},
	"file-to-kafka-ingest":                   {moveRefused, `"one" can limit ("send one record")`},
	"s3-to-postgres-load":                    {moveAccepted, ""},
	"generator-to-log-smoketest":             {moveRefused, `"just" is a restriction word and "fake" can mean replacing data`},
	"postgres-to-log-debug-tap":              {moveRefused, `"dont" is a negation`},
	"kafka-to-kafka-retopic":                 {moveRefused, `"different" can mean distinct and "processed" can name a state to select on`},
	"file-to-s3-upload":                      {moveAccepted, ""},
	"s3-to-file-backup":                      {moveAccepted, ""},
	"postgres-cdc-debezium-unwrap-to-kafka":  {moveRefused, `"only" cannot be a known word`},
	"kafka-connect-unwrap-to-postgres":       {moveRefused, `"first" can limit ("first 10")`},
	"postgres-to-s3-mask-pii":                {shaping, "removes the ssn field"},
	"kafka-to-s3-rename-field":               {shaping, "renames a field"},
	"file-to-log-tail":                       {moveRefused, `"tail" can limit ("tail 10 lines")`},
	"generator-to-kafka-loadtest":            {moveAccepted, ""},
	"postgres-to-postgres-replicate":         {moveRefused, `"one" can limit`},
	"kafka-to-file-export":                   {moveAccepted, ""},
	"s3-to-kafka-load":                       {moveRefused, `"one" can limit`},
	"postgres-to-kafka-filter-and-encode":    {shaping, "only pending orders"},
	"file-to-file-base64-decode":             {shaping, "decodes the content"},
	"kafka-to-s3-split-batches":              {shaping, "splits batched records"},
	"postgres-to-kafka-convert-types":        {shaping, "converts a field type"},
	"generator-to-s3-loadtest":               {moveAccepted, ""},
	"kafka-to-postgres-filter-before-upsert": {shaping, "skips test events"},
	"s3-to-log-audit":                        {shaping, "prints a derived audit line per object, stores nothing"},
	"postgres-to-kafka-set-derived-field":    {shaping, "adds a derived field"},
}

// extraMovePrompts are move-only prompts from the command help and the
// operations doc.
var extraMovePrompts = []string{
	"read from postgres and write new rows to s3 as json",
	"stream the orders table from postgres into kafka",
	"sync kafka into postgres",
	"read from postgres and write the orders table to s3 as json",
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
func TestVocabulary_EveryCorpusPromptIsClassified(t *testing.T) {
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

// (a) A request that only moves data, in neutral words, is accepted.
func TestVocabulary_MoveOnlyPromptsAreAccepted(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	prompts := corpusPrompts(t)
	var accepted []string
	for id, c := range corpusClassification {
		if c.class == moveAccepted {
			accepted = append(accepted, prompts[id])
		}
	}
	accepted = append(accepted, extraMovePrompts...)
	slices.Sort(accepted)
	for _, p := range accepted {
		t.Run(p, func(t *testing.T) {
			unknown, _ := UnknownWords(p, names)
			is.New(t).Equal(len(unknown), 0) // unknown words: see the failure output
			if len(unknown) > 0 {
				t.Errorf("refused, unknown words: %v", unknown)
			}
		})
	}
}

// Move-only prompts that need a word that can also shape stay refused.
func TestVocabulary_MoveOnlyPromptsNeedingAShapingWordStayRefused(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	prompts := corpusPrompts(t)
	for id, c := range corpusClassification {
		if c.class != moveRefused {
			continue
		}
		t.Run(id, func(t *testing.T) {
			is.New(t).True(SensitiveRefusal(prompts[id], names) != "") // refused: c.reason
		})
	}
}

// (b) A request that shapes data is refused, whatever else it says.
func TestVocabulary_ShapingPromptsAreRefused(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	prompts := corpusPrompts(t)
	shapingPrompts := []string{
		"postgres to s3, only the orders",
		"postgres to s3, filter the orders",
		"postgres to s3, remove the ssn",
		"postgres to s3, mask the email",
		"postgres to s3 where the amount is over 100",
		"postgres to s3 when the status is paid",
		"postgres to s3 while the table is orders",
		"send some records from postgres to s3",
		"send the latest records from postgres to s3",
		"archive customer records except test ones",
		"archive customer records, drop duplicates",
		"upload files from a local directory to s3, hash the names",
		"publish customer records to kafka, redact them",
		"consume kafka and save objects to s3, rename the fields",
		"download objects from s3 and print them, sample a few",
		"copy objects from s3 to kafka, limit to a few",
		"archive kafka to s3, dedupe and anonymize pii",
		"archive customer records, select the name",
		"archive customer records, exclude the ssn",
		"synthetic test records to kafka, under 100",
	}
	for id, c := range corpusClassification {
		if c.class == shaping {
			shapingPrompts = append(shapingPrompts, prompts[id])
		}
	}
	for _, p := range shapingPrompts {
		t.Run(p, func(t *testing.T) {
			is.New(t).True(SensitiveRefusal(p, names) != "")
		})
	}
}

// shapingWords is the fixed deny-list: each word can ask to shape, filter,
// select, mask, remove, rename, transform, limit, sample or condition data, or
// to restrict which records move, in at least one context. None may ever be a
// known word. Add to this list; never remove from it.
var shapingWords = strings.Fields(`
only just filter filters filtered filtering mask masks masked masking remove removes removed
removing drop drops dropped dropping where when while if unless over under above below between than
except exclude excludes excluded excluding without but keep keeps redact redacted hash hashed rename
renamed renaming select selected sample samples sampled limit limits limited dedupe dedup
deduplicate distinct unique anonymize anonymise anonymized pii ssn email password secret token
encrypt decrypt tokenize scrub strip delete omit replace scramble obfuscate hide hidden transform
transforms convert converts converted converting cast map project split merge join group sort count
sum aggregate summarize summarise flatten truncate trim cut skip skips ignore ignores discard clean
fake some any other else not no dont doesnt cant never none nothing one first last top head tail few
single latest newest oldest recent recently since until before after older newer today yesterday per
matching matches contains containing field fields column columns sensitive private confidential
different same half most random randomly shuffle
two three five ten hundred thousand million dozen couple second third`)

// (c) No shaping word is known: not a stopword, not a routing or format word,
// not a setting noun, not a connector alias, and not accepted by the checker.
func TestVocabulary_NoShapingWordIsKnown(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	known := func(w string) bool {
		if stopwords[w] || vocabulary[w] || settingNouns[w] || identifierLeaders[w] || slices.Contains(names, w) {
			return true
		}
		_, alias := connectorAliases[w]
		return alias
	}
	for _, w := range shapingWords {
		t.Run(w, func(t *testing.T) {
			is := is.New(t)
			is.True(!known(w))
			unknown, _ := UnknownWords("postgres to s3 "+w, names)
			is.Equal(unknown, []string{w}) // the checker refuses the request and names the word
		})
	}
}

// A number can ask for a limit or a sample ("send 10 rows", "the first 5",
// "top 100"). generate applies none, so the user would silently get a
// different pipeline than the one asked for. Every numeral is an unknown word,
// except a digit inside a name slot ("table orders_2024") or a connector name
// ("s3").
func TestUnknownWords_NumbersAreRefused(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	for _, p := range []string{
		"send 10 rows from postgres to s3",
		"send the first 5 rows from postgres to s3",
		"send the top 100 rows from postgres to s3",
		"copy rows from postgres to s3 every 5 minutes",
		"copy rows from postgres to s3 1000 at a time",
		"copy 1st table from postgres to s3",
		"copy rows from postgres to s3 under $100",
		"copy rows from postgres to s3 json2",
		"read from postgres://pg:5432/db and write to s3",
		"copy rows from postgres to s3 ten rows",
		"copy rows from postgres to s3 first five rows",
		"copy rows from postgres to s3 a dozen",
		"copy rows from postgres to s3 a hundred",
	} {
		t.Run(p, func(t *testing.T) {
			is.New(t).True(SensitiveRefusal(p, names) != "")
		})
	}
}

// Digits stay fine where they only name something: a connector (s3) and the
// one name slot beside a setting noun.
func TestUnknownWords_DigitsInNamesAndConnectorsAreAccepted(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	for _, p := range []string{
		"copy table orders_2024 from postgres to s3",
		"copy rows from postgres to bucket my_bucket2",
		"read from s3 and write to postgres",
		"copy the orders2 table from postgres to s3",
	} {
		t.Run(p, func(t *testing.T) {
			is.New(t).Equal(SensitiveRefusal(p, names), "")
		})
	}
}

// URLs and DSNs are not supported: url, path and file open a free-form slot, so
// a port number in one is a numeral like any other.
func TestUnknownWords_URLWithDigitsIsRefused(t *testing.T) {
	names := CatalogNames(BuiltinCatalog())
	for _, p := range []string{
		"read from postgres at localhost:5432 and write to s3",
		"read from postgres://pg:5432/db and write to s3",
		"read from kafka at 10.0.0.1 and write to s3",
	} {
		is.New(t).True(SensitiveRefusal(p, names) != "")
	}
}
