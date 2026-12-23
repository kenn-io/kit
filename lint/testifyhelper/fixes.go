package testifyhelper

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ast/inspector"
)

func testifyName(path string) string {
	switch path {
	case "github.com/stretchr/testify/assert":
		return "assert"
	case "github.com/stretchr/testify/require":
		return "require"
	default:
		return ""
	}
}

// fixRanges records where one run introduces each testify name in a file. Every
// fix is computed for the code as it is, so a second fix for the same name in an
// overlapping range could change what the first one's calls refer to. It is
// reported without a fix, and the next run offers one for the updated code.
type fixRanges map[string][][2]token.Pos

func (r fixRanges) claim(name string, pos, end token.Pos) bool {
	for _, other := range r[name] {
		if pos < other[1] && other[0] < end {
			return false
		}
	}
	r[name] = append(r[name], [2]token.Pos{pos, end})
	return true
}

// checkNames resolves objects so unrelated variables named req or asrt are ignored.
func checkNames(pass *analysis.Pass, cursor inspector.Cursor, fixes fixRanges) {
	file := cursor.Node().(*ast.File)
	for _, spec := range file.Imports {
		if spec.Name == nil {
			continue
		}
		pkg, ok := pass.TypesInfo.Defs[spec.Name].(*types.PkgName)
		if !ok {
			continue
		}
		name := testifyName(pkg.Imported().Path())
		if name == "" || spec.Name.Name == name || spec.Name.Name == "_" {
			continue
		}
		diagnostic := analysis.Diagnostic{Pos: spec.Name.Pos(), Message: "testify import must be named " + name}
		if edits := renameObject(pass, file, pkg, name); len(edits) > 0 && fixes.claim(name, file.FileStart, file.FileEnd) {
			diagnostic.SuggestedFixes = []analysis.SuggestedFix{{Message: "Use canonical testify import name", TextEdits: edits}}
		}
		pass.Report(diagnostic)
	}
	check := func(expr ast.Expr) {
		ident, ok := expr.(*ast.Ident)
		if !ok || ident.Name == "_" {
			return
		}
		obj, ok := pass.TypesInfo.Defs[ident].(*types.Var)
		if !ok {
			return
		}
		ptr, ok := obj.Type().(*types.Pointer)
		if !ok {
			return
		}
		named, ok := ptr.Elem().(*types.Named)
		if !ok || named.Obj().Name() != "Assertions" || named.Obj().Pkg() == nil {
			return
		}
		name := testifyName(named.Obj().Pkg().Path())
		if name == "" || ident.Name == name {
			return
		}
		edits, needsExpansion := expandHelper(pass, file, obj, name)
		if !needsExpansion {
			edits = renameObject(pass, file, obj, name)
		}
		diagnostic := analysis.Diagnostic{Pos: ident.Pos(), Message: "testify assertion object must be named " + name}
		if len(edits) > 0 && fixes.claim(name, obj.Parent().Pos(), obj.Parent().End()) {
			diagnostic.SuggestedFixes = []analysis.SuggestedFix{{Message: "Use canonical testify helper name", TextEdits: edits}}
		}
		pass.Report(diagnostic)
	}
	// These are the only nodes that declare variables.
	for c := range cursor.Preorder((*ast.AssignStmt)(nil), (*ast.RangeStmt)(nil), (*ast.ValueSpec)(nil), (*ast.Field)(nil)) {
		switch n := c.Node().(type) {
		case *ast.AssignStmt:
			if n.Tok == token.DEFINE {
				for _, lhs := range n.Lhs {
					check(lhs)
				}
			}
		case *ast.RangeStmt:
			if n.Tok == token.DEFINE {
				check(n.Key)
				check(n.Value)
			}
		case *ast.ValueSpec:
			for _, name := range n.Names {
				check(name)
			}
		case *ast.Field:
			for _, name := range n.Names {
				check(name)
			}
		}
	}
}

