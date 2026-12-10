package ingest

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"os"
	"strings"
	"sync"
)

// sourceFileCache avoids re-reading the same file for every definition
// during a single ingest run. It must be cleared at the start of each
// top-level ingest call — stale cached bytes combined with fresh AST
// offsets produces misaligned body slices (the offsets match the new
// parse, but the bytes are from before the file was edited).
var (
	sourceFileMu    sync.Mutex
	sourceFileCache = map[string][]byte{}
)

// clearSourceFileCache drops all cached file contents. Call at the start
// of each Ingest / IngestFile so later reads pick up current on-disk bytes.
func clearSourceFileCache() {
	sourceFileMu.Lock()
	sourceFileCache = map[string][]byte{}
	sourceFileMu.Unlock()
}

// renderNode extracts Go source text for an AST node.
// Uses the original source file to preserve all comments (including inline
// comments between statements that format.Node would drop).
// Falls back to format.Node if source text isn't available.
func renderNode(fset *token.FileSet, node ast.Node) string {
	start := fset.Position(node.Pos())
	end := fset.Position(node.End())
	if start.IsValid() && end.IsValid() && start.Filename != "" {
		sourceFileMu.Lock()
		data, ok := sourceFileCache[start.Filename]
		if !ok {
			var err error
			data, err = os.ReadFile(start.Filename)
			if err != nil {
				data = nil
			}
			sourceFileCache[start.Filename] = data
		}
		sourceFileMu.Unlock()
		if data != nil && end.Offset <= len(data) {
			// Include doc comment if present (it's before Pos).
			startOffset := start.Offset
			if fn, ok := node.(*ast.FuncDecl); ok && fn.Doc != nil {
				docStart := fset.Position(fn.Doc.Pos())
				if docStart.IsValid() && docStart.Offset < startOffset {
					startOffset = docStart.Offset
				}
			}
			if gd, ok := node.(*ast.GenDecl); ok && gd.Doc != nil {
				docStart := fset.Position(gd.Doc.Pos())
				if docStart.IsValid() && docStart.Offset < startOffset {
					startOffset = docStart.Offset
				}
			}
			return strings.TrimSpace(string(data[startOffset:end.Offset]))
		}
	}
	// Fallback to format.Node.
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		return "<render error>"
	}
	return buf.String()
}

// renderSignature extracts just the signature of a function (no body).
func renderSignature(fset *token.FileSet, fn *ast.FuncDecl) string {
	// Create a copy without the body to render just the signature.
	shallow := *fn
	shallow.Body = nil
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, &shallow); err != nil {
		return fn.Name.Name
	}
	return strings.TrimSpace(buf.String())
}

// valueSpecSignature renders a signature like `var Foo Bar` or
// `const Baz int` for a ValueSpec. When no explicit type is given,
// it infers the type from a composite-literal initializer if possible
// (e.g. `var X = Foo{...}` → `var X Foo`). Falls back to `kind name`
// if the type can't be recovered without running go/types.
func valueSpecSignature(kind, name string, s *ast.ValueSpec) string {
	if t := valueSpecType(name, s); t != "" {
		return fmt.Sprintf("%s %s %s", kind, name, t)
	}
	return fmt.Sprintf("%s %s", kind, name)
}

// valueSpecType returns the declared or inferrable type for `name` within
// a ValueSpec, or "" if no type can be recovered without go/types.
func valueSpecType(name string, s *ast.ValueSpec) string {
	if s.Type != nil {
		if t := typeString(s.Type); t != "<unknown>" {
			return t
		}
	}
	idx := identIndex(s.Names, name)
	if idx < 0 || idx >= len(s.Values) {
		return ""
	}
	return inferInitType(s.Values[idx])
}

func identIndex(names []*ast.Ident, target string) int {
	for i, n := range names {
		if n.Name == target {
			return i
		}
	}
	return -1
}

// inferInitType returns a type name for common initializer shapes:
// composite literals, unary address-of, and basic literals. Function
// calls are intentionally NOT handled — without go/types we can't
// distinguish `T(x)` (conversion to type T) from `f(x)` (call to
// function f), and mislabeling functions as types is worse than
// leaving the signature untyped.
func inferInitType(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.CompositeLit:
		return compositeLitType(e)
	case *ast.BasicLit:
		return basicLitType(e.Kind)
	case *ast.UnaryExpr:
		return unaryExprType(e)
	}
	return ""
}

func compositeLitType(e *ast.CompositeLit) string {
	if e.Type == nil {
		return ""
	}
	if t := typeString(e.Type); t != "<unknown>" {
		return t
	}
	return ""
}

func basicLitType(kind token.Token) string {
	switch kind {
	case token.INT:
		return "int"
	case token.FLOAT:
		return "float64"
	case token.STRING:
		return "string"
	case token.CHAR:
		return "rune"
	}
	return ""
}

func unaryExprType(e *ast.UnaryExpr) string {
	if e.Op != token.AND {
		return ""
	}
	inner := inferInitType(e.X)
	if inner == "" {
		return ""
	}
	return "*" + inner
}

// typeString returns a simple string representation of a type expression.
func typeString(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return "*" + typeString(t.X)
	case *ast.SelectorExpr:
		return typeString(t.X) + "." + t.Sel.Name
	case *ast.IndexExpr:
		return typeString(t.X) + "[" + typeString(t.Index) + "]"
	case *ast.IndexListExpr:
		args := make([]string, len(t.Indices))
		for i, idx := range t.Indices {
			args[i] = typeString(idx)
		}
		return typeString(t.X) + "[" + strings.Join(args, ", ") + "]"
	default:
		return "<unknown>"
	}
}

// seedSourceFileCache installs parse-time bytes (goload's snapshot) so
// renderNode and the stored file_sources rows use exactly what the AST
// offsets were computed against, never a later on-disk version.
func seedSourceFileCache(snap map[string][]byte) {
	sourceFileMu.Lock()
	defer sourceFileMu.Unlock()
	for name, data := range snap {
		sourceFileCache[name] = data
	}
}

// sourceBytes returns absFile's source as ingest should see it: the
// cached bytes when present (seeded from the parse-time snapshot by
// IngestPackages, or by IngestFile from the bytes it parsed), else a
// fresh read that is then cached so every later use of this file in the
// same ingest agrees with it.
func sourceBytes(absFile string) ([]byte, error) {
	sourceFileMu.Lock()
	defer sourceFileMu.Unlock()
	if data, ok := sourceFileCache[absFile]; ok && data != nil {
		return data, nil
	}
	data, err := os.ReadFile(absFile)
	if err != nil {
		return nil, err
	}
	sourceFileCache[absFile] = data
	return data, nil
}
