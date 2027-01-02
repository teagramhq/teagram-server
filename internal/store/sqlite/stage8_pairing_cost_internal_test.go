package sqlite

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

var (
	//go:embed queries/AlbumPhotoFilesForUpload.sql
	albumPhotoFilesForUploadSQL string
	//go:embed queries/ConsumeUploadGrants.sql
	consumeUploadGrantsSQL string
	//go:embed queries/ExistingOpenUserStickerSetReportTargets.sql
	existingOpenReportTargetsSQL string
	//go:embed queries/StickerFilesForOwner.sql
	stickerFilesForOwnerSQL string
	//go:embed queries/StickerFilesForUserSet.sql
	stickerFilesForUserSetSQL string
	//go:embed queries/UserCreatedStickerSetsBySearchCandidates.sql
	stickerSetsBySearchCandidatesSQL string
)

var pairingArgPattern = regexp.MustCompile(`sqlc\.n?arg\(([a-z0-9_]+)\)`)

// pairingSteps runs a query and returns the rows it returned or changed and its
// VM steps. A write is rolled back.
func pairingSteps(t *testing.T, store *DB, sqlText string, values map[string]any) (rows, steps int) {
	t.Helper()
	var args []any
	sqlText = pairingArgPattern.ReplaceAllStringFunc(sqlText, func(arg string) string {
		args = append(args, values[pairingArgPattern.FindStringSubmatch(arg)[1]])
		return "?"
	})
	conn, err := store.writer.Conn(t.Context())
	if err != nil {
		t.Fatalf("open writer connection: %v", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close writer connection: %v", err)
		}
	}()
	err = conn.Raw(func(dc any) (err error) {
		driverConn, ok := dc.(driver.Conn)
		if !ok {
			return fmt.Errorf("driver connection has type %T, want driver.Conn", dc)
		}
		raw := driverConn.Raw()
		if err := raw.Exec(`BEGIN`); err != nil {
			return err
		}
		defer func() {
			if rollbackErr := raw.Exec(`ROLLBACK`); err == nil {
				err = rollbackErr
			}
		}()
		stmt, _, err := raw.Prepare(sqlText)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := stmt.Close(); err == nil {
				err = closeErr
			}
		}()
		for i, arg := range args {
			switch v := arg.(type) {
			case int64:
				err = stmt.BindInt64(i+1, v)
			case string:
				err = stmt.BindText(i+1, v)
			case []byte:
				err = stmt.BindBlob(i+1, v)
			default:
				return fmt.Errorf("unsupported argument %T", arg)
			}
			if err != nil {
				return err
			}
		}
		for stmt.Step() {
			rows++
		}
		steps = stmt.Status(sqlite3.STMTSTATUS_VM_STEP, false)
		if stmt.ColumnCount() == 0 {
			rows = int(raw.Changes())
		}
		return stmt.Err()
	})
	if err != nil {
		t.Fatalf("run measured query: %v", err)
	}
	return rows, steps
}

func pairingArray(first, n int) string {
	values := make([]string, n)
	for i := range values {
		values[i] = strconv.Itoa(first + i)
	}
	return "[" + strings.Join(values, ",") + "]"
}

