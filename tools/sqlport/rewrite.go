package sqlport

import (
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"
	pg_query "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"
)

var (
	clockFunction       = regexp.MustCompile(`(?i)\b(?:now|transaction_timestamp|statement_timestamp|clock_timestamp)\s*\(\s*\)`)
	greatestFunction    = regexp.MustCompile(`(?i)\bGREATEST\s*\(`)
	leastFunction       = regexp.MustCompile(`(?i)\bLEAST\s*\(`)
	lockClause          = regexp.MustCompile(`(?i)\s+FOR\s+(?:NO\s+KEY\s+UPDATE|KEY\s+SHARE|UPDATE|SHARE)(?:\s+OF\s+[a-z_][a-z0-9_]*(?:\s*,\s*[a-z_][a-z0-9_]*)*)?(?:\s+(?:NOWAIT|SKIP\s+LOCKED))?`)
	arrayAny            = regexp.MustCompile(`(?is)([a-z_][a-z0-9_.]*)\s*=\s*ANY\s*\(\s*(sqlc\.arg\([a-z_][a-z0-9_]*\)|\$[1-9][0-9]*)\s*(?:::\s*[a-z_][a-z0-9_]*(?:\[\])?)?\s*\)`)
	rowConstructor      = regexp.MustCompile(`(?i)\bROW\s*\(`)
	sqlFunctionCall     = regexp.MustCompile(`(?i)\b([a-z_][a-z0-9_]*(?:\.[a-z_][a-z0-9_]*)?)\s*\(`)
	sqlcArgumentCall    = regexp.MustCompile(`(?i)\bsqlc\.(?:arg|narg)\s*\([^()]*\)`)
	unnestFunction      = regexp.MustCompile(`(?i)\bunnest\s*\(`)
	positionalAny       = regexp.MustCompile(`\$([1-9][0-9]*)`)
	distinctFrom        = regexp.MustCompile(`(?i)\bIS\s+DISTINCT\s+FROM\b`)
	updateAlias         = regexp.MustCompile(`(?i)\bUPDATE\s+([a-z_][a-z0-9_.]*)\s+(?:AS\s+)?([a-z_][a-z0-9_]*)\s+(SET\b)`)
	deleteAlias         = regexp.MustCompile(`(?i)\bDELETE\s+FROM\s+([a-z_][a-z0-9_.]*)\s+(?:AS\s+)?([a-z_][a-z0-9_]*)\s+(WHERE\b|USING\b|RETURNING\b)`)
	emptySelect         = regexp.MustCompile(`(?i)\bSELECT\s+FROM\b`)
	postgresFunction    = regexp.MustCompile(`(?i)\b(pg_[a-z_][a-z0-9_]*)\s*\(`)
	catalogFunction     = regexp.MustCompile(`(?i)\b(to_regclass|to_regprocedure)\s*\(`)
	customPostgresFunc  = regexp.MustCompile(`(?i)\b(channel_post_unread_suffix_counts|initialize_channel_post_expiring_summaries|initialize_channel_post_summaries|message_custom_emoji_document_ids|user_sticker_set_search_key)\s*\(`)
	postgresDatePart    = regexp.MustCompile(`(?i)\b(date_part)\s*\(`)
	octetLength         = regexp.MustCompile(`(?i)\boctet_length\s*\(`)
	catalogFunctionCall = regexp.MustCompile(`(?i)\bpg_catalog\s*\.\s*([a-z_][a-z0-9_]*)\s*\(`)
	sqliteTableClause   = regexp.MustCompile(`(?i)\b(?:FROM|JOIN|INTO|UPDATE|DELETE)\b`)
	sqliteLimitAll      = regexp.MustCompile(`(?i)\bLIMIT\s+ALL\b`)
	// sqliteFunctions lists built-in and registered calls that the SQLite rewrite supports.
	sqliteFunctions = map[string]struct{}{
		"abs": {}, "avg": {}, "changes": {}, "char": {}, "coalesce": {}, "concat": {}, "concat_ws": {},
		"count": {}, "date": {}, "datetime": {}, "glob": {}, "group_concat": {}, "hex": {}, "ifnull": {},
		"iif": {}, "instr": {}, "json": {}, "json_array": {}, "json_array_length": {}, "json_each": {},
		"json_error_position": {}, "json_extract": {}, "json_group_array": {}, "json_group_object": {},
		"json_insert": {}, "json_object": {}, "json_patch": {}, "json_quote": {}, "json_remove": {},
		"json_replace": {}, "json_set": {}, "json_tree": {}, "json_type": {}, "json_valid": {},
		"julianday": {}, "length": {}, "likelihood": {}, "likely": {}, "lower": {}, "ltrim": {},
		"max": {}, "min": {}, "nullif": {}, "now": {}, "octet_length": {}, "printf": {}, "quote": {}, "random": {},
		"randomblob": {}, "replace": {}, "round": {}, "rtrim": {}, "sqlite_compileoption_get": {},
		"sqlite_compileoption_used": {}, "sqlite_greatest": {}, "sqlite_least": {}, "sqlite_now_unix_micros": {},
		"sqlite_search_terms_json": {}, "sqlite_sha256": {}, "sqlite_source_id": {}, "sqlite_version": {}, "strftime": {}, "statement_timestamp": {}, "substr": {}, "substring": {},
		"sum": {}, "time": {}, "total": {}, "total_changes": {}, "trim": {}, "typeof": {}, "unicode": {},
		"transaction_timestamp": {}, "clock_timestamp": {}, "unixepoch": {}, "upper": {}, "zeroblob": {},
		"greatest": {}, "least": {},
		"dense_rank": {}, "first_value": {}, "lag": {}, "last_value": {}, "lead": {}, "nth_value": {},
		"ntile": {}, "percent_rank": {}, "rank": {}, "row_number": {}, "cume_dist": {},
		"sqlc.arg": {}, "sqlc.narg": {},
	}
	sqlFunctionSyntax = map[string]struct{}{
		"all": {}, "and": {}, "any": {}, "as": {}, "case": {}, "exists": {}, "filter": {}, "from": {},
		"in": {}, "join": {}, "not": {}, "or": {}, "over": {}, "select": {}, "values": {}, "with": {},
	}
	unsupportedRules = []unsupportedRule{
		{name: "LATERAL", pattern: regexp.MustCompile(`(?i)\bLATERAL\b`)},
		{name: "MATERIALIZED CTE", pattern: regexp.MustCompile(`(?i)\bAS\s+MATERIALIZED\b`)},
		{name: "PostgreSQL data-modifying CTE", pattern: regexp.MustCompile(`(?is)\bAS\s*\(\s*(?:UPDATE|INSERT|DELETE|REPLACE)\b`)},
		{name: "PostgreSQL DELETE USING", pattern: regexp.MustCompile(`(?i)\bDELETE\s+FROM\b[\s\S]*?\bUSING\b`)},
		{name: "CTE INSERT", pattern: regexp.MustCompile(`(?is)^\s*WITH\b[\s\S]*\bINSERT\s+INTO\b`)},
		{name: "PostgreSQL string aggregate", pattern: regexp.MustCompile(`(?i)\bstring_agg\s*\(`)},
		{name: "PostgreSQL binary encoding function", pattern: regexp.MustCompile(`(?i)\bencode\s*\(`)},
		{name: "unnest", pattern: regexp.MustCompile(`(?i)\bunnest\s*\(`)},
		{name: "ANY(array)", pattern: regexp.MustCompile(`(?i)=\s*ANY\s*\(`)},
		{name: "ALL(array)", pattern: regexp.MustCompile(`(?i)\bALL\s*\(`)},
		{name: "PostgreSQL array literal", pattern: regexp.MustCompile(`(?i)\bARRAY\s*\[`)},
		{name: "PostgreSQL array function", pattern: regexp.MustCompile(`(?i)\b(?:array_agg|array_position|cardinality|array_remove|array_length)\s*\(`)},
		{name: "PostgreSQL full-text search", pattern: regexp.MustCompile(`(?i)\b(?:tsvector|tsquery|to_tsvector|websearch_to_tsquery|plainto_tsquery|phraseto_tsquery)\b`)},
		{name: "PostgreSQL date or interval function", pattern: regexp.MustCompile(`(?i)\b(?:to_timestamp|date_trunc|age|make_interval)\s*\(|\binterval\b`)},
		{name: "PostgreSQL JSON operator", pattern: regexp.MustCompile(`(?:->>|->|#>>|#>)`)},
		{name: "PostgreSQL JSON function", pattern: regexp.MustCompile(`(?i)\bjsonb_(?:array_elements|each|build|set|strip|to_record|agg|object|extract|path)\w*\s*\(`)},
		{name: "PostgreSQL regex operator", pattern: regexp.MustCompile(`!~\*?|~\*?`)},
		{name: "PostgreSQL-specific type cast", pattern: regexp.MustCompile(`::`)},
		{name: "PostgreSQL lock clause", pattern: regexp.MustCompile(`(?i)\bFOR\s+(?:NO\s+KEY\s+UPDATE|KEY\s+SHARE|UPDATE|SHARE)\b`)},
		{name: "ILIKE", pattern: regexp.MustCompile(`(?i)\bILIKE\b`)},
		{name: "DISTINCT ON", pattern: regexp.MustCompile(`(?i)\bDISTINCT\s+ON\s*\(`)},
		{name: "PostgreSQL boolean aggregate", pattern: regexp.MustCompile(`(?i)\b(?:bool_or|bool_and)\s*\(`)},
		{name: "LIMIT ALL", pattern: sqliteLimitAll},
	}
)

