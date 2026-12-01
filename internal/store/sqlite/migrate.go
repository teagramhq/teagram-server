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

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("sqlite: begin migration %s: %w", file.version, err)
		}
		if _, err := tx.ExecContext(ctx, string(file.sql)); err != nil {
			return rollback(tx, fmt.Errorf("sqlite: apply migration %s: %w", file.version, err))
		}
		versionKey := strconv.FormatUint(file.order, 10)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(version, sha256) VALUES (?, ?)`, migrationMetadataTable), versionKey, file.hash); err != nil {
			return rollback(tx, fmt.Errorf("sqlite: record migration %s: %w", file.version, err))
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("sqlite: commit migration %s: %w", file.version, err)
		}
	}
	return nil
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
