// Package packagesize reports Go packages that have grown too large.
//
// A package is the unit that Go compiles, tests, vets and lints. An edit
// anywhere in it repeats all of that work for the whole package and for much of
// what imports it, and the package itself cannot be split over several cores.
//
// The size is the number of lines of all files that are built together, tests
// included, because they cost the same. Files with a "Code generated" header do
// not count: nobody can split them by hand. An external test package (package
// foo_test) is a package of its own.
//
// A repository that already has larger packages gives each of them a ceiling.
// They can then shrink but not grow, and no new one can appear.
package packagesize

import (
	"fmt"
	"go/ast"
	"maps"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// DefaultMaxLines is the limit for packages without a ceiling of their own.
const DefaultMaxLines = 100_000

// Analyzer applies the default limit to every package.
var Analyzer = New(Limits{})

// Limits configures the check.
type Limits struct {
	// MaxLines is the limit for a package that Ceilings does not name. Zero
	// means DefaultMaxLines.
	MaxLines int
	// Ceilings maps the import paths of packages that are allowed to be larger
	// to their own limit. The path of an external test package ends in _test.
	Ceilings map[string]int
}

// AddCeiling adds a ceiling written as path=lines.
func (l *Limits) AddCeiling(s string) error {
	path, number, _ := strings.Cut(s, "=")
	lines, err := strconv.Atoi(number)
	if path == "" || err != nil || lines <= 0 {
		return fmt.Errorf("want path=lines, got %q", s)
	}
	if l.Ceilings == nil {
		l.Ceilings = map[string]int{}
	}
	l.Ceilings[path] = lines
	return nil
}

// New returns an analyzer with these limits.
func New(limits Limits) *analysis.Analyzer {
	if limits.MaxLines == 0 {
		limits.MaxLines = DefaultMaxLines
	}
	limits.Ceilings = maps.Clone(limits.Ceilings)
	a := &analysis.Analyzer{
		Name: "packagesize",
		Doc:  "reports packages with too many lines of Go to compile, test and lint quickly",
		Run: func(pass *analysis.Pass) (any, error) {
			if limits.MaxLines < 0 {
				return nil, fmt.Errorf("max-lines is %d, want a positive number", limits.MaxLines)
			}
			check(pass, limits)
			return nil, nil
		},
	}
	a.Flags.IntVar(&limits.MaxLines, "max-lines", limits.MaxLines, "largest number of lines in a package, tests included")
	a.Flags.Func("ceiling", "import path and larger limit of one package, as path=lines (repeatable)", limits.AddCeiling)
	return a
}

func check(pass *analysis.Pass, limits Limits) {
	lines := 0
	var first *ast.File
	var firstName string
	for _, f := range pass.Files {
		if ast.IsGenerated(f) {
			continue
		}
		file := pass.Fset.File(f.FileStart)
		lines += file.LineCount()
		if first == nil || file.Name() < firstName {
			first, firstName = f, file.Name()
		}
	}
	if first == nil {
		return // all files are generated
	}
	ceiling, listed := limits.Ceilings[pass.Pkg.Path()]
	switch {
	case listed && lines > max(ceiling, limits.MaxLines):
		pass.Reportf(first.Package, "package %s has grown to %d lines of Go, over its ceiling of %d; move code to another package instead of raising the ceiling", pass.Pkg.Path(), lines, ceiling)
	case !listed && lines > limits.MaxLines:
		pass.Reportf(first.Package, "package %s has %d lines of Go, the limit is %d; split it by domain", pass.Pkg.Path(), lines, limits.MaxLines)
	}
}
