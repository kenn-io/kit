package lexical_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/lexical"
)

func TestPrepareNatural(t *testing.T) {
	got, err := lexical.Literal().PrepareNatural(`invoice rounding "exact   phrase" of`)
	require.NoError(t, err)
	assert.Equal(t, []string{"exact phrase"}, got.Phrases)
	assert.Equal(t, lexical.Literal().Identity, got.Identity)
	bodies := []string{"try", "trie", "tried"}
	db := ftsDB(t, bodies)
	for _, tc := range []struct {
		query string
		words []string
		match string
		hits  []string
	}{
		{"the of", []string{"the", "of"}, `"the" OR "of"`, nil},
		{"café v2", []string{"café", "v2"}, `"café" OR "v2"`, nil},
		{"The invoice", []string{"invoice"}, "", nil},
		{"When is the closing scheduled?", []string{"closing", "scheduled"}, "", nil},
		{"Where'd the invoice go?", []string{"invoice", "go"}, "", nil},
		{"What’s the total amount due?", []string{"total", "amount", "due"}, "", nil},
		{"Whats the total amount due?", []string{"total", "amount", "due"}, "", nil},
		{"who was it", []string{"who", "was"}, "", nil},
		{`"connection reset" the what`, nil, `"connection reset"`, nil},
		{"invoices invoice test tests", []string{"invoices", "test"}, "", nil},
		{"map mappings", []string{"map"}, "", nil},
		{"try trie tries", []string{"try"}, "", bodies},
		{"trie try tries", []string{"trie"}, "", bodies},
		{"invoices, please", []string{"invoices"}, "", nil},
		{"$ invoice +", []string{"invoice"}, "", nil},
		{"⚠️ build failed", []string{"build", "failed"}, "", nil},
		{"cafe\u0301", []string{"cafe\u0301"}, "", nil},
		{`unclosed "quote`, []string{"unclosed", "quote"}, "", nil},
		{`"first phrase" "second phrase"`, nil, `"first phrase" AND "second phrase"`, nil},
		{`"click “save” " retry "next"`, []string{"retry"}, `"click “save”" AND "next"`, nil},
		{`"first”,"second"`, nil, `"first" AND "second"`, nil},
		{"“invoice rounding”", nil, `"invoice rounding"`, nil},
		{"„invoice rounding“ retry", []string{"retry"}, `"invoice rounding"`, nil},
		{"«invoice rounding»", nil, `"invoice rounding"`, nil},
		{"«\u00a0invoice rounding\u202f»", nil, `"invoice rounding"`, nil},
		{`"Home » Settings"`, nil, `"Home » Settings"`, nil},
		{"“Home « Settings”", nil, `"Home « Settings"`, nil},
		{"Profile » Privacy » Cookies", []string{"profile", "privacy", "cookies"}, "", nil},
		{"Back » «release notes»", []string{"back"}, `"release notes"`, nil},
		{"Settings » Privacy «release notes»", []string{"settings", "privacy"}, `"release notes"`, nil},
		{"«“release notes”»", nil, `"release notes"`, nil},
		{`5" «release notes»`, []string{"5", "release", "notes"}, "", nil},
		{`5" screen «release notes»`, []string{"5", "screen", "release", "notes"}, "", nil},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got, err := lexical.Literal().PrepareNatural(tc.query)
			require.NoError(t, err)
			var words []string
			for _, word := range got.Words {
				words = append(words, word.Text)
			}
			assert.Equal(t, tc.words, words)
			if tc.match != "" {
				assert.Equal(t, tc.match, got.Match)
			}
			if tc.hits != nil {
				assert.ElementsMatch(t, tc.hits, matchBodies(t, db, got.Match))
			}
		})
	}
	for _, query := range []string{`""`, "$ +", `"! ?"`, `"$" invoice`, "\"invoice\x00 rounding\"", `"👩‍💻" invoice`} {
		t.Run(query, func(t *testing.T) {
			got, err := lexical.Literal().PrepareNatural(query)
			require.Error(t, err)
			assert.Equal(t, lexical.Natural{}, got)
		})
	}
	_, err = (lexical.Analyzer{}).PrepareNatural("invoice")
	require.Error(t, err)
}

