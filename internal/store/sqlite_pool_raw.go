package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

var (
	sqliteRawAnyArray = regexp.MustCompile(`(?i)\b([a-z_][a-z0-9_.]*)\s*=\s*ANY\s*\(\s*(\$[1-9][0-9]*)\s*::\s*[a-z_][a-z0-9_]*\s*\[\s*\]\s*\)`)
	sqliteRawTypeCast = regexp.MustCompile(`(?i)::\s*(?:double\s+precision|(?:smallint|bigint|integer|int|text|boolean|bool|numeric|real|timestamptz|timestamp|date|uuid|bytea)(?:\s*\[\s*\])?)`)
	sqliteRawClock    = regexp.MustCompile(`(?i)\b(?:now|transaction_timestamp|statement_timestamp|clock_timestamp)\s*\(\s*\)`)
	sqliteRawGreatest = regexp.MustCompile(`(?i)\bGREATEST\s*\(`)
	sqliteRawLeast    = regexp.MustCompile(`(?i)\bLEAST\s*\(`)
	sqliteRawLocks    = regexp.MustCompile(`(?i)\s+FOR\s+(?:NO\s+KEY\s+UPDATE|KEY\s+SHARE|UPDATE|SHARE)(?:\s+OF\s+[a-z_][a-z0-9_]*(?:\s*,\s*[a-z_][a-z0-9_]*)*)?(?:\s+(?:NOWAIT|SKIP\s+LOCKED))?`)
)

func sqliteRawSQLArgs(args []any) ([]any, error) {
	if len(args) > 0 {
		if _, ok := args[0].(pgx.QueryExecMode); ok {
			args = args[1:]
		}
	}
	converted := make([]any, len(args))
	for i, arg := range args {
		value := reflect.ValueOf(arg)
		if !value.IsValid() || value.Kind() != reflect.Slice || value.Type().Elem().Kind() == reflect.Uint8 {
			converted[i] = arg
			continue
		}
		encoded, err := json.Marshal(arg)
		if err != nil {
			return nil, fmt.Errorf("encode SQLite raw SQL array argument %d: %w", i+1, err)
		}
		converted[i] = string(encoded)
	}
	return converted, nil
}

func rewriteSQLiteRawSQL(query string) string {
	var output strings.Builder
	for offset := 0; offset < len(query); {
		end, quoted := sqliteRawQuotedOrCommentEnd(query, offset)
		if quoted {
			output.WriteString(query[offset:end])
			offset = end
			continue
		}
		end = offset + 1
		for end < len(query) {
			if _, quoted := sqliteRawQuotedOrCommentEnd(query, end); quoted {
				break
			}
			end++
		}
		output.WriteString(rewriteSQLiteRawCode(query[offset:end]))
		offset = end
	}
	return output.String()
}

func sqliteRawQuotedOrCommentEnd(query string, offset int) (int, bool) {
	if offset >= len(query) {
		return offset, false
	}
	if query[offset] == '-' && offset+1 < len(query) && query[offset+1] == '-' {
		if newline := strings.IndexByte(query[offset+2:], '\n'); newline >= 0 {
			return offset + 2 + newline + 1, true
		}
		return len(query), true
	}
	if query[offset] == '/' && offset+1 < len(query) && query[offset+1] == '*' {
		if end := strings.Index(query[offset+2:], "*/"); end >= 0 {
			return offset + 2 + end + 2, true
		}
		return len(query), true
	}
	quote := query[offset]
	if quote != '\'' && quote != '"' && quote != '`' {
		return offset, false
	}
	for end := offset + 1; end < len(query); end++ {
		if query[end] != quote {
			continue
		}
		if end+1 < len(query) && query[end+1] == quote {
			end++
			continue
		}
		return end + 1, true
	}
	return len(query), true
}

func rewriteSQLiteRawCode(code string) string {
	code = sqliteRawAnyArray.ReplaceAllString(code, "$1 IN (SELECT value FROM json_each(CAST($2 AS TEXT)))")
	code = sqliteRawTypeCast.ReplaceAllString(code, "")
	code = sqliteRawClock.ReplaceAllString(code, "sqlite_now_unix_micros()")
	code = sqliteRawGreatest.ReplaceAllString(code, "sqlite_greatest(")
	code = sqliteRawLeast.ReplaceAllString(code, "sqlite_least(")
	code = sqliteRawLocks.ReplaceAllString(code, "")
	return rewriteSQLiteNumberedParameters(code)
}

func rewriteSQLiteNumberedParameters(code string) string {
	var output strings.Builder
	for offset := 0; offset < len(code); {
		if code[offset] != '$' || offset+1 == len(code) || code[offset+1] < '1' || code[offset+1] > '9' {
			output.WriteByte(code[offset])
			offset++
			continue
		}
		end := offset + 2
		for end < len(code) && code[end] >= '0' && code[end] <= '9' {
			end++
		}
		if end < len(code) && (code[end] == '_' || code[end] == '$' ||
			(code[end] >= 'a' && code[end] <= 'z') || (code[end] >= 'A' && code[end] <= 'Z')) {
			output.WriteString(code[offset:end])
			offset = end
			continue
		}
		output.WriteByte('?')
		output.WriteString(code[offset+1 : end])
		offset = end
	}
	return output.String()
}

type sqliteRawDBTX interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sqlite.Rows, error)
	WriteQueryContext(context.Context, string, ...any) (*sqlite.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sqlite.Row
	WriteQueryRowContext(context.Context, string, ...any) *sqlite.Row
}