type unsupportedRule struct {
	name    string
	pattern *regexp.Regexp
}

type unsupportedConstructError struct {
	query     string
	construct string
}

func (err unsupportedConstructError) Error() string {
	return fmt.Sprintf("SQLite query rewrite: %s uses unsupported PostgreSQL construct %s", err.query, err.construct)
}

func rewriteQuery(name, query string) (string, error) {
	return rewriteQueryWithPositions(name, query, nil)
}

func rewriteSQLiteArguments(name, query string, positions map[int]string) (string, error) {
	byName := make(map[string]int, len(positions)*2)
	normalizedNames := make(map[string]int, len(positions))
	ambiguousNames := make(map[string]struct{})
	for index, parameter := range positions {
		if parameter != "" {
			byName[parameter] = index
			normalized := normalizeSQLArgumentName(parameter)
			if previous, exists := normalizedNames[normalized]; exists && previous != index {
				ambiguousNames[normalized] = struct{}{}
			} else {
				normalizedNames[normalized] = index
			}
		}
		byName["positional_"+strconv.Itoa(index)] = index
	}
	var output strings.Builder
	for i := 0; i < len(query); {
		if end, ok := sqlQuotedOrCommentEnd(query, i); ok {
			output.WriteString(query[i:end])
			i = end
			continue
		}
		prefix := ""
		for _, candidate := range []string{"sqlc.arg(", "sqlc.narg("} {
			if strings.HasPrefix(query[i:], candidate) {
				prefix = candidate
				break
			}
		}
		if prefix == "" {
			output.WriteByte(query[i])
			i++
			continue
		}
		argumentStart := i + len(prefix)
		relativeEnd := strings.IndexByte(query[argumentStart:], ')')
		if relativeEnd < 0 {
			return "", fmt.Errorf("SQLite query %s has an unterminated sqlc argument", name)
		}
		argumentEnd := argumentStart + relativeEnd
		argument := strings.TrimSpace(query[argumentStart:argumentEnd])
		if len(argument) >= 2 && (argument[0] == '\'' && argument[len(argument)-1] == '\'' || argument[0] == '"' && argument[len(argument)-1] == '"') {
			argument = argument[1 : len(argument)-1]
		}
		if argument == "" || !isSQLIdent(argument[0]) {
			return "", fmt.Errorf("SQLite query %s has invalid sqlc argument %q", name, argument)
		}
		for i := 1; i < len(argument); i++ {
			if !isSQLIdent(argument[i]) {
				return "", fmt.Errorf("SQLite query %s has invalid sqlc argument %q", name, argument)
			}
		}
		index, ok := byName[argument]
		if !ok {
			normalized := normalizeSQLArgumentName(argument)
			if _, ambiguous := ambiguousNames[normalized]; ambiguous {
				return "", fmt.Errorf("SQLite query %s has ambiguous sqlc argument %s", name, argument)
			}
			index, ok = normalizedNames[normalized]
		}
		if !ok {
			return "", fmt.Errorf("SQLite query %s names unknown sqlc argument %s", name, argument)
		}
		output.WriteByte('?')
		output.WriteString(strconv.Itoa(index))
		i = argumentEnd + 1
	}
	return output.String(), nil
}

