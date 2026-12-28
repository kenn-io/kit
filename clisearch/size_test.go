package clisearch_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/clisearch"
)

func sampleTree() *cobra.Command {
	root := &cobra.Command{Use: "tool"}
	for i := range 30 {
		cmd := runnable(fmt.Sprintf("item%02d", i), "needle comment details")
		if i%3 == 0 {
			cmd.Aliases = []string{"remove"}
		}
		if i%5 == 0 {
			clisearch.SetKeywords(cmd, "issue", "migrate")
		}
		cmd.Flags().Bool("all", false, "include every record")
		root.AddCommand(cmd)
	}
	return root
}

func BenchmarkSearch(b *testing.B) {
	root := &cobra.Command{Use: "tool"}
	for i := range 500 {
		cmd := runnable(fmt.Sprintf("record%03d", i), "Search archived records by author and date")
		cmd.Flags().String("author", "", "filter by author name")
		cmd.Flags().String("since", "", "include records after date")
		if i%10 == 0 {
			clisearch.SetKeywords(cmd, "find history lookup")
		}
		root.AddCommand(cmd)
	}
	b.ReportAllocs()
	for b.Loop() {
		clisearch.Search(root, "find records by author", 5, clisearch.Options{})
	}
}

func TestTypicalTextSize(t *testing.T) {
	root := sampleTree()
	var output bytes.Buffer
	root.SetOut(&output)
	require.NoError(t, clisearch.RenderText(root, clisearch.Response{Query: "comment", Results: clisearch.Search(root, "comment", 5, clisearch.Options{})}))
	assert.Less(t, output.Len(), 1024)
	t.Logf("five results and hint: %d bytes", output.Len())
}