func TestStage8ArrayPairingScalesLinearly(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "pairing-cost.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	// Each file's access hash equals its id, so one array serves as both.
	// Files 1-800 are free documents, 801-1600 are sticker items of sets 1-800,
	// and 1601-2400 are photos with upload grants.
	const size = 800
	const seq = `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 800) `
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot')`,
		seq + `INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored)
			SELECT n, 1, n, 1, 'image/webp', 'free', 1 FROM seq`,
		seq + `INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored)
			SELECT 800 + n, 1, 800 + n, 1, 'image/webp', 'item', 1 FROM seq`,
		seq + `INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
			SELECT 1600 + n, 1, 1600 + n, 1, 'image/jpeg', 'photo', 1, 'photo', 10, 10, '["send_photos"]' FROM seq`,
		seq + `INSERT INTO file_upload_grants (file_id, owner_id) SELECT 1600 + n, 1 FROM seq`,
		seq + `INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count)
			SELECT n, n, 1, 'set', 'set' || n, 'regular', 1 FROM seq`,
		seq + `INSERT INTO user_created_sticker_set_items (set_id, position, file_id, emoji, format, width, height)
			SELECT n, 0, 800 + n, 'x', 'WEBP', 100, 100 FROM seq`,
		seq + `INSERT INTO user_sticker_set_reports (reporter_id, set_id, message_peer_type, message_peer_id, message_id, reason)
			SELECT 1, n, 1, 1, n, 'abuse' FROM seq`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed pairing fixture: %v", err)
		}
	}

	files := func(first int) func(int) map[string]any {
		return func(n int) map[string]any {
			refs := pairingArray(first, n)
			return map[string]any{
				"file_ids": refs, "access_hashes": refs, "uploader_id": int64(1), "set_id": int64(1),
				"owner_id": int64(1), "not_before": int64(0),
			}
		}
	}
	for _, query := range []struct {
		name string
		sql  string
		args func(n int) map[string]any
	}{
		{"StickerFilesForOwner", stickerFilesForOwnerSQL, files(1)},
		{"StickerFilesForUserSet", stickerFilesForUserSetSQL, files(1)},
		{"AlbumPhotoFilesForUpload", albumPhotoFilesForUploadSQL, files(1601)},
		{"ConsumeUploadGrants", consumeUploadGrantsSQL, files(1601)},
		{"UserCreatedStickerSetsBySearchCandidates", stickerSetsBySearchCandidatesSQL, func(n int) map[string]any {
			refs := pairingArray(1, n)
			return map[string]any{"set_ids": refs, "access_hashes": refs}
		}},
		{"ExistingOpenUserStickerSetReportTargets", existingOpenReportTargetsSQL, func(n int) map[string]any {
			refs := pairingArray(1, n)
			return map[string]any{
				"set_ids": refs, "message_ids": refs, "reporter_id": int64(1),
				"message_peer_type": int64(1), "message_peer_id": int64(1), "reason": "abuse", "comment": "",
			}
		}},
	} {
		t.Run(query.name, func(t *testing.T) {
			smallRows, small := pairingSteps(t, store, query.sql, query.args(size/4))
			largeRows, large := pairingSteps(t, store, query.sql, query.args(size))
			if smallRows != size/4 || largeRows != size {
				t.Fatalf("rows = %d and %d, want %d and %d", smallRows, largeRows, size/4, size)
			}
			// Four times the input costs about four times the steps when
			// linear and about sixteen times when each element scans the other
			// array.
			if large >= 6*small {
				t.Fatalf("VM steps grew from %d to %d for %d and %d references", small, large, size/4, size)
			}
			t.Logf("VM steps: %d for %d references, %d for %d", small, size/4, large, size)
		})
	}
}

// TestStage8SearchCandidatesSkipArchivedItems keeps search bounded by a set's
// active items, however many archived ones it has collected.
func TestStage8SearchCandidatesSkipArchivedItems(t *testing.T) {
	const active = 3
	measure := func(t *testing.T, archived int) int {
		t.Helper()
		store, err := Open(filepath.Join(t.TempDir(), "archived-cost.db"), make([]byte, 32), Options{})
		if err != nil {
			t.Fatalf("open SQLite store: %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close SQLite store: %v", err)
			}
		})
		seq := fmt.Sprintf(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d) `, active+archived)
		for _, statement := range []string{
			`INSERT INTO users (id, kind) VALUES (1, 'bot')`,
			`INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count)
				VALUES (1, 1, 1, 'set', 'set', 'regular', 3)`,
			seq + `INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored)
				SELECT n, 1, n, 1, 'image/webp', 'item', 1 FROM seq`,
			seq + `INSERT INTO user_created_sticker_set_items (set_id, position, file_id, emoji, format, width, height, is_active)
				SELECT 1, n - 1, n, 'x', 'WEBP', 100, 100, n <= 3 FROM seq`,
		} {
			if _, err := store.ExecContext(t.Context(), statement); err != nil {
				t.Fatalf("seed archived fixture: %v", err)
			}
		}
		rows, steps := pairingSteps(t, store, stickerSetsBySearchCandidatesSQL, map[string]any{
			"set_ids": "[1]", "access_hashes": "[1]",
		})
		if rows != active {
			t.Fatalf("rows = %d with %d archived items, want %d", rows, archived, active)
		}
		return steps
	}

	none := measure(t, 0)
	history := measure(t, 20000)
	if history >= none+none/4+10 {
		t.Fatalf("VM steps grew from %d to %d for 20000 archived items", none, history)
	}
	t.Logf("VM steps: %d without history, %d with 20000 archived items", none, history)
}
