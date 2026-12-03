// Package detachedctx reports detached contexts passed unbounded to blocking operations.
//
// The check follows one context value inside a function, and through a
// variable that closures capture when the variable is assigned once, which
// is how deferred cleanup usually holds its context. It stops at a control
// flow merge, a variable assigned more than once, a struct field, and a
// call into another function: deciding those needs whole-program data flow,
// and a guess there would report bounded contexts.
//
// contextcheck reports a context that does not inherit from the caller's.
// It has no deadline logic, so the two checks do not overlap.
package detachedctx

import (
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

// Analyzer checks a context's local SSA value at known blocking calls.
var Analyzer = &analysis.Analyzer{
	Name:     "detachedctx",
	Doc:      "reports unbounded context.WithoutCancel results at known blocking SQL and network calls",
	Requires: []*analysis.Analyzer{buildssa.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	for _, fn := range pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA).SrcFuncs {
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				call, ok := instr.(ssa.CallInstruction)
				if !ok {
					continue
				}
				common := call.Common()
				target := callee(common)
				if !blocking(target) {
					continue
				}
				// The context is the first declared parameter. SSA includes a
				// receiver for direct calls and method expressions, while a
				// bound method value carries its receiver in the closure.
				i := len(common.Args) - target.Signature().Params().Len()
				if unbounded(common.Args[i]) {
					pass.Reportf(call.Pos(), "detached context reaches %s; give it its own deadline with context.WithTimeout or context.WithDeadline first", target.Name())
				}
			}
		}
	}
	return nil, nil
}

func callee(call *ssa.CallCommon) *types.Func {
	if call.IsInvoke() {
		return call.Method
	}
	if fn := call.StaticCallee(); fn != nil {
		obj, _ := fn.Object().(*types.Func)
		return obj
	}
	return nil
}

// Keep sinks explicit: accepting a context does not imply blocking. In
// particular, constructing an HTTP request does no network I/O.
func blocking(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	switch fn.Pkg().Path() {
	case "database/sql":
		switch fn.Name() {
		case "ExecContext", "QueryContext", "QueryRowContext", "PingContext", "PrepareContext", "BeginTx", "Conn":
			return fn.Signature().Recv() != nil
		}
	case "net":
		return fn.FullName() == "(*net.Dialer).DialContext" ||
			strings.HasPrefix(fn.FullName(), "(*net.Resolver).Lookup")
	case "net/http":
		return fn.FullName() == "(*net/http.Server).Shutdown"
	case "crypto/tls":
		return fn.FullName() == "(*crypto/tls.Dialer).DialContext" || fn.FullName() == "(*crypto/tls.Conn).HandshakeContext"
	}
	return false
}

func unbounded(value ssa.Value) bool {
	// A captured variable whose one assignment reads the variable itself
	// forms a cycle, so each load is followed once.
	var loads []*ssa.UnOp
	for {
		switch v := value.(type) {
		case *ssa.Call:
			fn := callee(v.Common())
			if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "context" {
				return false
			}
			switch fn.Name() {
			case "WithoutCancel":
				return true
			case "WithValue":
				value = v.Common().Args[0]
			default:
				return false
			}
		case *ssa.Extract:
			call, ok := v.Tuple.(*ssa.Call)
			if !ok || v.Index != 0 {
				return false
			}
			fn := callee(call.Common())
			if fn == nil || (fn.FullName() != "context.WithCancel" && fn.FullName() != "context.WithCancelCause") {
				return false
			}
			value = call.Common().Args[0]
		case *ssa.ChangeInterface:
			value = v.X
		case *ssa.UnOp:
			// A variable that a closure captures lives in a cell, and
			// every read of it is a load.
			if v.Op != token.MUL || slices.Contains(loads, v) {
				return false
			}
			loads = append(loads, v)
			stored := soleStore(v.X)
			if stored == nil {
				return false
			}
			value = stored
		default:
			return false
		}
	}
}

// soleStore returns the one value ever written to the local variable cell
// behind addr, or nil when the cell is written more than once or escapes.
// With a single write, every read sees that value or the zero value.
func soleStore(addr ssa.Value) ssa.Value {
	for {
		free, ok := addr.(*ssa.FreeVar)
		if !ok {
			break
		}
		// Step out to the cell the enclosing function bound to the closure.
		fn := free.Parent()
		makers := fn.Referrers()
		if makers == nil || len(*makers) != 1 {
			return nil
		}
		closure, ok := (*makers)[0].(*ssa.MakeClosure)
		if !ok {
			return nil
		}
		addr = closure.Bindings[slices.Index(fn.FreeVars, free)]
	}
	cell, ok := addr.(*ssa.Alloc)
	if !ok {
		return nil
	}
	stored, ok := appendStores(cell, nil)
	if !ok || len(stored) != 1 {
		return nil
	}
	return stored[0]
}

// appendStores collects the values written through addr, in the function
// that owns it and in every closure that captures it. It fails when addr is
// used for anything other than a load, a store, or a capture.
func appendStores(addr ssa.Value, stored []ssa.Value) ([]ssa.Value, bool) {
	for _, ref := range *addr.Referrers() {
		switch ref := ref.(type) {
		case *ssa.UnOp, *ssa.DebugRef:
		case *ssa.Store:
			if ref.Addr != addr {
				return nil, false
			}
			stored = append(stored, ref.Val)
		case *ssa.MakeClosure:
			fn, ok := ref.Fn.(*ssa.Function)
			if !ok {
				return nil, false
			}
			for i, binding := range ref.Bindings {
				if binding != addr {
					continue
				}
				if stored, ok = appendStores(fn.FreeVars[i], stored); !ok {
					return nil, false
				}
			}
		default:
			return nil, false
		}
	}
	return stored, true
}
