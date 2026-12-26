package sqlite

import (
	_ "embed"
	"fmt"
	"math"
	"path/filepath"
	"testing"
)

//go:embed queries/SearchGlobalMediaText.sql
var searchGlobalMediaTextSQL string

// A tab with several words walks the postings of the rarest one in each chat and
// channel: a word the account does not have, or has in three messages, costs the
// same however many messages hold the other, longer word.
func TestMediaTextSearchCostFollowsTheRarestWord(t *testing.T) {
	ctx := t.Context()
	steps := func(common int) (absent, rare int) {
		db, err := Open(filepath.Join(t.TempDir(), "media-text-cost.db"), testKey(), Options{})
		if err != nil {
			t.Fatalf("open database: %v", err)
		}
		t.Cleanup(func() { closeTestDB(t, db) })
		for _, seed := range []string{
			`UPDATE server_administration SET election_closed = 1 WHERE singleton_id = 1`,
			`INSERT INTO users (id, kind) VALUES (1, 'human'), (2, 'human')`,
			`INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name, stored, subtype_rights)
			 VALUES (7, 2, 1, 1, 'text/plain', 'file.txt', true, '[]')`,
			`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (9, 'Cost', 2, false)`,
			`INSERT INTO channel_state (channel_id, pts, next_local_id) VALUES (9, 1, 1)`,
			`INSERT INTO channel_participants (channel_id, user_id, role, join_pts, available_min_id) VALUES (9, 1, 0, 1, 0)`,
		} {
			if _, err := db.ExecContext(ctx, seed); err != nil {
				t.Fatalf("seed: %v", err)
			}
		}
		// Every message has the long word; three of each kind of chat also have
		// the short one.
		numbers := fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)`, common)
		for _, seed := range []string{
			numbers + ` INSERT INTO messages (owner_id, local_id, peer_id, peer_type, from_id, message, out, file_id)
			 SELECT 1, i, 2, 1, 2, CASE WHEN i <= 3 THEN 'quarterly fox' ELSE 'quarterly' END, false, 7 FROM n`,
			numbers + ` INSERT INTO channel_messages (channel_id, local_id, from_id, message, file_id)
			 SELECT 9, i, 2, CASE WHEN i <= 3 THEN 'quarterly fox' ELSE 'quarterly' END, 7 FROM n`,
		} {
			if _, err := db.ExecContext(ctx, seed); err != nil {
				t.Fatalf("seed messages: %v", err)
			}
		}
		search := func(query string, want int) int {
			rows, used := pairingSteps(t, db, searchGlobalMediaTextSQL, map[string]any{
				"owner_id": int64(1), "query": query, "tags": "[1]", "has_cursor": int64(0),
				"tie_lo": int64(math.MaxInt64), "tie_hi": int64(math.MaxInt64),
				"offset_peer_type": int64(0), "offset_peer_id": int64(0), "offset_id": int64(0), "lim": int64(20),
			})
			if rows != want {
				t.Fatalf("%q returns %d rows, want %d", query, rows, want)
			}
			return used
		}
		return search("quarterly zz", 0), search("quarterly fox", 6)
	}

	// Both sizes are past the count at which the choice of a word stops counting.
	absentSmall, rareSmall := steps(2000)
	absentLarge, rareLarge := steps(8000)
	t.Logf("VM steps with 2,000 and 8,000 messages holding the long word: absent word %d and %d, rare word %d and %d",
		absentSmall, absentLarge, rareSmall, rareLarge)
	const slack = 200
	if absentLarge > absentSmall+slack || rareLarge > rareSmall+slack {
		t.Errorf("cost grows with the messages that do not match: absent word %d to %d steps, rare word %d to %d",
			absentSmall, absentLarge, rareSmall, rareLarge)
	}
}
