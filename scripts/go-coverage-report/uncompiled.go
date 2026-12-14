package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"strconv"

	coveragescope "github.com/Helms-AI/agent-bus/scripts/coverage-scope"
)

const uncompiledVar = "agentBusUncompiled"

func readUncompiledBlocks(path string) (map[blockRange]blockCounts, error) {
	tool := exec.Command("go", "tool", "cover", "-mode=count", "-var="+uncompiledVar, path)
	raw, err := tool.Output()
	if err != nil {
		return nil, fmt.Errorf("count uncompiled file %s: %w", path, err)
	}
	tree, err := parser.ParseFile(token.NewFileSet(), path, raw, 0)
	if err != nil {
		return nil, err
	}
	var pos, statements []uint64
	for _, decl := range tree.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			values, ok := spec.(*ast.ValueSpec)
			if !ok || len(values.Names) != 1 || values.Names[0].Name != uncompiledVar {
				continue
			}
			if len(values.Values) != 1 {
				return nil, fmt.Errorf("missing cover metadata for %s", path)
			}
			profile, ok := values.Values[0].(*ast.CompositeLit)
			if !ok {
				return nil, fmt.Errorf("unexpected cover metadata for %s", path)
			}
			for _, element := range profile.Elts {
				keyed, ok := element.(*ast.KeyValueExpr)
				if !ok {
					return nil, fmt.Errorf("unkeyed cover metadata for %s", path)
				}
				key, keyOK := keyed.Key.(*ast.Ident)
				vector, vectorOK := keyed.Value.(*ast.CompositeLit)
				if !keyOK || !vectorOK {
					return nil, fmt.Errorf("unexpected cover metadata field for %s", path)
				}
				numbers := make([]uint64, 0, len(vector.Elts))
				for _, item := range vector.Elts {
					literal, ok := item.(*ast.BasicLit)
					if !ok {
						return nil, fmt.Errorf("invalid cover counter for %s", path)
					}
					number, err := strconv.ParseUint(literal.Value, 0, 32)
					if err != nil {
						return nil, err
					}
					numbers = append(numbers, number)
				}
				switch key.Name {
				case "Pos":
					pos = numbers
				case "NumStmt":
					statements = numbers
				}
			}
		}
	}
	if len(pos) != 3*len(statements) {
		return nil, fmt.Errorf("inconsistent cover metadata for %s", path)
	}
	blocks := make(map[blockRange]blockCounts, len(statements))
	for index, size := range statements {
		line := 3 * index
		columns := pos[line+2]
		location := blockRange{
			begin: coordinate{line: int(pos[line]), column: int(columns & 0xffff)},
			end:   coordinate{line: int(pos[line+1]), column: int(columns >> 16)},
		}
		blocks[location] = blockCounts{statements: int(size)}
	}
	return blocks, nil
}

func includeUncompiled(profile nativeProfile, root, module string) error {
	packages, err := coveragescope.Discover(coveragescope.ModuleRoot(root))
	if err != nil {
		return err
	}
	for _, pkg := range packages {
		for _, filename := range pkg.Uncompiled {
			full := filepath.Join(pkg.Directory, filename)
			relative, err := filepath.Rel(root, full)
			if err != nil {
				return err
			}
			name := module + "/" + filepath.ToSlash(relative)
			if _, exists := profile[name]; exists {
				continue
			}
			blocks, err := readUncompiledBlocks(full)
			if err != nil {
				return err
			}
			profile[name] = blocks
		}
	}
	return nil
}
