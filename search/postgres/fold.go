package postgres

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/search/textmatch"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/unicode/rangetable"
	"golang.org/x/text/width"
)

// Fold returns a SQL expression that folds the text expression expr as
// textmatch.Fold does, whatever the locale of the database or of expr. It
// repeats expr, so a ? in expr needs its argument once for each repetition, as
// Contains, which Fold can be passed to, supplies.
//
// The two match except for text with more than 30 combining marks in a row,
// where textmatch.Fold inserts U+034F and the SQL doesn't. SQL also differs
// from textmatch.Fold on combining sequences newer than the server's Unicode
// version, which it neither composes nor reorders.
//
// The database must use UTF8, and the server must have ICU, which is
// PostgreSQL's default build.
//
// Use a function made from FoldBody in index expressions and generated columns,
// so that a kit update can't change them.
func Fold(expr string) string {
	// The round trip through cstring drops the collation the body ends with,
	// which a caller's own COLLATE would otherwise conflict with.
	return "textin(textout(" + FoldBody("("+expr+")") + "))"
}

// FoldBody returns the body of a SQL function that folds its text parameter
// name as Fold does. It repeats name, so name must not be a larger expression:
//
//	CREATE FUNCTION fold(value text) RETURNS text
//	LANGUAGE sql IMMUTABLE PARALLEL SAFE RETURN <FoldBody("value")>
//
// Don't mark the function STRICT, which stops PostgreSQL from inlining it; a
// NULL value already gives NULL. Paste the output into a migration instead of
// calling FoldBody there, since a kit update can change it. The output is
// ASCII and holds no ?. The requirements of Fold apply.
func FoldBody(name string) string {
	return strings.ReplaceAll(foldTemplate(), foldParam, name)
}

// foldParam stands for the parameter in foldTemplate. The SQL holds no other
// NUL, since quoteASCII escapes control characters.
const foldParam = "\x00"

