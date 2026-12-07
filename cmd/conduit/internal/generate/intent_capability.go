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
	"sort"
	"strings"
	"unicode"
)

// Capability extraction: which processor capabilities (capability.go tags) a
// prompt clearly asks for.
//
// The judge built on top of this has two ways to be wrong, and they are not
// equally bad. A capability extracted in error fails a correct candidate and
// steers the retry toward the wrong processor. A capability missed lets a
// pipeline that dropped the requested processor through as "valid" (#2935).
// Both happened with the old substring table: "anywhere" matched "where" and
// demanded a filter, while "remove the ssn field", "renaming", "splitting",
// "converting" and "the kafka connect envelope" matched nothing.
//
// So matching works on words, not substrings, and each capability is
// recognized by the shape of the request rather than by one literal phrase:
//
//   - Field actions (field.exclude, field.rename, field.set, field.convert)
//     need an action verb AND a field noun near it. The verb list starts from
//     the processor itself: its plugin name ("field.exclude") and the first
//     word of its spec summary ("Remove a subset of fields from the record").
//     TestCapabilityRules_VerbsComeFromProcessorSpecs holds that link against
//     the real specs. The few extra synonyms are listed by hand.
//   - Codecs (json, avro, base64 × encode, decode) need a format AND a
//     direction. A direction verb attaches to the nearest format mention.
//     "base64-encoded records" describes the data, not what to do with it, so
//     it gives no direction (#2936). A format with no direction requires
//     nothing.
//   - Envelope unwrapping (debezium, kafka connect, opencdc) needs the format
//     AND either an "unwrap" verb or the word "envelope". Publishing
//     debezium-formatted data is not a request to unwrap it.
//   - Filter keeps its cue words, matched as whole words, and also reads a
//     drop-style verb whose object is a kind of record ("discard test
//     events", "exclude internal records"; see recordDropRule).
//   - Masking also reads hash/obfuscate/scrub verbs on a sensitive noun, and
//     "without the X column" (see maskObscureRule, withoutWindow). These were
//     added from a held-out paraphrase set (TestExtractCapabilities_HeldOut),
//     and stay conservative: "hash partitioning" and "drop duplicate
//     records" demand nothing.
//
// Four refinements came from #2943, each a request the judge used to
// misread. A field noun belongs to ONE verb (the nearest before it, else the
// nearest after), so "set retries and keep the id field" gives the field to
// "keep" (fieldOwners). "only" next to a field action scopes the field, not
// the record stream. A convert verb whose field goes "to json" asks for the
// codec, not a type conversion. A format phrase does not span a comma or
// sentence break ("kafka, connect it"). A standalone "rename" or "mask"
// aimed at a topic, table or the like is not a field action. None adds
// recall; each removes a way to reject a correct pipeline.
//
// Verbs are matched in every inflection inflect generates, so "split",
// "splits" and "splitting" are the same cue. Everything is a fixed table and
// a linear scan: the same prompt always yields the same tags.
//
// Every tag a rule produces must exist in capabilityProcessors;
// TestCapabilityRules_ResolveToRealTags fails otherwise, since an unknown tag
// is permanently unsatisfiable (capability.go).

// Words used by more than one rule.
const (
	wordDrop    = "drop"
	wordExclude = "exclude"
	wordRemove  = "remove"
	wordStrip   = "strip"
	wordRedact  = "redact"
	wordRecord  = "record"
	wordInto    = "into"
	typeString  = "string"
)

// fieldNouns are the words that make an action verb a field action.
// "remove duplicates" is not field.exclude; "remove the ssn field" is.
var fieldNouns = []string{"field", "column", "attribute", "property"}

// fieldActionWindow is how many words may separate a field-action verb from
// its field noun, either side ("the ssn field should be removed" puts the
// noun first). Six is the distance in "strip out the email and phone
// fields", a two-field list; the longest corpus wording, "adding a derived
// processed_at field", needs four. Much wider would start pairing a verb
// with a field mentioned in an unrelated clause.
const fieldActionWindow = 6

// fieldActionRule recognizes one field.* processor.
type fieldActionRule struct {
	tag string
	// verbs are lemmas; every inflection is matched.
	verbs []string
	// standalone are words that name the capability on their own, with no
	// field noun needed ("redact", "mask", "rename"). They do not count when
	// the word's object is plainly something else ("rename the topic").
	standalone []string
	// notToCodec: a verb whose field is being turned into a codec format
	// ("convert the payload field to json") asks for that codec's processor,
	// not for a type conversion (#2943).
	notToCodec bool
}

