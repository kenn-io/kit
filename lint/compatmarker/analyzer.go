// Package compatmarker reports compatibility shims due for removal.
package compatmarker

import (
	"errors"
	"fmt"
	"go/ast"
	"strings"

	"golang.org/x/mod/semver"
	"golang.org/x/tools/go/analysis"
)

// Analyzer compares markers with the release selected by its current-version flag.
var Analyzer = New()

// New returns an analyzer with independent release settings.
func New() *analysis.Analyzer {
	var current string
	a := &analysis.Analyzer{
		Name: "compatmarker",
		Doc:  "reports malformed or expired // compat:until=<version> markers",
		Run: func(pass *analysis.Pass) (any, error) {
			if current == "" {
				return nil, errors.New("compatmarker requires current-version")
			}
			for _, file := range pass.Files {
				for _, group := range file.Comments {
					for _, comment := range group.List {
						check(pass, comment, current)
					}
				}
			}
			return nil, nil
		},
	}
	a.Flags.Func("current-version", "current released module version", func(s string) error {
		v := version(s)
		if !semver.IsValid(v) {
			return fmt.Errorf("expected a released module version, got %q", s)
		}
		current = v
		return nil
	})
	return a
}

func check(pass *analysis.Pass, comment *ast.Comment, current string) {
	body, line := strings.CutPrefix(comment.Text, "//")
	tail, marker := strings.CutPrefix(strings.TrimSpace(body), "compat:until")
	if !line || !marker || (tail != "" && !strings.ContainsRune("= \t", rune(tail[0]))) {
		return
	}
	value, equals := strings.CutPrefix(tail, "=")
	fields := strings.Fields(value)
	if !equals || len(fields) == 0 || !semver.IsValid(version(fields[0])) {
		pass.Reportf(comment.Pos(), "invalid compat:until marker; use // compat:until=vX.Y.Z with a reason")
		return
	}
	if semver.Compare(version(fields[0]), current) <= 0 {
		pass.Reportf(comment.Pos(), "compatibility marker %s has expired at %s; remove the shim or move its version forward with a reason", fields[0], current)
	}
}

func version(s string) string { return "v" + strings.TrimPrefix(s, "v") }
