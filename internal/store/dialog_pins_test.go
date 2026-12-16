//nolint:testpackage // This test verifies transactional hooks and database constraints.
package store

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

func openDialogPinsStore(t *testing.T, options ...Option) *Store {
	t.Helper()
	ctx := context.Background()
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("create blob store: %v", err)
	}
	options = append(options, WithBlobStore(blobs))
	s, err := Open(ctx, pgtest.DSN(t), pgtest.EncKey(), options...)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

func TestDialogPinsPeerSnapshotCancellationKeepsConnectionReusable(t *testing.T) {
	pgtest.SkipSQLite(t, "verifies PostgreSQL connection reuse after snapshot cancellation")
	t.Parallel()
	ctx := context.Background()
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("create blob store: %v", err)
	}
	s, err := Open(ctx, pgtest.DSN(t)+"&pool_max_conns=2", pgtest.EncKey(), WithBlobStore(blobs))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})

	owner, err := s.CreateUser(ctx, "+15551369901")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551369902")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	if err := s.q.UpsertDialog(ctx, db.UpsertDialogParams{
		OwnerID: owner.ID, PeerType: int16(PeerTypeUser), PeerID: peer.ID,
	}); err != nil {
		t.Fatalf("insert peer dialog: %v", err)
	}
	if changed, err := s.ToggleDialogPin(ctx, owner.ID, DialogPinPeer{PeerType: PeerTypeUser, PeerID: peer.ID}, true, time.Now()); err != nil || !changed {
		t.Fatalf("pin peer dialog: changed=%v err=%v", changed, err)
	}

	pool := StorePool(s)
	if got := pool.Stat().TotalConns(); got != 1 {
		t.Fatalf("open pool connections before snapshot = %d, want 1", got)
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire connection before snapshot: %v", err)
	}
	backendPID := conn.Conn().PgConn().PID()
	conn.Release()

	operationCtx, cancelOperation := context.WithCancel(ctx)
	defer cancelOperation()
	SetPeerDialogsSnapshotHook(s, cancelOperation)
	defer SetPeerDialogsSnapshotHook(s, nil)
	if _, err := s.DialogPinsPeerSnapshot(operationCtx, owner.ID, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled pinned-dialog snapshot error = %v, want context.Canceled", err)
	}

	conn, err = s.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire connection after snapshot: %v", err)
	}
	defer conn.Release()
	if got := conn.Conn().PgConn().PID(); got != backendPID {
		t.Fatalf("backend PID after canceled snapshot = %d, want reusable connection %d", got, backendPID)
	}
	var result int
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(&result); err != nil {
		t.Fatalf("query on connection after canceled snapshot: %v", err)
	}
	if result != 1 {
		t.Fatalf("query result after canceled snapshot = %d, want 1", result)
	}
}

type dialogPinsQueryModeTracer struct {
	mu      sync.Mutex
	queries [][]any
}

func (tracer *dialogPinsQueryModeTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	tracer.mu.Lock()
	tracer.queries = append(tracer.queries, append([]any(nil), data.Args...))
	tracer.mu.Unlock()
	return ctx
}

func (*dialogPinsQueryModeTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tracer *dialogPinsQueryModeTracer) reset() {
	tracer.mu.Lock()
	tracer.queries = nil
	tracer.mu.Unlock()
}

func (tracer *dialogPinsQueryModeTracer) snapshot() [][]any {
	tracer.mu.Lock()
	defer tracer.mu.Unlock()
	queries := make([][]any, len(tracer.queries))
	for i := range tracer.queries {
		queries[i] = append([]any(nil), tracer.queries[i]...)
	}
	return queries
}

