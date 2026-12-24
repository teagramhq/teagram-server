package store

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

const (
	stage8ChatDateMicros = int64(1500000000345678)
	stage8LastSeenMicros = int64(1400000000456789)
)

type stage8Fixture struct {
	owner         User
	viewer        User
	other         User
	oldPhoto      db.File
	currentPhoto  db.File
	otherPhoto    db.File
	freeDocument  db.File
	laterDocument db.File
	setDocument   db.File
	markPhoto     db.File
	cats          db.UserCreatedStickerSet
	dogs          db.UserCreatedStickerSet
}

type stage8FileSnapshot struct {
	ID            int64
	UploaderID    int64
	AccessHash    int64
	Size          int64
	MimeType      string
	FileName      string
	Stored        bool
	SubtypeRights []string
	MediaKind     string
	Width         *int32
	Height        *int32
	ContentSHA256 []byte
	DateMicros    int64
}

type stage8ProfilePhotoSnapshot struct {
	HasPhoto         bool
	ID               int64
	UploaderID       int64
	AccessHash       int64
	Size             int64
	MimeType         string
	FileName         string
	Stored           bool
	SubtypeRights    []string
	MediaKind        string
	Width            *int32
	Height           *int32
	DerivativeFileID *int64
	MWidth           *int32
	MHeight          *int32
	MSize            *int32
	Stripped         []byte
	Total            int64
	DateMicros       int64
}

type stage8StickerFileSnapshot struct {
	ID            int64
	UploaderID    int64
	AccessHash    int64
	Size          int64
	MimeType      string
	FileName      string
	Stored        bool
	SubtypeRights []string
	MediaKind     string
	Width         *int32
	Height        *int32
	DateMicros    int64
}

type stage8SearchSetSnapshot struct {
	ID              int64
	AccessHash      int64
	CreatorID       int64
	Title           string
	ShortName       string
	Software        string
	Kind            string
	TextColor       bool
	ItemCount       int32
	SetHash         int32
	IsLive          bool
	CreatedAtMicros int64
	ThumbFileID     *int64
	ThumbFormat     *string
	ThumbSize       *int64
	ThumbWidth      *int32
	ThumbHeight     *int32
	ThumbDurationNs int64
	ThumbVersion    int32
	ThumbDocumentID int64
	Position        int32
	FileID          int64
	ItemAccessHash  int64
	Size            int64
	DateMicros      int64
	Emoji           string
	Keywords        string
	Format          string
	Width           int32
	Height          int32
	DurationNs      int64
	MaskCoords      string
}

type stage8ContactSnapshot struct {
	ContactID             int64
	Mutual                bool
	Total                 int64
	FirstName             string
	LastName              string
	IsOnline              bool
	LastSeenValid         bool
	LastSeenMicros        int64
	Username              *string
	Kind                  string
	EmojiStatusDocumentID *int64
	PhotoFileID           *int64
}

type stage8UploadPartSnapshot struct {
	Size    int64
	BlobKey string
}

func openStage8ParityPair(t *testing.T) (context.Context, *Store, *Store, string, func(*Store)) {
	t.Helper()
	ctx := context.Background()
	postgres, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open Postgres store: %v", err)
	}
	t.Cleanup(func() {
		if err := postgres.Close(); err != nil {
			t.Errorf("close Postgres store: %v", err)
		}
	})

	sqlitePath := filepath.Join(t.TempDir(), "stage8-parity.db")
	sqliteStore, err := Open(ctx, "sqlite:"+sqlitePath, pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() {
		if sqliteStore == nil {
			return
		}
		if err := sqliteStore.Close(); err != nil {
			t.Errorf("close SQLite store: %v", err)
		}
	})
	setSQLiteStore := func(next *Store) { sqliteStore = next }
	return ctx, postgres, sqliteStore, sqlitePath, setSQLiteStore
}

func seedStage8Fixture(t *testing.T, ctx context.Context, s *Store, phonePrefix string) stage8Fixture {
	t.Helper()
	var f stage8Fixture
	var err error
	if f.owner, err = s.CreateUser(ctx, phonePrefix+"01"); err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if f.viewer, err = s.CreateUser(ctx, phonePrefix+"02"); err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	if f.other, err = s.CreateUser(ctx, phonePrefix+"03"); err != nil {
		t.Fatalf("create other user: %v", err)
	}

	f.oldPhoto = insertStage8File(t, ctx, s, f.owner.ID, 9101, "old-photo.webp")
	f.currentPhoto = insertStage8File(t, ctx, s, f.owner.ID, 9102, "current-photo.webp")
	f.otherPhoto = insertStage8File(t, ctx, s, f.other.ID, 9103, "other-photo.webp")
	f.freeDocument = insertStage8File(t, ctx, s, f.owner.ID, 9201, "free-sticker.webp")
	f.setDocument = insertStage8File(t, ctx, s, f.owner.ID, 9202, "set-sticker.webp")
	f.laterDocument = insertStage8File(t, ctx, s, f.owner.ID, 9203, "later-sticker.webp")
	f.markPhoto = insertStage8File(t, ctx, s, f.owner.ID, 9301, "mark-photo.webp")
	for _, file := range []db.File{f.freeDocument, f.setDocument, f.laterDocument} {
		if _, err := s.q.MarkFileStored(ctx, file.ID); err != nil {
			t.Fatalf("mark document %d stored: %v", file.ID, err)
		}
	}
	for _, photo := range []db.File{f.oldPhoto, f.currentPhoto, f.otherPhoto} {
		width, height := int32(320), int32(240)
		if count, err := s.q.MarkPhotoFileStored(ctx, db.MarkPhotoFileStoredParams{
			ID: photo.ID, Width: &width, Height: &height, ContentSha256: bytesOf(32, 0x49),
		}); err != nil || count != 1 {
			t.Fatalf("mark photo %d stored: count=%d err=%v", photo.ID, count, err)
		}
	}

	for _, userID := range []int64{f.owner.ID, f.other.ID} {
		if err := s.q.EnsureProfilePhotoState(ctx, userID); err != nil {
			t.Fatalf("ensure profile state for %d: %v", userID, err)
		}
	}
	for clientFileID, photo := range map[int64]db.File{
		7101: f.oldPhoto,
		7102: f.currentPhoto,
		7201: f.otherPhoto,
	} {
		ownerID := photo.UploaderID
		if _, err := s.q.InsertUserPhoto(ctx, db.InsertUserPhotoParams{
			UserID: ownerID, FileID: photo.ID, ClientFileID: clientFileID,
		}); err != nil {
			t.Fatalf("insert profile photo %d for %d: %v", photo.ID, ownerID, err)
		}
	}
	for _, selection := range []struct{ userID, fileID int64 }{
		{f.owner.ID, f.currentPhoto.ID},
		{f.other.ID, f.otherPhoto.ID},
	} {
		if _, err := s.q.SelectProfilePhoto(ctx, db.SelectProfilePhotoParams{
			UserID: selection.userID, CurrentFileID: &selection.fileID,
		}); err != nil {
			t.Fatalf("select profile photo %d for %d: %v", selection.fileID, selection.userID, err)
		}
	}
	for _, photo := range []db.File{f.oldPhoto, f.currentPhoto} {
		if err := s.q.InsertFileUploadGrant(ctx, db.InsertFileUploadGrantParams{
			FileID: photo.ID, OwnerID: f.owner.ID,
		}); err != nil {
			t.Fatalf("insert upload grant for %d: %v", photo.ID, err)
		}
	}

	f.cats = createStage8StickerSet(t, ctx, s, f.owner.ID, 9401, "Cats", "cats")
	f.dogs = createStage8StickerSet(t, ctx, s, f.owner.ID, 9402, "Dogs", "dogs")
	if _, err := s.q.InsertUserCreatedStickerSetItem(ctx, db.InsertUserCreatedStickerSetItemParams{
		SetID: f.dogs.ID, FileID: f.setDocument.ID, Emoji: "😀", Format: "WEBP", Width: 100, Height: 100,
		ContentSha256: make([]byte, 32),
	}); err != nil {
		t.Fatalf("insert sticker-set item: %v", err)
	}
	for _, setID := range []int64{f.cats.ID, f.dogs.ID} {
		if _, err := s.q.InstallStickerSet(ctx, db.InstallStickerSetParams{UserID: f.owner.ID, SetID: setID}); err != nil {
			t.Fatalf("install sticker set %d: %v", setID, err)
		}
	}
	for _, report := range []struct{ setID, messageID int64 }{{f.dogs.ID, 42}, {f.cats.ID, 43}} {
		if err := s.q.InsertUserStickerSetReport(ctx, db.InsertUserStickerSetReportParams{
			ReporterID: f.viewer.ID, SetID: report.setID, MessagePeerType: 1, MessagePeerID: f.owner.ID,
			MessageID: report.messageID, Reason: "abuse", Comment: "same comment",
		}); err != nil {
			t.Fatalf("insert sticker-set report for %d: %v", report.setID, err)
		}
	}

	for _, edge := range [][2]int64{{f.owner.ID, f.viewer.ID}, {f.owner.ID, f.other.ID}, {f.other.ID, f.owner.ID}} {
		if _, err := s.AddContact(ctx, edge[0], edge[1]); err != nil {
			t.Fatalf("add contact %d -> %d: %v", edge[0], edge[1], err)
		}
	}
	chat, err := s.CreateChat(ctx, f.owner.ID, "shared parity chat", []int64{f.viewer.ID})
	if err != nil {
		t.Fatalf("create shared chat: %v", err)
	}
	setStage8Time(t, ctx, s, "chats", "date", chat.ID, stage8ChatDateMicros)
	setStage8Time(t, ctx, s, "users", "last_seen_at", f.other.ID, stage8LastSeenMicros)
	return f
}