// renameObject returns no edits when the rename could change what the code
// means: when name already refers to something else at a use, or when other
// files of the package can use obj.
func renameObject(pass *analysis.Pass, file *ast.File, obj types.Object, name string) []analysis.TextEdit {
	if v, ok := obj.(*types.Var); ok && (v.IsField() || v.Parent() == pass.Pkg.Scope()) {
		return nil
	}
	// A dot import has no name to rename at its uses.
	if obj.Name() == "." || obj.Parent().Lookup(name) != nil {
		return nil
	}
	var edits []analysis.TextEdit
	conflict := false
	ast.Inspect(file, func(n ast.Node) bool {
		ident, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if capturesPackage(pass, obj, ident, name) {
			conflict = true
		}
		if identObject(pass, ident) == obj {
			edits = append(edits, analysis.TextEdit{Pos: ident.Pos(), End: ident.End(), NewText: []byte(name)})
			// A local helper may shadow the testify package it is named after.
			if other := lookupAt(pass, ident.Pos(), name); other != nil && (isPackageName(obj) || !isPackageName(other)) {
				conflict = true
			}
		}
		return true
	})
	if conflict {
		return nil
	}
	return edits
}

// capturesPackage reports whether ident names the testify package at a place
// where the local obj, once renamed, would hide it. A package call would then
// become a method call with different arguments, which can still compile.
func capturesPackage(pass *analysis.Pass, obj types.Object, ident *ast.Ident, name string) bool {
	pkg, ok := pass.TypesInfo.Uses[ident].(*types.PkgName)
	if !ok || isPackageName(obj) || pkg.Name() != name || !obj.Parent().Contains(ident.Pos()) {
		return false
	}
	_, visible := obj.Parent().LookupParent(obj.Name(), ident.Pos())
	return visible == obj
}

func lookupAt(pass *analysis.Pass, pos token.Pos, name string) types.Object {
	_, obj := pass.Pkg.Scope().Innermost(pos).LookupParent(name, pos)
	return obj
}

func isPackageName(obj types.Object) bool {
	_, ok := obj.(*types.PkgName)
	return ok
}

// packageNeeded keeps package constants, types, constructors, and calls in
// nested functions accessible when introducing or renaming a local helper.
func packageNeeded(pass *analysis.Pass, body *ast.BlockStmt, name string, allowed []ast.Node) bool {
	allowedPackages := map[*ast.Ident]bool{}
	for _, node := range allowed {
		if call, ok := node.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if ident, ok := sel.X.(*ast.Ident); ok {
					allowedPackages[ident] = true
				}
			}
		}
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok && !allowedPackages[ident] {
			if pkg, ok := pass.TypesInfo.Uses[ident].(*types.PkgName); ok && testifyName(pkg.Imported().Path()) == name {
				found = true
			}
		}
		return !found
	})
	return found
}

func reportHelper(pass *analysis.Pass, fixes fixRanges, body *ast.BlockStmt, tName, name string, nodes []ast.Node, total int, message string) {
	diagnostic := analysis.Diagnostic{Pos: nodes[len(nodes)-1].Pos(), Message: fmt.Sprintf(message, total)}
	var edits []analysis.TextEdit
	first := nodes[0].Pos()
	insertion := token.NoPos
	for _, stmt := range body.List {
		if stmt.Pos() <= first && first <= stmt.End() {
			insertion = stmt.Pos()
			break
		}
	}
	// Package aliases are fixed separately; only offer helper edits once the
	// package already has its canonical name, avoiding overlapping renames.
	for _, node := range nodes {
		call := node.(*ast.CallExpr)
		sel := call.Fun.(*ast.SelectorExpr)
		pkg := sel.X.(*ast.Ident)
		if pkg.Name != name || len(call.Args) == 0 {
			insertion = token.NoPos
			break
		}
		arg, ok := call.Args[0].(*ast.Ident)
		if !ok || arg.Name != tName {
			insertion = token.NoPos
			break
		}
		// The helper must use the test that the calls use, not one that an inner
		// scope shadows.
		if obj := identObject(pass, arg); obj == nil || obj.Pos() > insertion || reassigned(pass, body, obj) {
			insertion = token.NoPos
			break
		}
		end := call.Args[0].End()
		if len(call.Args) > 1 {
			end = call.Args[1].Pos()
		}
		edits = append(edits, analysis.TextEdit{Pos: call.Args[0].Pos(), End: end})
	}
	if insertion.IsValid() && fixes.claim(name, body.Pos(), body.End()) {
		edits = append(edits, analysis.TextEdit{Pos: insertion, End: insertion, NewText: []byte(name + " := " + name + ".New(" + tName + ")\n")})
		diagnostic.SuggestedFixes = []analysis.SuggestedFix{{Message: "Create a local " + name + " helper", TextEdits: edits}}
	}
	pass.Report(diagnostic)
}

