package sqlite

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

var (
	//go:embed queries/AllocatedFileIDCeiling.sql
	allocatedFileIDCeilingSQL string
	//go:embed queries/UpsertUploadPart.sql
	upsertUploadPartSQL string
	//go:embed queries/MarkPhotoFileStored.sql
	markPhotoFileStoredSQL string
	//go:embed queries/LiveProfilePhotosForDeletion.sql
	liveProfilePhotosForDeletionSQL string
	//go:embed queries/ProfilePhotosByOwner.sql
	profilePhotosByOwnerSQL string
	//go:embed queries/RemoveProfilePhotoStateEntries.sql
	removeProfilePhotoStateEntriesSQL string
	//go:embed queries/SetInstalledStickerSetPositions.sql
	setInstalledStickerSetPositionsSQL string
	//go:embed queries/UserStickerSetOccupiedShortNames.sql
	occupiedShortNamesSQL string
	//go:embed queries/CommonChatsForUsers.sql
	commonChatsForUsersSQL string
	//go:embed queries/ContactsWithUsers.sql
	contactsWithUsersSQL string
)

// scopeCostStore holds user 1 with own of everything the measured queries read
// (photos, upload parts, installed sets, chats and channels shared with user 2,
// contacts), next to other rows of the same kinds that belong to other users.
// File own+1 is not stored yet.
func scopeCostStore(t *testing.T, own, other int) *DB {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "scope-cost.db"), make([]byte, 32), Options{})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})

	// Own rows use ids from 1, contacts from 1000 and other users' rows from 100000.
	ownSeq := fmt.Sprintf(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < %d) `, own)
	otherSeq := fmt.Sprintf(`WITH RECURSIVE seq(n) AS (SELECT 100001 UNION ALL SELECT n + 1 FROM seq WHERE n < %d) `, 100000+other)
	statements := []string{
		`INSERT INTO users (id, kind) VALUES (1, 'bot'), (2, 'bot')`,
		ownSeq + `INSERT INTO users (id, kind) SELECT 1000 + n, 'bot' FROM seq`,
		otherSeq + `INSERT INTO users (id, kind) SELECT n, 'bot' FROM seq`,
	}
	// One stored profile photo per id, owned by the user the expression names.
	photos := func(seq, fileID, ownerID string) []string {
		return []string{
			seq + `INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, media_kind, width, height, subtype_rights)
				SELECT ` + fileID + `, ` + ownerID + `, n, 1, 'image/jpeg', 'photo', 1, 'photo', 10, 10, '["send_photos"]' FROM seq`,
			seq + `INSERT INTO user_photos (user_id, file_id, client_file_id) SELECT ` + ownerID + `, ` + fileID + `, n FROM seq`,
		}
	}
	statements = slices.Concat(statements,
		photos(ownSeq, "n", "1"),
		photos(ownSeq, "1000 + n", "1000 + n"),
		photos(otherSeq, "n", "n"),
		[]string{
			fmt.Sprintf(`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored)
				VALUES (%d, 1, 1, 1, 'image/jpeg', 'pending', 0)`, own+1),
			`INSERT INTO profile_photo_state (user_id, current_file_id) VALUES (1, 1)`,
			ownSeq + `INSERT INTO profile_photo_state (user_id, current_file_id) SELECT 1000 + n, 1000 + n FROM seq`,
			otherSeq + `INSERT INTO profile_photo_state (user_id, current_file_id) SELECT n, n FROM seq`,
			ownSeq + `INSERT INTO upload_parts (user_id, file_id, part_index, size, blob_key) SELECT 1, 1, n, 1, 'own' || n FROM seq`,
			otherSeq + `INSERT INTO upload_parts (user_id, file_id, part_index, size, blob_key) SELECT n, 1, 0, 1, 'other' || n FROM seq`,
			ownSeq + `INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count)
				SELECT n, n, 1, 'set', 'set' || n, 'regular', 1 FROM seq`,
			otherSeq + `INSERT INTO user_created_sticker_sets (id, access_hash, creator_id, title, short_name, kind, item_count)
				SELECT n, n, n, 'set', 'set' || n, 'regular', 1 FROM seq`,
			ownSeq + `INSERT INTO user_sticker_sets (user_id, set_id) SELECT 1, n FROM seq`,
			otherSeq + `INSERT INTO user_sticker_sets (user_id, set_id) SELECT n, n FROM seq`,
			ownSeq + `INSERT INTO chats (id, title, creator_id) SELECT n, 'chat', 1 FROM seq`,
			ownSeq + `INSERT INTO chat_participants (chat_id, user_id, inviter_id) SELECT n, 1, 1 FROM seq`,
			ownSeq + `INSERT INTO chat_participants (chat_id, user_id, inviter_id) SELECT n, 2, 1 FROM seq`,
			otherSeq + `INSERT INTO chats (id, title, creator_id) SELECT n, 'chat', n FROM seq`,
			otherSeq + `INSERT INTO chat_participants (chat_id, user_id, inviter_id) SELECT n, n, n FROM seq`,
			ownSeq + `INSERT INTO channels (id, title, creator_id, megagroup) SELECT n, 'group', 1, 1 FROM seq`,
			ownSeq + `INSERT INTO channel_state (channel_id) SELECT n FROM seq`,
			ownSeq + `INSERT INTO channel_participants (channel_id, user_id) SELECT n, 1 FROM seq`,
			ownSeq + `INSERT INTO channel_participants (channel_id, user_id) SELECT n, 2 FROM seq`,
			otherSeq + `INSERT INTO channels (id, title, creator_id, megagroup) SELECT n, 'group', n, 1 FROM seq`,
			otherSeq + `INSERT INTO channel_state (channel_id) SELECT n FROM seq`,
			otherSeq + `INSERT INTO channel_participants (channel_id, user_id) SELECT n, n FROM seq`,
			ownSeq + `INSERT INTO user_contacts (owner_id, contact_id) SELECT 1, 1000 + n FROM seq`,
			ownSeq + `INSERT INTO user_contacts (owner_id, contact_id) SELECT 1000 + n, 1 FROM seq`,
			// Other users may list user 1 without being listed back.
			otherSeq + `INSERT INTO user_contacts (owner_id, contact_id) SELECT n, 1 FROM seq`,
			ownSeq + `INSERT INTO usernames (handle, owner_type, owner_id) SELECT 'contact' || n, 'user', 1000 + n FROM seq`,
			otherSeq + `INSERT INTO usernames (handle, owner_type, owner_id) SELECT 'other' || n, 'user', n FROM seq`,
			otherSeq + `INSERT INTO blocked_users (blocker_id, blocked_id) SELECT n, 2 FROM seq`,
		})
	for _, statement := range statements {
		if _, err := store.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("seed scope fixture: %v", err)
		}
	}
	return store
}

// TestStage8QueryCostScalesWithOwnRowsOnly bounds each override the way its
// Postgres query is bounded by indexes: cost follows the caller's own rows and
// input, not the size of the tables.
func TestStage8QueryCostScalesWithOwnRowsOnly(t *testing.T) {
	const own, other = 100, 100
	base := scopeCostStore(t, own, other)
	moreOwn := scopeCostStore(t, 4*own, other)
	moreOther := scopeCostStore(t, own, 16*other)

	// ids lists the first n of the caller's rows.
	ids := func(n int) string { return pairingArray(1, n) }
	names := func(n int) string {
		values := make([]string, n)
		for i := range values {
			values[i] = `"set` + strconv.Itoa(i+1) + `"`
		}
		return "[" + strings.Join(values, ",") + "]"
	}
	one := func(int) int { return 1 }
	each := func(n int) int { return n }
	for _, query := range []struct {
		name string
		sql  string
		args func(n int) map[string]any
		rows func(n int) int
	}{
		{"AllocatedFileIDCeiling", allocatedFileIDCeilingSQL, func(int) map[string]any { return nil }, one},
		{"UpsertUploadPart", upsertUploadPartSQL, func(int) map[string]any {
			return map[string]any{
				"user_id": int64(1), "file_id": int64(1), "part_index": int64(1),
				"size": int64(2), "blob_key": "next",
			}
		}, one},
		{"MarkPhotoFileStored", markPhotoFileStoredSQL, func(n int) map[string]any {
			return map[string]any{
				"id": int64(n + 1), "width": int64(10), "height": int64(10), "content_sha256": make([]byte, 32),
			}
		}, one},
		{"LiveProfilePhotosForDeletion", liveProfilePhotosForDeletionSQL, func(n int) map[string]any {
			return map[string]any{"user_id": int64(1), "file_ids": ids(n)}
		}, each},
		{"ProfilePhotosByOwner", profilePhotosByOwnerSQL, func(n int) map[string]any {
			return map[string]any{
				"owner_id": int64(1), "viewer_id": int64(2), "page_offset": int64(0), "max_id": int64(0),
				"page_limit": int64(n),
			}
		}, each},
		{"RemoveProfilePhotoStateEntries", removeProfilePhotoStateEntriesSQL, func(n int) map[string]any {
			return map[string]any{"user_id": int64(1), "file_ids": ids(n)}
		}, one},
		{"SetInstalledStickerSetPositions", setInstalledStickerSetPositionsSQL, func(n int) map[string]any {
			return map[string]any{"user_id": int64(1), "set_ids": ids(n)}
		}, each},
		{"UserStickerSetOccupiedShortNames", occupiedShortNamesSQL, func(n int) map[string]any {
			return map[string]any{"dollar_1": names(n)}
		}, each},
		{"CommonChatsForUsers", commonChatsForUsersSQL, func(n int) map[string]any {
			return map[string]any{"viewer_id": int64(1), "target_id": int64(2), "max_id": int64(0), "lim": int64(2 * n)}
		}, func(n int) int { return 2*n + 1 }}, // the appended count row
		{"ContactsWithUsers", contactsWithUsersSQL, func(int) map[string]any {
			return map[string]any{"owner_id": int64(1)}
		}, each},
	} {
		t.Run(query.name, func(t *testing.T) {
			measure := func(store *DB, n int) int {
				rows, steps := pairingSteps(t, store, query.sql, query.args(n))
				if rows != query.rows(n) {
					t.Fatalf("rows = %d, want %d", rows, query.rows(n))
				}
				return steps
			}
			small := measure(base, own)
			grown := measure(moreOwn, 4*own)
			crowded := measure(moreOther, own)
			// Four times the caller's rows: about four times the steps when
			// linear, about sixteen when quadratic.
			if grown >= 6*small {
				t.Errorf("VM steps grew from %d to %d for four times the own rows", small, grown)
			}
			// Sixteen times the unrelated rows must not show: a table scan would.
			if crowded >= small+small/4+10 {
				t.Errorf("VM steps grew from %d to %d for sixteen times the unrelated rows", small, crowded)
			}
			t.Logf("VM steps: %d, %d with 4x own rows, %d with 16x unrelated rows", small, grown, crowded)
		})
	}
}