func insertStage8File(t *testing.T, ctx context.Context, s *Store, ownerID, accessHash int64, name string) db.File {
	t.Helper()
	file, err := s.q.InsertFile(ctx, db.InsertFileParams{
		UploaderID: ownerID, AccessHash: accessHash, Size: 2048,
		MimeType: "image/webp", FileName: name,
	})
	if err != nil {
		t.Fatalf("insert file %q: %v", name, err)
	}
	setStage8Time(t, ctx, s, "files", "date", file.ID, 1700000000123456+accessHash)
	return file
}

// setStage8Time pins a timestamp the databases would otherwise stamp from their
// own clocks, so that snapshots can compare it.
func setStage8Time(t *testing.T, ctx context.Context, s *Store, table, column string, id, micros int64) {
	t.Helper()
	query, args := "UPDATE "+table+" SET "+column+" = $1 WHERE id = $2", []any{time.UnixMicro(micros), id}
	if s.isSQLite() {
		query, args = "UPDATE "+table+" SET "+column+" = ?1 WHERE id = ?2", []any{micros, id}
	}
	if _, err := s.pool.Exec(ctx, query, args...); err != nil {
		t.Fatalf("set %s.%s of %d: %v", table, column, id, err)
	}
}

func createStage8StickerSet(t *testing.T, ctx context.Context, s *Store, ownerID, accessHash int64, title, shortName string) db.UserCreatedStickerSet {
	t.Helper()
	set, err := s.q.CreateUserCreatedStickerSet(ctx, db.CreateUserCreatedStickerSetParams{
		AccessHash: accessHash, CreatorID: ownerID, Title: title, ShortName: shortName,
		Kind: "regular", ItemCount: 1,
	})
	if err != nil {
		t.Fatalf("create sticker set %q: %v", shortName, err)
	}
	setStage8Time(t, ctx, s, "user_created_sticker_sets", "created_at", set.ID, 1600000000234567+accessHash)
	return set
}

