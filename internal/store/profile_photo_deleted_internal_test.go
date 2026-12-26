package store

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/pgtest"
)

// Every read of a profile photo stops at a deleted account or a file that is not
// a photo, and the photos that come with UsersByIDForViewer and ContactsWithUsers
// are the ones CurrentProfilePhotoIDsForViewer gives. Runs on both dialects.
func TestProfilePhotoReadsFollowViewerAndDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("create blob store: %v", err)
	}
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), WithBlobStore(blobs))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	owner, err := s.CreateUser(ctx, "+15551564320")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	viewer, err := s.CreateUser(ctx, "+15551564321")
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}
	file, _, err := s.AllocateAndCompletePhotoFileWithDerivatives(ctx, owner.ID, 4, "image/jpeg", "avatar.jpg", 1<<30,
		func(File) (PhotoAssembly, error) {
			return PhotoAssembly{
				Dimensions:  PhotoDimensions{Width: 640, Height: 480},
				Derivatives: &PhotoDerivativeInput{MWidth: 320, MHeight: 240, MBytes: []byte("m"), Stripped: []byte{1, 1, 1}},
			}, nil
		})
	if err != nil {
		t.Fatalf("assemble photo: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO user_photos (user_id, file_id, client_file_id) VALUES ($1, $2, $3)`,
		owner.ID, file.ID, file.ID); err != nil {
		t.Fatalf("add gallery entry: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO profile_photo_state (user_id, current_file_id, mutation_revision) VALUES ($1, $2, 1)`,
		owner.ID, file.ID); err != nil {
		t.Fatalf("select photo: %v", err)
	}

	// The contact page carries the photo too, and it lists deleted contacts.
	if _, err := s.AddContact(ctx, viewer.ID, owner.ID); err != nil {
		t.Fatalf("add contact: %v", err)
	}

	check := func(state string, visible bool) {
		t.Helper()
		want := map[int64]int64{}
		if visible {
			want[owner.ID] = file.ID
		}
		current, err := s.CurrentProfilePhotoIDsForViewer(ctx, []int64{owner.ID, viewer.ID}, viewer.ID)
		if err != nil {
			t.Fatalf("%s: current photo ids: %v", state, err)
		}
		if !maps.Equal(current, want) {
			t.Errorf("%s: current photo ids = %v, want %v", state, current, want)
		}
		users, err := s.UsersByIDForViewer(ctx, []int64{owner.ID, viewer.ID}, viewer.ID)
		if err != nil {
			t.Fatalf("%s: users with photos: %v", state, err)
		}
		withUsers := map[int64]int64{}
		for id, user := range users {
			if user.ProfilePhotoID != 0 {
				withUsers[id] = user.ProfilePhotoID
			}
		}
		if len(users) != 2 || !maps.Equal(withUsers, want) {
			t.Errorf("%s: users = %d with photos %v, want 2 with %v", state, len(users), withUsers, want)
		}

		contacts, _, err := s.ContactsWithUsers(ctx, viewer.ID)
		if err != nil {
			t.Fatalf("%s: contacts with users: %v", state, err)
		}
		if len(contacts) != 1 || contacts[0].PhotoID != want[owner.ID] {
			t.Errorf("%s: contacts = %+v, want one with photo %d", state, contacts, want[owner.ID])
		}

		reads := map[string]error{}
		_, reads["gallery download"] = s.ProfilePhotoForDownload(ctx, owner.ID, file.ID, viewer.ID)
		_, reads["current download"] = s.CurrentProfilePhotoForDownload(ctx, owner.ID, file.ID, viewer.ID)
		_, reads["smaller size"] = s.ProfilePhotoDerivativeForDownload(ctx, owner.ID, file.ID, viewer.ID)
		_, reads["smaller size bytes"] = s.ProfilePhotoDerivativeChunkForDownload(ctx, owner.ID, file.ID, viewer.ID, 0, 1)
		for name, err := range reads {
			if visible && err != nil {
				t.Errorf("%s: %s: %v", state, name, err)
			}
			if !visible && !errors.Is(err, ErrFileNotFound) {
				t.Errorf("%s: %s error = %v, want ErrFileNotFound", state, name, err)
			}
		}

		listed, total, err := s.ProfilePhotosForOwner(ctx, owner.ID, viewer.ID, 0, 0, 10)
		if err != nil {
			t.Fatalf("%s: list photos: %v", state, err)
		}
		if len(listed) != len(want) || total != int64(len(want)) {
			t.Errorf("%s: listed %d of %d photos, want %d", state, len(listed), total, len(want))
		}
	}

	check("visible", true)
	if _, err := s.BlockUser(ctx, owner.ID, viewer.ID); err != nil {
		t.Fatalf("block viewer: %v", err)
	}
	check("blocked", false)
	if _, err := s.UnblockUser(ctx, owner.ID, viewer.ID); err != nil {
		t.Fatalf("unblock viewer: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE users SET deleted_at = $1 WHERE id = $2`, time.Now().UTC(), owner.ID); err != nil {
		t.Fatalf("mark owner deleted: %v", err)
	}
	check("deleted", false)
	if _, err := s.pool.Exec(ctx, `UPDATE users SET deleted_at = NULL WHERE id = $1`, owner.ID); err != nil {
		t.Fatalf("restore owner: %v", err)
	}
	check("restored", true)
	// The schema admits no unstored photo, so the media kind is what a current
	// file can fail on.
	if _, err := s.pool.Exec(ctx,
		`UPDATE files SET media_kind = 'document', width = NULL, height = NULL, subtype_rights = NULL WHERE id = $1`,
		file.ID); err != nil {
		t.Fatalf("turn the file into a document: %v", err)
	}
	check("not a photo", false)
}