func TestStraightQuotes(t *testing.T) {
	assert.Equal(t, `"a" "b" "c" "d" ‘e’ ‹f›`, lexical.StraightQuotes(`“a” „b“ «c» "d" ‘e’ ‹f›`))
	assert.Equal(t, `"invoice rounding"`, lexical.StraightQuotes(`"invoice rounding”`))
	assert.Equal(t, "\"first\"\u00a0\"second\"", lexical.StraightQuotes("\"first”\u00a0\"second\""))
	assert.Equal(t, `"first" " second"`, lexical.StraightQuotes(`"first” " second"`))
	assert.Equal(t, `"first" "second"`, lexical.StraightQuotes(`“first" “second"`))
	assert.Equal(t, `"keep “login page” here" "next"`, lexical.StraightQuotes(`"keep “login page” here" „next“`))
	for _, text := range []string{
		`a » b » c`, `a « b`, `» "a « b"`, `5" «release notes»`,
		`"the “login page” error ", retry`, `"buy 6” screws " cheap`,
		`"keep „login page“ here"`, `"buy 6” screws",`, `"buy 6” screws "`,
	} {
		assert.Equal(t, text, lexical.StraightQuotes(text))
	}
}

func TestNaturalForms(t *testing.T) {
	for _, family := range [][]string{
		{"invoice", "invoices", "invoiced", "invoicing"},
		{"age", "ages", "aged", "aging", "ageing"},
		{"ad", "ads"},
		{"up", "ups", "upped", "upping"},
		{"go", "goes"},
		{"round", "rounds", "rounded", "rounding"},
		{"stop", "stops", "stopped", "stopping"},
		{"control", "controls", "controlled", "controlling"},
		{"fuel", "fuels", "fueled", "fueling", "fuelled", "fuelling"},
		{"duel", "duels", "dueled", "dueling", "duelled", "duelling"},
		{"gym", "gyms", "gymmed", "gymming"},
		{"policy", "policies"},
		{"box", "boxes", "boxed", "boxing"},
		{"quiz", "quizzes", "quizzed", "quizzing"},
		{"quip", "quips", "quipped", "quipping"},
		{"topaz", "topazes"},
		{"try", "tries", "tried", "trying"},
		{"use", "uses", "used", "using"},
		{"cache", "caches", "caching"},
		{"cookie", "cookies"},
		{"add", "adds", "added", "adding"},
		{"queue", "queues", "queued", "queuing", "queueing"},
		{"free", "freed", "freeing"},
		{"panic", "panics", "panicked", "panicking"},
		{"shellac", "shellacs", "shellacked", "shellacking"},
		{"dye", "dyed", "dyeing"},
		{"die", "died", "dying"},
		{"untie", "unties", "untied", "untying"},
		{"birdie", "birdies", "birdied", "birdieing"},
		{"pie", "pies", "pied", "pieing"},
		{"deploy", "deploys", "deployed", "deploying"},
		{"show", "shows", "showed"},
		{"video", "videos"},
		{"sync", "synced", "syncing"},
		{"spec", "specs", "specced"},
		{"toe", "toes", "toed", "toeing"},
	} {
		t.Run(family[0], func(t *testing.T) {
			db := ftsDB(t, family)
			for _, word := range family {
				got, err := lexical.Literal().PrepareNatural(word)
				require.NoError(t, err)
				require.Len(t, got.Words, 1)
				assert.ElementsMatch(t, family, matchBodies(t, db, got.Match), word)
			}
		})
	}
	for _, tc := range []struct{ query, miss string }{
		{"spring", "spre"},
		{"caring", "car"},
		{"filing", "filled"},
		{"https", "http"},
		{"seed", "see"},
		{"specked", "spec"},
		{"picked", "pic"},
		{"feed", "fee"},
		{"uses", "us"},
		{"added", "ad"},
		{"news", "new"},
		{"lens", "len"},
		{"his", "hi"},
		{"has", "ha"},
		{"ties", "ty"},
		{"trie", "trying"},
		{"aws", "awed"},
		{"dos", "doing"},
		{"passed", "pas"},
		{"missing", "mis"},
		{"calling", "cal"},
		{"stuffed", "stuf"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got, err := lexical.Literal().PrepareNatural(tc.query)
			require.NoError(t, err)
			assert.NotContains(t, got.Words[0].Forms, tc.miss)
			reverse, err := lexical.Literal().PrepareNatural(tc.miss)
			require.NoError(t, err)
			assert.NotContains(t, reverse.Words[0].Forms, tc.query)
		})
	}
}