func normalizeSQLArgumentName(name string) string {
	return strings.ReplaceAll(strings.ToLower(name), "_", "")
}

func rewriteQueryWithPositions(name, query string, positionalNames map[int]string) (string, error) {
	return rewriteQueryWithValidator(name, query, positionalNames, nil)
}

func rewriteQueryWithValidator(name, query string, positionalNames map[int]string, validator *sqliteQueryValidator) (string, error) {
	originalQuery := query
	if unnestFunction.MatchString(sqlCodeOnly(query)) {
		return "", unsupportedConstructError{query: name, construct: "unnest"}
	}
	query, err := rewriteOutsideSQL(query, func(code string) (string, error) {
		return rewritePostgresCode(code, positionalNames)
	})
	if err != nil {
		if unsupported, ok := errors.AsType[unsupportedConstructError](err); ok {
			unsupported.query = name
			return "", unsupported
		}
		return "", fmt.Errorf("SQLite query rewrite %s: %w", name, err)
	}
	construct, err := unsupportedConstruct(query, originalQuery)
	if err != nil {
		return "", fmt.Errorf("SQLite query rewrite %s: %w", name, err)
	}
	if construct != "" {
		return "", unsupportedConstructError{query: name, construct: construct}
	}
	var validationErr error
	if validator != nil {
		validationErr = validator.Validate(name, query)
	} else {
		validationErr = validateSQLiteQuery(name, query)
	}
	if validationErr != nil {
		return "", validationErr
	}
	return query, nil
}

