// Package spanattr provides a go/analysis Analyzer that flags span attribute
// keys which neither start with `desirelines.` nor name an OpenTelemetry
// semantic-convention attribute. The rule is in
// docs/architecture/observability.md ("Span attributes"): every service uses
// one name per value, so one Trace explorer filter finds every span that
// carries it.
//
// It runs from the cmd/lintpub binary, so `just go-lint`, `just go-lintpub`
// and CI's lintpub step run it.
//
// What it checks: attributes built with a constant key, by the
// `go.opentelemetry.io/otel/attribute` constructors (`attribute.String("k",
// v)`, `attribute.Key("k").Int64(v)`, ...), when they are passed to
//
//   - `(trace.Span).SetAttributes(...)`
//   - `trace.WithAttributes(...)`, except as an argument of `AddEvent` or
//     `RecordError`: event attributes are read inside their event
//   - the shared helper `otel.StartSpan(ctx, tracer, name, attrs...)`
//
// either directly or through a slice declared in the same function
// (`attrs := []attribute.KeyValue{...}`, `attrs = append(attrs, ...)`,
// then `SetAttributes(attrs...)`).
//
// What it does not check: keys that aren't constants (such as a prefix
// joined to a route parameter name), metric labels (`metric.WithAttributes`,
// `otel.RecordDuration`), log fields, resource attributes and test files.
package spanattr

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const (
	attributePkgPath = "go.opentelemetry.io/otel/attribute"
	tracePkgPath     = "go.opentelemetry.io/otel/trace"
	sharedOtelPath   = "github.com/andy-esch/desirelines/packages/shared/otel"

	// startSpanAttrsIndex is where the attributes start in the shared
	// helper's arguments: StartSpan(ctx, tracer, name, attrs...).
	startSpanAttrsIndex = 3
)

// allowedPrefixes are the namespaces a span attribute key may use: ours, then
// the OpenTelemetry semantic-convention namespaces this codebase emits or is
// likely to. Keep in step with docs/architecture/observability.md ("Span
// attributes") and stravapipe's tests/unit/test_span_attribute_names.py.
var allowedPrefixes = []string{
	"desirelines.",
	"client.",
	"db.",
	"enduser.",
	"error.",
	"exception.",
	"http.",
	"messaging.",
	"network.",
	"rpc.",
	"server.",
	"url.",
}

// Analyzer is the go/analysis registration, run by cmd/lintpub.
var Analyzer = &analysis.Analyzer{
	Name: "spanattr",
	Doc:  "checks that span attribute keys start with desirelines. or name an OpenTelemetry semantic-convention attribute",
	Run:  run,
}

// keyAllowed reports whether a span attribute key follows the naming rule.
func keyAllowed(key string) bool {
	for _, p := range allowedPrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		if strings.HasSuffix(pass.Fset.Position(file.Pos()).Filename, "_test.go") {
			continue
		}
		ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
			if call, isCall := n.(*ast.CallExpr); isCall {
				checkCall(pass, call, stack)
			}
			return true
		})
	}
	return nil, nil
}

// checkCall reports the disallowed constant keys among the attributes a call
// puts on a span. stack holds the call's ancestors.
func checkCall(pass *analysis.Pass, call *ast.CallExpr, stack []ast.Node) {
	attrs, isSink := sinkAttrs(pass.TypesInfo, call, stack)
	if !isSink {
		return
	}
	for _, arg := range attrs {
		for _, kv := range attributeExprs(pass.TypesInfo, arg, call, outermostFunc(stack)) {
			key, hasKey := constantKey(pass.TypesInfo, kv)
			if hasKey && !keyAllowed(key) {
				pass.Reportf(kv.Pos(),
					"span attribute %q needs the desirelines. prefix, or an OpenTelemetry semantic-convention name "+
						"(see \"Span attributes\" in docs/architecture/observability.md)", key)
			}
		}
	}
}