// foldTemplate derives the SQL from textmatch.Fold by asking it about every
// character.
var foldTemplate = sync.OnceValue(func() string {
	// A mark that composes with nothing, so Fold drops it only after a letter
	// that loses its marks.
	const probe = "\u034f"
	lower := cases.Lower(language.Und)
	// PostgreSQL 16 normalizes with Unicode 15, and a server may not lowercase a
	// letter newer than that, so those are listed in both cases.
	serverKnows := rangetable.Assigned("15.0.0")
	var needsFold, letters, marks, checked []rune
	mapped := map[rune]string{}
	for r := rune(1); r <= unicode.MaxRune; r++ {
		// Characters with no name (unassigned or private) and Han ideographs have
		// no case, accents, or other forms.
		if !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z) ||
			unicode.Is(unicode.Unified_Ideograph, r) {
			continue
		}
		checked = append(checked, r)
		s := string(r)
		folded, lowered := textmatch.Fold(s), lower.String(s)
		if unicode.Is(unicode.Mn, r) {
			marks = append(marks, r)
		}
		// Besides characters Fold changes, alone or ending a word, lower() can't
		// fold one that joins the character before it.
		newer := folded != s && !unicode.Is(serverKnows, r)
		if folded != lowered || newer || textmatch.Fold("a"+s) != lower.String("a"+s) ||
			unicode.Is(unicode.M, r) || !norm.NFC.PropertiesString(s).BoundaryBefore() {
			needsFold = append(needsFold, r)
		}
		if norm.NFD.String(s) != s {
			continue
		}
		forms := []string{lowered}
		if newer {
			forms = append(forms, s)
		}
		for _, form := range forms {
			if folded != form {
				letter, _ := utf8.DecodeRuneInString(form)
				mapped[letter] = folded
			}
		}
		// Marks are removed before lowercasing, so both cases are listed.
		if textmatch.Fold(s+probe) == folded {
			letters = append(letters, r)
		}
	}

	// translate() lists: common letters, full-width letters and digits, and
	// newer and other scripts' letters.
	var from, to, wideFrom, wideTo, rareFrom, rareTo strings.Builder
	var expansions, wideReplaces, accentReplaces [][2]string
	wide, rare, accentMap := map[rune]bool{}, map[rune]bool{}, map[rune]string{}
	for _, letter := range slices.Sorted(maps.Keys(mapped)) {
		folded := mapped[letter]
		switch {
		case utf8.RuneCountInString(folded) > 1:
			expansions = append(expansions, [2]string{string(letter), folded})
			if letter == 'ß' {
				accentReplaces = append(accentReplaces, [2]string{string(letter), folded})
				accentMap[letter] = folded
			}
		case unicode.Is(serverKnows, letter) && width.LookupRune(letter).Kind() == width.EastAsianFullwidth:
			wide[letter] = true
			wideFrom.WriteRune(letter)
			wideTo.WriteString(folded)
			wideReplaces = append(wideReplaces, [2]string{string(letter), folded})
		case unicode.In(letter, unicode.Latin, unicode.Greek, unicode.Common, unicode.Inherited) &&
			unicode.Is(serverKnows, letter):
			from.WriteRune(letter)
			to.WriteString(folded)
			if !unicode.Is(unicode.M, letter) {
				accentReplaces = append(accentReplaces, [2]string{string(letter), folded})
				accentMap[letter] = folded
			}
		default:
			rare[letter] = true
			rareFrom.WriteRune(letter)
			rareTo.WriteString(folded)
		}
	}

	var needsMapping, needsWide, needsWideOrRare, needsRare []rune
	isMapped := func(r rune) bool {
		_, ok := mapped[r]
		return ok
	}
	isWide := func(r rune) bool { return wide[r] }
	isRare := func(r rune) bool { return rare[r] }
	for _, r := range needsFold {
		decomposed := norm.NFD.String(string(r))
		// The leading letter lowercases a capital sigma as the end of a word.
		lowered := lower.String("a" + decomposed)[1:]
		if strings.ContainsFunc(decomposed, isMapped) || strings.ContainsFunc(lowered, isMapped) {
			needsMapping = append(needsMapping, r)
		}
		holdsWide := strings.ContainsFunc(decomposed, isWide) || strings.ContainsFunc(lowered, isWide)
		if holdsWide {
			needsWide = append(needsWide, r)
		}
		holdsRare := strings.ContainsFunc(decomposed, isRare) || strings.ContainsFunc(lowered, isRare)
		if holdsRare {
			needsRare = append(needsRare, r)
		}
		if holdsRare || holdsWide {
			needsWideOrRare = append(needsWideOrRare, r)
		}
	}

	applyMap := func(s string, m map[rune]string) string {
		var out strings.Builder
		for _, r := range s {
			if rep, ok := m[r]; ok {
				out.WriteString(rep)
			} else {
				out.WriteRune(r)
			}
		}
		return out.String()
	}
	wideMap := map[rune]string{}
	for r := range wide {
		wideMap[r] = mapped[r]
	}
	yoWideFold := func(s string) string {
		return applyMap(strings.ReplaceAll(lower.String(s), "ё", "е"), wideMap)
	}
	accentStripped := func(s string) string {
		return lower.String(strings.Map(func(r rune) rune {
			if r >= '\u0300' && r <= '\u036f' {
				return -1
			}
			return r
		}, norm.NFD.String(s)))
	}
	var notYoWide, notAccented, needsAccent []rune
	for _, r := range checked {
		s := string(r)
		folded, afterA := textmatch.Fold(s), textmatch.Fold("a"+s)
		// Marks, characters that join the one before, and newer characters that
		// folding changes always fall through to the general branches.
		alwaysExclude := unicode.Is(unicode.M, r) ||
			!norm.NFC.PropertiesString(s).BoundaryBefore() ||
			(folded != s && !unicode.Is(serverKnows, r))
		if alwaysExclude ||
			yoWideFold(s) != folded ||
			yoWideFold("a"+s) != afterA {
			notYoWide = append(notYoWide, r)
		}
		stripped, strippedAfterA := accentStripped(s), accentStripped("a"+s)
		accented, accentedAfterA := applyMap(stripped, accentMap), applyMap(strippedAfterA, accentMap)
		if alwaysExclude || accented != folded || accentedAfterA != afterA {
			notAccented = append(notAccented, r)
		} else if accented != stripped || accentedAfterA != strippedAfterA {
			needsAccent = append(needsAccent, r)
		}
	}

	// Reading the value in the root locale keeps the locale of its database or
	// column from changing the result, or from rejecting the regexps. Every
	// function of it below inherits the collation.
	const value = foldParam + ` COLLATE "und-x-icu"`
	// holds is true when the value has none of runes.
	holds := func(runes []rune) string {
		return value + " !~ " + quoteASCII(bracketExpression(runes))
	}
	yoWide := "replace(lower(" + value + "), " + quoteASCII("ё") + ", " + quoteASCII("е") + ")"
	yoWideBranch := "CASE WHEN " + holds(needsWide) + " THEN " + yoWide +
		" ELSE " + replaceAll(yoWide, wideReplaces) + " END"
	accented := "lower(regexp_replace(normalize(" + value + ", NFD), " +
		quoteASCII("[\u0300-\u036f]+") + ", '', 'g'))"
	accentedBranch := "CASE WHEN " + holds(needsAccent) + " THEN " + accented +
		" ELSE " + replaceAll(accented, accentReplaces) + " END"
	// All marks after Latin and Greek letters go.
	stripped := "regexp_replace(normalize(" + value + ", NFD), " +
		quoteASCII("("+bracketExpression(letters)+")"+bracketExpression(marks)+"+") + ", " +
		quoteASCII(`\1`) + ", 'g')"
	// So does the diaeresis of ё. Reversed, a lookahead finds every diaeresis of
	// an е, however many marks sit between them.
	stripped = "reverse(regexp_replace(reverse(" + stripped + "), " +
		quoteASCII("\u0308(?="+bracketExpression(marks)+"*[еЕ])") + ", '', 'g'))"
	stripped = "lower(" + stripped + ")"
	// translate() scans its whole list for every character, so the full-width
	// letters and the rare ones, which are most of the list, are in it only for
	// values that hold one. It ignores the unused end of the longer to list.
	translated := "translate(" + stripped + ", CASE" +
		" WHEN " + holds(needsWideOrRare) + " THEN " + quoteASCII(from.String()) +
		" WHEN " + holds(needsRare) + " THEN " + quoteASCII(from.String()+wideFrom.String()) +
		" ELSE " + quoteASCII(from.String()+wideFrom.String()+rareFrom.String()) +
		" END, " + quoteASCII(to.String()+wideTo.String()+rareTo.String()) + ")"
	translated = replaceAll(translated, expansions)
	// The last COLLATE keeps "und-x-icu" out of the caller's comparisons.
	return "CASE WHEN octet_length(" + foldParam + ") = char_length(" + foldParam + ") OR " +
		holds(needsFold) + " THEN lower(" + value + ")" +
		" WHEN " + holds(notYoWide) + " THEN " + yoWideBranch +
		" WHEN " + holds(notAccented) + " THEN " + accentedBranch +
		" WHEN " + holds(needsMapping) + " THEN normalize(" + stripped + ", NFC)" +
		" ELSE normalize(" + translated + ", NFC)" +
		` END COLLATE "default"`
})

