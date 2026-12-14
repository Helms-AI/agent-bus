package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
)

const probeAlias = "agentBusCoverageProbe"

type insertion struct {
	offset int
	order  int
	text   string
}

type branchWork struct {
	file     *token.File
	script   string
	edits    []insertion
	outcomes []string
	ranges   map[*ast.RangeStmt]string
}

func (w *branchWork) insert(pos token.Pos, order int, text string) {
	w.edits = append(w.edits, insertion{offset: w.file.Offset(pos), order: order, text: text})
}

func (w *branchWork) point(pos token.Pos, kind string) string {
	return fmt.Sprintf("%s:%d:%s", w.script, w.file.Offset(pos), kind)
}

func (w *branchWork) hit(pos token.Pos, kind string) string {
	id := w.point(pos, kind)
	w.outcomes = append(w.outcomes, id)
	return probeAlias + ".Hit(" + fmt.Sprintf("%q", id) + ");"
}

func (w *branchWork) decision(expr ast.Expr, pos token.Pos, kind string) {
	id := w.point(pos, kind)
	w.outcomes = append(w.outcomes, id+":true", id+":false")
	width := int(expr.End() - expr.Pos())
	w.insert(expr.Pos(), -width, probeAlias+".Decision("+fmt.Sprintf("%q", id)+",(")
	w.insert(expr.End(), -1000000000+width, "))")
}

func (w *branchWork) condition(expr ast.Expr) {
	w.decision(expr, expr.Pos(), "condition")
	w.shortCircuit(expr)
}

func (w *branchWork) shortCircuit(expr ast.Expr) {
	switch current := expr.(type) {
	case *ast.ParenExpr:
		w.shortCircuit(current.X)
	case *ast.BinaryExpr:
		if current.Op == token.LAND || current.Op == token.LOR {
			w.decision(current.X, current.OpPos, "short-circuit")
			w.shortCircuit(current.X)
			w.shortCircuit(current.Y)
		}
	}
}

func (w *branchWork) switchCases(body *ast.BlockStmt) {
	if len(body.List) == 0 {
		return
	}
	hasDefault := false
	for _, part := range body.List {
		clause := part.(*ast.CaseClause)
		hasDefault = hasDefault || clause.List == nil
		w.insert(clause.Colon+1, 0, w.hit(clause.Colon, "case"))
	}
	if !hasDefault {
		w.insert(body.Rbrace, 0, "\ndefault:"+w.hit(body.Rbrace, "no-match")+"\n")
	}
}

func (w *branchWork) rangeLoop(loop *ast.RangeStmt, begin token.Pos) {
	flag := fmt.Sprintf("%sBreak%d", probeAlias, w.file.Offset(loop.For))
	w.ranges[loop] = flag
	w.insert(begin, -2000000000, "{ var "+flag+" bool; ")
	w.insert(loop.Body.Lbrace+1, 0, w.hit(loop.For, "range-next"))
	w.insert(loop.End(), 1000000000, "; if !"+flag+" {"+w.hit(loop.For, "range-end")+"}; }")
}

func breakRange(stack []ast.Node, label *ast.Ident) *ast.RangeStmt {
	for i := len(stack) - 1; i >= 0; i-- {
		node := stack[i]
		if label != nil {
			if labeled, ok := node.(*ast.LabeledStmt); ok && labeled.Label.Name == label.Name {
				loop, _ := labeled.Stmt.(*ast.RangeStmt)
				return loop
			}
			continue
		}
		switch current := node.(type) {
		case *ast.RangeStmt:
			return current
		case *ast.ForStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.FuncLit:
			return nil
		}
	}
	return nil
}

func instrumentSource(name, probePath string, source []byte) ([]byte, []string, error) {
	set := token.NewFileSet()
	tree, err := parser.ParseFile(set, name, source, 0)
	if err != nil {
		return nil, nil, err
	}
	work := branchWork{file: set.File(tree.Pos()), script: name, ranges: make(map[*ast.RangeStmt]string)}
	var stack []ast.Node
	var unsupportedGoto, reservedIdentifier bool
	ast.Inspect(tree, func(node ast.Node) bool {
		if node == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		switch current := node.(type) {
		case *ast.Ident:
			reservedIdentifier = reservedIdentifier || strings.HasPrefix(current.Name, probeAlias)
		case *ast.IfStmt:
			work.condition(current.Cond)
		case *ast.ForStmt:
			if current.Cond != nil {
				work.condition(current.Cond)
			}
		case *ast.RangeStmt:
			begin := current.Pos()
			if parent, ok := stack[len(stack)-1].(*ast.LabeledStmt); ok {
				begin = parent.Pos()
			}
			work.rangeLoop(current, begin)
		case *ast.SwitchStmt:
			work.switchCases(current.Body)
		case *ast.TypeSwitchStmt:
			work.switchCases(current.Body)
		case *ast.CommClause:
			work.insert(current.Colon+1, 0, work.hit(current.Colon, "select"))
		case *ast.BranchStmt:
			unsupportedGoto = unsupportedGoto || current.Tok == token.GOTO
			if current.Tok == token.BREAK {
				if flag := work.ranges[breakRange(stack, current.Label)]; flag != "" {
					work.insert(current.Pos(), 0, flag+" = true; ")
				}
			}
		}
		stack = append(stack, node)
		return true
	})
	if reservedIdentifier {
		return nil, nil, fmt.Errorf("branch instrumentation identifier already used in %s", name)
	}
	if unsupportedGoto && len(work.ranges) > 0 {
		return nil, nil, fmt.Errorf("cannot safely instrument range loops in a file with goto: %s", name)
	}
	if len(work.edits) == 0 {
		return source, nil, nil
	}
	work.insert(tree.Name.End(), 0, "\nimport "+probeAlias+" "+fmt.Sprintf("%q", probePath)+"\n")
	slices.SortStableFunc(work.edits, func(a, b insertion) int {
		if a.offset != b.offset {
			return a.offset - b.offset
		}
		return a.order - b.order
	})
	var rewritten strings.Builder
	start := 0
	for _, edit := range work.edits {
		rewritten.Write(source[start:edit.offset])
		rewritten.WriteString(edit.text)
		start = edit.offset
	}
	rewritten.Write(source[start:])
	return []byte(rewritten.String()), work.outcomes, nil
}