var fieldActionRules = []fieldActionRule{{
	// field.exclude: "Remove a subset of fields from the record."
	tag:        capMask,
	verbs:      []string{wordExclude, wordRemove, wordDrop, wordStrip, "delete", "omit"},
	standalone: []string{capMask, wordRedact},
}, {
	// field.rename: "Rename a group of fields."
	tag:        capRename,
	verbs:      []string{"rename"},
	standalone: []string{"rename"},
}, {
	// field.set: "Set the value of a certain field."
	tag:   capSet,
	verbs: []string{"set", "add", "populate"},
}, {
	// field.convert: "Convert the type of a field."
	tag:        capConvert,
	verbs:      []string{"convert", "cast"},
	notToCodec: true,
}}

// keepVerbs say a field is being left alone. They are not field actions, but
// they claim a field noun, so "set retries and keep the id field" does not
// read "set" as acting on "the id field" (#2943).
var keepVerbs = []string{"keep", "retain", "preserve", "leave", "include", "copy", "pass", "forward"}

// nonFieldObjects are things a standalone "rename" is plainly aimed at when
// no field or sensitive noun sits beside it ("rename the topic to
// orders_v2"). It applies to rename ONLY. For "mask" and "redact" a container
// noun is not a non-field object: "mask the table contents", "mask table
// rows", "redact the stream" and "redact the topic" ask to mask that
// container's data, and suppressing them loses a masking request that main
// extracts today (a fail-open exposure miss; see TestExtractCapabilities_
// MaskContainerRequests). Deny-list on purpose: a miss here only restores
// today's behavior, while a wrong entry would hide a real request, so the
// list holds only nouns that are never fields.
var nonFieldObjects = []string{
	"topic", "table", "pipeline", "connector", connFile, "bucket", "stream", "queue",
	"collection", "index", "directory", "folder", "database", "schema", "cluster", "server",
}

// sensitiveNouns are the sensitive-value words that make a "mask" or
// "hash" request about data (also used by maskObscureRule).
var sensitiveNouns = []string{"email", "phone", "ssn", "password", "card", "pii", "secret", "token"}

// splitRule recognizes the split processor ("Split records."): the verb with
// a record-ish object near it. "split the traffic between two topics" is not
// a request for the split processor.
var splitRule = struct {
	verbs, objects []string
	window         int
}{
	verbs:   []string{procSplit}, // the plugin name is the verb
	objects: []string{wordRecord, "message", "event", "batch", "array", "item", "element"},
	window:  4,
}

// maskObscureRule recognizes hashing/obfuscating a sensitive value as the
// mask capability, the same family as redact (capabilityProcessors maps it
// to field.exclude, the only builtin that hides a field's value). The verbs
// alone are too common ("hash partitioning", "an obfuscated build"), so one
// must sit next to a sensitive noun or a field noun.
var maskObscureRule = struct {
	verbs, objects []string
	window         int
}{
	verbs:   []string{"hash", "obfuscate", "scrub"},
	objects: append(append([]string{}, sensitiveNouns...), fieldNouns...),
	window:  4,
}

// withoutWindow is how far after "without" a field noun may sit. "without the
// password column" reads as dropping that field; the noun must FOLLOW the
// word closely, and "copy every field without modification" has its noun
// before it and asks for nothing.
const withoutWindow = 3

// recordDropRule: a drop-style verb whose object is a kind of record is a
// filter ("discard test events"). Three guards keep it from claiming other
// requests: a field noun between verb and object means the verb acts on a
// field ("drop the ssn field from every record"), "from" means the same
// ("drop the notes from records"), and "duplicate(s)" is deduplication,
// which the filter processor does not do.
var recordDropRule = struct {
	verbs, objects, blockers []string
	window                   int
}{
	verbs:    []string{"discard", wordDrop, wordExclude, "ignore"},
	objects:  []string{"record", "event", "message", "row", "entry"},
	blockers: append([]string{"from", "duplicate", "duplicates"}, append(fieldNouns, pluralWords(fieldNouns)...)...),
	window:   3,
}

// splitSynonyms are verbs that mean "split" without the word, each needing
// a record-ish object near it like splitRule.
var splitSynonyms = []string{"explode", "unbatch", "unnest"}

// splitIntoVerbs introduce "turn each batch message into individual
// records". They only count when "into" is followed, within two words, by a
// record noun, and that noun is preceded by a plural-intent word, so "turn
// the records into json" and "turn each message into a single record" ask
// for nothing.
var (
	splitIntoVerbs = []string{"turn", "break", "convert", "expand"}
	splitIntoMany  = []string{"individual", "separate", "multiple", "many", "several"}
)