func sqliteRawExec(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, query string, args ...any) (pgconn.CommandTag, error) {
	args, err := sqliteRawSQLArgs(args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	query = rewriteSQLiteRawSQL(query)
	result, err := db.ExecContext(ctx, query, args...)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return pgconn.CommandTag{}, fmt.Errorf("read SQLite raw SQL affected rows: %w", err)
	}
	verb := sqliteSQLVerb(query)
	if verb == "" {
		verb = "UPDATE"
	}
	return pgconn.NewCommandTag(fmt.Sprintf("%s %d", verb, rowsAffected)), nil
}

func sqliteRawQuery(ctx context.Context, db sqliteRawDBTX, query string, args ...any) (pgx.Rows, error) {
	args, err := sqliteRawSQLArgs(args)
	if err != nil {
		return nil, err
	}
	query = rewriteSQLiteRawSQL(query)
	var rows *sqlite.Rows
	if sqliteSQLReturnsRowsFromWrite(query) {
		rows, err = db.WriteQueryContext(ctx, query, args...)
	} else {
		rows, err = db.QueryContext(ctx, query, args...)
	}
	if err != nil {
		return nil, err
	}
	return &sqlitePGXRows{rows: rows, command: sqliteSQLVerb(query)}, nil
}

func sqliteRawQueryRow(ctx context.Context, db sqliteRawDBTX, query string, args ...any) pgx.Row {
	args, err := sqliteRawSQLArgs(args)
	if err != nil {
		return sqlitePGXRow{err: err}
	}
	query = rewriteSQLiteRawSQL(query)
	if sqliteSQLReturnsRowsFromWrite(query) {
		return sqlitePGXRow{row: db.WriteQueryRowContext(ctx, query, args...)}
	}
	return sqlitePGXRow{row: db.QueryRowContext(ctx, query, args...)}
}

func sqliteSQLReturnsRowsFromWrite(query string) bool {
	upper := strings.ToUpper(query)
	if !strings.Contains(upper, "RETURNING") {
		return false
	}
	for _, verb := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE"} {
		if strings.Contains(upper, verb) {
			return true
		}
	}
	return false
}

func sqliteSQLVerb(query string) string {
	query = strings.TrimSpace(query)
	for query != "" {
		switch {
		case strings.HasPrefix(query, "--"):
			if newline := strings.IndexByte(query, '\n'); newline >= 0 {
				query = strings.TrimSpace(query[newline+1:])
			} else {
				return ""
			}
		case strings.HasPrefix(query, "/*"):
			if end := strings.Index(query[2:], "*/"); end >= 0 {
				query = strings.TrimSpace(query[end+4:])
			} else {
				return ""
			}
		default:
			fields := strings.Fields(query)
			if len(fields) == 0 {
				return ""
			}
			verb := strings.Trim(fields[0], "(;")
			if strings.EqualFold(verb, "WITH") {
				upper := strings.ToUpper(query)
				for _, candidate := range []string{"INSERT", "UPDATE", "DELETE", "REPLACE"} {
					if strings.Contains(upper, candidate) {
						return candidate
					}
				}
			}
			return strings.ToUpper(verb)
		}
	}
	return ""
}

type sqlitePGXRow struct {
	row interface{ Scan(...any) error }
	err error
}

func (row sqlitePGXRow) Scan(dest ...any) error {
	if row.err != nil {
		return row.err
	}
	if row.row == nil {
		return pgx.ErrNoRows
	}
	err := row.row.Scan(dest...)
	if errors.Is(err, sql.ErrNoRows) {
		return pgx.ErrNoRows
	}
	return err
}

type sqlitePGXRows struct {
	rows      *sqlite.Rows
	command   string
	readCount int64
	closeErr  error
}

func (rows *sqlitePGXRows) Close() {
	if rows == nil || rows.rows == nil {
		return
	}
	rows.closeErr = rows.rows.Close()
}

func (rows *sqlitePGXRows) Err() error {
	if rows == nil || rows.rows == nil {
		return rows.closeErr
	}
	return errors.Join(rows.rows.Err(), rows.closeErr)
}

func (rows *sqlitePGXRows) CommandTag() pgconn.CommandTag {
	if rows == nil {
		return pgconn.CommandTag{}
	}
	return pgconn.NewCommandTag(fmt.Sprintf("%s %d", rows.command, rows.readCount))
}

func (*sqlitePGXRows) FieldDescriptions() []pgconn.FieldDescription { return nil }

func (rows *sqlitePGXRows) Next() bool {
	if rows == nil || rows.rows == nil {
		return false
	}
	if !rows.rows.Next() {
		return false
	}
	rows.readCount++
	return true
}

func (rows *sqlitePGXRows) Scan(dest ...any) error {
	if rows == nil || rows.rows == nil {
		return pgx.ErrNoRows
	}
	if err := rows.rows.Scan(dest...); err != nil {
		rows.Close()
		return err
	}
	return nil
}

func (rows *sqlitePGXRows) Values() ([]any, error) {
	if rows == nil || rows.rows == nil {
		return nil, pgx.ErrNoRows
	}
	columns, err := rows.rows.Columns()
	if err != nil {
		return nil, err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	if err := rows.rows.Scan(dest...); err != nil {
		rows.Close()
		return nil, err
	}
	return values, nil
}

func (*sqlitePGXRows) RawValues() [][]byte  { return nil }
func (*sqlitePGXRows) Conn() *pgx.Conn      { return nil }
func (*sqlitePGXRows) TypeMap() *pgtype.Map { return nil }

var (
	_ pgx.Row  = sqlitePGXRow{}
	_ pgx.Rows = (*sqlitePGXRows)(nil)
)
