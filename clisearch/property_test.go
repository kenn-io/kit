//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package clisearch_test

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/clisearch"
	"hegel.dev/go/hegel"
)

// sizedBytes and sizedText draw the length first, because Hegel's own lengths
// are mostly short. A failure still shrinks to the shortest value that causes it.
func sizedBytes(maxSize int) hegel.Generator[[]byte] {
	return hegel.Composite(func(tc hegel.TestCase) []byte {
		size := hegel.Draw(tc, hegel.Integers(0, maxSize))
		return hegel.Draw(tc, hegel.Binary(size, size))
	})
}

func sizedText(maxSize int) hegel.Generator[string] {
	return hegel.Composite(func(tc hegel.TestCase) string {
		size := hegel.Draw(tc, hegel.Integers(0, maxSize))
		return hegel.Draw(tc, hegel.Text().MinSize(size).MaxSize(size))
	})
}

// queries is arbitrary text, a sampled example or raw bytes. Samples include
// blank text, which arbitrary text almost never produces.
func queries() hegel.Generator[string] {
	raw := hegel.Map(sizedBytes(50), func(b []byte) string { return string(b) })
	samples := hegel.SampledFrom([]string{"needle", "remove", "TICKET!", "migrat", "comment", "the and", "", " \t"})
	return hegel.OneOf(samples, sizedText(49), raw, raw)
}

// limits covers the full int domain but favors the accepted 1–20 range and its
// boundaries.
func limits() hegel.Generator[int] {
	near := hegel.Integers(-5, 24)
	return hegel.OneOf(
		near, near,
		hegel.SampledFrom([]int{math.MinInt, -1, 0, 1, 19, 20, 21, math.MaxInt}),
		hegel.Integers(math.MinInt, math.MaxInt),
	)
}

// nonASCIILetters lists every letter outside ASCII that this Go version knows.
func nonASCIILetters() []string {
	var letters []string
	for c := rune(utf8.RuneSelf); c <= unicode.MaxRune; c++ {
		if unicode.IsLetter(c) {
			letters = append(letters, string(c))
		}
	}
	return letters
}

// drawPermutation returns a permutation of [0, n). Zero draws keep the order,
// so a failure shrinks to the fewest swaps that still cause it.
func drawPermutation(tc hegel.TestCase, n int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	for i := n - 1; i > 0; i-- {
		j := i - hegel.Draw(tc, hegel.Integers(0, i))
		order[i], order[j] = order[j], order[i]
	}
	return order
}

func TestCommandSearchAgreementProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		query, limit := hegel.Draw(ht, queries()), hegel.Draw(ht, limits())
		root := commandTree()
		root.SilenceErrors = true
		root.SilenceUsage = true
		// Enough matches for every accepted limit to truncate the results.
		for i := range 25 {
			root.AddCommand(runnable(fmt.Sprintf("item%02d", i), "needle comment details"))
		}
		var got clisearch.Response
		sentinel := errors.New("usage")
		opts := clisearch.Options{
			UsageError: func(err error) error { return fmt.Errorf("%w: %w", sentinel, err) },
			Render:     func(_ *cobra.Command, response clisearch.Response) error { got = response; return nil },
		}
		root.AddCommand(clisearch.NewCommand(root, opts))
		root.SetArgs([]string{"cli", "search", fmt.Sprintf("--limit=%d", limit), "--", query})
		err := root.ExecuteContext(ht.Context())
		if strings.TrimSpace(query) == "" || limit < 1 || limit > 20 {
			require.ErrorIs(ht, err, sentinel)
			return
		}
		require.NoError(ht, err)
		assert.Equal(ht, clisearch.Response{Query: query, Results: clisearch.Search(root, query, limit, opts)}, got)
	}, hegel.WithTestCases(2000))
}

func TestSearchSparseFieldProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(0, 500))
		root := &cobra.Command{Use: "tool"}
		keyword := runnable("target", "")
		clisearch.SetKeywords(keyword, "needle")
		root.AddCommand(keyword, runnable("aaa", "needle"))
		for i := range count {
			root.AddCommand(runnable(fmt.Sprintf("extra%d", i), "unrelated"))
		}
		got := clisearch.Search(root, "needle", 20, clisearch.Options{})
		require.Len(ht, got, 2)
		assert.Equal(ht, "tool target", got[0].Command)
	}, hegel.WithTestCases(1000))
}

func TestSearchCandidatePriorityProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(0, 100))
		root := &cobra.Command{Use: "tool"}
		root.AddCommand(runnable("exact", "quartz"), runnable("synonym", "zephyr"), runnable("prefix", "quartzen"), runnable("synprefix", "zephyren"))
		for i := range count {
			root.AddCommand(runnable(fmt.Sprintf("other%d", i), "quartz"))
		}
		got := clisearch.Search(root, "quartz", 20, clisearch.Options{Synonyms: map[string][]string{"quartz": {"zephyr"}}})
		// Exact evidence must remain ahead even when expansions are rarer.
		require.NotEmpty(ht, got)
		assert.Equal(ht, "tool exact", got[0].Command)
	}, hegel.WithTestCases(1000))
}

func TestSearchArbitraryBytesKnownHitProperty(t *testing.T) {
	root := &cobra.Command{Use: "tool"}
	root.AddCommand(runnable("target", "quartz"))
	hegel.Test(t, func(ht *hegel.T) {
		raw := hegel.Draw(ht, sizedBytes(49))
		got := clisearch.Search(root, string(raw)+" quartz", 5, clisearch.Options{})
		require.Len(ht, got, 1)
		assert.Equal(ht, "tool target", got[0].Command)
	}, hegel.WithTestCases(2000))
}

func TestSearchNormalizedFlagShadowProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		depth := hegel.Draw(ht, hegel.Integers(0, 2))
		hidden, warm := hegel.Draw(ht, hegel.Booleans()), hegel.Draw(ht, hegel.Booleans())
		root := &cobra.Command{Use: "tool"}
		armed := false
		root.SetGlobalNormalizationFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
			if armed {
				panic("normalizer called")
			}
			return pflag.NormalizedName(strings.ReplaceAll(name, "_", "-"))
		})
		root.PersistentFlags().String("output_format", "", "ancestorneedle")
		group := &cobra.Command{Use: "group"}
		root.AddCommand(group)
		leaf := runnable("leaf", "")
		group.AddCommand(leaf)
		sets := []*pflag.FlagSet{leaf.Flags(), leaf.PersistentFlags(), group.PersistentFlags()}
		set := sets[depth]
		set.String("output_format", "", "localneedle")
		if hidden {
			require.NoError(ht, set.MarkHidden("output_format"))
		} else {
			require.NoError(ht, set.MarkDeprecated("output_format", "obsolete"))
		}
		if warm {
			require.NoError(ht, leaf.ParseFlags(nil))
		}
		// Arm the trap after fixture construction and optional Cobra warmup.
		armed = true
		assert.Empty(ht, clisearch.Search(root, "ancestorneedle", 20, clisearch.Options{}))
	}, hegel.WithTestCases(1000))
}

func TestSearchAlternativesDoNotAccumulateProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		seed := hegel.Draw(ht, hegel.Integers[uint](0, math.MaxUint))
		count := hegel.Draw(ht, hegel.Integers(2, 5))
		query := fmt.Sprintf("target%d", seed)
		alternatives := make([]string, count)
		for i := range alternatives {
			alternatives[i] = fmt.Sprintf("candidate%d%d", seed, i)
		}
		root := &cobra.Command{Use: "tool"}
		root.AddCommand(
			runnable("exact", query),
			runnable("single", alternatives[0]),
			runnable("multiple", strings.Join(alternatives, " ")),
		)
		got := clisearch.Search(root, query, 20, clisearch.Options{Synonyms: map[string][]string{query: alternatives}})
		assert.Equal(ht, []string{"tool exact", "tool single", "tool multiple"}, paths(got))
	}, hegel.WithTestCases(2000))
}

func TestSearchInsertionOrderProperty(t *testing.T) {
	// Exercise traversal order instead of letting Cobra canonicalize both trees.
	sorting := cobra.EnableCommandSorting
	cobra.EnableCommandSorting = false
	t.Cleanup(func() { cobra.EnableCommandSorting = sorting })
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(4, 40))
		seed := hegel.Draw(ht, hegel.Integers[uint](0, math.MaxUint))
		term := fmt.Sprintf("needle%d", seed)
		summaries := make([]string, count)
		for i := range summaries {
			// Pairs have identical evidence (ties); other pairs have different scores.
			summaries[i] = strings.Repeat(term+" ", 1+i/2) + "unrelated"
		}
		build := func(order []int) *cobra.Command {
			root := &cobra.Command{Use: "tool"}
			group := &cobra.Command{Use: "group"}
			root.AddCommand(group)
			for _, i := range order {
				group.AddCommand(runnable(fmt.Sprintf("item%02d", i), summaries[i]))
			}
			return root
		}
		a := clisearch.Search(build(drawPermutation(ht, count)), term, 20, clisearch.Options{})
		b := clisearch.Search(build(drawPermutation(ht, count)), term, 20, clisearch.Options{})
		assert.Len(ht, a, min(count, 20))
		assert.Equal(ht, a, b)
	}, hegel.WithTestCases(2000))
}

