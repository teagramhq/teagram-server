package sqlite

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

//go:embed queries/AdminOpenUserStickerSetReportsForSets.sql
var adminOpenUserStickerSetReportsForSetsSQL string

var adminOpenArgPattern = regexp.MustCompile(`sqlc\.arg\(([a-z_]+)\)`)

// adminOpenStepCount runs the report page and returns the VM steps it takes.
// The count shows the rows read, which the page result does not.
func adminOpenStepCount(t *testing.T, store *DB, values map[string]any) int {
	t.Helper()
	var args []any
	sqlText := adminOpenArgPattern.ReplaceAllStringFunc(adminOpenUserStickerSetReportsForSetsSQL, func(arg string) string {
		name := adminOpenArgPattern.FindStringSubmatch(arg)[1]
		args = append(args, values[name])
		return "?"
	})
	conn, err := store.reader.Conn(t.Context())
	if err != nil {
		t.Fatalf("open reader connection: %v", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close reader connection: %v", err)
		}
	}()
	steps := 0
	err = conn.Raw(func(dc any) error {
		driverConn, ok := dc.(driver.Conn)
		if !ok {
			return fmt.Errorf("driver connection has type %T, want driver.Conn", dc)
		}
		raw := driverConn.Raw()
		stmt, _, err := raw.Prepare(sqlText)
		if err != nil {
			return err
		}
		defer func() {
			if err := stmt.Close(); err != nil {
				t.Errorf("close statement: %v", err)
			}
		}()
		for i, arg := range args {
			switch v := arg.(type) {
			case int64:
				err = stmt.BindInt64(i+1, v)
			case string:
				err = stmt.BindText(i+1, v)
			default:
				return fmt.Errorf("unsupported argument %T", arg)
			}
			if err != nil {
				return err
			}
		}
		for stmt.Step() {
		}
		if err := stmt.Err(); err != nil {
			return fmt.Errorf("step admin report page: %w", err)
		}
		steps = stmt.Status(sqlite3.STMTSTATUS_VM_STEP, false)
		return nil
	})
	if err != nil {
		t.Fatalf("run admin report page: %v", err)
	}
	return steps
}

func TestAdminOpenReportsUnrelatedSetDoesNotReadPageOffset(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "admin-reports-cost.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	const reportsPerSet = int64(3000)
	for _, statement := range []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot')`,
		`INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count)
		 VALUES (1, 101, 1, 'page set', 'page_set', 'regular', 1), (2, 102, 1, 'unrelated set', 'unrelated_set', 'regular', 1)`,
	} {
		if _, err := store.ExecContext(ctx, statement); err != nil {
			t.Fatalf("seed sticker sets: %v", err)
		}
	}
	// Each report has its own reporter, because (reporter, set) is unique.
	if _, err := store.ExecContext(ctx, `
		WITH RECURSIVE reporters(id) AS (SELECT 2 UNION ALL SELECT id + 1 FROM reporters WHERE id < ?1)
		INSERT INTO users (id, kind) SELECT id, 'bot' FROM reporters`, reportsPerSet+1); err != nil {
		t.Fatalf("seed reporters: %v", err)
	}
	for _, setID := range []int64{1, 2} {
		if _, err := store.ExecContext(ctx, `
			WITH RECURSIVE reporters(id) AS (SELECT 2 UNION ALL SELECT id + 1 FROM reporters WHERE id < ?1)
			INSERT INTO user_sticker_set_reports
			    (reporter_id, set_id, message_peer_type, message_peer_id, message_id, reason, status, created_at)
			SELECT id, ?2, 1, 1, 1, 'abuse', 'open', id * 1000000 FROM reporters`, reportsPerSet+1, setID); err != nil {
			t.Fatalf("seed open reports for set %d: %v", setID, err)
		}
	}
	if _, err := store.ExecContext(ctx, `ANALYZE user_sticker_set_reports`); err != nil {
		t.Fatalf("analyze reports: %v", err)
	}

	// The store requests the page set with every other set. Compare a page-set
	// request at offset 0 and at a deep offset with the same request plus an
	// unrelated set. The unrelated set may add only its limit rows, and the
	// skipped prefix is walked through the open-set index, never ranked, so each
	// skipped row costs a few VM steps.
	const deepOffset = int64(2000)
	page := func(setIDs string, offset int64) map[string]any {
		return map[string]any{"set_ids": setIDs, "page_set_id": int64(1), "offset_count": offset, "limit_count": int64(10)}
	}
	pageShallow := adminOpenStepCount(t, store, page("[1]", 0))
	pageDeep := adminOpenStepCount(t, store, page("[1]", deepOffset))
	withUnrelated := adminOpenStepCount(t, store, page("[1,2]", deepOffset))
	pageCost := pageDeep - pageShallow
	unrelatedCost := withUnrelated - pageDeep
	if pageCost <= 0 || int64(pageCost) > 10*deepOffset || unrelatedCost*4 >= pageCost {
		t.Fatalf("page set adds %d VM steps for %d skipped rows (offset 0 %d, offset %d %d, with unrelated set %d)",
			pageCost, deepOffset, pageShallow, deepOffset, pageDeep, withUnrelated)
	}
}
