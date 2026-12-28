package sqlport

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
)

type sqliteQueryValidator struct {
	conn *sqlite3.Conn
}

func newSQLiteQueryValidator(root string) (*sqliteQueryValidator, error) {
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		return nil, fmt.Errorf("open SQLite query validator: %w", err)
	}
	validator := &sqliteQueryValidator{conn: conn}
	closeOnError := func(err error) (*sqliteQueryValidator, error) {
		return nil, errors.Join(err, conn.Close())
	}
	if err := fts5.RegisterCustom(conn, func(api *fts5.API) error {
		return api.CreateTokenizer("teagram_search", func(args []string) (fts5.Tokenizer, error) {
			if len(args) != 0 {
				return nil, fmt.Errorf("unexpected tokenizer arguments: %v", args)
			}
			return sqliteValidationTokenizer{}, nil
		})
	}); err != nil {
		return closeOnError(fmt.Errorf("register FTS5 validator module: %w", err))
	}
	if err := registerSQLiteValidationFunctions(conn); err != nil {
		return closeOnError(err)
	}
	migrationsDir := filepath.Join(root, "internal", "store", "sqlite", "migrations_sqlite")
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		return closeOnError(fmt.Errorf("read SQLite validation migrations: %w", err))
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		path := filepath.Join(migrationsDir, entry.Name())
		schema, err := os.ReadFile(path) // #nosec G304 -- The path is inside the selected repository's fixed SQLite migrations directory.
		if err != nil {
			return closeOnError(fmt.Errorf("read SQLite validation migration %s: %w", entry.Name(), err))
		}
		if err := conn.Exec(string(schema)); err != nil {
			return closeOnError(fmt.Errorf("load SQLite validation migration %s: %w", entry.Name(), err))
		}
	}
	return validator, nil
}

type sqliteValidationTokenizer struct{}

func (sqliteValidationTokenizer) Tokenize(_ fts5.TokenizeFlag, _ string, _ string, _ fts5.TokenCallback) error {
	return nil
}

func registerSQLiteValidationFunctions(conn *sqlite3.Conn) error {
	functions := map[string]int{
		"message_delete_receipt_targets_are_normalized": 1,
		"user_created_sticker_keywords_within_limits":   1,
		"sqlite_text_array_valid":                       2,
		"sqlite_text_array_contains":                    2,
		"sqlite_text_array_equals":                      2,
		"sqlite_blob_from_base64":                       1,
		"sqlite_unicode_lower":                          1,
		"sqlite_unescape_like":                          1,
		"sqlite_blob_byte":                              2,
		"sqlite_base64":                                 1,
		"sqlite_fts5_query":                             1,
		"sqlite_message_has_url":                        1,
	}
	for name := range sqliteFunctions {
		if strings.HasPrefix(name, "sqlite_") {
			functions[name] = -1
		}
	}
	for name, arity := range functions {
		if err := conn.CreateFunction(name, arity, sqlite3.DETERMINISTIC|sqlite3.INNOCUOUS, func(ctx sqlite3.Context, _ ...sqlite3.Value) {
			ctx.ResultNull()
		}); err != nil {
			return fmt.Errorf("register SQLite validation function %s: %w", name, err)
		}
	}
	return nil
}

func (validator *sqliteQueryValidator) Validate(name, query string) error {
	query, err := rewriteOutsideSQL(query, func(code string) (string, error) {
		return sqlcArgumentCall.ReplaceAllString(code, "?"), nil
	})
	if err != nil {
		return fmt.Errorf("normalize SQLite arguments for %s: %w", name, err)
	}
	return validateSQLiteStatement(validator.conn, name, query)
}

func validateSQLiteStatement(conn *sqlite3.Conn, name, query string) error {
	stmt, tail, err := conn.Prepare(query)
	if err != nil {
		return unsupportedConstructError{query: name, construct: "SQLite SQL error: " + err.Error()}
	}
	if stmt != nil {
		if err := stmt.Close(); err != nil {
			return fmt.Errorf("close SQLite validator statement for %s: %w", name, err)
		}
	}
	if strings.TrimSpace(tail) == "" {
		return nil
	}
	extra, rest, err := conn.Prepare(tail)
	if err != nil {
		return unsupportedConstructError{query: name, construct: "SQLite SQL error: " + err.Error()}
	}
	if extra != nil {
		if err := extra.Close(); err != nil {
			return fmt.Errorf("close extra SQLite validator statement for %s: %w", name, err)
		}
		return unsupportedConstructError{query: name, construct: "multiple SQLite statements"}
	}
	if strings.TrimSpace(sqlCodeOnly(rest)) != "" {
		return unsupportedConstructError{query: name, construct: "multiple SQLite statements"}
	}
	return nil
}

func (validator *sqliteQueryValidator) Close() error {
	if validator == nil || validator.conn == nil {
		return nil
	}
	return validator.conn.Close()
}
