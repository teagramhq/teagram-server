package store

import (
	"slices"
	"testing"

	"github.com/teagramhq/teagram-server/internal/store/db"
)

func TestSortChannelDialogRowsByID(t *testing.T) {
	rows := []db.ChannelDialogsForUserRow{
		{ChannelID: 3_000_000_002},
		{ChannelID: 3_000_000_001},
	}
	sortChannelDialogRowsByID(rows)

	got := []int64{rows[0].ChannelID, rows[1].ChannelID}
	want := []int64{3_000_000_001, 3_000_000_002}
	if !slices.Equal(got, want) {
		t.Fatalf("channel dialog IDs = %v, want %v", got, want)
	}
}
