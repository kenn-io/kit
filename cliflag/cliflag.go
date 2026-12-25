// Package cliflag checks the values of command-line options.
package cliflag

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// RejectBlank returns an error naming the first of the given options that was
// set to a blank value, such as --account "$ACCOUNT" with ACCOUNT unset, which
// a command would otherwise read as no filter at all. A value of only spaces is
// blank, and so is a list that is empty or holds a blank item. An option left
// off the command line passes.
//
// Call it after flag parsing, from PreRunE or RunE. Every name must be a flag
// of cmd, including inherited ones; an unknown name is an error.
func RejectBlank(cmd *cobra.Command, names ...string) error {
	for _, name := range names {
		flag := cmd.Flags().Lookup(name)
		if flag == nil {
			return fmt.Errorf("reject blank --%s: no such flag", name)
		}
		if flag.Changed && blank(flag.Value) {
			return fmt.Errorf("invalid --%s: empty value", name)
		}
	}
	return nil
}

func blank(value pflag.Value) bool {
	isBlank := func(s string) bool { return strings.TrimSpace(s) == "" }
	if list, ok := value.(pflag.SliceValue); ok {
		items := list.GetSlice()
		return len(items) == 0 || slices.ContainsFunc(items, isBlank)
	}
	return isBlank(value.String())
}
