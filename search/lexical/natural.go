package lexical

import (
	"cmp"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Term holds one word, its regular spellings, and its analyzer match expression.
type Term struct {
	Text  string
	Forms []string
	Match string
}

// Natural holds required phrases and words for ranking.
// Match requires all phrases when present, or any word otherwise.
type Natural struct {
	Match      string
	Words      []Term
	CountTerms []Term
	Phrases    []string
	Identity   Identity
}

func isQuestionWord(word string) bool {
	if IsStopWord(word) {
		return false
	}
	if i := strings.IndexAny(word, "'’"); i >= 0 {
		switch word[i:] {
		case "'s", "’s", "'d", "’d", "'re", "’re", "'ll", "’ll", "'ve", "’ve":
			word = word[:i]
		}
	}
	switch word {
	case "what", "when", "where", "who", "whom", "whose", "which", "why", "how",
		"was", "were", "did", "have", "has", "had", "much", "many",
		"whats", "whens", "wheres", "whos", "whys", "hows":
		return true
	}
	return false
}

// Match the whitespace strings.Fields uses to split query words.
const querySpace = `\pZ\t-\r\x85`

var (
	// Consume both delimiters so a closing quote can't open another phrase.
	// A quote between spaces can start the next phrase if a curly mark
	// ended the previous one. Keep a complete curly pair inside the phrase.
	quotedPhrases = regexp.MustCompile(`"[^"]*[^"` + querySpace + `]"[` + querySpace + `]|` +
		`"[^"]*(?:[^"“”„` + querySpace + `]|[“„][^"“”„]*[“”])[` + querySpace + `]+"[` + querySpace + `]|` +
		`"[^"]*"([` + querySpace + `]*$|[\p{Pe}\p{Po}])|["“”„][^"“”„]*["“”„]|[“”„]`)
	curlyQuotes    = strings.NewReplacer("“", `"`, "”", `"`, "„", `"`)
	guillemetPairs = regexp.MustCompile(`"[^"]*"?|«[^«»"]*»`)
)

// StraightQuotes turns “ ” „ into straight quotes unless they're inside
// a straight-quoted phrase. It then converts «…» pairs
// outside quotes that contain no quotes or other guillemets.
// Apps that parse queries themselves call it first, so these marks quote a
// phrase there as they do in PrepareNatural.
func StraightQuotes(text string) string {
	text = quotedPhrases.ReplaceAllStringFunc(text, func(match string) string {
		if strings.Count(match, `"`) == 2 {
			return match
		}
		return curlyQuotes.Replace(match)
	})
	return guillemetPairs.ReplaceAllStringFunc(text, func(match string) string {
		if strings.HasPrefix(match, `"`) {
			return match
		}
		return `"` + match[len("«"):len(match)-len("»")] + `"`
	})
}

// PrepareNatural quotes words, expands regular English forms, and requires
// quoted phrases. It drops stop words, then question words, as long as
// other words or a quoted phrase remain after each step.
// Callers count matches with each CountTerm's Match expression.
// Chinese phrases stay literal, as in PreparePhrase.
func (a Analyzer) PrepareNatural(text string) (Natural, error) {
	if err := a.valid(); err != nil || strings.ContainsRune(text, 0) {
		return Natural{}, cmp.Or(err, errors.New("lexical: query text contains a NUL byte"))
	}
	segmentHan := a.Identity.Kind == KindChinese && !containsKanaOrHangul(text)
	result := Natural{Identity: a.Identity}
	var words, phraseWords []string
	segments := strings.Split(StraightQuotes(text), `"`)
	for i, segment := range segments {
		if i%2 == 0 || i == len(segments)-1 {
			words = append(words, strings.Fields(segment)...)
		} else {
			result.Phrases = append(result.Phrases, strings.Join(strings.Fields(segment), " "))
			phraseWords = append(phraseWords, strings.Fields(segment)...)
		}
	}
	var normalized []string
	normalize := func(word string) string {
		if !segmentHan || !containsHan(word) {
			word = strings.ToLower(word)
		}
		return strings.TrimFunc(word, wordless)
	}
	for _, word := range words {
		if word = normalize(word); hasLetterOrNumber(word) {
			normalized = append(normalized, word)
		}
	}
	for _, drop := range []func(string) bool{IsStopWord, isQuestionWord} {
		if kept := slices.DeleteFunc(slices.Clone(normalized), drop); len(kept) > 0 || len(result.Phrases) > 0 {
			normalized = kept
		}
	}
	for _, word := range normalized {
		result.Words = coalesce(result.Words, word)
		result.CountTerms = coalesce(result.CountTerms, word)
	}
	for _, word := range phraseWords {
		if word = normalize(word); hasLetterOrNumber(word) {
			result.CountTerms = coalesce(result.CountTerms, word)
		}
	}
	var parts []string
	join := " OR "
	for i, term := range result.Words {
		term.Match = a.renderForms(term.Forms)
		if segmentHan && containsHan(term.Text) {
			prepared, err := a.segmented(term.Text)
			if err != nil {
				return Natural{}, err
			}
			term.Match = "(" + prepared.Match + ")"
		}
		result.Words[i] = term
		parts = append(parts, term.Match)
	}
	for i, term := range result.CountTerms {
		term.Match = a.renderForms(term.Forms)
		if segmentHan && containsHan(term.Text) {
			if j := slices.IndexFunc(result.Words, func(word Term) bool { return word.Text == term.Text }); j >= 0 {
				term.Match = result.Words[j].Match
			}
		}
		result.CountTerms[i] = term
	}
	if len(result.Phrases) > 0 {
		parts, join = nil, " AND "
		for _, phrase := range result.Phrases {
			parts = append(parts, a.renderTerm(phrase))
		}
	}
	result.Match = strings.Join(parts, join)
	if result.Match == "" || slices.ContainsFunc(result.Phrases, func(phrase string) bool { return !hasLetterOrNumber(phrase) }) {
		return Natural{}, errors.New("lexical: query text or a quoted phrase is empty")
	}
	return result, nil
}

func (a Analyzer) renderForms(forms []string) string {
	var rendered []string
	for _, form := range forms {
		rendered = append(rendered, a.renderTerm(form))
	}
	match := strings.Join(rendered, " OR ")
	if len(rendered) > 1 {
		match = "(" + match + ")"
	}
	return match
}

// coalesce merges overlapping forms so word order does not change matches or counts.
func coalesce(terms []Term, word string) []Term {
	merged, at := Term{Text: word, Forms: inflections(word)}, len(terms)
	for i := len(terms) - 1; i >= 0; i-- {
		if !slices.ContainsFunc(terms[i].Forms, func(form string) bool { return slices.Contains(merged.Forms, form) }) {
			continue
		}
		for _, form := range merged.Forms {
			if !slices.Contains(terms[i].Forms, form) {
				terms[i].Forms = append(terms[i].Forms, form)
			}
		}
		merged, at = terms[i], i
		terms = slices.Delete(terms, i, i+1)
	}
	return slices.Insert(terms, at, merged)
}

// wordless reports runes that cannot make a word or phrase searchable on their own.
func wordless(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) }