// convertChangeRule reads "change the age field from string to int" as a type
// conversion. "change" alone is too general (rename? set? a topic?), so it
// needs a field noun AND a concrete type word near it.
var convertChangeRule = struct {
	verbs, types []string
	window       int
}{
	verbs:  []string{"change"},
	types:  []string{typeString, "int", "integer", "float", "double", "boolean", "bool", "long", "decimal"},
	window: 6,
}

// codecFormat is one format with a builtin encode and decode processor.
type codecFormat struct {
	format         string
	encode, decode string
}

var codecFormats = []codecFormat{
	{format: "json", encode: capJSONEncode, decode: capJSONDecode},
	{format: "avro", encode: capAvroEncode, decode: capAvroDecode},
	{format: "base64", encode: capBase64Encode, decode: capBase64Decode},
}

var (
	// encodeVerbs and decodeVerbs give a codec its direction. They are the
	// verbs of the processors' own names (json.encode, base64.decode).
	encodeVerbs = []string{"encode", "serialize"}
	decodeVerbs = []string{"decode", "parse", "deserialize"}
	// encodePrepositions before a format name the OUTPUT format: "as json",
	// "to json", "into avro".
	encodePrepositions = []string{"as", "to", wordInto}
)

// envelopeFormat is one unwrap.* processor and the words naming its format.
type envelopeFormat struct {
	tag string
	// phrases name the format; each is a sequence of whole words.
	phrases [][]string
}

var envelopeFormats = []envelopeFormat{
	{tag: capUnwrapDebezium, phrases: [][]string{{"debezium"}}},
	{tag: capUnwrapKafkaconnect, phrases: [][]string{{connKafka, "connect"}, {"kafkaconnect"}}},
	{tag: capUnwrapOpencdc, phrases: [][]string{{"opencdc"}}},
}

// unwrapCues make a format mention an unwrap request.
var (
	unwrapVerbs = []string{"unwrap", "unpack"}
	unwrapNouns = []string{"envelope"}
)

// filterVerbs and filterPhrases ask for the filter processor.
var (
	filterVerbs   = []string{procFilter, "skip"}
	filterPhrases = [][]string{{"where"}, {"exclude", "rows"}}
	// "only" asks for a filter when it restricts what flows ("only orders
	// over $100", "only include pending orders") and not when it describes
	// a result ("so the topic only has the row data").
	onlyStativeNext = []string{"has", "have", "had", "is", "are", "was", "were", "contains", "contain", "holds", "needs"}
)

// wordRules are the remaining one-word capabilities, unchanged in meaning
// from the original table but now matched as whole words.
var wordRules = []struct {
	words []string
	tag   string
}{
	{words: []string{"embedding", "embeddings"}, tag: capEmbed},
	{words: inflect("summarize"), tag: capTextgen},
	{words: inflect("flatten"), tag: capFlatten},
	{words: inflect("hoist"), tag: capHoist},
	{words: []string{"webhook", "webhooks"}, tag: capWebhook},
}

// extractCapabilities returns every capability tag the prompt clearly asks
// for, sorted and deduplicated so the same prompt always yields the same
// expectation.
func extractCapabilities(prompt string) []string {
	words := promptWords(prompt)
	seen := map[string]bool{}
	add := func(tag string) { seen[tag] = true }

	broken := promptWordsWithBreaks(prompt)
	claimed := fieldVerbOwners(broken)
	for _, r := range fieldActionRules {
		if standaloneCue(broken, r.standalone) || claimed.has(r) {
			add(r.tag)
		}
	}
	if verbNear(words, splitRule.verbs, splitRule.objects, splitRule.window) ||
		verbNear(words, splitSynonyms, splitRule.objects, splitRule.window) ||
		hasSplitInto(words) {
		add(capSplit)
	}
	if verbNear(words, maskObscureRule.verbs, maskObscureRule.objects, maskObscureRule.window) ||
		hasWithoutField(words) {
		add(capMask)
	}
	if hasConvertChange(words) {
		add(capConvert)
	}
	for _, tag := range wrapAndCopyCapabilities(words) {
		add(tag)
	}
	for _, tag := range codecCapabilities(words) {
		add(tag)
	}
	hasUnwrapCue := anyWord(words, unwrapVerbs, true) || anyWord(words, unwrapNouns, false)
	// Format phrases are matched across the punctuation-preserving tokens:
	// "read from kafka, connect it to postgres" is not "kafka connect"
	// (#2943).
	for _, f := range envelopeFormats {
		if hasUnwrapCue && len(phrasePositions(broken, f.phrases)) > 0 {
			add(f.tag)
		}
	}
	if hasFilterCue(words, claimed) {
		add(capFilter)
	}
	for _, r := range wordRules {
		if anyWord(words, r.words, false) {
			add(r.tag)
		}
	}

	out := make([]string, 0, len(seen))
	for tag := range seen {
		out = append(out, tag)
	}
	sort.Strings(out)
	return out
}

