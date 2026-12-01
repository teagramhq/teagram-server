package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"
	sqlite3driver "github.com/ncruces/go-sqlite3/driver"
)

type migrationSource struct {
	version string
	order   uint64
	name    string
	sql     []byte
	hash    string
}

func migrate(ctx context.Context, db *sql.DB, migrations fs.FS) error {
	files, err := readMigrations(migrations)
	if err != nil {
		return fmt.Errorf("sqlite: read embedded migrations: %w", err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (version TEXT PRIMARY KEY NOT NULL, sha256 TEXT NOT NULL)`, migrationMetadataTable)); err != nil {
		return fmt.Errorf("sqlite: create migration metadata table: %w", err)
	}

	applied, err := readAppliedMigrations(ctx, db)
	if err != nil {
		return err
	}
	filesByOrder := make(map[uint64]migrationSource, len(files))
	for _, file := range files {
		filesByOrder[file.order] = file
	}
	appliedOrders := make([]uint64, 0, len(applied))
	for order := range applied {
		appliedOrders = append(appliedOrders, order)
	}
	slices.Sort(appliedOrders)
	var highestApplied uint64
	hasApplied := false
	for _, order := range appliedOrders {
		appliedHash := applied[order]
		file, ok := filesByOrder[order]
		if !ok {
			return fmt.Errorf("sqlite: recorded migration %d has no embedded file", order)
		}
		if appliedHash != file.hash {
			return fmt.Errorf("sqlite: applied migration %s changed (recorded sha256 %s, embedded sha256 %s)", file.version, appliedHash, file.hash)
		}
		if !hasApplied || order > highestApplied {
			highestApplied = order
			hasApplied = true
		}
	}
	for _, file := range files {
		if _, ok := applied[file.order]; !ok && hasApplied && file.order < highestApplied {
			return fmt.Errorf("sqlite: pending migration %s precedes applied migration %d", file.version, highestApplied)
		}
	}

	for _, file := range files {
		if _, ok := applied[file.order]; ok {
			continue
		}

		conn, err := db.Conn(ctx)
		if err != nil {
			return fmt.Errorf("sqlite: begin migration %s: %w", file.version, err)
		}
		// Pool acquisition above is cancelable; the transaction must not auto-rollback while its authorizer is installed.
		tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
		if err != nil {
			return errors.Join(fmt.Errorf("sqlite: begin migration %s: %w", file.version, err), conn.Close())
		}
		if err := setMigrationTransactionControlAuthorizer(conn, true); err != nil {
			return rollbackMigration(conn, tx, fmt.Errorf("sqlite: protect migration %s transaction: %w", file.version, err))
		}
		_, applyErr := tx.ExecContext(ctx, string(file.sql))
		authorizerErr := setMigrationTransactionControlAuthorizer(conn, false)
		if applyErr != nil || authorizerErr != nil {
			var cause error
			if applyErr != nil {
				cause = errors.Join(cause, fmt.Errorf("sqlite: apply migration %s: %w", file.version, applyErr))
			}
			if authorizerErr != nil {
				cause = errors.Join(cause, fmt.Errorf("sqlite: remove migration %s transaction protection: %w", file.version, authorizerErr))
			}
			return rollbackMigration(conn, tx, cause)
		}
		versionKey := strconv.FormatUint(file.order, 10)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(version, sha256) VALUES (?, ?)`, migrationMetadataTable), versionKey, file.hash); err != nil {
			return rollbackMigration(conn, tx, fmt.Errorf("sqlite: record migration %s: %w", file.version, err))
		}
		if err := commitMigration(ctx, conn, tx, file.version); err != nil {
			return err
		}
	}
	return nil
}

func commitMigration(ctx context.Context, conn *sql.Conn, tx *sql.Tx, version string) error {
	if err := ctx.Err(); err != nil {
		return rollbackMigration(conn, tx, fmt.Errorf("sqlite: commit migration %s: %w", version, err))
	}
	if err := tx.Commit(); err != nil {
		return errors.Join(fmt.Errorf("sqlite: commit migration %s: %w", version, err), conn.Close())
	}
	if err := conn.Close(); err != nil {
		return fmt.Errorf("sqlite: close connection after migration %s: %w", version, err)
	}
	return nil
}

func rollbackMigration(conn *sql.Conn, tx *sql.Tx, cause error) error {
	return errors.Join(cause, tx.Rollback(), conn.Close())
}

func setMigrationTransactionControlAuthorizer(conn *sql.Conn, reject bool) error {
	return conn.Raw(func(driverConn any) error {
		sqliteConn, ok := driverConn.(sqlite3driver.Conn)
		if !ok {
			return fmt.Errorf("sqlite: unexpected migration driver connection type %T", driverConn)
		}
		if !reject {
			return sqliteConn.Raw().SetAuthorizer(nil)
		}
		return sqliteConn.Raw().SetAuthorizer(func(action sqlite3.AuthorizerActionCode, _, _, _, _ string) sqlite3.AuthorizerReturnCode {
			if action == sqlite3.AUTH_TRANSACTION || action == sqlite3.AUTH_SAVEPOINT {
				return sqlite3.AUTH_DENY
			}
			return sqlite3.AUTH_OK
		})
	})
}

