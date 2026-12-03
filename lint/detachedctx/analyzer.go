// Package detachedctx reports detached contexts passed unbounded to blocking operations.
package detachedctx

import (
	"go/types"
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
		default:
			return false
		}
	}
}