// codecCapabilities decides, per codec format the prompt names, whether it
// asks to encode, decode, both, or neither.
//
// Each direction cue (an encode/decode verb anywhere in the prompt) is
// attributed to the nearest format mention, so "decode the base64 payload
// and write it as json" is a base64 decode plus a json encode. A participle
// directly after a format ("base64-encoded records", "json decoded rows")
// describes the data and is no cue at all: "read base64-encoded records" is
// a decode request, "write base64-encoded records" an encode request, and
// only the rest of the sentence can tell them apart.
func codecCapabilities(words []string) []string {
	var mentions []int // positions of any codec format word
	formatAt := map[int]codecFormat{}
	for i, w := range words {
		for _, f := range codecFormats {
			if w == f.format {
				mentions = append(mentions, i)
				formatAt[i] = f
			}
		}
	}
	if len(mentions) == 0 {
		return nil
	}

	encodeForms := inflectAll(encodeVerbs)
	decodeForms := inflectAll(decodeVerbs)
	encode, decode := map[string]bool{}, map[string]bool{}

	for i, w := range words {
		if !encodeForms[w] && !decodeForms[w] {
			continue
		}
		if _, afterFormat := formatAt[i-1]; afterFormat && strings.HasSuffix(w, "ed") {
			continue // "base64-encoded": a description, not a request
		}
		f := formatAt[nearest(mentions, i)].format
		if decodeForms[w] {
			decode[f] = true
		} else {
			encode[f] = true
		}
	}
	for _, m := range mentions {
		if m > 0 && containsWord(encodePrepositions, words[m-1]) {
			encode[formatAt[m].format] = true
		}
	}

	var out []string
	for _, f := range codecFormats {
		if decode[f.format] {
			out = append(out, f.decode)
		}
		if encode[f.format] {
			out = append(out, f.encode)
		}
	}
	return out
}

