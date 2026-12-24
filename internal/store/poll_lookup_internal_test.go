package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

type pollLookupRecorder struct {
	Querier

	comparisons int64
	locked      []int64
	lockQueries int
}

func (q *pollLookupRecorder) PollIDsForMessageCopies(ctx context.Context, arg db.PollIDsForMessageCopiesParams) ([]int64, error) {
	q.comparisons += int64(len(arg.OwnerIds)) * int64(len(arg.LocalIds))
	return q.Querier.PollIDsForMessageCopies(ctx, arg)
}

func (q *pollLookupRecorder) PollsByIDsForUpdate(ctx context.Context, ids []int64) ([]int64, error) {
	q.lockQueries++
	locked, err := q.Querier.PollsByIDsForUpdate(ctx, ids)
	q.locked = append(q.locked, locked...)
	return locked, err
}

// Erasing an account locks every poll in its history while holding the owner
// lock, so the locks must not cost one round trip each.
func TestPollLocksTakeOneQuery(t *testing.T) {
	t.Parallel()
	s, err := Open(t.Context(), pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()
	owner, err := s.CreateUser(ctx, "+15551509172")
	if err != nil {
		t.Fatal(err)
	}
	const polls = 3
	refs := make([]messageCopyRef, 0, polls)
	want := make([]int64, 0, polls)
	for i := range int64(polls) {
		msg, _, _, _, err := s.SendMessage(ctx, owner.ID, owner.ID, "poll", i+1, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		poll, _, err := s.CreatePoll(ctx, owner.ID, PollMessageRef{PeerType: PeerTypeUser, PeerID: owner.ID, LocalID: msg.LocalID}, PollDraft{
			Question: []byte("Choose one"),
			Answers:  []PollAnswer{{Option: []byte("a"), Text: []byte("A")}, {Option: []byte("b"), Text: []byte("B")}},
		})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, poll.ID)
		refs = append(refs, messageCopyRef{ownerID: owner.ID, localID: msg.LocalID})
	}
	slices.Sort(want)
	slices.Reverse(refs)

	tx, err := s.begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if err := lockOwners(ctx, tx, owner.ID); err != nil {
		t.Fatal(err)
	}
	q := &pollLookupRecorder{Querier: s.queriesForTx(tx)}
	if err := s.lockPollsForDeletedMessageCopies(ctx, q, refs); err != nil {
		t.Fatal(err)
	}
	if q.lockQueries != 1 || !slices.Equal(q.locked, want) {
		t.Errorf("locked %v in %d queries, want %v in 1", q.locked, q.lockQueries, want)
	}
}

// A full basic chat with 250 messages has 50,000 copies. A nested scan of
// both ID arrays does 2.5 billion comparisons while holding the writer.
func TestSQLiteLargeChatPollLookup(t *testing.T) {
	t.Parallel()
	s, err := Open(t.Context(), pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if !s.isSQLite() {
		t.Skip("SQLite writer cost")
	}
	ctx := t.Context()
	owner, err := s.CreateUser(ctx, "+15551509171")
	if err != nil {
		t.Fatal(err)
	}
	msg, _, _, duplicate, err := s.SendMessage(ctx, owner.ID, owner.ID, "poll", 1, 0, 0)
	if err != nil || duplicate {
		t.Fatalf("seed poll message: duplicate=%v err=%v", duplicate, err)
	}
	poll, _, err := s.CreatePoll(ctx, owner.ID, PollMessageRef{PeerType: PeerTypeUser, PeerID: owner.ID, LocalID: msg.LocalID}, PollDraft{
		Question: []byte("Choose one"),
		Answers:  []PollAnswer{{Option: []byte("a"), Text: []byte("A")}, {Option: []byte("b"), Text: []byte("B")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	refs := make([]messageCopyRef, 250*maxChatParticipants)
	for i := range refs {
		refs[i] = messageCopyRef{ownerID: int64(i%maxChatParticipants + 1), localID: int64(i/maxChatParticipants + 1)}
	}
	if err := lockOwners(ctx, tx, owner.ID); err != nil {
		t.Fatal(err)
	}
	var small int64
	for _, size := range []int{5000, len(refs)} {
		// The same poll in the first and final batch must lock only once.
		refs[0] = messageCopyRef{ownerID: owner.ID, localID: msg.LocalID}
		refs[size-1] = refs[0]
		q := &pollLookupRecorder{Querier: s.queriesForTx(tx)}
		start := time.Now()
		if err := s.lockPollsForDeletedMessageCopies(t.Context(), q, refs[:size]); err != nil {
			t.Fatalf("poll lookup for %d copies: %v", size, err)
		}
		if !slices.Equal(q.locked, []int64{poll.ID}) {
			t.Errorf("locked polls = %v, want [%d]", q.locked, poll.ID)
		}
		t.Logf("%d copies in %s, at most %d pair comparisons", size, time.Since(start), q.comparisons)
		if small == 0 {
			small = q.comparisons
		} else if q.comparisons > 11*small {
			t.Errorf("10x copies raised pair comparison bound from %d to %d", small, q.comparisons)
		}
	}
}

type postingLockRecorder struct {
	Querier

	comparisons int64
}

func (q *postingLockRecorder) LockMessageCopiesForSearchPostings(
	ctx context.Context, arg db.LockMessageCopiesForSearchPostingsParams,
) ([]db.LockMessageCopiesForSearchPostingsRow, error) {
	q.comparisons += int64(len(arg.OwnerIds)) * int64(len(arg.LocalIds))
	return nil, nil
}

// Erasing an account locks its whole history at once. SQLite has no row or
// bucket locks to take, so a nested scan of the two ID arrays would hold the
// only writer for nothing.
func TestSQLiteSearchPostingLockSkipsHistoryScan(t *testing.T) {
	t.Parallel()
	s, err := Open(t.Context(), pgtest.DSN(t), pgtest.EncKey(), WithoutBlobStore())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if !s.isSQLite() {
		t.Skip("SQLite writer cost")
	}
	refs := make([]messageCopyRef, 50000)
	for i := range refs {
		refs[i] = messageCopyRef{ownerID: 1, localID: int64(i + 1)}
	}
	q := &postingLockRecorder{}
	if err := s.lockMessageCopiesForSearchPostings(t.Context(), q, refs); err != nil {
		t.Fatal(err)
	}
	if q.comparisons != 0 {
		t.Errorf("%d pair comparisons for locks SQLite does not take", q.comparisons)
	}
}
