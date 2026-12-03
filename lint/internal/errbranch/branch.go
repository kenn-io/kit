// Package errbranch recognizes error guards and exits shared by the error analyzers.
package errbranch

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ast/inspector"
)

var errorType = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

// CheckedError returns the variable in a comparison of an error against nil.
func CheckedError(info *types.Info, expr ast.Expr) *types.Var {
	id, ok := NonNilError(info, expr).(*ast.Ident)
	if !ok {
		return nil
	}
	v, _ := info.Uses[id].(*types.Var)
	return v
}

// NonNilError returns the error operand of a comparison against nil.
func NonNilError(info *types.Info, expr ast.Expr) ast.Expr {
	cmp, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok || cmp.Op != token.NEQ {
		return nil
	}
	value := cmp.X
	if info.Types[cmp.X].IsNil() {
		value = cmp.Y
	} else if !info.Types[cmp.Y].IsNil() {
		return nil
	}
	if !types.Implements(info.TypeOf(value), errorType) {
		return nil
	}
	return ast.Unparen(value)
}

// Exit says what the last statement of an error branch does to the error.
type Exit int

const (
	// Kept means code after the branch can still read the error: the branch
	// falls through, a bare return yields it as a named result, a caller
	// owns the captured variable, or a continue or break leaves a loop that
	// the variable outlives.
	Kept Exit = iota
	// NilError is an explicit return whose error results are all nil.
	NilError
	// OtherResult is an explicit return that has no error result or yields
	// a different error.
	OtherResult
	// BareReturn is a return of named results that do not include the error.
	BareReturn
	// Skip is a continue or break out of the block that declares the error.
	Skip
)

// ExitOf classifies the final statement of branch for the checked error.
// fallible reports whether the enclosing function has an error result, so
// it could have returned the error instead.
func ExitOf(info *types.Info, branch inspector.Cursor, checked *types.Var) (exit Exit, fallible bool) {
	body := branch.Node().(*ast.IfStmt).Body.List
	if len(body) == 0 {
		return Kept, false
	}
	// A function without results has a nil tuple, so track the signature.
	var sig *types.Signature
	for fn := range branch.Enclosing((*ast.FuncDecl)(nil), (*ast.FuncLit)(nil)) {
		if !declaredIn(checked, fn.Node()) {
			return Kept, false
		}
		switch n := fn.Node().(type) {
		case *ast.FuncDecl:
			if obj, ok := info.Defs[n.Name].(*types.Func); ok {
				sig = obj.Signature()
			}
		case *ast.FuncLit:
			sig, _ = info.TypeOf(n).(*types.Signature)
		}
		break
	}
	if sig == nil {
		return Kept, false
	}
	results := sig.Results()
	for result := range results.Variables() {
		fallible = fallible || types.Implements(result.Type(), errorType)
	}
	switch last := body[len(body)-1].(type) {
	case *ast.BranchStmt:
		// A labeled branch leaves at least the innermost statement, so the
		// innermost one decides for both forms.
		if left := leftBlock(branch, last.Tok); left != nil && declaredIn(checked, left) {
			return Skip, fallible
		}
	case *ast.ReturnStmt:
		if len(last.Results) == 0 {
			if checked.Kind() == types.ResultVar {
				return Kept, fallible
			}
			return BareReturn, fallible
		}
		if len(last.Results) != results.Len() {
			return OtherResult, fallible // return f() spreads a call's results
		}
		nilErrors := 0
		for i, value := range last.Results {
			if !types.Implements(results.At(i).Type(), errorType) {
				continue
			}
			if !info.Types[value].IsNil() {
				return OtherResult, fallible
			}
			nilErrors++
		}
		if nilErrors > 0 {
			return NilError, fallible
		}
		return OtherResult, fallible
	}
	return Kept, fallible
}

// ReadByClosure reports whether a function literal nested in the function
// that declares v reads it. A deferred handler or a callback can still act
// on the error after the branch exits. The walk covers the whole function,
// so call it last, for a branch that is otherwise reported.
func ReadByClosure(info *types.Info, branch inspector.Cursor, v *types.Var) bool {
	for fn := range branch.Enclosing((*ast.FuncDecl)(nil), (*ast.FuncLit)(nil)) {
		for use := range fn.Preorder((*ast.Ident)(nil)) {
			if info.Uses[use.Node().(*ast.Ident)] != v {
				continue
			}
			for lit := range use.Enclosing((*ast.FuncLit)(nil)) {
				if lit.Node() != fn.Node() {
					return true
				}
				break
			}
		}
		break
	}
	return false
}

func declaredIn(v *types.Var, scope ast.Node) bool {
	return scope.Pos() <= v.Pos() && v.Pos() < scope.End()
}

// leftBlock returns the body of the innermost statement that a continue or
// break leaves, or nil for goto and fallthrough.
func leftBlock(c inspector.Cursor, tok token.Token) *ast.BlockStmt {
	kinds := []ast.Node{(*ast.ForStmt)(nil), (*ast.RangeStmt)(nil)}
	if tok == token.BREAK {
		kinds = append(kinds, (*ast.SwitchStmt)(nil), (*ast.TypeSwitchStmt)(nil), (*ast.SelectStmt)(nil))
	} else if tok != token.CONTINUE {
		return nil
	}
	for stmt := range c.Enclosing(kinds...) {
		switch n := stmt.Node().(type) {
		case *ast.ForStmt:
			return n.Body
		case *ast.RangeStmt:
			return n.Body
		case *ast.SwitchStmt:
			return n.Body
		case *ast.TypeSwitchStmt:
			return n.Body
		case *ast.SelectStmt:
			return n.Body
		}
	}
	return nil
}