func TestNaturalFTS(t *testing.T) {
	for _, tc := range []struct {
		query  string
		bodies []string
		counts map[string]int
	}{
		{"invoice rounding decision", []string{"rounding of invoices", "invoice rounding decision", "the invoiced total was rounded"}, map[string]int{"rounding of invoices": 2, "invoice rounding decision": 3, "the invoiced total was rounded": 2}},
		{`"the connection" retry`, []string{"the connection retry"}, map[string]int{"the connection retry": 3}},
		{`trie "trying"`, []string{"trying"}, map[string]int{"trying": 1}},
		{`tries "trying tried" retry`, []string{"trying tried retry"}, map[string]int{"trying tried retry": 2}},
		{`nil-pointer "nil-pointer" retry`, []string{"nil pointer retry"}, map[string]int{"nil pointer retry": 2}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			got, err := lexical.Literal().PrepareNatural(tc.query)
			require.NoError(t, err)
			db := ftsDB(t, tc.bodies)
			counts := map[string]int{}
			for _, term := range got.CountTerms {
				for _, body := range matchBodies(t, db, term.Match) {
					counts[body]++
				}
			}
			assert.Equal(t, tc.counts, counts)
		})
	}
}

func TestNaturalCJK(t *testing.T) {
	got, err := lexical.CharacterPhrase().PrepareNatural("SQLite 検索")
	require.NoError(t, err)
	require.Len(t, got.Words, 2)
	assert.Equal(t, `"検 索"`, got.Words[1].Match)
	tokens := map[string][]lexical.Token{
		"搜索引擎": {{Text: "搜索"}, {Text: "引擎"}},
		"T恤":   {{Text: "T恤"}},
		"t恤":   {{Text: "t"}, {Text: "恤"}},
	}
	var calls []string
	chinese, err := lexical.Chinese("runtime", func(text string) ([]lexical.Token, error) {
		calls = append(calls, text)
		return tokens[text], nil
	})
	require.NoError(t, err)
	for _, tc := range []struct {
		query  string
		bodies []string
		want   []string
		calls  []string
	}{
		{"搜索引擎 retry", []string{"搜索 引擎", "引擎", "retry"}, []string{"搜索 引擎", "retry"}, []string{"搜索引擎"}},
		{"T恤 RETRY", []string{"T恤", "retried"}, []string{"T恤", "retried"}, []string{"T恤"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			calls = nil
			got, err := chinese.PrepareNatural(tc.query)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, matchBodies(t, ftsDB(t, tc.bodies), got.Match))
			assert.Equal(t, tc.calls, calls)
		})
	}
	calls = nil
	for _, tc := range []struct{ query, match string }{
		{`搜索引擎 かな`, `"搜索引擎" OR "かな"`},
		{`"搜索引擎"`, `"搜索引擎"`},
	} {
		got, err = chinese.PrepareNatural(tc.query)
		require.NoError(t, err)
		assert.Equal(t, tc.match, got.Match)
	}
	assert.Empty(t, calls)
	got, err = chinese.PrepareNatural(`搜索引擎 "搜索引擎 T恤"`)
	require.NoError(t, err)
	assert.Equal(t, []string{"搜索引擎"}, calls)
	require.Len(t, got.CountTerms, 2)
	assert.Equal(t, got.Words[0].Match, got.CountTerms[0].Match)
	assert.Equal(t, `"T恤"`, got.CountTerms[1].Match)
	calls = nil
	got, err = chinese.PrepareNatural("搜索\x00 invoice")
	require.Error(t, err)
	assert.Equal(t, lexical.Natural{}, got)
	assert.Empty(t, calls)
	failure := errors.New("segment failed")
	chinese.Segment = func(string) ([]lexical.Token, error) { return nil, failure }
	_, err = chinese.PrepareNatural("搜索")
	require.ErrorIs(t, err, failure)
}