func rewritePostgresCode(code string, positionalNames map[int]string) (string, error) {
	code = rewriteCatalogFunctionCalls(code)
	code = rowConstructor.ReplaceAllString(code, "(")
	code = clockFunction.ReplaceAllString(code, "sqlite_now_unix_micros()")
	code = greatestFunction.ReplaceAllString(code, "sqlite_greatest(")
	code = leastFunction.ReplaceAllString(code, "sqlite_least(")
	code = rewritePostgresSubstring(code)
	code = positionalAny.ReplaceAllStringFunc(code, func(placeholder string) string {
		index, err := strconv.Atoi(placeholder[1:])
		if err != nil {
			return placeholder
		}
		name := positionalNames[index]
		if name == "" {
			name = "positional_" + strconv.Itoa(index)
		}
		return "sqlc.arg(" + name + ")"
	})
	code = arrayAny.ReplaceAllString(code, `$1 IN (SELECT value FROM json_each(CAST($2 AS TEXT)))`)
	code = octetLength.ReplaceAllString(code, "length(")
	code = distinctFrom.ReplaceAllString(code, "IS NOT")
	code = rewriteUpdateAliases(code)
	code = rewriteDeleteAliases(code)
	code = emptySelect.ReplaceAllString(code, "SELECT 1 FROM")
	code = lockClause.ReplaceAllString(code, "")
	return rewriteCasts(code)
}

func rewriteCatalogFunctionCalls(code string) string {
	return catalogFunctionCall.ReplaceAllStringFunc(code, func(call string) string {
		function := catalogFunctionCall.FindStringSubmatch(call)
		if len(function) != 2 {
			return call
		}
		name := strings.ToLower(function[1])
		if _, supported := sqliteFunctions[name]; !supported {
			return call
		}
		return name + "("
	})
}

func validateSQLiteQuery(name, query string) (resultErr error) {
	code := sqlCodeOnly(query)
	if sqliteTableClause.MatchString(code) {
		return nil
	}
	if sqliteLimitAll.MatchString(code) {
		return unsupportedConstructError{query: name, construct: "LIMIT ALL"}
	}
	query, err := rewriteOutsideSQL(query, func(code string) (string, error) {
		return sqlcArgumentCall.ReplaceAllString(code, "?"), nil
	})
	if err != nil {
		return fmt.Errorf("SQLite query validation %s: %w", name, err)
	}
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		return fmt.Errorf("open SQLite query validator: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, conn.Close())
	}()
	for function := range sqliteFunctions {
		if !strings.HasPrefix(function, "sqlite_") {
			continue
		}
		if err := conn.CreateFunction(function, -1, 0, func(ctx sqlite3.Context, _ ...sqlite3.Value) {
			ctx.ResultNull()
		}); err != nil {
			return fmt.Errorf("register SQLite validation function %s: %w", function, err)
		}
	}
	if err := validateSQLiteStatement(conn, name, query); err != nil {
		if unsupported, ok := errors.AsType[unsupportedConstructError](err); ok && strings.Contains(strings.ToLower(unsupported.construct), "no such column:") {
			return nil
		}
		return err
	}
	return nil
}

func rewriteUpdateAliases(code string) string {
	for _, parts := range updateAlias.FindAllStringSubmatch(code, -1) {
		code = replaceAliasQualifier(code, parts[2], parts[1])
	}
	return updateAlias.ReplaceAllString(code, "UPDATE $1 $3")
}

func rewriteDeleteAliases(code string) string {
	for _, parts := range deleteAlias.FindAllStringSubmatch(code, -1) {
		code = replaceAliasQualifier(code, parts[2], parts[1])
	}
	return deleteAlias.ReplaceAllString(code, "DELETE FROM $1 $3")
}

func replaceAliasQualifier(sql, alias, table string) string {
	pattern := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(alias) + `\s*\.`)
	return pattern.ReplaceAllString(sql, table+".")
}

func rewriteCasts(code string) (string, error) {
	for searchFrom := 0; ; {
		castAt := strings.Index(code[searchFrom:], "::")
		if castAt < 0 {
			return code, nil
		}
		castAt += searchFrom
		start, ok := castExpressionStart(code, castAt)
		if !ok {
			return "", fmt.Errorf("cannot determine expression before cast at byte %d", castAt)
		}
		typ, end, ok := castType(code, castAt+2)
		if !ok {
			return "", fmt.Errorf("cannot determine type after cast at byte %d", castAt)
		}
		expression := strings.TrimSpace(code[start:castAt])
		if strings.EqualFold(typ, "interval") && !isSQLiteIntervalParameter(expression) {
			return "", unsupportedConstructError{construct: "cast to interval"}
		}
		mapped, ok := sqliteCastType(typ)
		if !ok {
			return "", unsupportedConstructError{construct: "cast to " + typ}
		}
		code = code[:start] + "CAST(" + expression + " AS " + mapped + ")" + code[end:]
		searchFrom = start + len("CAST(") + len(expression) + len(" AS ") + len(mapped) + 1
	}
}