func stage8WriteQuery(t *testing.T, ctx context.Context, s *Store, fn func(Querier) error) {
	t.Helper()
	tx, err := s.begin(ctx)
	if err != nil {
		t.Fatalf("begin store write: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() //nolint:errcheck // rollback is a no-op after commit
	if err := fn(s.queriesForTx(tx)); err != nil {
		t.Fatalf("run store write query: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit store write: %v", err)
	}
}

func stage8FileSnapshots(files []db.File) []stage8FileSnapshot {
	result := make([]stage8FileSnapshot, 0, len(files))
	for _, file := range files {
		result = append(result, stage8FileSnapshot{
			ID: file.ID, UploaderID: file.UploaderID, AccessHash: file.AccessHash, Size: file.Size,
			MimeType: file.MimeType, FileName: file.FileName, Stored: file.Stored,
			DateMicros:    file.Date.Time.UnixMicro(),
			SubtypeRights: slices.Clone(file.SubtypeRights), MediaKind: file.MediaKind,
			Width: file.Width, Height: file.Height, ContentSHA256: slices.Clone(file.ContentSha256),
		})
	}
	return result
}

func stage8StickerFileSnapshots(files []db.StickerFilesForOwnerRow) []stage8StickerFileSnapshot {
	result := make([]stage8StickerFileSnapshot, 0, len(files))
	for _, file := range files {
		result = append(result, stage8StickerFileSnapshot{
			ID: file.ID, UploaderID: file.UploaderID, AccessHash: file.AccessHash, Size: file.Size,
			MimeType: file.MimeType, FileName: file.FileName, Stored: file.Stored,
			DateMicros:    file.Date.Time.UnixMicro(),
			SubtypeRights: slices.Clone(file.SubtypeRights), MediaKind: file.MediaKind,
			Width: file.Width, Height: file.Height,
		})
	}
	return result
}

// stage8StickerRequest asks for two free documents in reverse id order, one of
// them twice, followed by a document that is already in a set.
func stage8StickerRequest(f stage8Fixture) (ids, hashes, want []int64) {
	for _, file := range []db.File{f.laterDocument, f.freeDocument, f.laterDocument, f.setDocument} {
		ids = append(ids, file.ID)
		hashes = append(hashes, file.AccessHash)
	}
	return ids, hashes, []int64{f.laterDocument.ID, f.freeDocument.ID, f.laterDocument.ID}
}

func stage8StickerFileIDs(files []stage8StickerFileSnapshot) []int64 {
	ids := make([]int64, len(files))
	for i, file := range files {
		ids[i] = file.ID
	}
	return ids
}

func stage8ProfilePhotoSnapshots(rows []db.ProfilePhotosByOwnerRow) []stage8ProfilePhotoSnapshot {
	result := make([]stage8ProfilePhotoSnapshot, 0, len(rows))
	for _, row := range rows {
		result = append(result, stage8ProfilePhotoSnapshot{
			HasPhoto: row.HasPhoto, ID: row.ID, UploaderID: row.UploaderID, AccessHash: row.AccessHash,
			Size: row.Size, MimeType: row.MimeType, FileName: row.FileName, Stored: row.Stored,
			DateMicros:    row.Date.Time.UnixMicro(),
			SubtypeRights: slices.Clone(row.SubtypeRights), MediaKind: row.MediaKind,
			Width: row.Width, Height: row.Height, DerivativeFileID: row.DerivativeFileID,
			MWidth: row.MWidth, MHeight: row.MHeight, MSize: row.MSize,
			Stripped: slices.Clone(row.Stripped), Total: row.Total,
		})
	}
	return result
}

func TestSQLiteStage8QueriesMatchPostgres(t *testing.T) {
	pgtest.SkipSQLiteParity(t)
	t.Parallel()
	ctx, postgres, sqliteStore, sqlitePath, setSQLiteStore := openStage8ParityPair(t)
	postgresFixture := seedStage8Fixture(t, ctx, postgres, "+1555991")
	sqliteFixture := seedStage8Fixture(t, ctx, sqliteStore, "+1555991")
	if postgresFixture.owner.ID != sqliteFixture.owner.ID || postgresFixture.currentPhoto.ID != sqliteFixture.currentPhoto.ID || postgresFixture.cats.ID != sqliteFixture.cats.ID {
		t.Fatalf("parity fixture identities differ: Postgres owner/file/set %d/%d/%d, SQLite %d/%d/%d",
			postgresFixture.owner.ID, postgresFixture.currentPhoto.ID, postgresFixture.cats.ID,
			sqliteFixture.owner.ID, sqliteFixture.currentPhoto.ID, sqliteFixture.cats.ID)
	}
	f := postgresFixture
	sf := sqliteFixture

	t.Run("MarkPhotoFileStored", func(t *testing.T) {
		mark := func(s *Store, fixture stage8Fixture) []int64 {
			var counts []int64
			stage8WriteQuery(t, ctx, s, func(q Querier) error {
				width, height := int32(320), int32(240)
				for _, id := range []int64{fixture.markPhoto.ID, fixture.markPhoto.ID, fixture.currentPhoto.ID} {
					count, err := q.MarkPhotoFileStored(ctx, db.MarkPhotoFileStoredParams{
						ID: id, Width: &width, Height: &height, ContentSha256: bytesOf(32, 0x49),
					})
					if err != nil {
						return err
					}
					counts = append(counts, count)
				}
				return nil
			})
			return counts
		}
		postgresCounts := mark(postgres, f)
		sqliteCounts := mark(sqliteStore, sf)
		if !reflect.DeepEqual(postgresCounts, sqliteCounts) || !reflect.DeepEqual(postgresCounts, []int64{1, 0, 0}) {
			t.Fatalf("photo-store affected rows: Postgres %v, SQLite %v, want [1 0 0]", postgresCounts, sqliteCounts)
		}
		postgresFiles, err := postgres.q.FilesByIDs(ctx, []int64{f.oldPhoto.ID, f.currentPhoto.ID, f.otherPhoto.ID, f.markPhoto.ID})
		if err != nil {
			t.Fatalf("read Postgres photo rows: %v", err)
		}
		sqliteFiles, err := sqliteStore.q.FilesByIDs(ctx, []int64{sf.oldPhoto.ID, sf.currentPhoto.ID, sf.otherPhoto.ID, sf.markPhoto.ID})
		if err != nil {
			t.Fatalf("read SQLite photo rows: %v", err)
		}
		byID := func(a, b db.File) int { return cmp.Compare(a.ID, b.ID) }
		slices.SortFunc(postgresFiles, byID)
		slices.SortFunc(sqliteFiles, byID)
		if !reflect.DeepEqual(stage8FileSnapshots(postgresFiles), stage8FileSnapshots(sqliteFiles)) {
			t.Fatalf("stored photo rows differ: Postgres %+v, SQLite %+v", stage8FileSnapshots(postgresFiles), stage8FileSnapshots(sqliteFiles))
		}
	})

	t.Run("AlbumPhotoFilesForUpload", func(t *testing.T) {
		notBefore := pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}
		for _, pair := range []struct {
			name string
			ids  []int64
			hash []int64
		}{{name: "empty"}, {name: "duplicates", ids: []int64{f.currentPhoto.ID, f.oldPhoto.ID, f.currentPhoto.ID}, hash: []int64{f.currentPhoto.AccessHash, f.oldPhoto.AccessHash, f.currentPhoto.AccessHash}}} {
			t.Run(pair.name, func(t *testing.T) {
				arg := db.AlbumPhotoFilesForUploadParams{FileIds: pair.ids, AccessHashes: pair.hash, OwnerID: f.owner.ID, NotBefore: notBefore}
				postgresRows, err := postgres.q.AlbumPhotoFilesForUpload(ctx, arg)
				if err != nil {
					t.Fatalf("read Postgres album files: %v", err)
				}
				sqliteRows, err := sqliteStore.q.AlbumPhotoFilesForUpload(ctx, arg)
				if err != nil {
					t.Fatalf("read SQLite album files: %v", err)
				}
				if !reflect.DeepEqual(stage8FileSnapshots(postgresRows), stage8FileSnapshots(sqliteRows)) {
					t.Fatalf("album file rows differ: Postgres %+v, SQLite %+v", stage8FileSnapshots(postgresRows), stage8FileSnapshots(sqliteRows))
				}
				if pair.name == "duplicates" {
					var got []int64
					for _, row := range postgresRows {
						got = append(got, row.ID)
					}
					if want := []int64{f.oldPhoto.ID, f.currentPhoto.ID, f.currentPhoto.ID}; !slices.Equal(got, want) {
						t.Fatalf("Postgres duplicate album references returned %v, want %v", got, want)
					}
				}
			})
		}
	})

	t.Run("ConsumeUploadGrants", func(t *testing.T) {
		notBefore := pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true}
		consume := func(s *Store, empty bool) []db.ConsumeUploadGrantsRow {
			var result []db.ConsumeUploadGrantsRow
			stage8WriteQuery(t, ctx, s, func(q Querier) error {
				ids, hashes := []int64{f.currentPhoto.ID, f.oldPhoto.ID, f.currentPhoto.ID}, []int64{f.currentPhoto.AccessHash, f.oldPhoto.AccessHash, f.currentPhoto.AccessHash}
				if empty {
					ids, hashes = []int64{}, []int64{}
				}
				var err error
				result, err = q.ConsumeUploadGrants(ctx, db.ConsumeUploadGrantsParams{FileIds: ids, AccessHashes: hashes, OwnerID: f.owner.ID, NotBefore: notBefore})
				return err
			})
			return result
		}
		for _, empty := range []bool{true, false} {
			postgresRows := consume(postgres, empty)
			sqliteRows := consume(sqliteStore, empty)
			normalize := func(rows []db.ConsumeUploadGrantsRow) []db.ConsumeUploadGrantsRow {
				result := append([]db.ConsumeUploadGrantsRow{}, rows...)
				sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
				return result
			}
			if !reflect.DeepEqual(normalize(postgresRows), normalize(sqliteRows)) {
				t.Fatalf("consumed grant rows differ for empty=%v: Postgres %+v, SQLite %+v", empty, postgresRows, sqliteRows)
			}
			if !empty && len(postgresRows) != 2 {
				t.Fatalf("Postgres consumed %d grants for duplicate references, want 2 distinct grants", len(postgresRows))
			}
		}
		postgresAgain := consume(postgres, false)
		sqliteAgain := consume(sqliteStore, false)
		if len(postgresAgain) != 0 || len(sqliteAgain) != 0 {
			t.Fatalf("consuming grants twice returned Postgres %v and SQLite %v, want no rows", postgresAgain, sqliteAgain)
		}
	})

	t.Run("UpsertUploadPart", func(t *testing.T) {
		write := func(s *Store) []string {
			results := make([]string, 0, 3)
			stage8WriteQuery(t, ctx, s, func(q Querier) error {
				for _, arg := range []db.UpsertUploadPartParams{
					{UserID: f.owner.ID, FileID: 771, PartIndex: 0, Size: 100, BlobKey: "first-part"},
					{UserID: f.owner.ID, FileID: 771, PartIndex: 0, Size: 120, BlobKey: "second-part"},
					{UserID: f.owner.ID, FileID: 771, PartIndex: 0, Size: 120, BlobKey: "second-part"},
				} {
					key, err := q.UpsertUploadPart(ctx, arg)
					if err != nil {
						return err
					}
					results = append(results, key)
				}
				return nil
			})
			return results
		}
		postgresKeys := write(postgres)
		sqliteKeys := write(sqliteStore)
		if !reflect.DeepEqual(postgresKeys, sqliteKeys) || !reflect.DeepEqual(postgresKeys, []string{"", "first-part", "second-part"}) {
			t.Fatalf("superseded upload keys: Postgres %q, SQLite %q, want [empty first-part second-part]", postgresKeys, sqliteKeys)
		}
		read := func(s *Store) stage8UploadPartSnapshot {
			query := `SELECT size, blob_key FROM upload_parts WHERE user_id = $1 AND file_id = $2 AND part_index = $3`
			if s.isSQLite() {
				query = `SELECT size, blob_key FROM upload_parts WHERE user_id = ?1 AND file_id = ?2 AND part_index = ?3`
			}
			var result stage8UploadPartSnapshot
			if err := s.pool.QueryRow(ctx, query, f.owner.ID, 771, int32(0)).Scan(&result.Size, &result.BlobKey); err != nil {
				t.Fatalf("read stored upload part: %v", err)
			}
			return result
		}
		if postgresRow, sqliteRow := read(postgres), read(sqliteStore); postgresRow != sqliteRow || postgresRow != (stage8UploadPartSnapshot{Size: 120, BlobKey: "second-part"}) {
			t.Fatalf("stored upload part differs: Postgres %+v, SQLite %+v", postgresRow, sqliteRow)
		}
	})

	t.Run("AllocatedFileIDCeiling", func(t *testing.T) {
		probePostgres := insertStage8File(t, ctx, postgres, f.owner.ID, 9501, "ceiling-probe.webp")
		probeSQLite := insertStage8File(t, ctx, sqliteStore, sf.owner.ID, 9501, "ceiling-probe.webp")
		if probePostgres.ID != probeSQLite.ID {
			t.Fatalf("probe file IDs differ: Postgres %d, SQLite %d", probePostgres.ID, probeSQLite.ID)
		}
		for _, s := range []*Store{postgres, sqliteStore} {
			ceiling, err := s.q.AllocatedFileIDCeiling(ctx)
			if err != nil {
				t.Fatalf("read allocated file ID ceiling: %v", err)
			}
			if ceiling < probePostgres.ID {
				t.Fatalf("allocated file ID ceiling %d is below allocated ID %d", ceiling, probePostgres.ID)
			}
		}
		deleteProbe := func(s *Store) {
			query, args := `DELETE FROM files WHERE id = $1`, []any{probePostgres.ID}
			if s.isSQLite() {
				query = `DELETE FROM files WHERE id = ?1`
			}
			if _, err := s.pool.Exec(ctx, query, args...); err != nil {
				t.Fatalf("delete ceiling probe: %v", err)
			}
			ceiling, err := s.q.AllocatedFileIDCeiling(ctx)
			if err != nil || ceiling < probePostgres.ID {
				t.Fatalf("allocated ceiling after deleting %d = %d, err=%v", probePostgres.ID, ceiling, err)
			}
		}
		deleteProbe(postgres)
		deleteProbe(sqliteStore)
		if err := sqliteStore.Close(); err != nil {
			t.Fatalf("close SQLite store before restart: %v", err)
		}
		var err error
		sqliteStore, err = Open(ctx, "sqlite:"+sqlitePath, pgtest.EncKey(), WithoutBlobStore())
		if err != nil {
			t.Fatalf("reopen SQLite store: %v", err)
		}
		setSQLiteStore(sqliteStore)
		ceiling, err := sqliteStore.q.AllocatedFileIDCeiling(ctx)
		if err != nil || ceiling < probeSQLite.ID {
			t.Fatalf("SQLite ceiling after restart = %d, err=%v; want at least allocated ID %d", ceiling, err, probeSQLite.ID)
		}
		// The probe row is gone, so only the persisted sequence keeps its ID unused.
		nextPostgres := insertStage8File(t, ctx, postgres, f.owner.ID, 9502, "after-restart.webp")
		nextSQLite := insertStage8File(t, ctx, sqliteStore, sf.owner.ID, 9502, "after-restart.webp")
		if nextSQLite.ID <= probeSQLite.ID || nextSQLite.ID != nextPostgres.ID {
			t.Fatalf("file ID after restart: Postgres %d, SQLite %d, want both above deleted ID %d", nextPostgres.ID, nextSQLite.ID, probeSQLite.ID)
		}
	})

	t.Run("LiveProfilePhotosForDeletion", func(t *testing.T) {
		for _, ids := range [][]int64{{}, {f.otherPhoto.ID, f.currentPhoto.ID, f.oldPhoto.ID, f.currentPhoto.ID}} {
			arg := db.LiveProfilePhotosForDeletionParams{UserID: f.owner.ID, FileIds: ids}
			postgresIDs, err := postgres.q.LiveProfilePhotosForDeletion(ctx, arg)
			if err != nil {
				t.Fatalf("read Postgres live profile photos: %v", err)
			}
			sqliteIDs, err := sqliteStore.q.LiveProfilePhotosForDeletion(ctx, arg)
			if err != nil {
				t.Fatalf("read SQLite live profile photos: %v", err)
			}
			if !reflect.DeepEqual(postgresIDs, sqliteIDs) {
				t.Fatalf("live profile photo IDs differ for %v: Postgres %v, SQLite %v", ids, postgresIDs, sqliteIDs)
			}
			if len(ids) > 0 && !reflect.DeepEqual(postgresIDs, []int64{f.currentPhoto.ID, f.oldPhoto.ID}) {
				t.Fatalf("live profile photos = %v, want current and older owner rows only", postgresIDs)
			}
		}
	})

	t.Run("ProfilePhotosByOwner", func(t *testing.T) {
		for _, page := range []struct {
			name          string
			offset, maxID int64
			want          []int64
		}{
			{name: "first page", want: []int64{f.currentPhoto.ID, f.oldPhoto.ID}},
			{name: "exact photo", offset: -1, maxID: f.currentPhoto.ID, want: []int64{f.currentPhoto.ID}},
			{name: "offset", offset: 1, want: []int64{f.oldPhoto.ID}},
		} {
			t.Run(page.name, func(t *testing.T) {
				arg := db.ProfilePhotosByOwnerParams{
					OwnerID: f.owner.ID, ViewerID: f.viewer.ID, PageOffset: page.offset, MaxID: page.maxID, PageLimit: 10,
				}
				postgresRows, err := postgres.q.ProfilePhotosByOwner(ctx, arg)
				if err != nil {
					t.Fatalf("read Postgres profile photo page: %v", err)
				}
				sqliteRows, err := sqliteStore.q.ProfilePhotosByOwner(ctx, arg)
				if err != nil {
					t.Fatalf("read SQLite profile photo page: %v", err)
				}
				if !reflect.DeepEqual(stage8ProfilePhotoSnapshots(postgresRows), stage8ProfilePhotoSnapshots(sqliteRows)) {
					t.Fatalf("profile photo pages differ: Postgres %+v, SQLite %+v", stage8ProfilePhotoSnapshots(postgresRows), stage8ProfilePhotoSnapshots(sqliteRows))
				}
				var got []int64
				for _, row := range postgresRows {
					got = append(got, row.ID)
					if row.Total != 2 {
						t.Fatalf("profile photo total = %d, want 2", row.Total)
					}
				}
				if !slices.Equal(got, page.want) {
					t.Fatalf("profile photo page = %v, want %v", got, page.want)
				}
			})
		}
	})

	t.Run("RemoveProfilePhotoStateEntries", func(t *testing.T) {
		remove := func(s *Store, ids []int64) db.ProfilePhotoState {
			var result db.ProfilePhotoState
			stage8WriteQuery(t, ctx, s, func(q Querier) error {
				var err error
				result, err = q.RemoveProfilePhotoStateEntries(ctx, db.RemoveProfilePhotoStateEntriesParams{UserID: f.owner.ID, FileIds: ids})
				return err
			})
			return result
		}
		postgresEmpty := remove(postgres, []int64{})
		sqliteEmpty := remove(sqliteStore, []int64{})
		if !reflect.DeepEqual(postgresEmpty, sqliteEmpty) || postgresEmpty.MutationRevision != 1 {
			t.Fatalf("empty profile deletion state: Postgres %+v, SQLite %+v", postgresEmpty, sqliteEmpty)
		}
		ids := []int64{f.currentPhoto.ID, f.oldPhoto.ID, f.oldPhoto.ID}
		postgresRemoved := remove(postgres, ids)
		sqliteRemoved := remove(sqliteStore, ids)
		if !reflect.DeepEqual(postgresRemoved, sqliteRemoved) || postgresRemoved.CurrentFileID != nil || postgresRemoved.MutationRevision != 4 {
			t.Fatalf("profile deletion state: Postgres %+v, SQLite %+v, want cleared pointer and revision 4", postgresRemoved, sqliteRemoved)
		}
	})

	t.Run("SetInstalledStickerSetPositions", func(t *testing.T) {
		setPositions := func(s *Store, ids []int64) int64 {
			var count int64
			stage8WriteQuery(t, ctx, s, func(q Querier) error {
				var err error
				count, err = q.SetInstalledStickerSetPositions(ctx, db.SetInstalledStickerSetPositionsParams{UserID: f.owner.ID, SetIds: ids})
				return err
			})
			return count
		}
		if postgresCount, sqliteCount := setPositions(postgres, []int64{}), setPositions(sqliteStore, []int64{}); postgresCount != sqliteCount || postgresCount != 0 {
			t.Fatalf("empty set position update changed Postgres %d rows and SQLite %d", postgresCount, sqliteCount)
		}
		ids := []int64{f.cats.ID, f.dogs.ID, f.cats.ID}
		postgresCount, sqliteCount := setPositions(postgres, ids), setPositions(sqliteStore, ids)
		if postgresCount != sqliteCount {
			t.Fatalf("duplicate set position update changed Postgres %d rows and SQLite %d", postgresCount, sqliteCount)
		}
		readPositions := func(s *Store) [][2]int64 {
			query := `SELECT set_id, COALESCE(sort_position, -1) FROM user_sticker_sets WHERE user_id = $1 ORDER BY set_id`
			if s.isSQLite() {
				query = `SELECT set_id, COALESCE(sort_position, -1) FROM user_sticker_sets WHERE user_id = ?1 ORDER BY set_id`
			}
			rows, err := s.pool.Query(ctx, query, f.owner.ID)
			if err != nil {
				t.Fatalf("read installed sticker positions: %v", err)
			}
			defer rows.Close()
			var result [][2]int64
			for rows.Next() {
				var row [2]int64
				if err := rows.Scan(&row[0], &row[1]); err != nil {
					t.Fatalf("scan installed sticker positions: %v", err)
				}
				result = append(result, row)
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("iterate installed sticker positions: %v", err)
			}
			return result
		}
		postgresPositions, sqlitePositions := readPositions(postgres), readPositions(sqliteStore)
		if !reflect.DeepEqual(postgresPositions, sqlitePositions) {
			t.Fatalf("installed sticker positions differ: Postgres %v, SQLite %v", postgresPositions, sqlitePositions)
		}
	})

	t.Run("ExistingOpenUserStickerSetReportTargets", func(t *testing.T) {
		query := func(s *Store, setIDs, messageIDs []int64) [][2]int64 {
			rows, err := s.q.ExistingOpenUserStickerSetReportTargets(ctx, db.ExistingOpenUserStickerSetReportTargetsParams{
				ReporterID: f.viewer.ID, MessagePeerType: 1, MessagePeerID: f.owner.ID,
				Reason: "abuse", Comment: "same comment", SetIds: setIDs, MessageIds: messageIDs,
			})
			if err != nil {
				t.Fatalf("read open report targets: %v", err)
			}
			result := make([][2]int64, 0, len(rows))
			for _, row := range rows {
				result = append(result, [2]int64{row.SetID, row.MessageID})
			}
			sort.Slice(result, func(i, j int) bool {
				if result[i][0] != result[j][0] {
					return result[i][0] < result[j][0]
				}
				return result[i][1] < result[j][1]
			})
			return result
		}
		if p, s := query(postgres, nil, nil), query(sqliteStore, nil, nil); !reflect.DeepEqual(p, s) || len(p) != 0 {
			t.Fatalf("empty report candidates: Postgres %v, SQLite %v", p, s)
		}
		setIDs := []int64{f.dogs.ID, f.dogs.ID, f.cats.ID}
		messageIDs := []int64{42, 42, 43}
		postgresRows, sqliteRows := query(postgres, setIDs, messageIDs), query(sqliteStore, setIDs, messageIDs)
		if !reflect.DeepEqual(postgresRows, sqliteRows) || len(postgresRows) != 3 {
			t.Fatalf("duplicate report candidates: Postgres %v, SQLite %v, want three matching pairs", postgresRows, sqliteRows)
		}
	})

	t.Run("StickerFilesForOwner", func(t *testing.T) {
		read := func(s *Store, ids, hashes []int64) []stage8StickerFileSnapshot {
			rows, err := s.q.StickerFilesForOwner(ctx, db.StickerFilesForOwnerParams{FileIds: ids, UploaderID: f.owner.ID, AccessHashes: hashes})
			if err != nil {
				t.Fatalf("read sticker files for owner: %v", err)
			}
			converted := make([]db.StickerFilesForOwnerRow, len(rows))
			copy(converted, rows)
			return stage8StickerFileSnapshots(converted)
		}
		ids, hashes, want := stage8StickerRequest(f)
		postgresRows, sqliteRows := read(postgres, ids, hashes), read(sqliteStore, ids, hashes)
		if !reflect.DeepEqual(postgresRows, sqliteRows) || !slices.Equal(stage8StickerFileIDs(postgresRows), want) {
			t.Fatalf("sticker files for owner: Postgres %+v, SQLite %+v, want files %v in request order", postgresRows, sqliteRows, want)
		}
		postgresEmpty, sqliteEmpty := read(postgres, nil, nil), read(sqliteStore, nil, nil)
		if len(postgresEmpty) != 0 || !reflect.DeepEqual(postgresEmpty, sqliteEmpty) {
			t.Fatalf("empty sticker file input: Postgres %+v, SQLite %+v", postgresEmpty, sqliteEmpty)
		}
	})

	t.Run("StickerFilesForUserSet", func(t *testing.T) {
		read := func(s *Store, ids, hashes []int64) []stage8StickerFileSnapshot {
			rows, err := s.q.StickerFilesForUserSet(ctx, db.StickerFilesForUserSetParams{
				FileIds: ids, UploaderID: f.owner.ID, AccessHashes: hashes, SetID: f.cats.ID,
			})
			if err != nil {
				t.Fatalf("read files for user set: %v", err)
			}
			converted := make([]db.StickerFilesForOwnerRow, len(rows))
			for i, row := range rows {
				converted[i] = db.StickerFilesForOwnerRow(row)
			}
			return stage8StickerFileSnapshots(converted)
		}
		if p, s := read(postgres, nil, nil), read(sqliteStore, nil, nil); len(p) != 0 || !reflect.DeepEqual(p, s) {
			t.Fatalf("empty sticker files for set: Postgres %+v, SQLite %+v", p, s)
		}
		ids, hashes, want := stage8StickerRequest(f)
		p, s := read(postgres, ids, hashes), read(sqliteStore, ids, hashes)
		if !reflect.DeepEqual(p, s) || !slices.Equal(stage8StickerFileIDs(p), want) {
			t.Fatalf("sticker files for set: Postgres %+v, SQLite %+v, want files %v in request order", p, s, want)
		}
	})

	t.Run("UserCreatedStickerSetsBySearchCandidates", func(t *testing.T) {
		arg := db.UserCreatedStickerSetsBySearchCandidatesParams{
			SetIds: []int64{f.dogs.ID, f.cats.ID, f.dogs.ID}, AccessHashes: []int64{f.dogs.AccessHash, f.cats.AccessHash, f.dogs.AccessHash},
		}
		read := func(s *Store) []stage8SearchSetSnapshot {
			rows, err := s.q.UserCreatedStickerSetsBySearchCandidates(ctx, arg)
			if err != nil {
				t.Fatalf("read search candidate sets: %v", err)
			}
			result := make([]stage8SearchSetSnapshot, 0, len(rows))
			for _, row := range rows {
				result = append(result, stage8SearchSetSnapshot{
					ID: row.ID, AccessHash: row.AccessHash, CreatorID: row.CreatorID, Title: row.Title,
					ShortName: row.ShortName, Software: row.Software, Kind: row.Kind, TextColor: row.TextColor,
					ItemCount: row.ItemCount, SetHash: row.SetHash, IsLive: row.IsLive,
					CreatedAtMicros: row.CreatedAt.Time.UnixMicro(), DateMicros: row.Date.Time.UnixMicro(),
					ThumbFileID: row.ThumbFileID, ThumbFormat: row.ThumbFormat, ThumbSize: row.ThumbSize,
					ThumbWidth: row.ThumbWidth, ThumbHeight: row.ThumbHeight, ThumbDurationNs: row.ThumbDurationNs,
					ThumbVersion: row.ThumbVersion, ThumbDocumentID: row.ThumbDocumentID,
					Position: row.Position, FileID: row.FileID, ItemAccessHash: row.ItemAccessHash,
					Size: row.Size, Emoji: row.Emoji, Keywords: row.Keywords, Format: row.Format,
					Width: row.Width, Height: row.Height, DurationNs: row.DurationNs, MaskCoords: row.MaskCoords,
				})
			}
			return result
		}
		postgresRows, sqliteRows := read(postgres), read(sqliteStore)
		if !reflect.DeepEqual(postgresRows, sqliteRows) || len(postgresRows) != 2 || postgresRows[0].FileID != f.setDocument.ID {
			t.Fatalf("search candidate results differ: Postgres %+v, SQLite %+v", postgresRows, sqliteRows)
		}
		arg = db.UserCreatedStickerSetsBySearchCandidatesParams{}
		if p, s := read(postgres), read(sqliteStore); len(p) != 0 || !reflect.DeepEqual(p, s) {
			t.Fatalf("empty search candidates: Postgres %+v, SQLite %+v", p, s)
		}
		// Only the dogs set has items, so it alone can show a missing check.
		arg = db.UserCreatedStickerSetsBySearchCandidatesParams{SetIds: []int64{f.dogs.ID}, AccessHashes: []int64{f.dogs.AccessHash + 1}}
		if p, s := read(postgres), read(sqliteStore); len(p) != 0 || len(s) != 0 {
			t.Fatalf("search candidates with a wrong hash: Postgres %+v, SQLite %+v, want none", p, s)
		}
		setLive := func(live bool) {
			for dialect, s := range map[string]*Store{"Postgres": postgres, "SQLite": sqliteStore} {
				query := `UPDATE user_created_sticker_sets SET is_live = $1 WHERE id = $2`
				if s.isSQLite() {
					query = `UPDATE user_created_sticker_sets SET is_live = ?1 WHERE id = ?2`
				}
				if _, err := s.pool.Exec(ctx, query, live, f.dogs.ID); err != nil {
					t.Fatalf("set %s sticker set liveness: %v", dialect, err)
				}
			}
		}
		setLive(false)
		defer setLive(true)
		arg.AccessHashes = []int64{f.dogs.AccessHash}
		if p, s := read(postgres), read(sqliteStore); len(p) != 0 || len(s) != 0 {
			t.Fatalf("search candidates for a deactivated set: Postgres %+v, SQLite %+v, want none", p, s)
		}
	})

	t.Run("UserStickerSetOccupiedShortNames", func(t *testing.T) {
		read := func(s *Store, names []string) []string {
			rows, err := s.q.UserStickerSetOccupiedShortNames(ctx, names)
			if err != nil {
				t.Fatalf("read occupied sticker names: %v", err)
			}
			sort.Strings(rows)
			return rows
		}
		if p, s := read(postgres, nil), read(sqliteStore, nil); !reflect.DeepEqual(p, s) || len(p) != 0 {
			t.Fatalf("empty occupied names: Postgres %v, SQLite %v", p, s)
		}
		names := []string{"cats", "cats", "dogs", "missing"}
		if p, s := read(postgres, names), read(sqliteStore, names); !reflect.DeepEqual(p, s) || !reflect.DeepEqual(p, []string{"cats", "dogs"}) {
			t.Fatalf("occupied names: Postgres %v, SQLite %v, want cats and dogs", p, s)
		}
	})

	t.Run("CommonChatsForUsers", func(t *testing.T) {
		read := func(s *Store, maxID int64) []db.CommonChatsForUsersRow {
			rows, err := s.q.CommonChatsForUsers(ctx, db.CommonChatsForUsersParams{
				ViewerID: f.owner.ID, TargetID: f.viewer.ID, MaxID: maxID, Lim: 20,
			})
			if err != nil {
				t.Fatalf("read common chats: %v", err)
			}
			return rows
		}
		snapshot := func(rows []db.CommonChatsForUsersRow) [][12]any {
			result := make([][12]any, 0, len(rows))
			for _, row := range rows {
				result = append(result, [12]any{row.ID, row.PeerType, row.Title, row.CreatorID, row.Version, row.DefaultBannedRights, row.ParticipantCount, row.Username, row.MemberRole, row.TotalCount, row.Date.Valid, row.Date.Time.UnixMicro()})
			}
			return result
		}
		postgresRows, sqliteRows := read(postgres, 0), read(sqliteStore, 0)
		if !reflect.DeepEqual(snapshot(postgresRows), snapshot(sqliteRows)) {
			t.Fatalf("common chats differ: Postgres %+v, SQLite %+v", postgresRows, sqliteRows)
		}
		// The shared chat, then the count row the query always appends.
		if len(postgresRows) != 2 || postgresRows[0].ID == 0 || postgresRows[0].TotalCount != 1 ||
			postgresRows[1].ID != 0 || postgresRows[1].DefaultBannedRights != nil {
			t.Fatalf("common chats = %#v, want the shared chat and a count row with no rights", snapshot(postgresRows))
		}
		if got := postgresRows[0].Date.Time.UnixMicro(); got != stage8ChatDateMicros {
			t.Fatalf("shared chat date = %d, want %d", got, stage8ChatDateMicros)
		}
		// A page past the last chat returns only the count row.
		postgresCount, sqliteCount := read(postgres, postgresRows[0].ID), read(sqliteStore, postgresRows[0].ID)
		if !reflect.DeepEqual(snapshot(postgresCount), snapshot(sqliteCount)) {
			t.Fatalf("common chats count rows differ: Postgres %#v, SQLite %#v", snapshot(postgresCount), snapshot(sqliteCount))
		}
		if len(postgresCount) != 1 || postgresCount[0].ID != 0 || postgresCount[0].TotalCount != 1 || postgresCount[0].DefaultBannedRights != nil {
			t.Fatalf("common chats count row = %#v, want total 1 with no rights", postgresCount)
		}
	})

	t.Run("ContactsWithUsers", func(t *testing.T) {
		read := func(s *Store) []stage8ContactSnapshot {
			rows, err := s.q.ContactsWithUsers(ctx, f.owner.ID)
			if err != nil {
				t.Fatalf("read contacts with users: %v", err)
			}
			result := make([]stage8ContactSnapshot, 0, len(rows))
			for _, row := range rows {
				result = append(result, stage8ContactSnapshot{
					ContactID: row.ContactID, Mutual: row.Mutual, Total: row.Total,
					FirstName: row.FirstName, LastName: row.LastName, IsOnline: row.IsOnline,
					LastSeenValid:  row.LastSeenAt.Valid,
					LastSeenMicros: row.LastSeenAt.Time.UnixMicro(), Username: row.Username, Kind: row.Kind,
					EmojiStatusDocumentID: row.EmojiStatusDocumentID, PhotoFileID: row.PhotoFileID,
				})
			}
			sort.Slice(result, func(i, j int) bool { return result[i].ContactID < result[j].ContactID })
			return result
		}
		postgresRows, sqliteRows := read(postgres), read(sqliteStore)
		if !reflect.DeepEqual(postgresRows, sqliteRows) || len(postgresRows) != 2 {
			t.Fatalf("contact rows differ: Postgres %+v, SQLite %+v", postgresRows, sqliteRows)
		}
		for _, row := range postgresRows {
			if row.ContactID == f.other.ID && (!row.Mutual || row.PhotoFileID == nil || *row.PhotoFileID != f.otherPhoto.ID) {
				t.Fatalf("other contact row = %+v, want mutual with its current photo", row)
			}
			if row.ContactID == f.other.ID && (!row.LastSeenValid || row.LastSeenMicros != stage8LastSeenMicros) {
				t.Fatalf("other contact last seen = %+v, want %d", row, stage8LastSeenMicros)
			}
		}
	})

	t.Run("BlockedViewerPhotos", func(t *testing.T) {
		block := func(s *Store, blockerID, blockedID int64) {
			if _, err := s.BlockUser(ctx, blockerID, blockedID); err != nil {
				t.Fatalf("block %d -> %d: %v", blockerID, blockedID, err)
			}
		}
		for dialect, s := range map[string]*Store{"Postgres": postgres, "SQLite": sqliteStore} {
			read := func() (contactPhoto *int64, photos []db.ProfilePhotosByOwnerRow) {
				rows, err := s.q.ContactsWithUsers(ctx, f.owner.ID)
				if err != nil {
					t.Fatalf("read %s contacts with users: %v", dialect, err)
				}
				i := slices.IndexFunc(rows, func(row db.ContactsWithUsersRow) bool { return row.ContactID == f.other.ID })
				if i < 0 {
					t.Fatalf("%s contacts omitted user %d: %+v", dialect, f.other.ID, rows)
				}
				photos, err = s.q.ProfilePhotosByOwner(ctx, db.ProfilePhotosByOwnerParams{
					OwnerID: f.other.ID, ViewerID: f.owner.ID, PageLimit: 10,
				})
				if err != nil {
					t.Fatalf("read %s profile photos: %v", dialect, err)
				}
				return rows[i].PhotoFileID, photos
			}

			// The viewer blocking a contact does not hide that contact's photos.
			block(s, f.owner.ID, f.other.ID)
			contactPhoto, photos := read()
			if contactPhoto == nil || *contactPhoto != f.otherPhoto.ID || len(photos) != 1 || photos[0].ID != f.otherPhoto.ID {
				t.Fatalf("%s photos after the viewer's block = %v, %+v, want photo %d", dialect, contactPhoto, photos, f.otherPhoto.ID)
			}

			block(s, f.other.ID, f.owner.ID)
			contactPhoto, photos = read()
			if contactPhoto != nil || len(photos) != 1 || photos[0].HasPhoto || photos[0].ID != 0 || photos[0].Total != 0 {
				t.Fatalf("%s photos after the owner's block = %v, %+v, want no photo identity or count", dialect, contactPhoto, photos)
			}
		}
	})

	t.Run("DeleteProfilePhotos", func(t *testing.T) {
		for dialect, s := range map[string]*Store{"Postgres": postgres, "SQLite": sqliteStore} {
			// A loaded runner can exceed the production lock wait; busy means nothing was written.
			var deleted []int64
			var err error
			for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				deleted, err = s.DeleteProfilePhotos(ctx, f.other.ID, []int64{f.oldPhoto.ID, f.otherPhoto.ID})
				if !errors.Is(err, ErrProfilePhotoBusy) || time.Now().After(deadline) {
					break
				}
			}
			if err != nil || !slices.Equal(deleted, []int64{f.otherPhoto.ID}) {
				t.Fatalf("%s deleted photos = %v, err=%v, want only own photo %d", dialect, deleted, err, f.otherPhoto.ID)
			}
			var state db.ProfilePhotoState
			stage8WriteQuery(t, ctx, s, func(q Querier) error {
				var err error
				state, err = q.LockProfilePhotoState(ctx, f.other.ID)
				return err
			})
			if state.CurrentFileID != nil {
				t.Fatalf("%s current photo after deletion = %d, want none", dialect, *state.CurrentFileID)
			}
			kept, err := s.q.LiveProfilePhotosForDeletion(ctx, db.LiveProfilePhotosForDeletionParams{
				UserID: f.owner.ID, FileIds: []int64{f.oldPhoto.ID, f.currentPhoto.ID},
			})
			if err != nil || !slices.Equal(kept, []int64{f.oldPhoto.ID, f.currentPhoto.ID}) {
				t.Fatalf("%s other owner's gallery = %v, err=%v, want both photos", dialect, kept, err)
			}
		}
	})

	t.Run("StickerFilesRefuseForeignFiles", func(t *testing.T) {
		for dialect, s := range map[string]*Store{"Postgres": postgres, "SQLite": sqliteStore} {
			for name, ref := range map[string]struct{ uploaderID, accessHash int64 }{
				"another account": {f.viewer.ID, f.freeDocument.AccessHash},
				"wrong hash":      {f.owner.ID, f.freeDocument.AccessHash + 1},
			} {
				ids, hashes := []int64{f.freeDocument.ID}, []int64{ref.accessHash}
				owned, err := s.q.StickerFilesForOwner(ctx, db.StickerFilesForOwnerParams{
					FileIds: ids, UploaderID: ref.uploaderID, AccessHashes: hashes,
				})
				if err != nil || len(owned) != 0 {
					t.Fatalf("%s sticker files for owner with %s = %+v, err=%v, want none", dialect, name, owned, err)
				}
				forSet, err := s.q.StickerFilesForUserSet(ctx, db.StickerFilesForUserSetParams{
					FileIds: ids, UploaderID: ref.uploaderID, AccessHashes: hashes, SetID: f.cats.ID,
				})
				if err != nil || len(forSet) != 0 {
					t.Fatalf("%s sticker files for set with %s = %+v, err=%v, want none", dialect, name, forSet, err)
				}
			}
		}
	})

	// Runs last: it tombstones fixture users in both databases.
	t.Run("DeletedUsers", func(t *testing.T) {
		for dialect, s := range map[string]*Store{"Postgres": postgres, "SQLite": sqliteStore} {
			rows, err := s.q.ProfilePhotosByOwner(ctx, db.ProfilePhotosByOwnerParams{OwnerID: f.owner.ID, ViewerID: f.viewer.ID, PageLimit: 10})
			if err != nil || len(rows) == 0 || !rows[0].HasPhoto {
				t.Fatalf("%s owner gallery before deletion = %+v, err=%v, want a photo", dialect, rows, err)
			}
		}
		if _, err := postgres.pool.Exec(ctx, "UPDATE users SET deleted_at = to_timestamp(1700000000) WHERE id = $1", f.viewer.ID); err != nil {
			t.Fatalf("tombstone Postgres viewer: %v", err)
		}
		if _, err := sqliteStore.pool.Exec(ctx, "UPDATE users SET deleted_at = 1700000000000000 WHERE id = ?1", f.viewer.ID); err != nil {
			t.Fatalf("tombstone SQLite viewer: %v", err)
		}
		for _, arg := range []db.CommonChatsForUsersParams{
			{ViewerID: f.owner.ID, TargetID: f.viewer.ID, Lim: 20},
			{ViewerID: f.viewer.ID, TargetID: f.owner.ID, Lim: 20},
		} {
			for dialect, s := range map[string]*Store{"Postgres": postgres, "SQLite": sqliteStore} {
				rows, err := s.q.CommonChatsForUsers(ctx, arg)
				if err != nil {
					t.Fatalf("read %s common chats: %v", dialect, err)
				}
				if len(rows) != 1 || rows[0].ID != 0 || rows[0].TotalCount != 0 {
					t.Fatalf("%s common chats with a deleted user = %+v, want only the empty total row", dialect, rows)
				}
			}
		}
		read := func(s *Store) map[int64]int64 {
			rows, err := s.q.ContactsWithUsers(ctx, f.owner.ID)
			if err != nil {
				t.Fatalf("read contacts with users: %v", err)
			}
			deleted := make(map[int64]int64, len(rows))
			for _, row := range rows {
				if row.DeletedAt.Valid {
					deleted[row.ContactID] = row.DeletedAt.Time.Unix()
				}
			}
			return deleted
		}
		want := map[int64]int64{f.viewer.ID: 1700000000}
		if p, s := read(postgres), read(sqliteStore); !reflect.DeepEqual(p, want) || !reflect.DeepEqual(s, want) {
			t.Fatalf("deleted contacts: Postgres %v, SQLite %v, want %v", p, s, want)
		}

		if _, err := postgres.pool.Exec(ctx, "UPDATE users SET deleted_at = to_timestamp(1700000000) WHERE id = $1", f.owner.ID); err != nil {
			t.Fatalf("tombstone Postgres owner: %v", err)
		}
		if _, err := sqliteStore.pool.Exec(ctx, "UPDATE users SET deleted_at = 1700000000000000 WHERE id = ?1", f.owner.ID); err != nil {
			t.Fatalf("tombstone SQLite owner: %v", err)
		}
		photos := func(s *Store) []stage8ProfilePhotoSnapshot {
			rows, err := s.q.ProfilePhotosByOwner(ctx, db.ProfilePhotosByOwnerParams{OwnerID: f.owner.ID, ViewerID: f.viewer.ID, PageLimit: 10})
			if err != nil {
				t.Fatalf("read deleted owner's photos: %v", err)
			}
			return stage8ProfilePhotoSnapshots(rows)
		}
		if p, s := photos(postgres), photos(sqliteStore); !reflect.DeepEqual(p, s) {
			t.Fatalf("deleted owner's photos differ: Postgres %+v, SQLite %+v", p, s)
		}
	})
}

func bytesOf(length int, value byte) []byte {
	result := make([]byte, length)
	for i := range result {
		result[i] = value
	}
	return result
}