func TestDialogsWithPinsUsesCustomPlans(t *testing.T) {
	pgtest.SkipSQLite(t, "uses StorePool raw SQL for PostgreSQL dialog page plans")
	t.Parallel()
	tracer := &dialogPinsQueryModeTracer{}
	s := openDialogPinsStore(t, WithQueryTracer(tracer))
	ctx := context.Background()
	owner, err := s.CreateUser(ctx, "+15551369991")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	firstPeer, err := s.CreateUser(ctx, "+15551369992")
	if err != nil {
		t.Fatalf("create first peer: %v", err)
	}
	secondPeer, err := s.CreateUser(ctx, "+15551369993")
	if err != nil {
		t.Fatalf("create second peer: %v", err)
	}
	for _, dialog := range []struct {
		peerID     int64
		topMessage int64
	}{{firstPeer.ID, 20}, {secondPeer.ID, 10}} {
		if err := s.q.UpsertDialog(ctx, db.UpsertDialogParams{
			OwnerID: owner.ID, PeerType: int16(PeerTypeUser), PeerID: dialog.peerID,
			TopMessage: dialog.topMessage,
		}); err != nil {
			t.Fatalf("insert dialog for peer %d: %v", dialog.peerID, err)
		}
	}
	factoryCalls := 0
	s.queryForDBTX = func(dbtx DBTX) Querier {
		factoryCalls++
		if _, ok := dbtx.(customPlanDB); !ok {
			t.Errorf("dialog page query target has type %T, want custom-plan DBTX", dbtx)
		}
		return db.New(dbtx)
	}

	for _, page := range []struct {
		name           string
		offsetID       int64
		offsetPeerType PeerType
		offsetPeerID   int64
		wantPeerID     int64
	}{
		{name: "first", wantPeerID: firstPeer.ID},
		{name: "cursor", offsetID: 20, offsetPeerType: PeerTypeUser, offsetPeerID: firstPeer.ID, wantPeerID: secondPeer.ID},
	} {
		t.Run(page.name, func(t *testing.T) {
			tracer.reset()
			factoryCalls = 0
			got, err := s.DialogsWithPins(ctx, owner.ID, page.offsetID, page.offsetPeerType, page.offsetPeerID, 1, false)
			if err != nil {
				t.Fatalf("read %s page: %v", page.name, err)
			}
			if len(got) != 1 || got[0].PeerID != page.wantPeerID {
				t.Fatalf("%s page = %+v, want peer %d", page.name, got, page.wantPeerID)
			}
			if factoryCalls != 1 {
				t.Fatalf("%s page query factory calls = %d, want one", page.name, factoryCalls)
			}
			queries := tracer.snapshot()
			if len(queries) != 1 || len(queries[0]) == 0 || queries[0][0] != pgx.QueryExecModeExec {
				t.Fatalf("%s page query args = %v, want QueryExecModeExec as the first argument", page.name, queries)
			}
		})
	}
}

func TestDialogsWithPinsRunsThroughSQLiteRawPool(t *testing.T) {
	t.Parallel()
	s := openDialogPinsStore(t)
	ctx := context.Background()
	owner, err := s.CreateUser(ctx, "+15551369981")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	peer, err := s.CreateUser(ctx, "+15551369982")
	if err != nil {
		t.Fatalf("create peer: %v", err)
	}
	if _, _, _, _, err := s.SendMessage(ctx, owner.ID, peer.ID, "dialog with custom-plan wrapper", 6981, 0, 0); err != nil {
		t.Fatalf("send message: %v", err)
	}

	dialogs, err := s.DialogsWithPins(ctx, owner.ID, 0, 0, 0, 10, false)
	if err != nil {
		t.Fatalf("read dialogs with pins: %v", err)
	}
	if len(dialogs) != 1 || dialogs[0].PeerID != peer.ID {
		t.Fatalf("dialogs with pins = %v, want peer %d", dialogs, peer.ID)
	}
}

