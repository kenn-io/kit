// Package cliflag checks the values of command-line options.
package cliflag

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// RejectBlank returns an error for the first named option that was set to a
// blank value. With ACCOUNT unset, --account "$ACCOUNT" is blank, and a command
// that reads it as no filter would search every account. A value of only
// whitespace is blank, and so is a list that is empty or holds a blank item
// after parsing. An option left off the command line passes.
//
// It can't see an empty value that parsing drops. A StringSlice, IPSlice,
// IPNetSlice, or BoolSlice option drops an empty repeat, so --tag a --tag ""
// and --tag "" --tag a both pass. An IP option ignores an empty value, so
// --ip "" passes if the option has a default or an earlier value.
//
// Call it after flag parsing, from PreRunE or RunE. Every name must be a flag
// of cmd, including inherited ones; an unknown name is an error.
//
// Do not name an option backed by a function (Func, BoolFunc, or Go's
// flag.Func). Its value can't be read, so it is always reported blank. Reject
// blanks in its callback instead.
func RejectBlank(cmd *cobra.Command, names ...string) error {
	for _, name := range names {
		flag := cmd.Flags().Lookup(name)
		if flag == nil {
			return fmt.Errorf("reject blank --%s: no such flag", name)
		}
		if flag.Changed && blank(flag.Value) {
			return fmt.Errorf("invalid --%s: blank value", name)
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
	return isBlank(value.String()) || value.Type() == "ip" && value.String() == "<nil>" || value.Type() == "ipNetSlice" && value.String() == "[]"
}
