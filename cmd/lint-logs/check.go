package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"regexp"
	"strconv"
	"strings"
)

const allowMarker = "lint:allow-log-pii"

var allowCommentRE = regexp.MustCompile(`lint:allow-log-pii\s+reason="[^"]+"`)

// fieldMethods are the zerolog Event/Context methods that take a field key and
// can carry text. Numeric, boolean, and time fields cannot hold personal data.
var fieldMethods = set("Str", "Strs", "Stringer", "Stringers", "Interface", "Any", "RawJSON", "Bytes", "IPAddr")

type finding struct {
	File     string
	Line     int
	Func     string
	Category category
	Subject  string
}

func (f finding) String() string {
	return fmt.Sprintf("%s:%d: %s logs %s (%s)", f.File, f.Line, f.Func, f.Category, f.Subject)
}

func (f finding) baselineKey() string {
	return strings.Join([]string{f.File, f.Func, f.Subject}, "\t")
}

type checkResult struct {
	findings     []finding
	markerErrors []string
}

type checker struct {
	fset        *token.FileSet
	path        string
	allowedLine map[int]bool
	funcName    string
	stmtLine    int
	findings    []finding
}

func checkSource(path string, src []byte) (checkResult, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return checkResult{}, fmt.Errorf("parse %s: %w", path, err)
	}

	allowed, markerErrors := collectMarkers(fset, path, file)
	c := &checker{fset: fset, path: path, allowedLine: allowed}
	for _, decl := range file.Decls {
		c.funcName = declName(decl)
		c.walk(decl)
	}
	return checkResult{findings: c.findings, markerErrors: markerErrors}, nil
}

func collectMarkers(fset *token.FileSet, path string, file *ast.File) (map[int]bool, []string) {
	allowed := map[int]bool{}
	var errs []string
	for _, group := range file.Comments {
		for _, comment := range group.List {
			if !strings.Contains(comment.Text, allowMarker) {
				continue
			}
			line := fset.Position(comment.Slash).Line
			if !allowCommentRE.MatchString(comment.Text) {
				errs = append(errs, fmt.Sprintf("%s:%d: %s needs a reason=\"...\" clause", path, line, allowMarker))
				continue
			}
			allowed[line] = true
		}
	}
	return allowed, errs
}

func declName(decl ast.Decl) string {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		return "package scope"
	}
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + types.ExprString(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

// walk tracks the start line of the innermost statement so an opt-out comment
// above a multi-line log chain covers every field in it.
func (c *checker) walk(root ast.Node) {
	var stack []ast.Node
	var stmtLines []int
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			if isStatement(stack[len(stack)-1]) {
				stmtLines = stmtLines[:len(stmtLines)-1]
			}
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		if isStatement(n) {
			stmtLines = append(stmtLines, c.fset.Position(n.Pos()).Line)
		}
		if call, ok := n.(*ast.CallExpr); ok {
			c.stmtLine = 0
			if len(stmtLines) > 0 {
				c.stmtLine = stmtLines[len(stmtLines)-1]
			}
			c.checkCall(call)
		}
		return true
	})
}

func isStatement(n ast.Node) bool {
	if _, ok := n.(ast.Stmt); !ok {
		return false
	}
	_, isBlock := n.(*ast.BlockStmt)
	return !isBlock
}

func (c *checker) checkCall(call *ast.CallExpr) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	switch method := sel.Sel.Name; {
	case fieldMethods[method] && len(call.Args) >= 2:
		key, ok := stringLiteral(call.Args[0])
		if !ok {
			return
		}
		if cat, ok := classifyName(key); ok {
			c.report(call.Args[0].Pos(), cat, fmt.Sprintf("field %q", key))
			return
		}
		c.checkValues(call.Args[1:])
	case method == "Msg":
		c.checkValues(call.Args)
	case method == "Msgf" && len(call.Args) > 1:
		c.checkValues(call.Args[1:])
	}
}

func (c *checker) checkValues(values []ast.Expr) {
	for _, v := range values {
		c.checkValue(v)
	}
}

// checkValue reports a logged variable or struct field that names personal
// data, following string concatenation. It does not look inside calls, so
// derived values such as len(email) or hashEmail(email) pass.
func (c *checker) checkValue(expr ast.Expr) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		c.checkValue(e.X)
	case *ast.StarExpr:
		c.checkValue(e.X)
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			c.checkValue(e.X)
			c.checkValue(e.Y)
		}
	case *ast.Ident:
		if cat, ok := classifyName(e.Name); ok {
			c.report(e.Pos(), cat, "value "+e.Name)
		}
	case *ast.SelectorExpr:
		cat, ok := classifyName(e.Sel.Name)
		if !ok {
			cat, ok = classifyName(receiverName(e.X) + "_" + e.Sel.Name)
			ok = ok && cat == categoryPersonName
		}
		if ok {
			c.report(e.Pos(), cat, "value "+types.ExprString(e))
		}
	}
}

func (c *checker) report(pos token.Pos, cat category, subject string) {
	line := c.fset.Position(pos).Line
	if c.allowedLine[line-1] || c.allowedLine[c.stmtLine-1] {
		return
	}
	c.findings = append(c.findings, finding{File: c.path, Line: line, Func: c.funcName, Category: cat, Subject: subject})
}

func receiverName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return e.Sel.Name
	}
	return ""
}

func stringLiteral(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(lit.Value)
	return value, err == nil
}
