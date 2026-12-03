package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	sqldriver "database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	sqlite3 "github.com/ncruces/go-sqlite3"
	sqlite3driver "github.com/ncruces/go-sqlite3/driver"
)

type migrationSource struct {
	version            string
	order              uint64
	name               string
	sql                []byte
	hash               string
	disableForeignKeys bool
}

func migrate(ctx context.Context, db *sql.DB, migrations fs.FS) error {
	files, err := readMigrations(migrations)
	if err != nil {
		return fmt.Errorf("sqlite: read embedded migrations: %w", err)
	}
	for _, file := range files {
		if migrationDropsTable(file.sql) && !file.disableForeignKeys {
			return fmt.Errorf("sqlite: migration %s contains DROP TABLE without the exact first-line %q directive", file.version, migrationForeignKeysOffDirective)
		}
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
		if file.disableForeignKeys {
			if err := setMigrationForeignKeys(ctx, conn, false); err != nil {
				return errors.Join(fmt.Errorf("sqlite: disable foreign keys for migration %s: %w", file.version, err), closeMigrationConnection(conn))
			}
		}
		// Pool acquisition above is cancelable; the transaction must not auto-rollback while its authorizer is installed.
		tx, err := conn.BeginTx(context.WithoutCancel(ctx), nil)
		if err != nil {
			return errors.Join(fmt.Errorf("sqlite: begin migration %s: %w", file.version, err), closeMigrationConnection(conn))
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
	if err := validateMigrationServerAdministrationGuard(ctx, tx); err != nil {
		return rollbackMigration(conn, tx, fmt.Errorf("sqlite: validate migration %s server-administration election: %w", version, err))
	}
	if err := validateMigrationForeignKeys(ctx, tx); err != nil {
		return rollbackMigration(conn, tx, fmt.Errorf("sqlite: validate migration %s foreign keys: %w", version, err))
	}
	if err := tx.Commit(); err != nil {
		return errors.Join(fmt.Errorf("sqlite: commit migration %s: %w", version, err), closeMigrationConnection(conn))
	}
	if err := closeMigrationConnection(conn); err != nil {
		return fmt.Errorf("sqlite: close connection after migration %s: %w", version, err)
	}
	return nil
}

func validateMigrationForeignKeys(ctx context.Context, tx *sql.Tx) (resultErr error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return fmt.Errorf("sqlite: run foreign-key check: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("sqlite: close foreign-key check rows: %w", err))
		}
	}()

	if rows.Next() {
		var table, parent string
		var rowID sql.NullInt64
		var constraint int
		if err := rows.Scan(&table, &rowID, &parent, &constraint); err != nil {
			return fmt.Errorf("sqlite: read foreign-key check result: %w", err)
		}
		location := "WITHOUT ROWID table"
		if rowID.Valid {
			location = "row " + strconv.FormatInt(rowID.Int64, 10)
		}
		return fmt.Errorf("foreign-key violation in table %q %s references %q (constraint %d)", table, location, parent, constraint)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqlite: read foreign-key check results: %w", err)
	}
	return nil
}

func setMigrationForeignKeys(ctx context.Context, conn *sql.Conn, enabled bool) error {
	pragma := "OFF"
	want := 0
	if enabled {
		pragma = "ON"
		want = 1
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys="+pragma); err != nil {
		return err
	}
	var got int
	if err := conn.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&got); err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("foreign_keys = %d, want %d", got, want)
	}
	return nil
}

func closeMigrationConnection(conn *sql.Conn) error {
	if err := setMigrationForeignKeys(context.Background(), conn, true); err != nil {
		// A connection whose pragma state cannot be restored must not return to the pool.
		discardErr := conn.Raw(func(any) error { return sqldriver.ErrBadConn })
		if discardErr != nil && !errors.Is(discardErr, sqldriver.ErrBadConn) {
			err = errors.Join(err, fmt.Errorf("sqlite: discard migration connection: %w", discardErr))
		}
		return errors.Join(fmt.Errorf("sqlite: restore migration foreign-key enforcement: %w", err), conn.Close())
	}
	return conn.Close()
}

func validateMigrationServerAdministrationGuard(ctx context.Context, tx *sql.Tx) error {
	var guardTableExists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM sqlite_schema
			WHERE type = 'table' AND name = '_sqlite_human_user_guard'
		)
	`).Scan(&guardTableExists); err != nil {
		return fmt.Errorf("sqlite: detect migration server-administration guard: %w", err)
	}
	if !guardTableExists {
		return nil
	}
	return validateServerAdministrationGuard(ctx, tx)
}

func rollbackMigration(conn *sql.Conn, tx *sql.Tx, cause error) error {
	return errors.Join(cause, tx.Rollback(), closeMigrationConnection(conn))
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
		disableForeignKeys, err := migrationDisablesForeignKeys(contents)
		if err != nil {
			return fmt.Errorf("migration %q: %w", name, err)
		}
		hash := sha256.Sum256(contents)
		files = append(files, migrationSource{
			version:            version,
			order:              order,
			name:               name,
			sql:                contents,
			hash:               hex.EncodeToString(hash[:]),
			disableForeignKeys: disableForeignKeys,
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

const migrationForeignKeysOffDirective = "-- teagram: foreign-keys=off"

var migrationDropTablePattern = regexp.MustCompile(`(?i)\bdrop(?:\s|/\*[\s\S]*?\*/|--[^\r\n]*(?:\r?\n|$))+table\b`)

func migrationDropsTable(contents []byte) bool {
	return migrationDropTablePattern.Match(contents)
}

func migrationDisablesForeignKeys(contents []byte) (bool, error) {
	lines := strings.Split(string(contents), "\n")
	disabled := false
	for index, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		comment := strings.TrimLeft(line, " \t")
		comment = strings.TrimPrefix(comment, "\ufeff")
		comment = strings.TrimLeft(comment, " \t")
		if !strings.HasPrefix(comment, "--") {
			continue
		}
		marker := strings.ToLower(strings.TrimLeft(comment[2:], " \t"))
		if !strings.HasPrefix(marker, "teagram") {
			continue
		}
		if len(marker) > len("teagram") {
			next := marker[len("teagram")]
			if next >= 'a' && next <= 'z' || next >= '0' && next <= '9' {
				continue
			}
		}
		if index != 0 {
			return false, fmt.Errorf("teagram migration directive must be on the first line (found on line %d)", index+1)
		}
		if line != migrationForeignKeysOffDirective {
			return false, fmt.Errorf("unsupported or malformed teagram migration directive %q", line)
		}
		disabled = true
	}
	return disabled, nil
}
