package sqlport

import (
	_ "embed"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
)

// GenerateFromCWD derives and generates the SQLite query package from the repository containing the current directory.
func GenerateFromCWD() error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("read current directory: %w", err)
	}
	root, err := repositoryRoot(cwd)
	if err != nil {
		return err
	}
	return Generate(root)
}

// Generate writes the SQLite sqlc package and its Store adapter from the shared query source.
func Generate(root string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve repository root: %w", err)
	}
	queriesDir := filepath.Join(root, "internal", "store", "queries")
	overridesDir := filepath.Join(root, "internal", "store", "sqlite", "queries")
	pendingPath := filepath.Join(root, "internal", "store", "sqlite", "PENDING")
	dbDir := filepath.Join(root, "internal", "store", "db")
	source, err := loadQueryDirectory(queriesDir)
	if err != nil {
		return err
	}
	overrides, err := loadOverrides(overridesDir)
	if err != nil {
		return err
	}
	knownPending, hasPending, err := readPending(pendingPath)
	if err != nil {
		return err
	}
	positionalNames, err := loadPositionalNames(dbDir)
	if err != nil {
		return err
	}
	validator, err := newSQLiteQueryValidator(root)
	if err != nil {
		return err
	}
	prepared, prepareErr := prepareQueriesWithValidator(source, overrides, knownPending, hasPending, positionalNames, validator)
	closeErr := validator.Close()
	if prepareErr != nil {
		return prepareErr
	}
	if closeErr != nil {
		return fmt.Errorf("close SQLite query validator: %w", closeErr)
	}
	sqliteOut := filepath.Join(root, "internal", "store", "dbsqlite")
	if err := cleanSQLiteQueryPackage(sqliteOut); err != nil {
		return err
	}
	if err := writeSQLitePackageFromPostgres(dbDir, sqliteOut, prepared, positionalNames); err != nil {
		return err
	}
	if err := writeSQLiteRetentionWrites(sqliteOut); err != nil {
		return err
	}
	interfacesPath := filepath.Join(root, "internal", "store", "interfaces.go")
	interfaces, err := os.ReadFile(interfacesPath) // #nosec G304 -- Generate uses a fixed path inside the selected repository root.
	if err != nil {
		return fmt.Errorf("read Store query interface: %w", err)
	}
	sqliteMethods, err := loadSQLiteQueryMethods(sqliteOut)
	if err != nil {
		return err
	}
	adapter, err := renderAdapter(interfaces, prepared.pending, sqliteMethods)
	if err != nil {
		return err
	}
	adapterPath := filepath.Join(root, "internal", "store", "sqlite_adapter_gen.go")
	if err := os.WriteFile(adapterPath, []byte(adapter), 0o644); err != nil { // #nosec G306,G703 -- Generated Go source stays readable; adapterPath is fixed under the selected checkout root.
		return fmt.Errorf("write generated SQLite adapter: %w", err)
	}
	if err := writePending(pendingPath, prepared.pending); err != nil {
		return err
	}
	if err := generateSQLitePositionalParameterProbe(root); err != nil {
		return err
	}
	fmt.Printf("SQLite SQL generation: %d unchanged, %d rewritten, %d overridden, %d pending\n", prepared.unchanged, prepared.rewritten, prepared.overridden, len(prepared.pending))
	return nil
}

//go:embed sqlite_retention_writes.go.tmpl
var sqliteRetentionWritesSource []byte

func writeSQLiteRetentionWrites(outputDir string) error {
	path := filepath.Join(outputDir, "retention_writes.go")
	if err := os.WriteFile(path, sqliteRetentionWritesSource, 0o644); err != nil { // #nosec G306,G703 -- Generated Go source stays readable; outputDir is selected by Generate under the repository root.
		return fmt.Errorf("write generated SQLite retention methods: %w", err)
	}
	return nil
}

func cleanSQLiteQueryPackage(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- Generated source directories use standard repository permissions.
		return fmt.Errorf("create generated SQLite query package: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read generated SQLite query package: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name != "db.go" && name != "models.go" && !strings.HasSuffix(name, ".sql.go") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("clean generated SQLite query package entry %s: %w", name, err)
		}
	}
	return nil
}

func loadSQLiteQueryMethods(dir string) (map[string]sqliteQueryMethod, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read generated SQLite methods: %w", err)
	}
	files := make(map[string]*ast.File)
	packageTypes := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".go" || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.AllErrors)
		if err != nil {
			return nil, fmt.Errorf("parse generated SQLite file %s: %w", entry.Name(), err)
		}
		files[entry.Name()] = file
		for _, declaration := range file.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || general.Tok != token.TYPE {
				continue
			}
			for _, spec := range general.Specs {
				if typeSpec, ok := spec.(*ast.TypeSpec); ok {
					packageTypes[typeSpec.Name.Name] = struct{}{}
				}
			}
		}
	}
	methods := make(map[string]sqliteQueryMethod)
	for _, file := range files {
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Recv == nil || function.Type == nil {
				continue
			}
			params := flattenTypes(function.Type.Params)
			if len(params) > 0 && typeString(params[0]) == "context.Context" {
				params = params[1:]
			}
			results := flattenTypes(function.Type.Results)
			if len(results) > 0 && isErrorType(results[len(results)-1]) {
				results = results[:len(results)-1]
			}
			method := sqliteQueryMethod{params: make([]string, len(params)), results: make([]string, len(results))}
			for i, parameter := range params {
				method.params[i] = sqliteQueryTypeString(parameter, packageTypes)
			}
			for i, result := range results {
				method.results[i] = sqliteQueryTypeString(result, packageTypes)
			}
			methods[function.Name.Name] = method
		}
	}
	return methods, nil
}

func sqliteQueryTypeString(expression ast.Expr, packageTypes map[string]struct{}) string {
	switch expression := expression.(type) {
	case *ast.Ident:
		if _, ok := packageTypes[expression.Name]; ok {
			return "dbsqlite." + expression.Name
		}
		return expression.Name
	case *ast.SelectorExpr:
		return sqliteQueryTypeString(expression.X, packageTypes) + "." + expression.Sel.Name
	case *ast.StarExpr:
		return "*" + sqliteQueryTypeString(expression.X, packageTypes)
	case *ast.ArrayType:
		return "[]" + sqliteQueryTypeString(expression.Elt, packageTypes)
	case *ast.MapType:
		return "map[" + sqliteQueryTypeString(expression.Key, packageTypes) + "]" + sqliteQueryTypeString(expression.Value, packageTypes)
	default:
		return typeString(expression)
	}
}

func flattenTypes(fields *ast.FieldList) []ast.Expr {
	if fields == nil {
		return nil
	}
	var result []ast.Expr
	for _, field := range fields.List {
		count := len(field.Names)
		if count == 0 {
			count = 1
		}
		for range count {
			result = append(result, field.Type)
		}
	}
	return result
}

func repositoryRoot(start string) (string, error) {
	for dir := start; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, "sqlc.yaml")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "internal", "store", "queries")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	return "", fmt.Errorf("cannot find repository root from %s", start)
}
