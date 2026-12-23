// Package astutil provides shared AST and go/types helpers for kit lint analyzers.
package astutil

import (
	"go/ast"
	"go/types"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

// TestifyPollingFuncs lists testify polling assertions checked by kit analyzers.
var TestifyPollingFuncs = []string{
	"Eventually", "Eventuallyf",
	"EventuallyWithT", "EventuallyWithTf",
	"Never", "Neverf",
}

// IsPackageFunc reports whether call statically resolves to one of names in pkgPath.
func IsPackageFunc(pass *analysis.Pass, call *ast.CallExpr, pkgPath string, names ...string) bool {
	// Functions keep their declared name at every call, so most calls are ruled
	// out without resolving them.
	id := calleeIdent(call)
	return id != nil && slices.Contains(names, id.Name) && IsFunc(typeutil.StaticCallee(pass.TypesInfo, call), pkgPath, names...)
}

// calleeIdent returns the identifier that names the called function, if any.
func calleeIdent(call *ast.CallExpr) *ast.Ident {
	for fun := call.Fun; ; {
		switch f := fun.(type) {
		case *ast.ParenExpr:
			fun = f.X
		case *ast.IndexExpr:
			fun = f.X
		case *ast.IndexListExpr:
			fun = f.X
		case *ast.SelectorExpr:
			return f.Sel
		case *ast.Ident:
			return f
		default:
			return nil
		}
	}
}

// IsFunc reports whether fn, which may be nil, is one of names in pkgPath.
func IsFunc(fn *types.Func, pkgPath string, names ...string) bool {
	return fn != nil && slices.Contains(names, fn.Name()) && fn.Pkg() != nil && fn.Pkg().Path() == pkgPath
}

// Imports reports whether file imports path.
func Imports(file *ast.File, path string) bool {
	return slices.ContainsFunc(file.Imports, func(spec *ast.ImportSpec) bool {
		imported, err := strconv.Unquote(spec.Path.Value)
		return err == nil && imported == path
	})
}

// IsTestifyFunc reports whether call statically resolves to one of names in
// github.com/stretchr/testify/assert or github.com/stretchr/testify/require.
func IsTestifyFunc(pass *analysis.Pass, call *ast.CallExpr, names ...string) bool {
	for _, path := range []string{"github.com/stretchr/testify/assert", "github.com/stretchr/testify/require"} {
		if IsPackageFunc(pass, call, path, names...) {
			return true
		}
	}
	return false
}

// CalleeName returns "<pkg>.<name>" for a statically resolved call.
func CalleeName(pass *analysis.Pass, call *ast.CallExpr) string {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	return fn.Pkg().Name() + "." + fn.Name()
}

// IsPackageVar reports whether obj is declared at package scope.
func IsPackageVar(obj types.Object) bool {
	return obj != nil && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}

// IsNamed reports whether typ, which may be nil, is the named type pkgPath.name
// or an alias for it.
func IsNamed(typ types.Type, pkgPath, name string) bool {
	if typ == nil {
		return false
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Name() == name && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkgPath
}

// IsTestFile reports whether n sits in a *_test.go file.
func IsTestFile(pass *analysis.Pass, n ast.Node) bool {
	return strings.HasSuffix(pass.Fset.Position(n.Pos()).Filename, "_test.go")
}

// PreorderFiles visits the nodes of the given types in the *_test.go files, or
// in the other files when tests is false. It skips whole files, which is much
// cheaper than asking IsTestFile about each node.
func PreorderFiles(pass *analysis.Pass, insp *inspector.Inspector, tests bool, nodeTypes []ast.Node, visit func(inspector.Cursor)) {
	for c := range insp.Root().Children() {
		file := c.Node().(*ast.File)
		mixed := hasLineDirective(file)
		if !mixed && IsTestFile(pass, file) != tests {
			continue
		}
		for n := range c.Preorder(nodeTypes...) {
			if !mixed || IsTestFile(pass, n.Node()) == tests {
				visit(n)
			}
		}
	}
}

// hasLineDirective reports whether the file may contain a //line comment,
// which gives the nodes after it another file name.
func hasLineDirective(file *ast.File) bool {
	for _, group := range file.Comments {
		for _, c := range group.List {
			if strings.HasPrefix(c.Text[2:], "line ") {
				return true
			}
		}
	}
	return false
}

// ArgAt returns call.Args[i], or nil when i is out of range.
func ArgAt(call *ast.CallExpr, i int) ast.Expr {
	if i < 0 || i >= len(call.Args) {
		return nil
	}
	return call.Args[i]
}

// MayContainFold reports whether text can contain word, a lowercase ASCII
// word, under the case folding that (?i) regular expressions use. It is a
// cheap test to run before them.
func MayContainFold(text, word string) bool {
	ascii := true
	for i := range len(text) {
		if text[i]|0x20 == word[0] && len(text)-i >= len(word) && strings.EqualFold(text[i:i+len(word)], word) {
			return true
		}
		ascii = ascii && text[i] < utf8.RuneSelf
	}
	// The regular expressions also fold U+017F to s and U+212A to k.
	return !ascii && strings.ContainsAny(text, "\u017f\u212a")
}