func TestSearchQueryOrderDoesNotChangeRankingProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		seed := hegel.Draw(ht, hegel.Integers[uint](0, math.MaxUint))
		count := hegel.Draw(ht, hegel.Integers(2, 5))
		terms := make([]string, count)
		for i := range terms {
			terms[i] = fmt.Sprintf("term%dq%d", seed, i)
		}
		root := &cobra.Command{Use: "tool"}
		root.AddCommand(runnable("both", strings.Join(terms, " ")))
		for i, term := range terms {
			root.AddCommand(runnable(fmt.Sprintf("entry%d", i), term))
		}
		forward := clisearch.Search(root, strings.Join(terms, " "), 20, clisearch.Options{})
		// Different punctuation/case still denotes the same normalized terms.
		reordered := append(slices.Clone(terms), terms[hegel.Draw(ht, hegel.Integers(0, count-1))])
		slices.Reverse(reordered)
		reverse := clisearch.Search(root, strings.ToUpper(strings.Join(reordered, "! ")), 20, clisearch.Options{})
		permuted := make([]string, len(reordered))
		for i, j := range drawPermutation(ht, len(reordered)) {
			permuted[i] = reordered[j]
		}
		shuffled := clisearch.Search(root, strings.Join(permuted, " "), 20, clisearch.Options{})
		require.Len(ht, forward, len(terms)+1)
		assert.Equal(ht, "tool both", forward[0].Command)
		assert.Equal(ht, forward, reverse)
		assert.Equal(ht, forward, shuffled)
	}, hegel.WithTestCases(2000))
}

func TestSearchRepeatedQueryTermsDoNotChangeRankingProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		seed := hegel.Draw(ht, hegel.Integers[uint](0, math.MaxUint))
		repeats := hegel.Draw(ht, hegel.Integers(2, 5))
		first := fmt.Sprintf("first%d", seed)
		second := fmt.Sprintf("second%d", seed)
		root := &cobra.Command{Use: "tool"}
		root.AddCommand(runnable("single", first), runnable("repeated", second+" "+second))

		got := clisearch.Search(root, first+" "+second, 5, clisearch.Options{})
		repeated := clisearch.Search(root, strings.Repeat(first+" ", repeats)+second, 5, clisearch.Options{})
		require.Len(ht, got, 2)
		assert.Equal(ht, "tool repeated", got[0].Command)
		assert.Equal(ht, got, repeated)
	}, hegel.WithTestCases(2000))
}

func TestSearchUnicodePrefixProperty(t *testing.T) {
	letter := hegel.SampledFrom(nonASCIILetters())
	hegel.Test(t, func(ht *hegel.T) {
		size := hegel.Draw(ht, hegel.Integers(1, 50))
		prefix := strings.Join(hegel.Draw(ht, hegel.Lists(letter).MinSize(size).MaxSize(size)), "")
		word := prefix + hegel.Draw(ht, letter)
		root := &cobra.Command{Use: "tool"}
		root.AddCommand(runnable("one", word))
		got := clisearch.Search(root, prefix, 20, clisearch.Options{})
		if utf8.RuneCountInString(prefix) < 3 {
			assert.Empty(ht, got)
			return
		}
		assert.Equal(ht, []clisearch.Result{{Command: "tool one", Summary: word, Usage: "tool one"}}, got)
	}, hegel.WithTestCases(2000))
}

type failAtWriter struct {
	remaining int
	err       error
}

func (w *failAtWriter) Write(p []byte) (int, error) {
	if w.remaining == 0 {
		return 0, w.err
	}
	w.remaining--
	return len(p), nil
}

func TestRenderTextErrorIdentityProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(0, 20))
		at := hegel.Draw(ht, hegel.Integers(0, count))
		root := &cobra.Command{Use: "tool"}
		sentinel := errors.New("writer failure")
		root.SetOut(&failAtWriter{remaining: at, err: sentinel})
		response := clisearch.Response{Results: make([]clisearch.Result, count)}
		for i := range response.Results {
			response.Results[i] = clisearch.Result{Command: fmt.Sprintf("tool item%d", i), Summary: "quartz"}
		}
		assert.ErrorIs(ht, clisearch.RenderText(root, response), sentinel)
	}, hegel.WithTestCases(1000))
}
