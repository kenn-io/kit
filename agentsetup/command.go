package agentsetup

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"

	"github.com/spf13/cobra"
)

// ErrNotReady indicates that the report contains an item that is not ready.
var ErrNotReady = errors.New("agent setup is not ready")

// NewCommand returns a setup command ready to attach to an application.
func NewCommand(setup Options) *cobra.Command {
	var jsonOutput, printOnly bool
	cmd := &cobra.Command{Use: "setup", Short: "Set up agent integrations", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if printOnly {
			return Print(cmd.OutOrStdout(), setup)
		}
		if setup.SetupCommand == "" {
			setup.SetupCommand = cmd.CommandPath()
		}
		report, err := run(cmd.Context(), setup, cmd.InOrStdin(), cmd.ErrOrStderr())
		if err != nil && len(report.Rows) == 0 {
			return err
		}
		runErr := err
		if jsonOutput {
			err = json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), report)
		} else {
			checkCommand := ""
			if !setup.CheckOnly {
				checkCommand = setup.setupCommand() + " --check"
			}
			err = report.WriteText(cmd.OutOrStdout(), checkCommand)
		}
		if err != nil {
			return err
		}
		if runErr != nil {
			return runErr
		}
		if report.ExitCode() != 0 {
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			return ErrNotReady
		}
		return nil
	}}
	cmd.Flags().StringSliceVar(&setup.Agents, "agent", setup.Agents, "agent to configure (repeatable)")
	cmd.Flags().BoolVar(&setup.CheckOnly, "check", setup.CheckOnly, "check without installing")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output JSON")
	cmd.Flags().BoolVar(&printOnly, "print", false, "print manual MCP commands")
	cmd.Flags().BoolVar(&setup.ReplaceForeign, "replace", setup.ReplaceForeign, "take over hooks with this application's marker and same-named MCP servers it did not write")
	cmd.Flags().StringArrayVar(&setup.ReplaceOnly, "replace-only", setup.ReplaceOnly, "like --replace, but only for the named item (repeatable)")
	return cmd
}
