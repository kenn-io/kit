// Package lexical prepares literal, phrase, and analyzer-specific full-text
// queries and records the analyzer identity that must match the index.
//
// PrepareNatural requires quoted phrases and uses unquoted words for ranking.
// CountTerms includes words from required phrases, including stop words.
// Without phrases, any word matches. Regular English forms expand the query
// without changing index text or analyzer identities.
//
// Three identities stay distinct. Literal quoting does not segment text.
// Character-phrase analysis preserves adjacency of Han, Hiragana, Katakana,
// and Hangul characters; it is not morphological analysis. Chinese
// segmentation is performed by a caller-supplied segmenter whose runtime and
// dictionary fingerprint is part of the identity. This package does not
// install that runtime.
//
// CJK search is off on the zero CJK value. The ordinary full-text index
// answers every query until the caller turns the second index on:
//
//	cjk := lexical.EnableCharacterPhrase()
//	switch cjk.IndexFor(query) {
//	case lexical.IndexOrdinary:
//	    // Query the stock full-text index.
//	case lexical.IndexCJK:
//	    analyzer, _ := cjk.Analyzer(query)
//	    prepared, _ := analyzer.PrepareLiteral(query)
//	    // Query the caller's CJK index with prepared.Match.
//	}
//
// IndexFor chooses the CJK index when the text contains Han, Hangul,
// Hiragana, or Katakana. A mixed query such as "run 搜索" uses that index
// too. Digits, punctuation, and ordinary words stay on the stock index.
// The caller creates the second index and names it. sqlitefts.New receives
// it through WithIndexTable. postgres.LexicalMapping.Vector names the stored
// search vector. clickhouse.TextRequest names Table and TextColumn. This
// package does not create those indexes.
//
// EnableCharacterPhrase stores Han, kana, and Hangul as adjacent characters
// and keeps a Latin run as one word. EnableChinese is the same switch with
// a caller-supplied dictionary cutter for Han text. Kana and Hangul stay
// unsegmented, and the caller keeps the dictionary files. Index and query
// preparation must use the same identity.
//
// SplitUnspaced finds the words that need a substring match because their
// script puts no spaces between words. It takes one typed word, so callers
// handle quoted phrases first. Ordinary words are not split again: "foo,bar"
// stays whole. Pass each unspaced word to sqlitefts.Contains or
// postgres.Contains, which need no second index but scan every eligible row.
// Callers choose the matching; ordinary text uses textmatch. The fold
// argument receives SQL expressions, so textmatch.Fold can't be passed as it.
// On PostgreSQL pass postgres.Fold. With sqlitefts, store Fold(text) and
// search it for Fold(word) with a nil fold, or register Fold as a SQL function
// and have fold call it.
//
// Intentional query syntax uses PrepareAdvanced and is not inferred from
// punctuation.
package lexical