func isSQLiteIntervalParameter(expression string) bool {
	for _, prefix := range []string{"sqlc.arg(", "sqlc.narg("} {
		if !strings.HasPrefix(expression, prefix) || !strings.HasSuffix(expression, ")") {
			continue
		}
		argument := expression[len(prefix) : len(expression)-1]
		if argument == "" {
			return false
		}
		for i := range len(argument) {
			if !isSQLIdent(argument[i]) {
				return false
			}
		}
		return true
	}
	return false
}

func castExpressionStart(sql string, end int) (int, bool) {
	i := end - 1
	for i >= 0 && isSQLSpace(sql[i]) {
		i--
	}
	if i < 0 {
		return 0, false
	}
	switch sql[i] {
	case ')':
		open := matchingOpen(sql, i, '(', ')')
		if open < 0 {
			return 0, false
		}
		start := open
		nameEnd := open
		for nameEnd > 0 && isSQLSpace(sql[nameEnd-1]) {
			nameEnd--
		}
		nameStart := nameEnd
		for nameStart > 0 && isSQLIdent(sql[nameStart-1]) {
			nameStart--
		}
		if nameStart < nameEnd {
			name := strings.ToUpper(sql[nameStart:nameEnd])
			if name == "FILTER" {
				beforeModifier := strings.TrimRight(sql[:nameStart], " \n\r\t")
				if expressionStart, ok := castExpressionStart(sql, len(beforeModifier)); ok {
					return expressionStart, true
				}
				return start, true
			}
			if isSQLKeyword(name) {
				return start, true
			}
			for nameStart > 0 && sql[nameStart-1] == '.' {
				nameStart--
				for nameStart > 0 && isSQLIdent(sql[nameStart-1]) {
					nameStart--
				}
			}
			start = nameStart
		}
		return start, true
	case ']':
		open := matchingOpen(sql, i, '[', ']')
		if open < 0 {
			return 0, false
		}
		start := open
		if start > 0 && isSQLIdent(sql[start-1]) {
			for start > 0 && isSQLIdent(sql[start-1]) {
				start--
			}
		}
		return start, true
	}
	if isSQLIdent(sql[i]) || sql[i] == '?' || sql[i] == '$' || sql[i] == '\'' {
		start := i
		for start > 0 && (isSQLIdent(sql[start-1]) || sql[start-1] == '.' || sql[start-1] == '?') {
			start--
		}
		if start > 0 && sql[start-1] == '-' && (start == 1 || !isSQLIdent(sql[start-2])) {
			start--
		}
		if strings.EqualFold(sql[start:end], "END") {
			if caseStart, ok := caseExpressionStart(sql, start); ok {
				return caseStart, true
			}
		}
		return start, true
	}
	return 0, false
}

func caseExpressionStart(sql string, target int) (int, bool) {
	var cases []int
	for i := 0; i < len(sql) && i <= target; {
		if end, ok := sqlQuotedOrCommentEnd(sql, i); ok {
			i = end
			continue
		}
		if !isSQLIdent(sql[i]) || sql[i] >= '0' && sql[i] <= '9' {
			i++
			continue
		}
		start := i
		for i < len(sql) && isSQLIdent(sql[i]) {
			i++
		}
		word := strings.ToUpper(sql[start:i])
		switch word {
		case "CASE":
			cases = append(cases, start)
		case "END":
			if len(cases) > 0 {
				caseStart := cases[len(cases)-1]
				cases = cases[:len(cases)-1]
				if start == target {
					return caseStart, true
				}
			}
		}
	}
	return 0, false
}

func isSQLKeyword(name string) bool {
	switch name {
	case "AND", "AS", "ELSE", "IN", "NOT", "ON", "OR", "RETURNING", "SELECT", "SET", "THEN", "WHEN", "WHERE":
		return true
	default:
		return false
	}
}

