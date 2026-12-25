package cliflag_test

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/kit/cliflag"
)

func TestRejectBlank(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "left out"},
		{name: "value", args: []string{"--account", "a", "--tag", "b,c", "--repo", "d"}},
		{name: "empty", args: []string{"--account", ""}, wantErr: "invalid --account: blank value"},
		{name: "spaces", args: []string{"--account=  "}, wantErr: "invalid --account: blank value"},
		{name: "inherited", args: []string{"--project="}, wantErr: "invalid --project: blank value"},
		{name: "empty list", args: []string{"--tag", ""}, wantErr: "invalid --tag: blank value"},
		{name: "blank list item", args: []string{"--tag", "a, "}, wantErr: "invalid --tag: blank value"},
		{name: "blank repeated item", args: []string{"--repo", "", "--repo", "a"}, wantErr: "invalid --repo: blank value"},
		{name: "empty IP", args: []string{"--ip", ""}, wantErr: "invalid --ip: blank value"},
		{name: "empty network list", args: []string{"--cidr", ""}, wantErr: "invalid --cidr: blank value"},
		{name: "addresses", args: []string{"--ip", "10.0.0.1", "--cidr", "10.0.0.0/8"}},
		{name: "unnamed option", args: []string{"--note", ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := &cobra.Command{Use: "tool"}
			root.PersistentFlags().String("project", "", "")
			cmd := &cobra.Command{Use: "search", RunE: func(cmd *cobra.Command, _ []string) error {
				return cliflag.RejectBlank(cmd, "account", "project", "tag", "repo", "ip", "cidr")
			}}
			cmd.Flags().String("account", "", "")
			cmd.Flags().String("note", "", "")
			cmd.Flags().StringSlice("tag", nil, "")
			cmd.Flags().StringArray("repo", nil, "")
			cmd.Flags().IP("ip", nil, "")
			cmd.Flags().IPNetSlice("cidr", nil, "")
			root.AddCommand(cmd)
			root.SetArgs(append([]string{"search"}, tt.args...))
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)

			err := root.ExecuteContext(t.Context())

			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tt.wantErr)
			}
		})
	}
}

func TestRejectBlankUnknownName(t *testing.T) {
	err := cliflag.RejectBlank(&cobra.Command{Use: "tool"}, "acount")

	assert.EqualError(t, err, "reject blank --acount: no such flag")
}
