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
	"regexp"
	"strings"
)

// The blanket vocabulary: the words that make a request protective or
// sensitive at all. It is the TRIGGER of the sensitive-data floor, and it is
// the floor's guarantee of last resort.
//
// #3685 refused every request containing one of these words, before any
// provider call, because the semantic checker could not tell which field a
// removal or mask hit (a field.exclude of ANY field satisfied "remove the
// ssn"). Verification is now structural (sensitive.go, sensitive_targets.go,
// sensitive_chain.go): a request is verified only when every field it names
// is removed or masked on every source-to-destination record path. The
// blanket survives as the fallback. A request that matches this vocabulary
// and that the structural check cannot map to a concrete field is refused
// with generate.sensitive_intent_unsupported before any provider call, and a
// request that it can map is verified or refused with
// generate.sensitive_intent_unverified. TestSensitiveFloor_NeverNarrowerThanTheBlanket
// holds that: for every prompt with a blanket match, the floor either
// requires coverage of a named target or refuses.
//
// It over-refuses on purpose ("drop duplicates", "without the schema
// registry"): a false refusal costs one flag or one hand-written processor, a
// false pass leaks a record field.

// blanketVerbs are protective actions, matched as whole words in every
// inflection listed, on lower-cased, accent-folded text. Each entry is a
// regexp fragment without anchors. English first, then the Spanish, German
// and French verbs for the same actions.
var blanketVerbs = []string{
	`mask(?:s|ed|ing)?`,
	`redact(?:s|ed|ing|ion|ions)?`,
	`remov(?:e|es|ed|ing|al)`,
	`drop(?:s|ped|ping)?`,
	`exclud(?:e|es|ed|ing)`,
	`strip(?:s|ped|ping)?`,
	`delet(?:e|es|ed|ing|ion)`,
	`omit(?:s|ted|ting)?`,
	`hash(?:es|ed|ing)?`,
	`encrypt(?:s|ed|ing|ion)?`,
	`anonymi[sz](?:e|es|ed|ing|ation)`,
	`pseudonymi[sz](?:e|es|ed|ing|ation)`,
	`obfuscat(?:e|es|ed|ing|ion)`,
	`scrub(?:s|bed|bing)?`,
	`tokeni[sz](?:e|es|ed|ing|ation)`,
	`de-?identif(?:y|ies|ied|ying|ication)`,
	`hid(?:e|es|ing|den)|hid`,
	`censor(?:s|ed|ing)?`,
	`saniti[sz](?:e|es|ed|ing)`,
	`nullif(?:y|ies|ied|ying)`,
	`without`,
	`except`,
	`leave(?:s)? out|leaving out|left out`,
	`filter(?:s|ed|ing)? out`,
	`take(?:s|n)? out|took out|taking out`,
	`get(?:s)? rid of|getting rid of`,
	// Spanish.
	`eliminar(?:e|a|an|lo|la|los|las)?|eliminando|elimine`,
	`borr(?:ar|a|e|ando)`,
	`ocult(?:ar|a|e|ando)`,
	`enmascar(?:ar|a|e|ando)`,
	`anonimiz(?:ar|a|e|ando)`,
	`quit(?:ar|a|e|ando)`,
	`excluir|excluye|excluya`,
	`cifr(?:ar|a|e|ando)`,
	// German.
	`entfern(?:e|en|t|st)`,
	`losch(?:e|en|t)|loesch(?:e|en|t)`,
	`ausblend(?:e|en|et)`,
	`maskier(?:e|en|t)`,
	`anonymisier(?:e|en|t)`,
	`verschlussel(?:e|n|t)|verschluessel(?:e|n|t)`,
	`weglass(?:e|en)`,
	`ausschliess(?:e|en)`,
	`ohne`,
	// French.
	`supprim(?:er|e|ez)`,
	`masqu(?:er|e|ez)`,
	`anonymis(?:er|e|ez)`,
	`retir(?:er|e|ez)`,
	`exclure|exclus`,
	`chiffr(?:er|e|ez)`,
	`sans`,
}

// blanketNouns are fields and regimes that mark a request as being about
// protected data, whatever the verb.
var blanketNouns = []string{
	`ssns?`,
	`social[ -]security`,
	`e-?mails?`,
	`passwords?`,
	`passwd`,
	`phones?`,
	`cards?`, // also covers "credit card" and "card number"
	`dob`,
	`date[ -]of[ -]birth`,
	`birth ?dates?`,
	`address(?:es)?`,
	`pii`,
	`personal(?:ly)?`,
	`sensitive`,
	`confidential`,
	`salary|salaries`,
	`passports?`,
	`tax[ -]ids?`,
	`gdpr`,
	`hipaa`,
	`ccpa`,
	`pci`,
	// Non-English nouns (accent-folded).
	`seguro social|correo(?: electronico)?|contrasena|telefono|tarjeta|fecha de nacimiento|direccion|salario`,
	`sozialversicherungsnummer|passwort|kennwort|telefonnummer|kreditkarte(?:nnummer)?|geburtsdatum|adresse|anschrift|gehalt`,
	`securite sociale|mot de passe|numero de telephone|carte bancaire|courriel`,
}

var (
	blanketVerbRE = regexp.MustCompile(`\b(?:` + strings.Join(blanketVerbs, `|`) + `)\b`)
	blanketNounRE = regexp.MustCompile(`\b(?:` + strings.Join(blanketNouns, `|`) + `)\b`)
	blanketRE     = regexp.MustCompile(`\b(?:` + strings.Join(blanketVerbs, `|`) + `|` + strings.Join(blanketNouns, `|`) + `)\b`)
)

// accentFolder maps the accented Latin letters of the supported languages to
// their ASCII base, so "número", "teléfono" and "Größe" match one spelling.
var accentFolder = strings.NewReplacer(
	"á", "a", "à", "a", "â", "a", "ä", "a", "Á", "A", "À", "A", "Â", "A", "Ä", "A",
	"é", "e", "è", "e", "ê", "e", "ë", "e", "É", "E", "È", "E", "Ê", "E", "Ë", "E",
	"í", "i", "ì", "i", "î", "i", "ï", "i", "Í", "I", "Ì", "I", "Î", "I", "Ï", "I",
	"ó", "o", "ò", "o", "ô", "o", "ö", "o", "Ó", "O", "Ò", "O", "Ô", "O", "Ö", "O",
	"ú", "u", "ù", "u", "û", "u", "ü", "u", "Ú", "U", "Ù", "U", "Û", "U", "Ü", "U",
	"ñ", "n", "Ñ", "N", "ç", "c", "Ç", "C", "ß", "ss",
)

// foldAccents returns s with accented letters replaced by their base letter.
func foldAccents(s string) string { return accentFolder.Replace(s) }

// SensitiveTerms returns the distinct protective verbs and sensitive nouns
// found in prompt, lower-cased and in order of first appearance. An empty
// result means the prompt matches nothing the sensitive-data floor looks at.
func SensitiveTerms(prompt string) []string {
	var terms []string
	for _, m := range blanketRE.FindAllString(strings.ToLower(foldAccents(prompt)), -1) {
		terms = appendUnique(terms, m)
	}
	return terms
}