func TestDialogPinPositionMustBePresent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openDialogPinsStore(t)
	owner, err := s.CreateUser(ctx, "+15551360001")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO user_dialog_pins (owner_id, peer_type, peer_id, position)
		VALUES ($1, 1, 999, NULL)
	`, owner.ID); err == nil {
		t.Fatal("pin without a position passed the schema constraint")
	}
}

func TestChannelRemovalSerializesWithDialogPinMutation(t *testing.T) {
	pgtest.SkipSQLite(t, "requires SQLite transaction savepoints for a channel fixture")
	t.Parallel()
	ctx := context.Background()
	s := openDialogPinsStore(t)
	creator, err := s.CreateUser(ctx, "+15551360002")
	if err != nil {
		t.Fatalf("create channel creator: %v", err)
	}
	owner, err := s.CreateUser(ctx, "+15551360003")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	channel, err := s.CreateChannel(ctx, creator.ID, "Pin race", "", false)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	invite, err := s.CreateChannelInvite(ctx, channel.ID, creator.ID)
	if err != nil {
		t.Fatalf("create channel invite: %v", err)
	}
	if _, _, err := s.JoinChannelByInvite(ctx, invite, owner.ID); err != nil {
		t.Fatalf("join channel: %v", err)
	}

	pinLocked := make(chan struct{})
	releasePin := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releasePin) }) }
	t.Cleanup(release)
	s.dialogPinMutationHook = func() {
		close(pinLocked)
		<-releasePin
	}
	leaveAtOwnerLock := make(chan struct{})
	s.leaveChannelOwnerLockHook = func() { close(leaveAtOwnerLock) }

	type pinResult struct {
		changed bool
		err     error
	}
	toggleDone := make(chan pinResult, 1)
	go func() {
		changed, err := s.ToggleDialogPin(ctx, owner.ID, DialogPinPeer{PeerType: PeerTypeChannel, PeerID: channel.ID}, true, time.Now())
		toggleDone <- pinResult{changed: changed, err: err}
	}()
	<-pinLocked

	type leaveResult struct {
		left bool
		err  error
	}
	leaveDone := make(chan leaveResult, 1)
	go func() {
		left, err := s.LeaveChannel(ctx, channel.ID, owner.ID)
		leaveDone <- leaveResult{left: left, err: err}
	}()
	<-leaveAtOwnerLock
	select {
	case result := <-leaveDone:
		t.Fatalf("channel removal passed the owner's pin lock: left=%v err=%v", result.left, result.err)
	case <-time.After(50 * time.Millisecond):
	}

	release()
	s.dialogPinMutationHook = nil
	s.leaveChannelOwnerLockHook = nil
	if result := <-toggleDone; result.err != nil || !result.changed {
		t.Fatalf("pin that acquired the owner lock first: changed=%v err=%v", result.changed, result.err)
	}
	if result := <-leaveDone; result.err != nil || !result.left {
		t.Fatalf("removal after pin: left=%v err=%v", result.left, result.err)
	}

	snapshot, err := s.DialogPinsPeerSnapshot(ctx, owner.ID, time.Now())
	if err != nil {
		t.Fatalf("read pins after channel removal: %v", err)
	}
	if len(snapshot.Pins) != 0 || len(snapshot.PeerDialogs.Dialogs) != 0 {
		t.Fatalf("removed channel remained visible: pins=%+v dialogs=%+v", snapshot.Pins, snapshot.PeerDialogs.Dialogs)
	}
	if _, err := s.ToggleDialogPin(ctx, owner.ID, DialogPinPeer{PeerType: PeerTypeChannel, PeerID: channel.ID}, true, time.Now()); !errors.Is(err, ErrDialogPinPeerInvalid) {
		t.Fatalf("pin after committed removal error = %v, want inaccessible peer", err)
	}
}

func TestChannelBanSerializesWithDialogPinMutation(t *testing.T) {
	pgtest.SkipSQLite(t, "requires SQLite transaction savepoints for a channel fixture")
	t.Parallel()
	for _, tc := range []struct {
		name    string
		reorder bool
	}{
		{name: "toggle"},
		{name: "reorder", reorder: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := openDialogPinsStore(t)
			creator, err := s.CreateUser(ctx, "+15551360004")
			if err != nil {
				t.Fatalf("create channel creator: %v", err)
			}
			owner, err := s.CreateUser(ctx, "+15551360005")
			if err != nil {
				t.Fatalf("create pin owner: %v", err)
			}
			channel, err := s.CreateChannel(ctx, creator.ID, "Ban and pin race", "", false)
			if err != nil {
				t.Fatalf("create channel: %v", err)
			}
			invite, err := s.CreateChannelInvite(ctx, channel.ID, creator.ID)
			if err != nil {
				t.Fatalf("create channel invite: %v", err)
			}
			if _, _, err := s.JoinChannelByInvite(ctx, invite, owner.ID); err != nil {
				t.Fatalf("join channel: %v", err)
			}

			peer := DialogPinPeer{PeerType: PeerTypeChannel, PeerID: channel.ID}
			ownerLockHeld := make(chan struct{})
			releaseMutation := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseMutation) }) }
			t.Cleanup(release)
			s.dialogPinMutationHook = func() {
				close(ownerLockHeld)
				<-releaseMutation
			}

			type mutationResult struct {
				changed bool
				err     error
			}
			mutationDone := make(chan mutationResult, 1)
			go func() {
				var changed bool
				var err error
				if tc.reorder {
					changed, err = s.ReorderDialogPins(ctx, owner.ID, []DialogPinPeer{peer}, true, time.Now())
				} else {
					changed, err = s.ToggleDialogPin(ctx, owner.ID, peer, true, time.Now())
				}
				mutationDone <- mutationResult{changed: changed, err: err}
			}()
			select {
			case <-ownerLockHeld:
			case <-time.After(10 * time.Second):
				t.Fatal("pin mutation did not acquire the owner lock")
			}

			banDone := make(chan error, 1)
			go func() { banDone <- s.SetChannelBan(ctx, channel.ID, creator.ID, owner.ID, nil, true) }()

			waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
			waitForOwnerLock := make(chan error, 1)
			go func() { waitForOwnerLock <- WaitForLockWaiters(waitCtx, s, 1) }()
			select {
			case err := <-waitForOwnerLock:
				if err != nil {
					select {
					case banErr := <-banDone:
						t.Fatalf("ban completed while pin mutation held the owner lock: %v", banErr)
					default:
						t.Fatalf("ban did not wait for the pin owner's lock: %v", err)
					}
				}
			case banErr := <-banDone:
				cancelWait()
				t.Fatalf("ban completed before the pin mutation released the owner lock: %v", banErr)
			}
			cancelWait()

			release()
			s.dialogPinMutationHook = nil
			result := <-mutationDone
			if result.err != nil || !result.changed {
				t.Fatalf("pin mutation before ban: changed=%v err=%v", result.changed, result.err)
			}
			if err := <-banDone; err != nil {
				t.Fatalf("ban after pin mutation: %v", err)
			}
			member, found, err := s.ChannelMemberOf(ctx, channel.ID, owner.ID)
			if err != nil || !found || !member.Banned(time.Now()) {
				t.Fatalf("channel member after serialized ban: found=%v member=%+v err=%v", found, member, err)
			}
		})
	}
}