func matchingOpen(sql string, closeAt int, openByte, closeByte byte) int {
	depth := 0
	for i := closeAt; i >= 0; i-- {
		switch sql[i] {
		case closeByte:
			depth++
		case openByte:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func castType(sql string, start int) (string, int, bool) {
	i := start
	for i < len(sql) && isSQLSpace(sql[i]) {
		i++
	}
	nameStart := i
	for i < len(sql) && (isSQLIdent(sql[i]) || sql[i] == '.') {
		i++
	}
	if nameStart == i {
		return "", 0, false
	}
	nameEnd := i
	typ := strings.ToLower(sql[nameStart:i])
	for i < len(sql) && isSQLSpace(sql[i]) {
		i++
	}
	if i < len(sql) && sql[i] == '[' && i+1 < len(sql) && sql[i+1] == ']' {
		return typ + "[]", i + 2, true
	}
	switch {
	case strings.EqualFold(typ, "double") && strings.HasPrefix(strings.ToLower(sql[i:]), "precision"):
		i += len("precision")
		typ = "double precision"
	case strings.EqualFold(typ, "character") && strings.HasPrefix(strings.ToLower(sql[i:]), "varying"):
		i += len("varying")
		typ = "character varying"
	default:
		return typ, nameEnd, true
	}
	return typ, i, true
}

func sqliteCastType(typ string) (string, bool) {
	switch strings.ToLower(typ) {
	case "bigint", "int8", "integer", "int", "int4", "smallint", "int2", "boolean", "bool", "timestamptz", "timestamp with time zone", "timestamp", "date", "time", "interval":
		return "INTEGER", true
	case "text", "varchar", "character varying", "character", "uuid", "inet", "citext", "json", "jsonb":
		return "TEXT", true
	case "bytea":
		return "BLOB", true
	case "numeric", "decimal":
		return "NUMERIC", true
	case "double precision", "real", "float", "float4", "float8":
		return "REAL", true
	default:
		if strings.HasSuffix(typ, "[]") {
			return "", false
		}
		// PostgreSQL enum and domain types are represented as text in the SQLite baseline.
		if !strings.Contains(typ, " ") && !strings.Contains(typ, ".") {
			return "TEXT", true
		}
		return "", false
	}
}

func unsupportedConstruct(query, originalQuery string) (string, error) {
	code := sqlCodeOnly(query)
	if hasPostgresUpdateFrom(code) {
		return "PostgreSQL UPDATE FROM", nil
	}
	if function := customPostgresFunc.FindStringSubmatch(code); function != nil {
		return "PostgreSQL function " + strings.ToLower(function[1]), nil
	}
	if function := postgresFunction.FindStringSubmatch(code); function != nil {
		return "PostgreSQL function " + strings.ToLower(function[1]), nil
	}
	if function := catalogFunction.FindStringSubmatch(code); function != nil {
		return "PostgreSQL function " + strings.ToLower(function[1]), nil
	}
	if function := postgresDatePart.FindStringSubmatch(code); function != nil {
		return "PostgreSQL function " + strings.ToLower(function[1]), nil
	}
	for _, rule := range unsupportedRules {
		if rule.pattern.MatchString(code) {
			return rule.name, nil
		}
	}
	function, err := unsupportedSQLiteFunction(originalQuery)
	if err != nil {
		return "", err
	}
	if function != "" {
		return "SQL function " + function, nil
	}
	return "", nil
}

func unsupportedSQLiteFunction(sql string) (string, error) {
	code := sqlCodeOnly(sql)
	needsParse := hasQuotedSQLIdentifier(sql)
	for _, candidate := range sqlFunctionCall.FindAllStringSubmatch(code, -1) {
		name := normalizeSQLiteFunctionName(candidate[1])
		if _, ok := sqliteFunctions[name]; ok {
			continue
		}
		if _, ok := sqlFunctionSyntax[name]; ok {
			continue
		}
		needsParse = true
		break
	}
	if !needsParse {
		return "", nil
	}
	normalized, err := rewriteOutsideSQL(sql, func(code string) (string, error) {
		return sqlcArgumentCall.ReplaceAllString(code, "$$1"), nil
	})
	if err != nil {
		return "", fmt.Errorf("normalize SQL arguments while checking SQLite function support: %w", err)
	}
	tree, err := pg_query.Parse(normalized)
	if err != nil {
		return "", fmt.Errorf("parse SQL while checking SQLite function support: %w", err)
	}
	var unsupported []string
	var visit func(protoreflect.Message)
	visit = func(message protoreflect.Message) {
		if !message.IsValid() {
			return
		}
		if message.Descriptor().Name() == "FuncCall" {
			name := normalizeSQLiteFunctionName(sqlFunctionName(message))
			if name != "" {
				if _, ok := sqliteFunctions[name]; !ok {
					unsupported = append(unsupported, name)
				}
			}
		}
		message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
			if field.Kind() != protoreflect.MessageKind {
				return true
			}
			if field.IsList() {
				list := value.List()
				listLength := list.Len()
				for index := range listLength {
					visit(list.Get(index).Message())
				}
				return true
			}
			visit(value.Message())
			return true
		})
	}
	visit(tree.ProtoReflect())
	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		return unsupported[0], nil
	}
	return "", nil
}

func sqlFunctionName(message protoreflect.Message) string {
	field := message.Descriptor().Fields().ByName("funcname")
	if field == nil || !field.IsList() {
		return ""
	}
	functionParts := message.Get(field).List()
	parts := make([]string, 0, functionParts.Len())
	partsLength := functionParts.Len()
	for index := range partsLength {
		var name string
		functionParts.Get(index).Message().Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
			if field.Kind() != protoreflect.MessageKind {
				return true
			}
			identifier := value.Message()
			if identifier.Descriptor().Name() != "String" {
				return true
			}
			valueField := identifier.Descriptor().Fields().ByName("sval")
			if valueField != nil {
				name = identifier.Get(valueField).String()
			}
			return false
		})
		if name != "" {
			parts = append(parts, name)
		}
	}
	return strings.Join(parts, ".")
}