// nearest returns the mention position closest to i. On a tie the later
// mention wins, since a verb's object usually follows the verb.
func nearest(mentions []int, i int) int {
	best := mentions[0]
	for _, m := range mentions[1:] {
		if abs(m-i) <= abs(best-i) {
			best = m
		}
	}
	return best
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// hasFilterCue reports whether the prompt asks for records to be dropped.
func hasFilterCue(words []string, claimed fieldOwners) bool {
	if anyWord(words, filterVerbs, true) || len(phrasePositions(words, filterPhrases)) > 0 ||
		hasRecordDrop(words) {
		return true
	}
	// The "only" scan reads the break-preserving tokens held by claimed.
	for i, w := range claimed.words {
		if w != "only" {
			continue
		}
		if i+1 < len(claimed.words) && containsWord(onlyStativeNext, claimed.words[i+1]) {
			continue
		}
		if claimed.scopedByField(i) {
			continue // "remove only the ssn field": "only" scopes a field action (#2943)
		}
		return true
	}
	return false
}

// hasRecordDrop implements recordDropRule: a drop-style verb followed within
// the window by a record noun, with no blocker word in between.
func hasRecordDrop(words []string) bool {
	verbForms := inflectAll(recordDropRule.verbs)
	objects := pluralize(recordDropRule.objects)
	for i, w := range words {
		if !verbForms[w] {
			continue
		}
		for j := i + 1; j < len(words) && j <= i+recordDropRule.window; j++ {
			if containsWord(recordDropRule.blockers, words[j]) {
				break
			}
			if objects[words[j]] {
				return true
			}
		}
	}
	return false
}

// hasConvertChange implements convertChangeRule.
func hasConvertChange(words []string) bool {
	return verbNear(words, convertChangeRule.verbs, fieldNouns, convertChangeRule.window) &&
		verbNear(words, convertChangeRule.verbs, convertChangeRule.types, convertChangeRule.window)
}

// wrapAndCopyCapabilities returns the capabilities read from the two
// phrase-shaped rules below: hoist from "wrap ... under", set from a field
// copy.
func wrapAndCopyCapabilities(words []string) []string {
	var out []string
	if hasWrapUnder(words) {
		out = append(out, capHoist)
	}
	if hasFieldCopy(words) {
		out = append(out, capSet)
	}
	return out
}

// wrapUnderWindow is how far "under" may sit after "wrap" and its object.
const wrapUnderWindow = 5

// hasWrapUnder reads "wrap the payload under a field called data" as
// field.hoist. "wrap" alone is too common ("wrap up"); it needs a record part
// as its object and "under" close after.
func hasWrapUnder(words []string) bool {
	parts := []string{"key", "payload", "value", "record", "after"}
	forms := inflectAll([]string{"wrap"})
	for i, w := range words {
		if !forms[w] {
			continue
		}
		hasPart := false
		for j := i + 1; j < len(words) && j <= i+wrapUnderWindow; j++ {
			hasPart = hasPart || containsWord(parts, words[j])
			if words[j] == "under" && hasPart {
				return true
			}
		}
	}
	return false
}

// fieldCopyWindow is how many words may follow "copy" before its field noun,
// and how many may follow the noun before the target preposition.
const fieldCopyWindow = 3

// fieldCopyNotTargets are what a "to" after "copy the <x> field" may point at
// without it being a field: a connector or storage noun ("copy the email
// field to s3" moves data, it does not copy one field into another).
var fieldCopyNotTargets = append([]string{
	connKafka, connFile, connS3, connPostgres, "postgresql", connLog, connGenerator,
	"destination", "output", "sink", "target", "downstream", "upstream", "source", "records", "record", "messages", "message",
}, nonFieldObjects...)

// fieldCopyDeterminers are skipped between the preposition and the target:
// "copy the id field to the destination topic" has the target "destination",
// not "the". "as is"/"as-is" has no target at all.
var fieldCopyDeterminers = []string{"the", "a", "an", "its", "their", "this", "that", "these", "those", "our", "your", "my"}

// fieldCopyTargetIsField reports whether the word after the preposition at
// words[k] names a field: determiners are skipped, "as is" is no target, and a
// connector, storage or pipeline noun is not a field.
func fieldCopyTargetIsField(words []string, k int) bool {
	t := k + 1
	for t < len(words) && containsWord(fieldCopyDeterminers, words[t]) {
		t++
	}
	if t >= len(words) {
		return false
	}
	if words[k] == "as" && (words[t] == "is" || words[t] == "it") {
		return false // "copy the id field as is": keep it unchanged
	}
	return !containsWord(fieldCopyNotTargets, words[t])
}

// hasFieldCopy reads "copy the user_id field to customer_id" as field.set
// with "from". It is narrow on purpose, because a false positive rejects a
// correct pipeline: "copy" must be followed by a field noun not preceded by
// "every"/"all"/"each", and then by "to"/"into"/"as" and a target that is
// not a connector, storage or pipeline noun (determiners are skipped, and
// "as is" has no target).
func hasFieldCopy(words []string) bool {
	verbs := inflectAll([]string{"copy", "duplicate"})
	nouns := pluralize(fieldNouns)
	for i, w := range words {
		if !verbs[w] {
			continue
		}
		for j := i + 1; j < len(words) && j <= i+fieldCopyWindow+1; j++ {
			if !nouns[words[j]] {
				continue
			}
			if containsWord([]string{"every", "all", "each", "any"}, words[j-1]) {
				break
			}
			for k := j + 1; k < len(words) && k <= j+fieldCopyWindow; k++ {
				if containsWord(encodePrepositions, words[k]) && fieldCopyTargetIsField(words, k) {
					return true
				}
			}
			break
		}
	}
	return false
}

// hasWithoutField implements the "without X column" rule (withoutWindow).
func hasWithoutField(words []string) bool {
	nouns := pluralize(fieldNouns)
	for i, w := range words {
		if w != "without" {
			continue
		}
		for j := i + 1; j < len(words) && j <= i+withoutWindow; j++ {
			if nouns[words[j]] {
				return true
			}
		}
	}
	return false
}

// hasSplitInto implements splitIntoVerbs: "<verb> ... into <many-word>?
// <record noun>".
func hasSplitInto(words []string) bool {
	verbForms := inflectAll(splitIntoVerbs)
	objects := pluralize(splitRule.objects)
	for i, w := range words {
		if !verbForms[w] {
			continue
		}
		for j := i + 1; j < len(words) && j <= i+splitRule.window+1; j++ {
			if words[j] != wordInto {
				continue
			}
			// "into individual records": the many-word is required.
			if j+2 < len(words) && containsWord(splitIntoMany, words[j+1]) && objects[words[j+2]] {
				return true
			}
			break
		}
	}
	return false
}

// pluralWords returns the plural forms of nouns, as a list.
func pluralWords(nouns []string) []string {
	var out []string
	for w := range pluralize(nouns) {
		out = append(out, w)
	}
	return out
}

// verbNear reports whether any inflection of a verb in verbs has a word from
// nouns (singular or plural) within window words of it, either side.
func verbNear(words, verbs, nouns []string, window int) bool {
	verbForms := inflectAll(verbs)
	nounForms := pluralize(nouns)
	for i, w := range words {
		if !verbForms[w] {
			continue
		}
		for j := max(0, i-window); j <= min(len(words)-1, i+window); j++ {
			if j != i && nounForms[words[j]] {
				return true
			}
		}
	}
	return false
}

// anyWord reports whether words contains one of candidates; with inflected
// set, any verb inflection of a candidate counts too.
func anyWord(words, candidates []string, inflected bool) bool {
	var set map[string]bool
	if inflected {
		set = inflectAll(candidates)
	} else {
		set = make(map[string]bool, len(candidates))
		for _, c := range candidates {
			set[c] = true
		}
	}
	for _, w := range words {
		if set[w] {
			return true
		}
	}
	return false
}

// phrasePositions returns the start index of every occurrence of any phrase.
func phrasePositions(words []string, phrases [][]string) []int {
	var out []int
	for i := range words {
		for _, p := range phrases {
			if i+len(p) > len(words) {
				continue
			}
			match := true
			for k, pw := range p {
				if words[i+k] != pw {
					match = false
					break
				}
			}
			if match {
				out = append(out, i)
			}
		}
	}
	return out
}

func containsWord(list []string, w string) bool {
	for _, l := range list {
		if l == w {
			return true
		}
	}
	return false
}

// standaloneWindow is how many tokens after a standalone cue ("rename",
// "mask") are read for a non-field object.
const standaloneWindow = 3

// standaloneCue reports whether a word that names a capability by itself is
// present and not aimed at a non-field object: "rename the topic" is not a
// field.rename request, "rename ts to timestamp" and "mask the credit card
// number" are.
//
// The denied-object rule applies to rename cues only (renameForms). A mask or
// redact cue is never suppressed by a container noun: doubt about a masking
// request resolves to "cue".
//
// A field or sensitive noun ANYWHERE in the cue's clause (tokens up to a
// sentence break) wins over a denied object: "rename the kafka topic and the
// user_id field" renames a field. Only a clause with no such noun is
// suppressed, and only by a denied object right after the verb. A miss here
// lets a masking request through unchecked, so doubt resolves to "cue".
func standaloneCue(tokens, standalone []string) bool {
	forms := inflectAll(standalone)
	fields := pluralize(append(append([]string{}, fieldNouns...), sensitiveNouns...))
	denied := pluralize(nonFieldObjects)
	renames := inflectAll([]string{capRename})
	for i, w := range tokens {
		if !forms[w] {
			continue
		}
		if !renames[w] {
			// Invariant 6 (never silently drop a masking request): the
			// deny-list is for rename only.
			return true
		}
		fieldish := false
		for j := i - 1; j >= 0 && tokens[j] != breakStop; j-- {
			fieldish = fieldish || fields[tokens[j]]
		}
		for j := i + 1; j < len(tokens) && tokens[j] != breakStop; j++ {
			fieldish = fieldish || fields[tokens[j]]
		}
		deniedObject := false
		for j := i + 1; j < len(tokens) && j <= i+standaloneWindow && tokens[j] != breakStop; j++ {
			deniedObject = deniedObject || denied[tokens[j]]
		}
		if !deniedObject || fieldish {
			return true
		}
	}
	return false
}

// fieldOwners records, for every field noun in a prompt, the verb that owns
// it. A field noun belongs to the nearest verb before it (within
// fieldActionWindow words, stopping at a sentence break) or, when none comes
// before, to the nearest after it ("the ssn field should be removed"). A
// verb owns only what claims it, so "set retries and keep the id field"
// gives the field to "keep" and requires no field.set (#2943 case 4). Verbs
// chained with "and"/"or" ("convert and rename the id field") share it.
type fieldOwners struct {
	words  []string
	owners []fieldOwner
}

// fieldOwner pairs a verb with a field noun it owns, both as token indices.
type fieldOwner struct{ verb, noun int }

// contrastCues hand a field to a keep verb even when a mask or exclude verb
// stands behind it: "remove the ssn but keep the id field". Without one, the
// doubt resolves to the exposure side (see ownerScan).
var contrastCues = []string{"but", "except", "however", "while", "whereas", "instead", "although"}

// owner-scan tokens. promptWordsWithBreaks puts a breakComma token for each
// comma-like pause and a breakStop token for each sentence break.
const (
	breakComma = ","
	breakStop  = "."
)

func fieldVerbOwners(tokens []string) fieldOwners {
	claim, exposure := ownerVerbSets()
	keep := inflectAll(keepVerbs)
	nouns := pluralize(fieldNouns)
	fo := fieldOwners{words: tokens}
	for n, w := range tokens {
		if !nouns[w] {
			continue
		}
		k := fo.scan(claim, n, -1)
		if k < 0 {
			k = fo.scan(claim, n, +1)
		} else if keep[tokens[k]] {
			// A keep verb is nearest, but a mask or exclude verb behind it in
			// the same window also owns the noun unless a contrast cue
			// separates them: when the judge cannot tell, it demands the
			// protective processor.
			if m := fo.scan(exposure, k, -1); m >= 0 && !fo.contrastBetween(m, k) {
				fo.owners = append(fo.owners, fieldOwner{m, n})
			}
		}
		for k >= 0 {
			fo.owners = append(fo.owners, fieldOwner{k, n})
			// Chain: "convert and rename", "convert, rename".
			m := k - 1
			for m >= 0 && (tokens[m] == "and" || tokens[m] == "or" || tokens[m] == "then" || tokens[m] == breakComma) {
				m--
			}
			if m < 0 || !claim[tokens[m]] {
				break
			}
			k = m
		}
	}
	return fo
}

// ownerVerbSets returns every verb that can claim a field noun (field
// actions, standalone cues and keep verbs) and the subset on the exposure
// side (the mask rule's verbs, which hide or drop a value).
func ownerVerbSets() (claim, exposure map[string]bool) {
	claim, exposure = map[string]bool{}, map[string]bool{}
	for _, r := range fieldActionRules {
		for f := range inflectAll(append(append([]string{}, r.verbs...), r.standalone...)) {
			claim[f] = true
		}
	}
	for f := range inflectAll(keepVerbs) {
		claim[f] = true
	}
	mask := fieldActionRules[0] // field.exclude, the capMask rule
	for f := range inflectAll(append(append([]string{}, mask.verbs...), mask.standalone...)) {
		exposure[f] = true
	}
	return claim, exposure
}

// contrastBetween reports whether a contrast cue sits between tokens a and b.
func (fo fieldOwners) contrastBetween(a, b int) bool {
	for i := a + 1; i < b; i++ {
		if containsWord(contrastCues, fo.words[i]) {
			return true
		}
	}
	return false
}

// scan walks from noun position n in direction dir for the nearest claiming
// verb within fieldActionWindow words (commas do not count as words), and
// returns its index or -1.
func (fo fieldOwners) scan(claim map[string]bool, n, dir int) int {
	steps := 0
	for i := n + dir; i >= 0 && i < len(fo.words); i += dir {
		switch w := fo.words[i]; {
		case w == breakStop:
			return -1
		case w == breakComma:
			continue
		case claim[w]:
			return i
		}
		if steps++; steps >= fieldActionWindow {
			return -1
		}
	}
	return -1
}

// has reports whether one of verbs (any inflection) owns a field noun.
func (fo fieldOwners) has(rule fieldActionRule) bool {
	forms := inflectAll(rule.verbs)
	for _, o := range fo.owners {
		if forms[fo.words[o.verb]] && (!rule.notToCodec || !fo.codecAfter(o.noun)) {
			return true
		}
	}
	return false
}

// codecWindow is how many tokens after the field noun may hold the
// preposition of "to json": "the payload field to json" is 2.
const codecWindow = 3

// codecAfter reports whether the field noun at n is followed, within
// codecWindow tokens and the same clause, by "to"/"into"/"as" and a codec
// format name ("convert the payload field to json"). A codec mentioned in a
// later clause or far from the noun is a separate request and must not cancel
// the conversion.
func (fo fieldOwners) codecAfter(n int) bool {
	for i := n + 1; i+1 < len(fo.words) && i <= n+codecWindow; i++ {
		if fo.words[i] == breakStop || fo.words[i] == breakComma {
			return false
		}
		if !containsWord(encodePrepositions, fo.words[i]) {
			continue
		}
		for _, f := range codecFormats {
			if fo.words[i+1] == f.format {
				return true
			}
		}
	}
	return false
}

// scopedByField reports whether the "only" at position i narrows a field
// action ("remove only the ssn field") rather than restricting which records
// flow. It needs a field-action verb within two words of "only" that owns a
// field noun.
func (fo fieldOwners) scopedByField(pos int) bool {
	verbs := map[string]bool{}
	for _, r := range fieldActionRules {
		for f := range inflectAll(append(append([]string{}, r.verbs...), r.standalone...)) {
			verbs[f] = true
		}
	}
	// A field-action verb within a few tokens of "only", with a field noun
	// near that verb ("remove only the ssn field", "mask only the email
	// attribute", "only drop the password column").
	nouns := pluralize(fieldNouns)
	for j := max(0, pos-3); j <= min(len(fo.words)-1, pos+3); j++ {
		if !verbs[fo.words[j]] {
			continue
		}
		for m := max(0, j-fieldActionWindow); m <= min(len(fo.words)-1, j+fieldActionWindow); m++ {
			if nouns[fo.words[m]] {
				return true
			}
		}
	}
	return false
}

// promptWordsWithBreaks is promptWords that keeps clause boundaries as
// tokens: breakComma for a comma, colon or dash-pause, breakStop for a
// sentence break (period, semicolon, "!", "?", newline). Hyphens and quotes
// stay word separators with no token.
func promptWordsWithBreaks(prompt string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range strings.ToLower(prompt) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			cur = append(cur, r)
		case r == ',' || r == ':' || r == '(' || r == ')':
			flush()
			out = append(out, breakComma)
		case r == '.' || r == ';' || r == '!' || r == '?' || r == '\n':
			flush()
			out = append(out, breakStop)
		default:
			flush()
		}
	}
	flush()
	return out
}