func replaceAll(expr string, pairs [][2]string) string {
	for _, p := range pairs {
		expr = "replace(" + expr + ", " + quoteASCII(p[0]) + ", " + quoteASCII(p[1]) + ")"
	}
	return expr
}

// bracketExpression matches any of runes, which are in order and hold no ASCII
// punctuation.
func bracketExpression(runes []rune) string {
	var class strings.Builder
	class.WriteByte('[')
	for i := 0; i < len(runes); {
		end := i
		for end+1 < len(runes) && runes[end+1] == runes[end]+1 {
			end++
		}
		class.WriteRune(runes[i])
		if end > i {
			if end > i+1 {
				class.WriteByte('-')
			}
			class.WriteRune(runes[end])
		}
		i = end + 1
	}
	class.WriteByte(']')
	return class.String()
}

// quoteASCII writes s as an ASCII string literal, so a migration holds no
// invisible marks an editor could normalize, and no ? a driver could take for a
// placeholder.
func quoteASCII(s string) string {
	var out strings.Builder
	out.WriteString("E'")
	for _, r := range s {
		switch {
		case r < ' ' || r == '\'' || r == '\\' || r == '?':
			fmt.Fprintf(&out, `\x%02x`, r)
		case r <= '~':
			out.WriteRune(r)
		case r <= 0xffff:
			fmt.Fprintf(&out, `\u%04x`, r)
		default:
			fmt.Fprintf(&out, `\U%08x`, r)
		}
	}
	out.WriteByte('\'')
	return out.String()
}