// reassigned reports whether obj can change after its declaration. A helper keeps
// the test it was made for, but a package call uses the variable's new value.
func reassigned(pass *analysis.Pass, root ast.Node, obj types.Object) bool {
	found := false
	changes := func(expr ast.Expr) {
		if ident, ok := ast.Unparen(expr).(*ast.Ident); ok && pass.TypesInfo.Uses[ident] == obj {
			found = true
		}
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				changes(lhs)
			}
		case *ast.RangeStmt:
			changes(n.Key)
			changes(n.Value)
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				changes(n.X)
			}
		}
		return !found
	})
	return found
}

// expandHelper preserves package access by returning this helper's method
// calls to package calls with their original test argument.
func expandHelper(pass *analysis.Pass, file *ast.File, obj types.Object, name string) ([]analysis.TextEdit, bool) {
	var declaration *ast.AssignStmt
	var body *ast.BlockStmt
	ast.Inspect(file, func(n ast.Node) bool {
		var candidate *ast.BlockStmt
		switch fn := n.(type) {
		case *ast.FuncDecl:
			candidate = fn.Body
		case *ast.FuncLit:
			candidate = fn.Body
		}
		if candidate != nil && candidate.Pos() <= obj.Pos() && obj.Pos() < candidate.End() {
			body = candidate
		}
		if stmt, ok := n.(*ast.AssignStmt); ok && len(stmt.Lhs) == 1 && len(stmt.Rhs) == 1 {
			if ident, ok := stmt.Lhs[0].(*ast.Ident); ok && identObject(pass, ident) == obj {
				declaration = stmt
			}
		}
		return true
	})
	if declaration == nil || body == nil || !packageNeeded(pass, body, name, []ast.Node{declaration.Rhs[0]}) {
		return nil, false
	}
	call, ok := declaration.Rhs[0].(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return nil, true
	}
	constructor, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || constructor.Sel.Name != "New" {
		return nil, true
	}
	pkg, ok := constructor.X.(*ast.Ident)
	if !ok {
		return nil, true
	}
	pkgObj, ok := pass.TypesInfo.Uses[pkg].(*types.PkgName)
	if !ok || testifyName(pkgObj.Imported().Path()) != name {
		return nil, true
	}
	arg, ok := call.Args[0].(*ast.Ident)
	if !ok {
		return nil, true
	}
	edits := []analysis.TextEdit{{Pos: declaration.Pos(), End: declaration.End()}}
	handled := map[*ast.Ident]bool{}
	visible := !reassigned(pass, file, identObject(pass, arg)) // The argument and the package, at every call.
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok || identObject(pass, ident) != obj {
			return true
		}
		if lookupAt(pass, call.Pos(), arg.Name) != identObject(pass, arg) || lookupAt(pass, call.Pos(), pkg.Name) != pkgObj {
			visible = false
		}
		handled[ident] = true
		edits = append(edits, analysis.TextEdit{Pos: ident.Pos(), End: ident.End(), NewText: []byte(pkg.Name)})
		text := arg.Name
		if len(call.Args) > 0 {
			text += ", "
		}
		edits = append(edits, analysis.TextEdit{Pos: call.Lparen + 1, End: call.Lparen + 1, NewText: []byte(text)})
		return true
	})
	if !visible {
		return nil, true
	}
	for ident, used := range pass.TypesInfo.Uses {
		if used == obj && !handled[ident] {
			return nil, true
		}
	}
	return edits, true
}