// sinkAttrs reports whether call puts attributes on a span, and if so which of
// its arguments are the attributes.
func sinkAttrs(info *types.Info, call *ast.CallExpr, stack []ast.Node) ([]ast.Expr, bool) {
	fn, _ := calledFunc(info, call)
	if fn == nil || fn.Pkg() == nil {
		return nil, false
	}
	switch {
	case fn.Pkg().Path() == tracePkgPath && fn.Name() == "SetAttributes":
		return call.Args, true
	case fn.Pkg().Path() == tracePkgPath && fn.Name() == "WithAttributes":
		if len(stack) > 0 && isEventCall(stack[len(stack)-1]) {
			return nil, false
		}
		return call.Args, true
	case fn.Pkg().Path() == sharedOtelPath && fn.Name() == "StartSpan":
		if len(call.Args) <= startSpanAttrsIndex {
			return nil, false
		}
		return call.Args[startSpanAttrsIndex:], true
	}
	return nil, false
}

// isEventCall reports whether n is a call to a span's AddEvent or RecordError,
// whose attributes describe the event rather than the span.
func isEventCall(n ast.Node) bool {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "AddEvent" || sel.Sel.Name == "RecordError")
}

// calledFunc returns the function or method a call invokes, or nil, and the
// expression left of the dot when the call is written `x.f(...)`.
func calledFunc(info *types.Info, call *ast.CallExpr) (*types.Func, ast.Expr) {
	var id *ast.Ident
	var recv ast.Expr
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		id, recv = fun.Sel, fun.X
	default:
		return nil, nil
	}
	fn, ok := info.ObjectOf(id).(*types.Func)
	if !ok {
		return nil, nil
	}
	return fn, recv
}

// attributeExprs returns the attribute expressions an argument contributes:
// the argument itself, or, for `attrs...` naming a local slice, every
// attribute added to that slice in the function that holds the call.
func attributeExprs(info *types.Info, arg ast.Expr, call *ast.CallExpr, body *ast.BlockStmt) []ast.Expr {
	id, isIdent := arg.(*ast.Ident)
	if !isIdent || !call.Ellipsis.IsValid() || body == nil || info.ObjectOf(id) == nil {
		return []ast.Expr{arg}
	}
	slice := info.ObjectOf(id)
	var exprs []ast.Expr
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range node.Lhs {
				lhsID, ok := lhs.(*ast.Ident)
				if !ok || info.ObjectOf(lhsID) != slice || i >= len(node.Rhs) {
					continue
				}
				exprs = append(exprs, sliceElems(info, node.Rhs[i])...)
			}
		case *ast.ValueSpec:
			for i, name := range node.Names {
				if info.ObjectOf(name) == slice && i < len(node.Values) {
					exprs = append(exprs, sliceElems(info, node.Values[i])...)
				}
			}
		}
		return true
	})
	return exprs
}

// sliceElems returns the attributes in a slice literal or an append call.
func sliceElems(info *types.Info, e ast.Expr) []ast.Expr {
	switch v := e.(type) {
	case *ast.CompositeLit:
		return v.Elts
	case *ast.CallExpr:
		if id, ok := v.Fun.(*ast.Ident); ok && id.Name == "append" && len(v.Args) > 1 {
			if _, builtin := info.ObjectOf(id).(*types.Builtin); builtin {
				return v.Args[1:]
			}
		}
	}
	return nil
}

// constantKey returns the key of an attribute built with a constant key:
// `attribute.String("k", v)` and its siblings, or `attribute.Key("k").T(v)`
// on a constant Key.
func constantKey(info *types.Info, e ast.Expr) (string, bool) {
	call, isCall := e.(*ast.CallExpr)
	if !isCall {
		return "", false
	}
	fn, recv := calledFunc(info, call)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != attributePkgPath {
		return "", false
	}
	// A method on attribute.Key takes its key from the receiver; the
	// constructors take it as their first argument.
	key := recv
	if fn.Signature().Recv() == nil && len(call.Args) > 0 {
		key = call.Args[0]
	}
	return stringConstant(info, key)
}

func stringConstant(info *types.Info, e ast.Expr) (string, bool) {
	tv, ok := info.Types[e]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

// outermostFunc returns the body of the outermost function on the stack. A
// slice declared in a function can reach a span inside a closure there, and
// attributeExprs matches the slice by its object, so the whole body is safe to
// search.
func outermostFunc(stack []ast.Node) *ast.BlockStmt {
	for _, node := range stack {
		switch fn := node.(type) {
		case *ast.FuncDecl:
			return fn.Body
		case *ast.FuncLit:
			return fn.Body
		}
	}
	return nil
}