func normalizeSQLiteFunctionName(name string) string {
	name = strings.ToLower(name)
	if after, ok := strings.CutPrefix(name, "pg_catalog."); ok {
		return after
	}
	return name
}

func hasQuotedSQLIdentifier(sql string) bool {
	for i := 0; i < len(sql); {
		end, ok := sqlQuotedOrCommentEnd(sql, i)
		if !ok {
			i++
			continue
		}
		if sql[i] == '"' {
			return true
		}
		i = end
	}
	return false
}

func sqlCodeOnly(sql string) string {
	var out strings.Builder
	segmentStart := 0
	for i := 0; i < len(sql); {
		end, ok := sqlQuotedOrCommentEnd(sql, i)
		if !ok {
			i++
			continue
		}
		out.WriteString(sql[segmentStart:i])
		out.WriteString(strings.Repeat(" ", end-i))
		i = end
		segmentStart = end
	}
	out.WriteString(sql[segmentStart:])
	return out.String()
}

func validateOverrideNames(sourceNames, overrideNames map[string]struct{}) error {
	var stale []string
	for name := range overrideNames {
		if _, ok := sourceNames[name]; !ok {
			stale = append(stale, name)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	sort.Strings(stale)
	return fmt.Errorf("SQLite query overrides have no source query: %s", strings.Join(stale, ", "))
}

func rewriteOutsideSQL(sql string, transform func(string) (string, error)) (string, error) {
	var out strings.Builder
	var code strings.Builder
	protected := make(map[string]string)
	flushCode := func() error {
		if code.Len() == 0 {
			return nil
		}
		transformed, err := transform(code.String())
		if err != nil {
			return err
		}
		out.WriteString(transformed)
		code.Reset()
		return nil
	}
	protectedIndex := 0
	for i := 0; i < len(sql); {
		if (sql[i] == 'E' || sql[i] == 'e') && i+1 < len(sql) && sql[i+1] == '\'' && (i == 0 || !isSQLIdent(sql[i-1])) {
			if err := flushCode(); err != nil {
				return "", err
			}
			end, ok := postgresEscapeStringEnd(sql, i+1)
			if !ok {
				return "", fmt.Errorf("unterminated PostgreSQL escape string at byte %d", i)
			}
			literal, err := decodePostgresEscapeString(sql[i+2 : end-1])
			if err != nil {
				return "", unsupportedConstructError{construct: "PostgreSQL escape string literal"}
			}
			out.WriteString(sqliteStringExpression(literal))
			i = end
			continue
		}
		end, ok := sqlQuotedOrCommentEnd(sql, i)
		if !ok {
			code.WriteByte(sql[i])
			i++
			continue
		}
		if sql[i] == '\'' || sql[i] == '"' || sql[i] == '`' || sql[i] == '$' {
			marker := fmt.Sprintf("__SQLPORT_LITERAL_%d__", protectedIndex)
			protectedIndex++
			protected[marker] = sql[i:end]
			code.WriteString(marker)
			i = end
			continue
		}
		if err := flushCode(); err != nil {
			return "", err
		}
		out.WriteString(sql[i:end])
		i = end
	}
	if err := flushCode(); err != nil {
		return "", err
	}
	result := out.String()
	for marker, literal := range protected {
		result = strings.ReplaceAll(result, marker, literal)
	}
	return result, nil
}

func postgresEscapeStringEnd(sql string, quoteAt int) (int, bool) {
	for i := quoteAt + 1; i < len(sql); i++ {
		if sql[i] == '\\' {
			i++
			continue
		}
		if sql[i] != '\'' {
			continue
		}
		if i+1 < len(sql) && sql[i+1] == '\'' {
			i++
			continue
		}
		return i + 1, true
	}
	return len(sql), false
}

func decodePostgresEscapeString(value string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\'' && i+1 < len(value) && value[i+1] == '\'' {
			out.WriteByte('\'')
			i++
			continue
		}
		if value[i] != '\\' {
			out.WriteByte(value[i])
			continue
		}
		if i+1 >= len(value) {
			return "", errors.New("trailing escape")
		}
		i++
		switch value[i] {
		case '\\', '\'':
			out.WriteByte(value[i])
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'n':
			out.WriteByte('\n')
		case 'r':
			out.WriteByte('\r')
		case 't':
			out.WriteByte('\t')
		case 'v':
			out.WriteByte('\v')
		default:
			return "", fmt.Errorf("unsupported escape \\%c", value[i])
		}
	}
	return out.String(), nil
}

func sqliteStringExpression(value string) string {
	if strings.ContainsRune(value, '\\') {
		return "CAST(X'" + strings.ToUpper(hex.EncodeToString([]byte(value))) + "' AS TEXT)"
	}
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func matchingCloseSQL(sql string, open int) int {
	depth := 0
	for i := open; i < len(sql); {
		if end, ok := sqlQuotedOrCommentEnd(sql, i); ok {
			i = end
			continue
		}
		switch sql[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
		i++
	}
	return -1
}

func rewritePostgresSubstring(code string) string {
	searchFrom := 0
	for searchFrom < len(code) {
		loc := regexp.MustCompile(`(?i)\bsubstring\s*\(`).FindStringIndex(code[searchFrom:])
		if loc == nil {
			return code
		}
		start := searchFrom + loc[0]
		open := searchFrom + loc[1] - 1
		closeAt := matchingCloseSQL(code, open)
		if closeAt < 0 {
			return code
		}
		inner := code[open+1 : closeAt]
		fromAt := topLevelSQLKeyword(inner, "FROM", 0)
		if fromAt < 0 {
			searchFrom = closeAt + 1
			continue
		}
		forAt := topLevelSQLKeyword(inner, "FOR", fromAt+4)
		if forAt < 0 {
			searchFrom = closeAt + 1
			continue
		}
		expression := strings.TrimSpace(inner[:fromAt])
		begin := strings.TrimSpace(inner[fromAt+4 : forAt])
		length := strings.TrimSpace(inner[forAt+3:])
		if expression == "" || begin == "" || length == "" {
			searchFrom = closeAt + 1
			continue
		}
		replacement := "substr(" + expression + ", " + begin + ", " + length + ")"
		code = code[:start] + replacement + code[closeAt+1:]
		searchFrom = start + len(replacement)
	}
	return code
}

func topLevelSQLKeyword(sql, keyword string, start int) int {
	depth := 0
	for i := 0; i < len(sql); {
		if end, ok := sqlQuotedOrCommentEnd(sql, i); ok {
			i = end
			continue
		}
		switch sql[i] {
		case '(':
			depth++
		case ')':
			depth--
		default:
			if depth == 0 && i >= start && i+len(keyword) <= len(sql) && strings.EqualFold(sql[i:i+len(keyword)], keyword) &&
				(i == 0 || !isSQLIdent(sql[i-1])) && (i+len(keyword) == len(sql) || !isSQLIdent(sql[i+len(keyword)])) {
				return i
			}
		}
		i++
	}
	return -1
}

func hasPostgresUpdateFrom(sql string) bool {
	updateAt := topLevelSQLKeyword(sql, "UPDATE", 0)
	if updateAt < 0 {
		return false
	}
	setAt := topLevelSQLKeyword(sql, "SET", updateAt+len("UPDATE"))
	if setAt < 0 {
		return false
	}
	fromAt := topLevelSQLKeyword(sql, "FROM", setAt+len("SET"))
	if fromAt < 0 {
		return false
	}
	whereAt := topLevelSQLKeyword(sql, "WHERE", setAt+len("SET"))
	return whereAt < 0 || fromAt < whereAt
}

func sqlQuotedOrCommentEnd(sql string, start int) (int, bool) {
	if start >= len(sql) {
		return start, false
	}
	switch sql[start] {
	case '\'', '"', '`':
		quote := sql[start]
		for i := start + 1; i < len(sql); i++ {
			if sql[i] != quote {
				continue
			}
			if i+1 < len(sql) && sql[i+1] == quote {
				i++
				continue
			}
			return i + 1, true
		}
		return len(sql), true
	case '-':
		if start+1 < len(sql) && sql[start+1] == '-' {
			if end := strings.IndexByte(sql[start+2:], '\n'); end >= 0 {
				return start + 2 + end + 1, true
			}
			return len(sql), true
		}
	case '/':
		if start+1 < len(sql) && sql[start+1] == '*' {
			depth := 1
			for i := start + 2; i < len(sql)-1; i++ {
				if sql[i] == '/' && sql[i+1] == '*' {
					depth++
					i++
				} else if sql[i] == '*' && sql[i+1] == '/' {
					depth--
					i++
					if depth == 0 {
						return i + 1, true
					}
				}
			}
			return len(sql), true
		}
	case '$':
		if end := dollarQuoteEnd(sql, start); end > start {
			return end, true
		}
	}
	return start, false
}

func dollarQuoteEnd(sql string, start int) int {
	endTag := start + 1
	for endTag < len(sql) && (isSQLIdent(sql[endTag]) || sql[endTag] == '$') {
		endTag++
	}
	if endTag >= len(sql) || sql[endTag] != '$' {
		return 0
	}
	tag := sql[start : endTag+1]
	end := strings.Index(sql[endTag+1:], tag)
	if end < 0 {
		return len(sql)
	}
	return endTag + 1 + end + len(tag)
}

func isSQLSpace(value byte) bool {
	return value == ' ' || value == '\n' || value == '\r' || value == '\t'
}

func isSQLIdent(value byte) bool {
	return value == '_' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9'
}