func hasLetterOrNumber(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) })
}

// inflections expands query forms against unchanged indexes.
// clisearch's fold normalizes both query and command text.
func inflections(word string) []string {
	forms := []string{word}
	if len(word) < 2 || IsStopWord(word) || strings.ContainsFunc(word, func(r rune) bool { return r < 'a' || r > 'z' }) {
		return forms
	}
	bases := []string{word}
	for _, suffix := range []string{"s", "es", "ies", "ed", "ied", "ing"} {
		stem, ok := strings.CutSuffix(word, suffix)
		if !ok {
			continue
		}
		bases = append(bases, stem, stem+"e", stem+"y")
		if prefix, ok := strings.CutSuffix(stem, "y"); ok {
			bases = append(bases, prefix+"ie")
		}
		if strings.HasSuffix(stem, "ck") {
			bases = append(bases, strings.TrimSuffix(stem, "k"))
		}
		if len(stem) > 1 && stem[len(stem)-1] == stem[len(stem)-2] {
			bases = append(bases, stem[:len(stem)-1])
		}
	}
	for _, base := range bases {
		// Keep function words and ambiguous tokens literal.
		if IsStopWord(base) || base == "us" || base == "new" || base == "len" || len(base) < 2 || (len(base) == 2 && strings.ContainsRune("aiuyw", rune(base[1]))) || !strings.ContainsAny(strings.TrimSuffix(base, "e"), "aeiouy") {
			continue
		}
		variants := regular(base)
		if !slices.Contains(variants, word) {
			continue
		}
		for _, form := range variants {
			if !IsStopWord(form) && !slices.Contains(forms, form) {
				forms = append(forms, form)
			}
		}
	}
	return forms
}

// regular includes its base so suffix recovery uses the same spelling rules.
func regular(base string) []string {
	plural, past, present := base+"s", strings.TrimSuffix(base, "e")+"ed", base+"ing"
	if strings.HasSuffix(base, "s") || strings.HasSuffix(base, "x") || strings.HasSuffix(base, "z") || strings.HasSuffix(base, "ch") || strings.HasSuffix(base, "sh") {
		plural = base + "es"
	}
	var extra []string
	if len(base) > 4 && strings.HasSuffix(base, "c") {
		extra = append(extra, past, present, base+"ked", base+"king")
	}
	if strings.HasSuffix(base, "ue") || strings.HasSuffix(base, "ge") {
		extra = append(extra, base+"ing")
	}
	switch {
	case strings.HasSuffix(base, "y") && !vowel(base[len(base)-2]):
		plural, past = base[:len(base)-1]+"ies", base[:len(base)-1]+"ied"
	case base == "trie":
		return []string{base, plural}
	case strings.HasSuffix(base, "ie"):
		extra = append(extra, base[:len(base)-2]+"ying")
	case len(base) == 3 && strings.HasSuffix(base, "ee"):
		past = plural // seed and feed are words of their own
	case strings.HasSuffix(base, "e") && !strings.ContainsRune("eyo", rune(base[len(base)-2])):
		present = base[:len(base)-1] + "ing"
	default:
		sounds := strings.ReplaceAll(base, "qu", "q")
		n := len(sounds)
		vowels := 0
		for i := range len(sounds) {
			if vowel(sounds[i]) {
				vowels++
			}
		}
		if base != "ad" && n >= 2 && vowel(sounds[n-2]) && !vowel(sounds[n-1]) && !strings.ContainsRune("swxy", rune(sounds[n-1])) && (vowels > 1 || !strings.ContainsRune("fl", rune(sounds[n-1]))) {
			doubled := base + base[len(base)-1:]
			if vowels > 1 {
				extra = append(extra, past, present)
			} else if strings.HasSuffix(base, "z") {
				plural = doubled + "es"
			}
			past, present = doubled+"ed", doubled+"ing"
		}
	}
	if strings.HasSuffix(base, "o") {
		extra = append(extra, base+"es")
	}
	return append([]string{base, plural, past, present}, extra...)
}

func vowel(c byte) bool { return strings.ContainsRune("aeiouy", rune(c)) }
