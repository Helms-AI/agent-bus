// Command go-coverage-report summarizes the native Go profile using exact
// statement, executable-line, and entered-function counts.
package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type counts struct {
	Covered int `json:"covered"`
	Total   int `json:"total"`
}

func (c *counts) record(executed bool) {
	c.Total++
	if executed {
		c.Covered++
	}
}

type totals struct {
	Statements counts  `json:"statements"`
	Lines      counts  `json:"lines"`
	Functions  counts  `json:"functions"`
	Branches   *counts `json:"branches,omitempty"`
}

type report struct {
	Total totals `json:"total"`
}

type coordinate struct {
	line   int
	column int
}

func (p coordinate) compare(other coordinate) int {
	if order := cmp.Compare(p.line, other.line); order != 0 {
		return order
	}
	return cmp.Compare(p.column, other.column)
}

type blockRange struct {
	begin coordinate
	end   coordinate
}

type blockCounts struct {
	statements int
	executed   bool
}

type nativeProfile map[string]map[blockRange]blockCounts

var nativeEntry = regexp.MustCompile(`^(.+):(\d+)\.(\d+),(\d+)\.(\d+) (\d+) (\d+)$`)

func readProfile(input io.Reader) (nativeProfile, error) {
	scanner := bufio.NewScanner(input)
	if !scanner.Scan() {
		return nil, errors.New("missing Go coverage profile")
	}
	switch scanner.Text() {
	case "mode: set", "mode: count", "mode: atomic":
	default:
		return nil, errors.New("invalid Go coverage mode")
	}
	profile := make(nativeProfile)
	for scanner.Scan() {
		fields := nativeEntry.FindStringSubmatch(scanner.Text())
		if fields == nil {
			return nil, fmt.Errorf("invalid Go coverage record: %q", scanner.Text())
		}
		var values [6]int
		for index := range values {
			number, err := strconv.Atoi(fields[index+2])
			if err != nil {
				return nil, err
			}
			values[index] = number
		}
		location := blockRange{
			begin: coordinate{line: values[0], column: values[1]},
			end:   coordinate{line: values[2], column: values[3]},
		}
		if location.begin.line < 1 || location.begin.column < 1 ||
			location.end.column < 1 || location.begin.compare(location.end) > 0 {
			return nil, fmt.Errorf("invalid Go coverage range in %s", fields[1])
		}
		blocks := profile[fields[1]]
		if blocks == nil {
			blocks = make(map[blockRange]blockCounts)
			profile[fields[1]] = blocks
		}
		entry, seen := blocks[location]
		if seen && entry.statements != values[4] {
			return nil, fmt.Errorf("inconsistent statement count in %s", fields[1])
		}
		blocks[location] = blockCounts{statements: values[4], executed: entry.executed || values[5] > 0}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(profile) == 0 {
		return nil, errors.New("empty Go coverage profile")
	}
	return profile, nil
}

func fileTotals(path string, blocks map[blockRange]blockCounts) (totals, error) {
	var result totals
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, path, nil, 0)
	if err != nil {
		return result, err
	}
	lines := make(map[int]bool)
	for _, hit := range blocks {
		result.Statements.Total += hit.statements
		if hit.executed {
			result.Statements.Covered += hit.statements
		}
	}
	position := func(pos token.Pos) coordinate {
		p := positions.PositionFor(pos, false)
		return coordinate{line: p.Line, column: p.Column}
	}
	recordFunction := func(body *ast.BlockStmt) {
		if body == nil {
			return
		}
		begin, end := position(body.Lbrace), position(body.End())
		for span, hit := range blocks {
			if hit.executed && span.begin.compare(begin) >= 0 && span.end.compare(end) <= 0 {
				result.Functions.record(true)
				return
			}
		}
		result.Functions.record(false)
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch stmt := node.(type) {
		case *ast.FuncDecl:
			recordFunction(stmt.Body)
		case *ast.FuncLit:
			recordFunction(stmt.Body)
		case *ast.BlockStmt, *ast.EmptyStmt, *ast.CaseClause, *ast.CommClause:
			// Blocks and labels aren't executable line markers; their statements are visited below.
		case ast.Stmt:
			start := position(stmt.Pos())
			for span, hit := range blocks {
				if hit.statements != 0 && span.begin.compare(start) <= 0 && start.compare(span.end) < 0 {
					lines[start.line] = lines[start.line] || hit.executed
				}
			}
		}
		return true
	})
	for _, executed := range lines {
		result.Lines.record(executed)
	}
	return result, nil
}

func addCounts(a, b counts) counts {
	return counts{Covered: a.Covered + b.Covered, Total: a.Total + b.Total}
}

func summarize(profile nativeProfile, root, module string) (report, error) {
	var summary report
	for name, entries := range profile {
		path, found := strings.CutPrefix(name, module+"/")
		if !found || !filepath.IsLocal(filepath.FromSlash(path)) {
			return summary, fmt.Errorf("Go coverage file outside the module: %q", name)
		}
		file, err := fileTotals(filepath.Join(root, filepath.FromSlash(path)), entries)
		if err != nil {
			return summary, err
		}
		summary.Total.Lines = addCounts(summary.Total.Lines, file.Lines)
		summary.Total.Statements = addCounts(summary.Total.Statements, file.Statements)
		summary.Total.Functions = addCounts(summary.Total.Functions, file.Functions)
	}
	return summary, nil
}

func run(args []string, output io.Writer) error {
	if len(args) < 2 || len(args) > 3 {
		return errors.New("usage: go run ./scripts/go-coverage-report MODULE COVERPROFILE [BRANCH_COUNTS]")
	}
	file, err := os.Open(args[1])
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	profile, err := readProfile(file)
	if err != nil {
		return err
	}
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	if err := includeUncompiled(profile, root, args[0]); err != nil {
		return err
	}
	summary, err := summarize(profile, root, args[0])
	if err != nil {
		return err
	}
	if len(args) == 3 {
		data, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		var branches counts
		if err := json.Unmarshal(data, &branches); err != nil {
			return err
		}
		if branches.Total <= 0 || branches.Covered < 0 || branches.Covered > branches.Total {
			return errors.New("missing or invalid Go branch counts")
		}
		summary.Total.Branches = &branches
	}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	return encoder.Encode(summary)
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
