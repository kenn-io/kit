// Package cliargs checks the words typed after a command.
package cliargs

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// HelpOnlyAnnotation is the annotation RefuseExtra sets to "true" on each
// command group it makes runnable only to print help. Usage templates and
// command listings can read it to keep treating the command as a group.
const HelpOnlyAnnotation = "cliargsHelpOnly"

// RefuseExtra makes the tree under root refuse words that no command takes.
//
// A command that sets no Args takes none: an extra word fails with an error
// naming it. A command that takes words must set Args, such as
// cobra.ArbitraryArgs if it checks them itself. This includes a command with
// DisableFlagParsing that passes its arguments on. Under a command with
// subcommands, the error also lists close subcommand names.
//
// Cobra prints help and succeeds when a group with no action is given an
// unknown subcommand, so RefuseExtra gives each such group a help action and
// an Args check that reports the word. Running such a group by itself to see its
// help then runs persistent hooks and fails if a required flag is missing. A
// hook that can fail should return nil for commands marked with
// HelpOnlyAnnotation.
//
// A root with subcommands and no action is left as is, because Cobra already
// reports its unknown commands unless TraverseChildren is set, and so is the
// help command.
//
// Call it once, after adding every command and configuring completion and
// output. It creates Cobra's completion command early to check its words too,
// and completion scripts go to the output writer set at that point.
func RefuseExtra(root *cobra.Command) {
	root.InitDefaultCompletionCmd()
	refuseExtra(root)
}

func refuseExtra(cmd *cobra.Command) {
	// Cobra's help command takes a command path and sets no Args.
	if cmd.Name() == "help" && cmd.Parent() == cmd.Root() {
		return
	}
	if cmd.HasParent() && cmd.HasSubCommands() && !cmd.Runnable() {
		if cmd.Annotations == nil {
			cmd.Annotations = make(map[string]string)
		}
		cmd.Annotations[HelpOnlyAnnotation] = "true"
		cmd.Args = UnknownSubcommand
		cmd.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	}
	if cmd.Args == nil {
		switch {
		case !cmd.HasSubCommands():
			cmd.Args = cobra.NoArgs
		case cmd.HasParent() || cmd.Runnable():
			cmd.Args = UnknownSubcommand
		}
	}
	for _, child := range cmd.Commands() {
		refuseExtra(child)
	}
}

// UnknownSubcommand is cobra.NoArgs with the subcommand suggestions Cobra adds
// only at the root command.
func UnknownSubcommand(cmd *cobra.Command, args []string) error {
	err := cobra.NoArgs(cmd, args)
	if err == nil || cmd.DisableSuggestions {
		return err
	}
	if cmd.SuggestionsMinimumDistance <= 0 {
		cmd.SuggestionsMinimumDistance = 2 // Cobra's root default
	}
	if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
		return fmt.Errorf("%w\n\nDid you mean this?\n\t%s", err, strings.Join(suggestions, "\n\t"))
	}
	return err
}