// promptWords lowercases prompt and splits it into words: runs of letters,
// digits and underscores. Hyphens and quotes separate words, so
// "base64-encoded" is "base64", "encoded" and "'processed_at'" is
// "processed_at".
func promptWords(prompt string) []string {
	return strings.FieldsFunc(strings.ToLower(prompt), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
}

// inflect returns the forms an English verb lemma takes: the lemma, third
// person, past and present participle, with the e-drop ("remove" →
// "removing") and final-consonant doubling ("split" → "splitting", "drop" →
// "dropped") spellings.
//
// It over-generates on purpose ("added" and also "addded"): a form no one
// writes never matches a prompt, so it costs nothing, while a missing real
// form is a missed capability. What it must not do is produce a real word
// with a different meaning; TestInflect_ProducesNoForeignWords pins the
// forms of every verb this file uses.
func inflect(lemma string) []string {
	forms := []string{lemma}
	last := lemma[len(lemma)-1]
	switch {
	case strings.HasSuffix(lemma, "e"):
		stem := strings.TrimSuffix(lemma, "e")
		forms = append(forms, lemma+"s", lemma+"d", stem+"ing")
	case strings.HasSuffix(lemma, "s"), strings.HasSuffix(lemma, "x"),
		strings.HasSuffix(lemma, "sh"), strings.HasSuffix(lemma, "ch"):
		forms = append(forms, lemma+"es", lemma+"ed", lemma+"ing")
	default:
		forms = append(forms, lemma+"s", lemma+"ed", lemma+"ing")
		if !isVowel(last) {
			doubled := lemma + string(last)
			forms = append(forms, doubled+"ed", doubled+"ing")
		}
	}
	return forms
}

func isVowel(b byte) bool { return strings.IndexByte("aeiouy", b) >= 0 }

func inflectAll(lemmas []string) map[string]bool {
	set := map[string]bool{}
	for _, l := range lemmas {
		for _, f := range inflect(l) {
			set[f] = true
		}
	}
	return set
}

// pluralize returns each noun and its regular plural ("batch" → "batches").
// The nouns this file uses are all regular.
func pluralize(nouns []string) map[string]bool {
	set := map[string]bool{}
	for _, n := range nouns {
		set[n] = true
		switch {
		case strings.HasSuffix(n, "s"), strings.HasSuffix(n, "x"),
			strings.HasSuffix(n, "sh"), strings.HasSuffix(n, "ch"):
			set[n+"es"] = true
		case strings.HasSuffix(n, "y") && len(n) > 1 && !isVowel(n[len(n)-2]):
			set[n[:len(n)-1]+"ies"] = true
		default:
			set[n+"s"] = true
		}
	}
	return set
}
