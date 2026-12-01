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

	for _, file := range files {
		var appliedHash string
		err := db.QueryRowContext(ctx, fmt.Sprintf(`SELECT sha256 FROM %s WHERE version = ?`, migrationMetadataTable), file.version).Scan(&appliedHash)
		if err == nil {
			if appliedHash != file.hash {
				return fmt.Errorf("sqlite: applied migration %s changed (recorded sha256 %s, embedded sha256 %s)", file.version, appliedHash, file.hash)
			}
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("sqlite: read migration %s state: %w", file.version, err)
		}

		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("sqlite: begin migration %s: %w", file.version, err)
		}
		if _, err := tx.ExecContext(ctx, string(file.sql)); err != nil {
			return rollback(tx, fmt.Errorf("sqlite: apply migration %s: %w", file.version, err))
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s(version, sha256) VALUES (?, ?)`, migrationMetadataTable), file.version, file.hash); err != nil {
			return rollback(tx, fmt.Errorf("sqlite: record migration %s: %w", file.version, err))
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("sqlite: commit migration %s: %w", file.version, err)
		}
	}
	return nil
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
