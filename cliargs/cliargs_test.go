package cliargs_test

import (
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/cliargs"
)

func TestRefuseExtra(t *testing.T) {
	tests := []struct {
		args    string
		wantRan string
		wantErr string
	}{
		{args: "pause", wantRan: "pause"},
		{args: "pause ../other-repo", wantErr: `unknown command "../other-repo" for "tool pause"`},
		{args: "show a b", wantRan: "show a b"},
		{args: "community"},
		{args: "community list", wantRan: "list"},
		{args: "community lst", wantErr: "unknown command \"lst\" for \"tool community\"\n\nDid you mean this?\n\tlist"},
		{args: "community zzz", wantErr: `unknown command "zzz" for "tool community"`},
		{args: "remote", wantRan: "remote"},
		{args: "remote ad", wantErr: "unknown command \"ad\" for \"tool remote\"\n\nDid you mean this?\n\tadd"},
		{args: "completion bsh", wantErr: "unknown command \"bsh\" for \"tool completion\"\n\nDid you mean this?\n\tbash\n\tfish\n\tzsh"},
		{args: "help community list"},
		{args: "puase", wantErr: "unknown command \"puase\" for \"tool\"\n\nDid you mean this?\n\tpause\n"},
	}
	for _, tt := range tests {
		t.Run(tt.args, func(t *testing.T) {
			var ran string
			record := func(cmd *cobra.Command, args []string) {
				ran = strings.Join(append([]string{cmd.Name()}, args...), " ")
			}
			root := &cobra.Command{Use: "tool", SilenceUsage: true, SilenceErrors: true}
			community := &cobra.Command{Use: "community"}
			community.AddCommand(&cobra.Command{Use: "list", Run: record})
			remote := &cobra.Command{Use: "remote", Run: record}
			remote.AddCommand(&cobra.Command{Use: "add", Run: record})
			root.AddCommand(community, remote,
				&cobra.Command{Use: "pause", Run: record},
				&cobra.Command{Use: "show", Args: cobra.ArbitraryArgs, Run: record})
			// Some tools create help early to group or document it.
			root.InitDefaultHelpCmd()
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			cliargs.RefuseExtra(root)
			root.SetArgs(strings.Fields(tt.args))

			err := root.ExecuteContext(t.Context())

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.wantErr)
			}
			assert.Equal(t, tt.wantRan, ran)
		})
	}
}

func TestRefuseExtraChecksRunnableRoot(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantRan bool
		wantErr string
	}{
		{name: "no words", args: []string{}, wantRan: true},
		{name: "after terminator", args: []string{"--", "extra"}, wantErr: `unknown command "extra" for "tool"`},
		{name: "empty word", args: []string{""}, wantErr: "unknown command \"\" for \"tool\"\n\nDid you mean this?\n\tadd\n\tcompletion"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ran bool
			root := &cobra.Command{
				Use: "tool", SilenceUsage: true, SilenceErrors: true,
				Run: func(*cobra.Command, []string) { ran = true },
			}
			root.AddCommand(&cobra.Command{Use: "add", Run: func(*cobra.Command, []string) {}})
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			cliargs.RefuseExtra(root)
			root.SetArgs(tt.args)

			err := root.ExecuteContext(t.Context())

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.wantErr)
			}
			assert.Equal(t, tt.wantRan, ran)
		})
	}
}

func TestRefuseExtraMarksHelpOnlyGroups(t *testing.T) {
	root := &cobra.Command{Use: "tool"}
	group := &cobra.Command{Use: "group"}
	leaf := &cobra.Command{Use: "leaf", Run: func(*cobra.Command, []string) {}}
	group.AddCommand(leaf)
	root.AddCommand(group)

	cliargs.RefuseExtra(root)

	assert.Equal(t, "true", group.Annotations[cliargs.HelpOnlyAnnotation])
	assert.NotContains(t, leaf.Annotations, cliargs.HelpOnlyAnnotation)
	assert.NotContains(t, root.Annotations, cliargs.HelpOnlyAnnotation)
}
