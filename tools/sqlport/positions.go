package sqlport

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	upperBoundary = regexp.MustCompile(`([A-Z]+)([A-Z][a-z])`)
	lowerBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)
)

// loadPositionalNames reads sqlc's existing PostgreSQL argument structs so
// positional parameters in the shared SQL keep the same names in SQLite.
func loadPositionalNames(dbDir string) (map[string]map[int]string, error) {
	entries, err := os.ReadDir(dbDir)
	if err != nil {
		return nil, fmt.Errorf("read PostgreSQL generated queries: %w", err)
	}
	fileSet := token.NewFileSet()
	var files []*ast.File
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".go" || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(dbDir, entry.Name())
		file, err := parser.ParseFile(fileSet, path, nil, parser.AllErrors)
		if err != nil {
			return nil, fmt.Errorf("parse PostgreSQL generated query file %s: %w", path, err)
		}
		files = append(files, file)
	}

	params := make(map[string]*ast.StructType)
	for _, file := range files {
		for _, declaration := range file.Decls {
			gen, ok := declaration.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				typeSpec, ok := spec.(*ast.TypeSpec)
				if !ok || !strings.HasSuffix(typeSpec.Name.Name, "Params") {
					continue
				}
				if structType, ok := typeSpec.Type.(*ast.StructType); ok {
					params[typeSpec.Name.Name] = structType
				}
			}
		}
	}

	result := make(map[string]map[int]string)
	for _, file := range files {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Recv == nil || !isQueriesReceiver(function.Recv) {
				continue
			}
			arguments := positionalArgumentNames(function.Type.Params, params)
			if len(arguments) == 0 {
				continue
			}
			for _, argument := range sqliteOnlyQueryArgs[function.Name.Name] {
				arguments[len(arguments)+1] = argument.name
			}
			if _, exists := result[function.Name.Name]; exists {
				return nil, fmt.Errorf("duplicate PostgreSQL query method %s", function.Name.Name)
			}
			result[function.Name.Name] = arguments
		}
	}
	return result, nil
}

func isQueriesReceiver(receiver *ast.FieldList) bool {
	if receiver == nil || len(receiver.List) != 1 {
		return false
	}
	expression := receiver.List[0].Type
	if pointer, ok := expression.(*ast.StarExpr); ok {
		expression = pointer.X
	}
	ident, ok := expression.(*ast.Ident)
	return ok && ident.Name == "Queries"
}

func positionalArgumentNames(fields *ast.FieldList, params map[string]*ast.StructType) map[int]string {
	if fields == nil {
		return nil
	}
	var names []string
	for _, field := range fields.List {
		if isContextType(field.Type) {
			continue
		}
		parameterType := field.Type
		if pointer, ok := parameterType.(*ast.StarExpr); ok {
			parameterType = pointer.X
		}
		if ident, ok := parameterType.(*ast.Ident); ok && strings.HasSuffix(ident.Name, "Params") {
			if argumentStruct := params[ident.Name]; argumentStruct != nil {
				for _, argument := range argumentStruct.Fields.List {
					for _, name := range argument.Names {
						names = append(names, snakeCase(name.Name))
					}
				}
				continue
			}
		}
		for _, name := range field.Names {
			names = append(names, snakeCase(name.Name))
		}
	}
	if len(names) == 0 {
		return nil
	}
	result := make(map[int]string, len(names))
	for i, name := range names {
		result[i+1] = name
	}
	return result
}

func isContextType(expression ast.Expr) bool {
	selector, ok := expression.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != "Context" {
		return false
	}
	packageName, ok := selector.X.(*ast.Ident)
	return ok && packageName.Name == "context"
}

func snakeCase(name string) string {
	name = upperBoundary.ReplaceAllString(name, `${1}_${2}`)
	name = lowerBoundary.ReplaceAllString(name, `${1}_${2}`)
	return strings.ToLower(name)
}
