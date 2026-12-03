package sqlport

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var namedQueryHeader = regexp.MustCompile(`(?m)^--\s*name:\s*([A-Za-z_][A-Za-z0-9_]*)\s+:[a-z]+\b`)

type namedQuery struct {
	name string
	text string
}

type preparedQueries struct {
	queries    []namedQuery
	pending    map[string]string
	unchanged  int
	rewritten  int
	overridden int
}

func splitQueries(contents string) ([]namedQuery, error) {
	indexes := namedQueryHeader.FindAllStringSubmatchIndex(contents, -1)
	if len(indexes) == 0 {
		return nil, errors.New("query file contains no sqlc named queries")
	}
	queries := make([]namedQuery, 0, len(indexes))
	for i, match := range indexes {
		start, end := match[0], len(contents)
		if i == 0 {
			start = 0
		}
		if i+1 < len(indexes) {
			end = indexes[i+1][0]
		}
		queries = append(queries, namedQuery{name: contents[match[2]:match[3]], text: contents[start:end]})
	}
	return queries, nil
}

func loadQueryDirectory(dir string) (map[string]namedQuery, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read SQL query directory %s: %w", dir, err)
	}
	queries := make(map[string]namedQuery)
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		contents, err := os.ReadFile(path) // #nosec G304 -- The path is a query file inside the fixed repository query directory.
		if err != nil {
			return nil, fmt.Errorf("read SQL query file %s: %w", path, err)
		}
		fileQueries, err := splitQueries(string(contents))
		if err != nil {
			return nil, fmt.Errorf("parse SQL query file %s: %w", path, err)
		}
		for _, query := range fileQueries {
			if _, exists := queries[query.name]; exists {
				return nil, fmt.Errorf("duplicate SQL query name %s", query.name)
			}
			queries[query.name] = query
		}
	}
	return queries, nil
}

func loadOverrides(dir string) (map[string]namedQuery, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]namedQuery{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read SQLite override directory %s: %w", dir, err)
	}
	overrides := make(map[string]namedQuery)
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		contents, err := os.ReadFile(path) // #nosec G304 -- The path is an override file inside the fixed repository query directory.
		if err != nil {
			return nil, fmt.Errorf("read SQLite override %s: %w", path, err)
		}
		queries, err := splitQueries(string(contents))
		if err != nil {
			return nil, fmt.Errorf("parse SQLite override %s: %w", path, err)
		}
		if len(queries) != 1 {
			return nil, fmt.Errorf("SQLite override %s must contain exactly one named query", path)
		}
		name := queries[0].name
		if entry.Name() != name+".sql" {
			return nil, fmt.Errorf("SQLite override %s must be named %s.sql", entry.Name(), name)
		}
		if _, exists := overrides[name]; exists {
			return nil, fmt.Errorf("duplicate SQLite override for query %s", name)
		}
		overrides[name] = queries[0]
	}
	return overrides, nil
}

func readPending(path string) (result map[string]struct{}, exists bool, err error) {
	file, err := os.Open(path) // #nosec G304 -- The CLI supplies the fixed PENDING path inside the repository.
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open SQLite PENDING list: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close SQLite PENDING list: %w", closeErr)
		}
	}()
	result = make(map[string]struct{})
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if _, exists := result[fields[0]]; exists {
			return nil, true, fmt.Errorf("duplicate query %s in SQLite PENDING list", fields[0])
		}
		result[fields[0]] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return nil, true, fmt.Errorf("read SQLite PENDING list: %w", err)
	}
	return result, true, nil
}

func prepareQueries(source, overrides map[string]namedQuery, knownPending map[string]struct{}, hasPending bool, positionalNames ...map[string]map[int]string) (preparedQueries, error) {
	positions := map[string]map[int]string(nil)
	if len(positionalNames) > 0 {
		positions = positionalNames[0]
	}
	return prepareQueriesWithValidator(source, overrides, knownPending, hasPending, positions, nil)
}

func prepareQueriesWithValidator(source, overrides map[string]namedQuery, knownPending map[string]struct{}, hasPending bool, positions map[string]map[int]string, validator *sqliteQueryValidator) (preparedQueries, error) {
	sourceNames := make(map[string]struct{}, len(source))
	overrideNames := make(map[string]struct{}, len(overrides))
	for name := range source {
		sourceNames[name] = struct{}{}
	}
	for name := range overrides {
		overrideNames[name] = struct{}{}
	}
	if err := validateOverrideNames(sourceNames, overrideNames); err != nil {
		return preparedQueries{}, err
	}
	names := make([]string, 0, len(source))
	for name := range source {
		names = append(names, name)
	}
	sort.Strings(names)
	result := preparedQueries{pending: make(map[string]string)}
	for _, name := range names {
		query := source[name]
		if override, ok := overrides[name]; ok {
			if validator != nil {
				if err := validator.Validate(name, override.text); err != nil {
					return preparedQueries{}, fmt.Errorf("SQLite override %s failed SQLite validation: %w", name, err)
				}
			}
			result.queries = append(result.queries, override)
			result.overridden++
			continue
		}
		rewritten, err := rewriteQueryWithValidator(name, query.text, positions[name], validator)
		if err == nil {
			if stripSQLiteQueryDocumentation(rewritten) == stripSQLiteQueryDocumentation(query.text) {
				result.unchanged++
			} else {
				result.rewritten++
			}
			query.text = rewritten
			result.queries = append(result.queries, query)
			continue
		}
		var unsupported unsupportedConstructError
		if !errors.As(err, &unsupported) {
			return preparedQueries{}, err
		}
		if hasPending {
			if _, allowed := knownPending[name]; !allowed {
				return preparedQueries{}, fmt.Errorf("query %s now needs SQLite support for %s; add a SQLite override or port it instead of growing PENDING", name, unsupported.construct)
			}
		}
		result.pending[name] = unsupported.construct
	}
	return result, nil
}

func writePending(path string, pending map[string]string) error {
	var body strings.Builder
	body.WriteString("# Queries intentionally unavailable in SQLite mode. This list may only shrink.\n")
	names := make([]string, 0, len(pending))
	for name := range pending {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&body, "%s\t%s\n", name, pending[name])
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o644); err != nil { // #nosec G306 -- The generated PENDING source list is committed and repository-readable.
		return fmt.Errorf("write SQLite PENDING list: %w", err)
	}
	return nil
}

func stripSQLiteQueryDocumentation(query string) string {
	var out strings.Builder
	for i := 0; i < len(query); {
		if query[i] == '\'' || query[i] == '"' || query[i] == '`' {
			end, _ := sqlQuotedOrCommentEnd(query, i)
			out.WriteString(query[i:end])
			i = end
			continue
		}
		if i+1 < len(query) && query[i] == '-' && query[i+1] == '-' {
			end := strings.IndexByte(query[i:], '\n')
			if end < 0 {
				end = len(query)
			} else {
				end += i
			}
			comment := strings.TrimSpace(query[i:end])
			if strings.HasPrefix(comment, "-- name:") || strings.HasPrefix(comment, "-- sqlc:") {
				out.WriteString(query[i:end])
			}
			if end < len(query) {
				out.WriteByte('\n')
				end++
			}
			i = end
			continue
		}
		if i+1 < len(query) && query[i] == '/' && query[i+1] == '*' {
			end, _ := sqlQuotedOrCommentEnd(query, i)
			for _, value := range query[i:end] {
				if value == '\n' {
					out.WriteByte('\n')
				}
			}
			i = end
			continue
		}
		out.WriteByte(query[i])
		i++
	}
	return out.String()
}