func readAppliedMigrations(ctx context.Context, db *sql.DB) (applied map[uint64]string, resultErr error) {
	rows, err := db.QueryContext(ctx, `SELECT version, sha256 FROM `+migrationMetadataTable)
	if err != nil {
		return nil, fmt.Errorf("sqlite: read migration state: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("sqlite: close migration state rows: %w", err))
		}
	}()

	applied = make(map[uint64]string)
	for rows.Next() {
		var version string
		var hash string
		if err := rows.Scan(&version, &hash); err != nil {
			return nil, fmt.Errorf("sqlite: read migration state row: %w", err)
		}
		order, err := strconv.ParseUint(version, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("sqlite: recorded migration version %q is invalid: %w", version, err)
		}
		if _, exists := applied[order]; exists {
			return nil, fmt.Errorf("sqlite: duplicate recorded migration version %d", order)
		}
		applied[order] = hash
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: read migration state rows: %w", err)
	}
	return applied, nil
}

func readMigrations(fsys fs.FS) ([]migrationSource, error) {
	var files []migrationSource
	err := fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || path.Ext(name) != ".sql" {
			return nil
		}
		base := path.Base(name)
		stem := strings.TrimSuffix(base, ".sql")
		version, _, ok := strings.Cut(stem, "_")
		if !ok || version == "" {
			return fmt.Errorf("migration filename %q must start with a numeric version and underscore", name)
		}
		order, err := strconv.ParseUint(version, 10, 64)
		if err != nil {
			return fmt.Errorf("migration filename %q has an invalid version: %w", name, err)
		}
		contents, err := fs.ReadFile(fsys, name)
		if err != nil {
			return fmt.Errorf("read %q: %w", name, err)
		}
		if err := rejectMigrationTransactionControl(string(contents)); err != nil {
			return fmt.Errorf("migration %q: %w", name, err)
		}
		hash := sha256.Sum256(contents)
		files = append(files, migrationSource{
			version: version,
			order:   order,
			name:    name,
			sql:     contents,
			hash:    hex.EncodeToString(hash[:]),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].order < files[j].order
	})
	for i := 1; i < len(files); i++ {
		if files[i-1].order == files[i].order {
			return nil, fmt.Errorf("duplicate migration version %s in %q and %q", files[i].version, files[i-1].name, files[i].name)
		}
	}
	return files, nil
}

func rejectMigrationTransactionControl(source string) error {
	var statement []string
	inTriggerBody := false
	caseDepth := 0
	for offset := 0; offset < len(source); {
		word, semicolon, next := nextMigrationSQLToken(source, offset)
		offset = next
		if semicolon {
			if inTriggerBody {
				continue
			}
			if err := checkMigrationTransactionControl(statement); err != nil {
				return err
			}
			statement = statement[:0]
			continue
		}
		if word == "" {
			continue
		}
		statement = append(statement, word)
		if inTriggerBody {
			switch word {
			case "CASE":
				caseDepth++
			case "END":
				if caseDepth > 0 {
					caseDepth--
				} else {
					inTriggerBody = false
				}
			}
		} else if word == "BEGIN" && migrationStatementIsTrigger(statement) {
			inTriggerBody = true
		}
	}
	if !inTriggerBody {
		return checkMigrationTransactionControl(statement)
	}
	return nil
}

func checkMigrationTransactionControl(statement []string) error {
	if len(statement) == 0 {
		return nil
	}
	switch statement[0] {
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE":
		return fmt.Errorf("transaction-control statement %s is not allowed", statement[0])
	default:
		return nil
	}
}

func migrationStatementIsTrigger(statement []string) bool {
	if len(statement) == 0 || statement[0] != "CREATE" {
		return false
	}
	for _, word := range statement[1:] {
		if word == "TRIGGER" {
			return true
		}
		if word == "BEGIN" || word == ";" {
			return false
		}
	}
	return false
}

func nextMigrationSQLToken(source string, offset int) (word string, semicolon bool, next int) {
	for offset < len(source) {
		current := source[offset]
		switch {
		case current == ' ' || current == '\t' || current == '\n' || current == '\r' || current == '\f':
			offset++
			continue
		case current == '-' && offset+1 < len(source) && source[offset+1] == '-':
			offset += 2
			for offset < len(source) && source[offset] != '\n' && source[offset] != '\r' {
				offset++
			}
			continue
		case current == '/' && offset+1 < len(source) && source[offset+1] == '*':
			offset += 2
			for offset+1 < len(source) && (source[offset] != '*' || source[offset+1] != '/') {
				offset++
			}
			if offset+1 < len(source) {
				offset += 2
			} else {
				return "", false, len(source)
			}
			continue
		case current == ';':
			return "", true, offset + 1
		case current == '\'' || current == '"' || current == '`' || current == '[':
			closing := current
			if current == '[' {
				closing = ']'
			}
			offset++
			for offset < len(source) {
				if source[offset] != closing {
					offset++
					continue
				}
				if offset+1 < len(source) && source[offset+1] == closing {
					offset += 2
					continue
				}
				offset++
				break
			}
			return "", false, offset
		case isMigrationWordByte(current):
			start := offset
			for offset < len(source) && isMigrationWordByte(source[offset]) {
				offset++
			}
			return strings.ToUpper(source[start:offset]), false, offset
		default:
			return "", false, offset + 1
		}
	}
	return "", false, len(source)
}

func isMigrationWordByte(current byte) bool {
	return current == '_' || current >= 'a' && current <= 'z' || current >= 'A' && current <= 'Z' || current >= '0' && current <= '9'
}
