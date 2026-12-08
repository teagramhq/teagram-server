//nolint:testpackage // in-package smoke test needs internal Store construction seams.
package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/teagramhq/teagram-server/internal/store/db"
	"github.com/teagramhq/teagram-server/internal/store/dbsqlite"
	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestSQLiteStoreSendsMessageAndReadsBothHistories(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "store.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	pool := &sqliteSmokePool{db: database}
	store := &Store{
		pool: pool,
		q:    newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database})),
		queryForDBTX: func(dbtx DBTX) Querier {
			if notifying, ok := dbtx.(*notifyingTx); ok {
				if tx, ok := notifying.Tx.(*sqliteSmokeTx); ok {
					return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx.tx}))
				}
			}
			return newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database}))
		},
		locker:   sqliteSmokeLocker{},
		notifier: sqliteSmokeNotifier{},
		log:      slog.Default(),
	}

	sender, err := store.CreateUser(ctx, "+15551240001")
	if err != nil {
		t.Fatalf("create sender: %v", err)
	}
	recipient, err := store.CreateUser(ctx, "+15551240002")
	if err != nil {
		t.Fatalf("create recipient: %v", err)
	}

	message, senderPts, recipientPts, duplicate, err := store.SendMessage(ctx, sender.ID, recipient.ID, "encrypted SQLite hello", 91001, 0, 0)
	if err != nil {
		t.Fatalf("send message: %v", err)
	}
	if duplicate || senderPts != 1 || recipientPts != 1 {
		t.Fatalf("send result duplicate=%t sender pts=%d recipient pts=%d, want false/1/1", duplicate, senderPts, recipientPts)
	}
	if message.OwnerID != sender.ID || message.LocalID != 1 || message.Text != "encrypted SQLite hello" {
		t.Fatalf("sender message = %+v, want sender's first local message", message)
	}
	senderState, err := store.q.GetState(ctx, sender.ID)
	if err != nil {
		t.Fatalf("read sender state: %v", err)
	}
	recipientState, err := store.q.GetState(ctx, recipient.ID)
	if err != nil {
		t.Fatalf("read recipient state: %v", err)
	}
	if senderState.Pts != 1 || recipientState.Pts != 1 {
		t.Fatalf("persisted owner pts = %d/%d, want 1/1", senderState.Pts, recipientState.Pts)
	}

	for _, owner := range []struct {
		user     User
		peerID   int64
		wantOut  bool
		wantFrom int64
	}{
		{user: sender, peerID: recipient.ID, wantOut: true, wantFrom: sender.ID},
		{user: recipient, peerID: sender.ID, wantOut: false, wantFrom: sender.ID},
	} {
		history, err := store.History(ctx, owner.user.ID, PeerTypeUser, owner.peerID, 0, 10)
		if err != nil {
			t.Fatalf("read owner %d history: %v", owner.user.ID, err)
		}
		if len(history) != 1 {
			t.Fatalf("owner %d history has %d messages, want one: %+v", owner.user.ID, len(history), history)
		}
		got := history[0]
		if got.OwnerID != owner.user.ID || got.LocalID != 1 || got.Out != owner.wantOut || got.FromID != owner.wantFrom || got.Text != "encrypted SQLite hello" {
			t.Errorf("owner %d history message = %+v", owner.user.ID, got)
		}
	}

	paired, err := store.q.LockMessageCopiesForSearchPostings(ctx, db.LockMessageCopiesForSearchPostingsParams{
		OwnerIds: []int64{sender.ID, recipient.ID},
		LocalIds: []int64{1, 999},
	})
	if err != nil {
		t.Fatalf("read zipped owner/local ids: %v", err)
	}
	if len(paired) != 1 || paired[0].OwnerID != sender.ID || paired[0].LocalID != 1 {
		t.Fatalf("zipped message copies = %+v, want only sender's (owner, local_id) pair", paired)
	}
	empty, err := store.q.LockMessageCopiesForSearchPostings(ctx, db.LockMessageCopiesForSearchPostingsParams{})
	if err != nil {
		t.Fatalf("read empty owner/local id arrays: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty owner/local id arrays returned %+v", empty)
	}
}

func TestSQLiteAcknowledgeEncryptedEventsReturnsAndDeletes(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "acknowledge-encrypted-events.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	const chatID int64 = 91012
	pool := &sqliteSmokePool{db: database}
	store := &Store{
		pool: pool,
		q:    newSQLiteQuerier(dbsqlite.New(database)),
		queryForDBTX: func(dbtx DBTX) Querier {
			if notifying, ok := dbtx.(*notifyingTx); ok {
				if tx, ok := notifying.Tx.(*sqliteSmokeTx); ok {
					return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx.tx}))
				}
			}
			return newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database}))
		},
		locker:   sqliteSmokeLocker{},
		notifier: sqliteSmokeNotifier{},
		log:      slog.Default(),
	}
	owner, err := store.CreateUser(ctx, "+15551240110")
	if err != nil {
		t.Fatalf("create event owner: %v", err)
	}
	otherOwner, err := store.CreateUser(ctx, "+15551240111")
	if err != nil {
		t.Fatalf("create other event owner: %v", err)
	}
	if _, err := database.ExecContext(ctx,
		`INSERT INTO secret_chats (id, admin_id, participant_id, state) VALUES (?1, ?2, ?3, 'active')`,
		chatID, owner.ID, otherOwner.ID); err != nil {
		t.Fatalf("insert event chat: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO encrypted_events (owner_id, qts, chat_id, random_id, bytes)
		VALUES (?1, 1, ?3, 101, X'01'), (?1, 2, ?3, 102, X'02'), (?2, 1, ?3, 201, X'03')
	`, owner.ID, otherOwner.ID, chatID); err != nil {
		t.Fatalf("insert encrypted events: %v", err)
	}

	ids, err := store.AcknowledgeEncryptedEvents(ctx, owner.ID, 2)
	if err != nil {
		t.Fatalf("acknowledge encrypted events: %v", err)
	}
	gotIDs := make(map[int64]bool, len(ids))
	for _, id := range ids {
		gotIDs[id] = true
	}
	if len(ids) != 2 || !gotIDs[101] || !gotIDs[102] {
		t.Fatalf("acknowledged IDs = %v, want [101 102]", ids)
	}
	var ownerRemaining, otherOwnerRemaining int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM encrypted_events WHERE owner_id = ?1`, owner.ID).Scan(&ownerRemaining); err != nil {
		t.Fatalf("count acknowledged owner events: %v", err)
	}
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM encrypted_events WHERE owner_id = ?1`, otherOwner.ID).Scan(&otherOwnerRemaining); err != nil {
		t.Fatalf("count other owner events: %v", err)
	}
	if ownerRemaining != 0 || otherOwnerRemaining != 1 {
		t.Fatalf("remaining events = owner:%d other:%d, want owner:0 other:1", ownerRemaining, otherOwnerRemaining)
	}
}

func TestSQLiteDeleteUserPhotosByIDsReturnsAndDeletes(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "delete-user-photos.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	pool := &sqliteSmokePool{db: database}
	store := &Store{
		pool: pool,
		queryForDBTX: func(dbtx DBTX) Querier {
			if notifying, ok := dbtx.(*notifyingTx); ok {
				if tx, ok := notifying.Tx.(*sqliteSmokeTx); ok {
					return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx.tx}))
				}
			}
			return newSQLiteQuerier(dbsqlite.New(database))
		},
		locker:   sqliteSmokeLocker{},
		notifier: sqliteSmokeNotifier{},
		log:      slog.Default(),
	}
	owner, err := store.CreateUser(ctx, "+15551240112")
	if err != nil {
		t.Fatalf("create photo owner: %v", err)
	}
	const firstFileID, secondFileID int64 = 91021, 91022
	if _, err := database.ExecContext(ctx, `
		INSERT INTO files (id, uploader_id, access_hash, size, mime_type, file_name)
		VALUES (?1, ?2, 92021, 1, 'image/jpeg', 'first.jpg'),
		       (?3, ?2, 92022, 1, 'image/jpeg', 'second.jpg')
	`, firstFileID, owner.ID, secondFileID); err != nil {
		t.Fatalf("insert owner files: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO user_photos (user_id, file_id, client_file_id)
		VALUES (?1, ?2, 1), (?1, ?3, 2)
	`, owner.ID, firstFileID, secondFileID); err != nil {
		t.Fatalf("insert owner photos: %v", err)
	}

	deletedIDs, err := dbsqlite.New(database).DeleteUserPhotosByIDs(ctx, dbsqlite.DeleteUserPhotosByIDsParams{
		UserID:  owner.ID,
		FileIds: []int64{firstFileID, secondFileID},
	})
	if err != nil {
		t.Fatalf("delete user photos: %v", err)
	}
	gotIDs := make(map[int64]bool, len(deletedIDs))
	for _, id := range deletedIDs {
		gotIDs[id] = true
	}
	if len(deletedIDs) != 2 || !gotIDs[firstFileID] || !gotIDs[secondFileID] {
		t.Fatalf("deleted photo IDs = %v, want [%d %d]", deletedIDs, firstFileID, secondFileID)
	}
	var remaining int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM user_photos WHERE user_id = ?1`, owner.ID).Scan(&remaining); err != nil {
		t.Fatalf("count remaining owner photos: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("remaining owner photos = %d, want 0", remaining)
	}
}

func TestSQLiteConcurrentSendsKeepOwnerPtsGapless(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "concurrent-sends.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	pool := &sqliteSmokePool{db: database}
	store := &Store{
		pool: pool,
		q:    newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database})),
		queryForDBTX: func(dbtx DBTX) Querier {
			if notifying, ok := dbtx.(*notifyingTx); ok {
				if tx, ok := notifying.Tx.(*sqliteSmokeTx); ok {
					return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx.tx}))
				}
			}
			return newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database}))
		},
		locker:   NewInProcessLocker(),
		notifier: NewInProcessNotifier(2048, slog.Default()),
		log:      slog.Default(),
	}
	sender, err := store.CreateUser(ctx, "+15551249901")
	if err != nil {
		t.Fatalf("create sender: %v", err)
	}
	owner, err := store.CreateUser(ctx, "+15551249902")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}

	const goroutines = 50
	const messagesPerGoroutine = 20
	const total = goroutines * messagesPerGoroutine
	pts := make(chan int, total)
	errs := make(chan error, total)
	var wg sync.WaitGroup
	for worker := range goroutines {
		wg.Go(func() {
			for message := range messagesPerGoroutine {
				randomID := int64(worker*messagesPerGoroutine + message + 1)
				_, _, ownerPts, duplicate, err := store.SendMessage(ctx, sender.ID, owner.ID, "parallel write", randomID, 0, 0)
				if err != nil {
					errs <- err
					continue
				}
				if duplicate {
					errs <- errors.New("new concurrent send was reported as a duplicate")
					continue
				}
				pts <- ownerPts
			}
		})
	}
	wg.Wait()
	close(pts)
	close(errs)
	var firstErr error
	errorCount := 0
	for err := range errs {
		errorCount++
		if firstErr == nil {
			firstErr = err
		}
	}
	if errorCount > 0 {
		t.Fatalf("concurrent sends had %d errors; first: %v", errorCount, firstErr)
	}
	seen := make([]bool, total+1)
	count := 0
	for value := range pts {
		if value < 1 || value > total {
			t.Errorf("owner pts = %d, want range 1..%d", value, total)
			continue
		}
		if seen[value] {
			t.Errorf("owner pts %d was returned twice", value)
			continue
		}
		seen[value] = true
		count++
	}
	if count != total {
		t.Fatalf("successful owner pts results = %d, want %d", count, total)
	}
	for value := 1; value <= total; value++ {
		if !seen[value] {
			t.Errorf("owner pts %d was not returned", value)
		}
	}
	state, err := store.q.GetState(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner state: %v", err)
	}
	if state.Pts != total {
		t.Fatalf("owner pts = %d, want %d", state.Pts, total)
	}
}

func TestSQLiteDroppedUpdateNotificationRecoversThroughDifferenceWindow(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "difference-recovery.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	pool := &sqliteSmokePool{db: database}
	notifier := NewInProcessNotifier(1, slog.Default())
	store := &Store{
		pool: pool,
		q:    newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database})),
		queryForDBTX: func(dbtx DBTX) Querier {
			if notifying, ok := dbtx.(*notifyingTx); ok {
				if tx, ok := notifying.Tx.(*sqliteSmokeTx); ok {
					return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx.tx}))
				}
			}
			return newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database}))
		},
		locker:   NewInProcessLocker(),
		notifier: notifier,
		log:      slog.Default(),
	}
	listener, err := notifier.Listen(ctx, "", []string{ChannelUpdates})
	if err != nil {
		t.Fatalf("listen for updates: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(ctx); err != nil {
			t.Errorf("close listener: %v", err)
		}
	})
	if err := notifier.Notify(ctx, ChannelUpdates, "occupy-queue"); err != nil {
		t.Fatalf("fill notification queue: %v", err)
	}

	sender, err := store.CreateUser(ctx, "+15551249991")
	if err != nil {
		t.Fatalf("create sender: %v", err)
	}
	owner, err := store.CreateUser(ctx, "+15551249992")
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	before, err := store.StateWithoutUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner state before send: %v", err)
	}
	if _, _, _, _, err := store.SendMessage(ctx, sender.ID, owner.ID, "recover me", 91991, 0, 0); err != nil {
		t.Fatalf("send message with full notification queue: %v", err)
	}
	if err := store.Notify(ctx, ChannelUpdates, strconv.FormatInt(owner.ID, 10)); err != nil {
		t.Fatalf("publish post-commit owner notification: %v", err)
	}
	if notifier.Dropped() == 0 {
		t.Fatal("full notification queue did not drop the send notification")
	}
	occupied, err := listener.WaitForNotification(ctx)
	if err != nil || occupied.Payload != "occupy-queue" {
		t.Fatalf("occupied notification = %+v, %v; want occupy-queue", occupied, err)
	}

	after, err := store.StateWithoutUnread(ctx, owner.ID)
	if err != nil {
		t.Fatalf("read owner state after send: %v", err)
	}
	events, err := store.EventsWindow(ctx, owner.ID, before.Pts, after.Pts, 10)
	if err != nil {
		t.Fatalf("poll getDifference event window: %v", err)
	}
	clientPts := before.Pts
	for _, event := range events {
		if event.Pts != clientPts+1 {
			t.Fatalf("difference event pts = %d after client pts %d; want contiguous events", event.Pts, clientPts)
		}
		clientPts = event.Pts
	}
	if len(events) == 0 || clientPts != after.Pts {
		t.Fatalf("client pts after difference poll = %d with %d events; server pts = %d", clientPts, len(events), after.Pts)
	}
}

func TestSQLiteNotificationsFollowBatchCommitOrder(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "notify-order.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	base := NewInProcessNotifier(4, slog.Default())
	notifier := &blockingSQLiteNotifier{
		base:         base,
		firstStart:   make(chan struct{}),
		secondStart:  make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	listener, err := base.Listen(ctx, "", []string{ChannelUpdates})
	if err != nil {
		t.Fatalf("listen for updates: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(ctx); err != nil {
			t.Errorf("close listener: %v", err)
		}
	})
	store := &Store{pool: &sqliteSmokePool{db: database}, notifier: notifier, locker: sqliteSmokeLocker{}, log: slog.Default()}
	first, err := store.begin(ctx)
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupStoreTx(t, ctx, first)
	if err := store.notifyTx(ctx, first, ChannelUpdates, "first"); err != nil {
		t.Fatalf("buffer first notification: %v", err)
	}

	secondStarted := make(chan struct{})
	secondResult := make(chan struct {
		tx  NotifyingTx
		err error
	}, 1)
	go func() {
		close(secondStarted)
		tx, err := store.begin(ctx)
		secondResult <- struct {
			tx  NotifyingTx
			err error
		}{tx: tx, err: err}
	}()
	<-secondStarted
	time.Sleep(10 * time.Millisecond)
	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit(ctx) }()
	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin second caller: %v", second.err)
	}
	cleanupStoreTx(t, ctx, second.tx)
	if err := store.notifyTx(ctx, second.tx, ChannelUpdates, "second"); err != nil {
		t.Fatalf("buffer second notification: %v", err)
	}
	secondCommit := make(chan error, 1)
	go func() { secondCommit <- second.tx.Commit(ctx) }()

	select {
	case <-notifier.firstStart:
	case <-time.After(time.Second):
		t.Fatal("first post-commit notification did not start")
	}
	secondBeforeRelease := false
	select {
	case <-notifier.secondStart:
		secondBeforeRelease = true
	case <-time.After(30 * time.Millisecond):
	}
	close(notifier.releaseFirst)
	if err := <-firstCommit; err != nil {
		t.Fatalf("commit first caller: %v", err)
	}
	if err := <-secondCommit; err != nil {
		t.Fatalf("commit second caller: %v", err)
	}
	if secondBeforeRelease {
		t.Fatal("second notification published while the first commit-order hook was blocked")
	}
	for _, want := range []string{"first", "second"} {
		got, err := listener.WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("wait for %q: %v", want, err)
		}
		if got.Channel != ChannelUpdates || got.Payload != want {
			t.Fatalf("notification = %+v, want updates/%q", got, want)
		}
	}
}

func TestSQLiteOpenRowsCommitRetryKeepsBufferedNotification(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "open-rows-notification.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	notifier := &sqliteCommitRetryNotifier{notifications: make(chan transactionNotification, 2)}
	store := &Store{
		pool:     &sqliteSmokePool{db: database},
		locker:   NewInProcessLocker(),
		notifier: notifier,
		log:      slog.Default(),
	}
	tx, err := store.begin(ctx)
	if err != nil {
		t.Fatalf("begin notifying transaction: %v", err)
	}
	defer func() {
		if err := tx.Rollback(context.Background()); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback notifying transaction during cleanup: %v", err)
		}
	}()
	wrapped, ok := tx.(*notifyingTx)
	if !ok {
		t.Fatalf("transaction type = %T, want *notifyingTx", tx)
	}
	raw, ok := wrapped.Tx.(*sqliteSmokeTx)
	if !ok {
		t.Fatalf("underlying transaction type = %T, want *sqliteSmokeTx", wrapped.Tx)
	}
	rawTx := raw.tx
	rows, err := rawTx.QueryContext(ctx, `SELECT 1 UNION ALL SELECT 2`)
	if err != nil {
		t.Fatalf("query rows: %v", err)
	}
	if !rows.Next() {
		t.Fatalf("first row missing: %v", rows.Err())
	}
	if err := store.notifyTx(ctx, tx, ChannelUpdates, "retry-commit"); err != nil {
		t.Fatalf("buffer commit notification: %v", err)
	}
	if err := tx.Commit(ctx); !errors.Is(err, sqlite.ErrRowsOpen) {
		t.Fatalf("commit during open rows = %v, want ErrRowsOpen", err)
	}
	if !rows.Next() {
		t.Fatalf("second row was truncated by rejected commit: %v", rows.Err())
	}
	if rows.Next() {
		t.Fatal("query returned more than two rows")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read query rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close query rows: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit after rows closed: %v", err)
	}

	select {
	case got := <-notifier.notifications:
		if got.channel != ChannelUpdates || got.payload != "retry-commit" {
			t.Fatalf("notification = %s/%q, want %s/%q", got.channel, got.payload, ChannelUpdates, "retry-commit")
		}
	case <-time.After(time.Second):
		t.Fatal("commit retry lost its buffered notification")
	}
}

func TestSQLiteFailedMiddleSavepointKeepsNeighborRowsPtsAndNotifications(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "failed-middle-savepoint.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := database.ExecContext(ctx, `CREATE TABLE grouped_updates (id INTEGER PRIMARY KEY, pts INTEGER NOT NULL UNIQUE)`); err != nil {
		t.Fatalf("create grouped update table: %v", err)
	}
	notifier := NewInProcessNotifier(4, slog.Default())
	listener, err := notifier.Listen(ctx, "", []string{ChannelUpdates})
	if err != nil {
		t.Fatalf("listen for updates: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(ctx); err != nil {
			t.Errorf("close listener: %v", err)
		}
	})
	store := &Store{pool: &sqliteSmokePool{db: database}, notifier: notifier, locker: NewInProcessLocker(), log: slog.Default()}

	first, err := store.begin(ctx)
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupStoreTx(t, ctx, first)
	if err := insertGroupedSmokeUpdate(ctx, first, 1, 1); err != nil {
		t.Fatalf("insert first caller update: %v", err)
	}
	if err := store.notifyTx(ctx, first, ChannelUpdates, "first"); err != nil {
		t.Fatalf("buffer first caller notification: %v", err)
	}

	secondStarted := make(chan struct{})
	secondResult := make(chan struct {
		tx  NotifyingTx
		err error
	}, 1)
	go func() {
		close(secondStarted)
		tx, err := store.begin(ctx)
		secondResult <- struct {
			tx  NotifyingTx
			err error
		}{tx: tx, err: err}
	}()
	<-secondStarted
	time.Sleep(10 * time.Millisecond)
	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit(ctx) }()
	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin middle caller: %v", second.err)
	}
	cleanupStoreTx(t, ctx, second.tx)
	if err := insertGroupedSmokeUpdate(ctx, second.tx, 2, 2); err != nil {
		t.Fatalf("insert middle caller update: %v", err)
	}
	if err := store.notifyTx(ctx, second.tx, ChannelUpdates, "middle"); err != nil {
		t.Fatalf("buffer middle caller notification: %v", err)
	}
	if err := insertGroupedSmokeUpdate(ctx, second.tx, 1, 1); err == nil {
		t.Fatal("middle caller's duplicate update succeeded")
	}

	thirdStarted := make(chan struct{})
	thirdResult := make(chan struct {
		tx  NotifyingTx
		err error
	}, 1)
	go func() {
		close(thirdStarted)
		tx, err := store.begin(ctx)
		thirdResult <- struct {
			tx  NotifyingTx
			err error
		}{tx: tx, err: err}
	}()
	<-thirdStarted
	time.Sleep(10 * time.Millisecond)
	if err := second.tx.Commit(ctx); err == nil {
		t.Fatal("middle caller committed after its statement failed")
	}
	third := <-thirdResult
	if third.err != nil {
		t.Fatalf("begin third caller: %v", third.err)
	}
	cleanupStoreTx(t, ctx, third.tx)
	if err := insertGroupedSmokeUpdate(ctx, third.tx, 3, 2); err != nil {
		t.Fatalf("insert third caller update: %v", err)
	}
	if err := store.notifyTx(ctx, third.tx, ChannelUpdates, "third"); err != nil {
		t.Fatalf("buffer third caller notification: %v", err)
	}
	thirdCommit := make(chan error, 1)
	go func() { thirdCommit <- third.tx.Commit(ctx) }()
	if err := <-firstCommit; err != nil {
		t.Fatalf("commit first caller: %v", err)
	}
	if err := <-thirdCommit; err != nil {
		t.Fatalf("commit third caller: %v", err)
	}

	rows, err := database.QueryContext(ctx, `SELECT id, pts FROM grouped_updates ORDER BY pts`)
	if err != nil {
		t.Fatalf("read committed grouped updates: %v", err)
	}
	var got [][2]int64
	for rows.Next() {
		var row [2]int64
		if err := rows.Scan(&row[0], &row[1]); err != nil {
			t.Fatalf("scan committed grouped update: %v", err)
		}
		got = append(got, row)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close grouped update rows: %v", err)
	}
	if !reflect.DeepEqual(got, [][2]int64{{1, 1}, {3, 2}}) {
		t.Fatalf("committed rows and pts = %v, want [[1 1] [3 2]]", got)
	}
	for _, want := range []string{"first", "third"} {
		notification, err := listener.WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("wait for %q notification: %v", want, err)
		}
		if notification.Payload != want {
			t.Fatalf("notification payload = %q, want %q", notification.Payload, want)
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if notification, err := listener.WaitForNotification(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("middle caller notification = %+v, %v; want none", notification, err)
	}
}

func TestSQLiteCancellationAfterSavepointReleaseDoesNotAbortBatch(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "cancelled-released-savepoint.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{WriteBatchDelay: 5 * time.Second})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := database.ExecContext(ctx, `CREATE TABLE grouped_updates (id INTEGER PRIMARY KEY, pts INTEGER NOT NULL UNIQUE)`); err != nil {
		t.Fatalf("create grouped update table: %v", err)
	}
	notifier := NewInProcessNotifier(4, slog.Default())
	listener, err := notifier.Listen(ctx, "", []string{ChannelUpdates})
	if err != nil {
		t.Fatalf("listen for updates: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(ctx); err != nil {
			t.Errorf("close listener: %v", err)
		}
	})
	locker := NewInProcessLocker()
	pool := &sqliteSmokePool{db: database, begin: make(chan struct{}, 4)}
	store := &Store{pool: pool, notifier: notifier, locker: locker, log: slog.Default()}

	first, err := store.begin(ctx)
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupStoreTx(t, ctx, first)
	if err := insertGroupedSmokeUpdate(ctx, first, 1, 1); err != nil {
		t.Fatalf("insert first caller update: %v", err)
	}
	if err := store.notifyTx(ctx, first, ChannelUpdates, "first"); err != nil {
		t.Fatalf("buffer first caller notification: %v", err)
	}

	type beginResult struct {
		tx  NotifyingTx
		err error
	}
	beginPending := func(beginCtx context.Context) <-chan beginResult {
		result := make(chan beginResult, 1)
		go func() {
			tx, err := store.begin(beginCtx)
			result <- beginResult{tx: tx, err: err}
		}()
		return result
	}
	secondQueued := make(chan struct{})
	secondCtx := sqlite.WithWriteQueueObserver(ctx, func() { close(secondQueued) })
	secondResult := beginPending(secondCtx)
	select {
	case <-secondQueued:
	case <-time.After(time.Second):
		t.Fatal("middle caller was not admitted to the SQLite writer queue")
	}
	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit(ctx) }()
	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin middle caller: %v", second.err)
	}
	cleanupStoreTx(t, ctx, second.tx)
	if err := insertGroupedSmokeUpdate(ctx, second.tx, 2, 2); err != nil {
		t.Fatalf("insert middle caller update: %v", err)
	}
	if err := store.notifyTx(ctx, second.tx, ChannelUpdates, "middle"); err != nil {
		t.Fatalf("buffer middle caller notification: %v", err)
	}
	const heldKey int64 = 99003
	if acquired, err := locker.TryXactLock(ctx, second.tx, heldKey); err != nil || !acquired {
		t.Fatalf("take middle caller transaction lock = %t, %v; want acquired", acquired, err)
	}

	thirdQueued := make(chan struct{})
	thirdCtx := sqlite.WithWriteQueueObserver(ctx, func() { close(thirdQueued) })
	thirdResult := beginPending(thirdCtx)
	select {
	case <-thirdQueued:
	case <-time.After(time.Second):
		t.Fatal("third caller was not admitted to the SQLite writer queue")
	}
	commitCtx, cancelCommit := context.WithCancel(ctx)
	defer cancelCommit()
	secondCommit := make(chan error, 1)
	go func() { secondCommit <- second.tx.Commit(commitCtx) }()
	third := <-thirdResult
	if third.err != nil {
		t.Fatalf("begin third caller after middle savepoint release: %v", third.err)
	}
	cleanupStoreTx(t, ctx, third.tx)

	// Keep the group batch window open while the third caller is activated, then
	// cancel the middle commit while it waits for the outer group commit.
	cancelCommit()
	select {
	case err := <-secondCommit:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("middle caller commit after cancellation = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled middle caller remained blocked on the group commit")
	}
	otherSession := &lockerTestDBTX{id: 92}
	if acquired, err := locker.TrySessionLock(ctx, otherSession, heldKey); err != nil || acquired {
		t.Fatalf("session try-lock after canceled savepoint wait = %t, %v; want still held until batch closes", acquired, err)
	}
	if err := insertGroupedSmokeUpdate(ctx, third.tx, 3, 3); err != nil {
		t.Fatalf("insert third caller update: %v", err)
	}
	if err := store.notifyTx(ctx, third.tx, ChannelUpdates, "third"); err != nil {
		t.Fatalf("buffer third caller notification: %v", err)
	}
	thirdCommit := make(chan error, 1)
	go func() { thirdCommit <- third.tx.Commit(ctx) }()
	if err := <-firstCommit; err != nil {
		t.Fatalf("first caller commit after middle cancellation: %v", err)
	}
	if err := <-thirdCommit; err != nil {
		t.Fatalf("third caller commit after middle cancellation: %v", err)
	}
	if acquired, err := locker.TrySessionLock(ctx, otherSession, heldKey); err != nil || !acquired {
		t.Fatalf("session try-lock after batch close = %t, %v; want released", acquired, err)
	}
	if released, err := locker.SessionUnlock(ctx, otherSession, heldKey); err != nil || !released {
		t.Fatalf("release lock probe = %t, %v; want true", released, err)
	}

	rows, err := database.QueryContext(ctx, `SELECT id, pts FROM grouped_updates ORDER BY pts`)
	if err != nil {
		t.Fatalf("read committed grouped updates: %v", err)
	}
	var got [][2]int64
	for rows.Next() {
		var row [2]int64
		if err := rows.Scan(&row[0], &row[1]); err != nil {
			t.Fatalf("scan committed grouped update: %v", err)
		}
		got = append(got, row)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close grouped update rows: %v", err)
	}
	if !reflect.DeepEqual(got, [][2]int64{{1, 1}, {2, 2}, {3, 3}}) {
		t.Fatalf("committed rows and pts = %v, want [[1 1] [2 2] [3 3]]", got)
	}
	for _, want := range []string{"first", "middle", "third"} {
		notification, err := listener.WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("wait for %q notification: %v", want, err)
		}
		if notification.Payload != want {
			t.Fatalf("notification payload = %q, want %q", notification.Payload, want)
		}
	}
}

func TestSQLiteFailedGroupCommitPublishesNoCallerNotifications(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "failed-commit-notifications.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	for _, query := range []string{
		`CREATE TABLE commit_parent (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE commit_child (parent_id INTEGER NOT NULL REFERENCES commit_parent(id) DEFERRABLE INITIALLY DEFERRED)`,
		`INSERT INTO commit_parent (id) VALUES (1)`,
	} {
		if _, err := database.ExecContext(ctx, query); err != nil {
			t.Fatalf("prepare deferred constraint fixture: %v", err)
		}
	}

	notifier := NewInProcessNotifier(4, slog.Default())
	listener, err := notifier.Listen(ctx, "", []string{ChannelUpdates})
	if err != nil {
		t.Fatalf("listen for updates: %v", err)
	}
	t.Cleanup(func() {
		if err := listener.Close(ctx); err != nil {
			t.Errorf("close listener: %v", err)
		}
	})
	pool := &sqliteSmokePool{db: database}
	store := &Store{pool: pool, notifier: notifier, locker: NewInProcessLocker(), log: slog.Default()}
	first, err := store.begin(ctx)
	if err != nil {
		t.Fatalf("begin first caller: %v", err)
	}
	cleanupStoreTx(t, ctx, first)
	if _, err := sqliteSmokeBackendTx(t, first).ExecContext(ctx, `INSERT INTO commit_child (parent_id) VALUES (99)`); err != nil {
		t.Fatalf("write deferred invalid row: %v", err)
	}
	if err := store.notifyTx(ctx, first, ChannelUpdates, "first"); err != nil {
		t.Fatalf("buffer first caller notification: %v", err)
	}

	secondResult := make(chan struct {
		tx  NotifyingTx
		err error
	}, 1)
	secondQueued := make(chan struct{})
	secondCtx := sqlite.WithWriteQueueObserver(ctx, func() { close(secondQueued) })
	go func() {
		tx, err := store.begin(secondCtx)
		secondResult <- struct {
			tx  NotifyingTx
			err error
		}{tx: tx, err: err}
	}()
	select {
	case <-secondQueued:
	case <-time.After(time.Second):
		t.Fatal("second caller was not admitted to the SQLite writer queue")
	}
	firstCommit := make(chan error, 1)
	go func() { firstCommit <- first.Commit(ctx) }()
	second := <-secondResult
	if second.err != nil {
		t.Fatalf("begin second caller: %v", second.err)
	}
	cleanupStoreTx(t, ctx, second.tx)
	if _, err := sqliteSmokeBackendTx(t, second.tx).ExecContext(ctx, `INSERT INTO commit_child (parent_id) VALUES (1)`); err != nil {
		t.Fatalf("write valid second caller row: %v", err)
	}
	if err := store.notifyTx(ctx, second.tx, ChannelUpdates, "second"); err != nil {
		t.Fatalf("buffer second caller notification: %v", err)
	}
	secondCommit := make(chan error, 1)
	go func() { secondCommit <- second.tx.Commit(ctx) }()
	if err := <-firstCommit; err == nil {
		t.Fatal("first caller reported success after the group's COMMIT failed")
	}
	if err := <-secondCommit; err == nil {
		t.Fatal("second caller reported success after the group's COMMIT failed")
	}

	var count int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM commit_child`).Scan(&count); err != nil {
		t.Fatalf("read after failed group: %v", err)
	}
	if count != 0 {
		t.Fatalf("rows after failed group = %d, want 0", count)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if notification, err := listener.WaitForNotification(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("notification after failed group = %+v, %v; want none", notification, err)
	}
}

func cleanupStoreTx(t *testing.T, ctx context.Context, tx Tx) {
	t.Helper()
	t.Cleanup(func() {
		if err := tx.Rollback(ctx); err != nil && !errors.Is(err, sql.ErrTxDone) && !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("rollback store transaction during cleanup: %v", err)
		}
	})
}

func sqliteSmokeBackendTx(t *testing.T, tx NotifyingTx) *sqlite.Tx {
	t.Helper()
	wrapped, ok := tx.(*notifyingTx)
	if !ok {
		t.Fatal("SQLite smoke transaction lost notification wrapper")
	}
	smoke, ok := wrapped.Tx.(*sqliteSmokeTx)
	if !ok {
		t.Fatal("SQLite smoke transaction lost SQLite backend")
	}
	return smoke.tx
}

func insertGroupedSmokeUpdate(ctx context.Context, tx NotifyingTx, id, pts int64) error {
	wrapped, ok := tx.(*notifyingTx)
	if !ok {
		return errors.New("SQLite smoke transaction lost notification wrapper")
	}
	smoke, ok := wrapped.Tx.(*sqliteSmokeTx)
	if !ok {
		return errors.New("SQLite smoke transaction lost SQLite backend")
	}
	_, err := smoke.tx.ExecContext(ctx, `INSERT INTO grouped_updates (id, pts) VALUES (?, ?)`, id, pts)
	return err
}

type blockingSQLiteNotifier struct {
	base         *InProcessNotifier
	firstStart   chan struct{}
	secondStart  chan struct{}
	releaseFirst chan struct{}
	firstOnce    sync.Once
	secondOnce   sync.Once
}

func (n *blockingSQLiteNotifier) Notify(ctx context.Context, channel, payload string) error {
	if payload == "first" {
		n.firstOnce.Do(func() { close(n.firstStart) })
		<-n.releaseFirst
	}
	if payload == "second" {
		n.secondOnce.Do(func() { close(n.secondStart) })
	}
	return n.base.Notify(ctx, channel, payload)
}

func (n *blockingSQLiteNotifier) NotifyTx(ctx context.Context, tx NotifyingTx, channel, payload string) error {
	return n.base.NotifyTx(ctx, tx, channel, payload)
}

func (n *blockingSQLiteNotifier) Listen(ctx context.Context, dsn string, channels []string) (NotificationTransport, error) {
	return n.base.Listen(ctx, dsn, channels)
}

func TestSQLiteStorePreservesPermanentChannelBan(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "permanent-ban.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})

	pool := &sqliteSmokePool{db: database}
	s := &Store{
		pool: pool,
		q:    newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database})),
		queryForDBTX: func(DBTX) Querier {
			if tx := pool.currentTx(); tx != nil {
				return newSQLiteQuerier(dbsqlite.New(sqliteSmokeTxQueries{tx: tx}))
			}
			return newSQLiteQuerier(dbsqlite.New(sqliteSmokeDBQueries{db: database}))
		},
		locker:   sqliteSmokeLocker{},
		notifier: sqliteSmokeNotifier{},
		log:      slog.Default(),
	}

	for _, query := range []string{
		`INSERT INTO users (id, kind) VALUES (1001, 'bot'), (1002, 'bot')`,
		`INSERT INTO channels (id, title, creator_id, megagroup) VALUES (2001, 'Permanent ban', 1001, 1)`,
		`INSERT INTO channel_state (channel_id) VALUES (2001)`,
		`INSERT INTO channel_participants (channel_id, user_id, role) VALUES (2001, 1001, 2), (2001, 1002, 0)`,
	} {
		if _, err := database.ExecContext(ctx, query); err != nil {
			t.Fatalf("insert permanent-ban fixture: %v", err)
		}
	}
	if err := s.SetChannelBan(ctx, 2001, 1001, 1002, nil, true); err != nil {
		t.Fatalf("ban member forever: %v", err)
	}

	participant, err := s.q.ChannelParticipantByUser(ctx, db.ChannelParticipantByUserParams{
		ChannelID: 2001, UserID: 1002,
	})
	if err != nil {
		t.Fatalf("read banned participant: %v", err)
	}
	if !participant.BannedUntil.Valid || participant.BannedUntil.InfinityModifier != pgtype.Infinity {
		t.Fatalf("banned_until = %#v, want PostgreSQL infinity", participant.BannedUntil)
	}
	if _, err := s.q.ChannelParticipantForDelete(ctx, db.ChannelParticipantForDeleteParams{
		ChannelID: 2001, UserID: 1002,
	}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("ported delete authorization query error = %v, want no row for permanent ban", err)
	}
}

func TestSQLiteArrayAdapterPreservesEmptyAnd64BitIntegerJSON(t *testing.T) {
	for _, test := range []struct {
		name string
		ids  []int64
		want string
	}{
		{name: "empty", ids: []int64{}, want: `[]`},
		{name: "64-bit", ids: []int64{9007199254740993}, want: `[9007199254740993]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := sqliteConvert[string](test.ids)
			if err != nil {
				t.Fatalf("encode integer IDs: %v", err)
			}
			if got != test.want {
				t.Fatalf("encoded IDs = %q, want %q", got, test.want)
			}
			var sqliteArgument any = test.ids
			converted, err := sqliteConvert[any](sqliteArgument)
			if err != nil {
				t.Fatalf("encode generated interface array argument: %v", err)
			}
			if converted != test.want {
				t.Fatalf("generated interface array argument = %#v, want %q", converted, test.want)
			}
		})
	}
}

func TestSQLiteAdapterPendingQueryReturnsTypedError(t *testing.T) {
	adapter := newSQLiteQuerier(nil)
	_, err := adapter.LockMessageSearchPostingDialogBuckets(context.Background(), db.LockMessageSearchPostingDialogBucketsParams{})
	var notPorted *QueryNotPortedError
	if !errors.As(err, &notPorted) || notPorted.Query != "LockMessageSearchPostingDialogBuckets" || !errors.Is(err, ErrQueryNotPorted) {
		t.Fatalf("pending query error = %#v, want typed SQLite not-ported error", err)
	}
}

func TestSQLiteProfileMutationWaitDoesNotBlockUploadFinalization(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "profile-mutation-order.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	if _, err := database.ExecContext(ctx, `CREATE TABLE profile_upload_finalization (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create profile upload finalization table: %v", err)
	}

	pool := &sqlitePinnedSmokePool{sqliteSmokePool: &sqliteSmokePool{db: database}}
	uploadConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire profile upload session: %v", err)
	}
	class, object, ok := profileOwnerLockKey(27)
	if !ok {
		t.Fatal("profile owner key was unavailable")
	}
	locker := &sqliteProfileMutationOrderingLocker{
		InProcessLocker:     NewInProcessLocker(),
		uploadConn:          uploadConn,
		mutationWaitStarted: make(chan struct{}),
	}
	store := &Store{pool: pool, locker: locker, log: slog.Default()}
	if err := locker.SessionLockPair(ctx, uploadConn, class, object); err != nil {
		uploadConn.Release()
		t.Fatalf("take profile upload session lock: %v", err)
	}
	profileLockHeld := true
	t.Cleanup(func() {
		if profileLockHeld {
			if _, err := locker.SessionUnlockPair(context.Background(), uploadConn, class, object); err != nil {
				t.Errorf("release profile upload session lock during cleanup: %v", err)
			}
		}
		uploadConn.Release()
	})

	type mutationResult struct {
		conn PoolConn
		tx   Tx
		err  error
	}
	mutationCtx, cancelMutation := context.WithCancel(ctx)
	defer cancelMutation()
	mutationDone := make(chan mutationResult, 1)
	go func() {
		conn, tx, err := store.beginProfilePhotoMutationWithWait(mutationCtx, 27, 10*time.Second)
		mutationDone <- mutationResult{conn: conn, tx: tx, err: err}
	}()
	select {
	case <-locker.mutationWaitStarted:
	case <-time.After(time.Second):
		t.Fatal("profile mutation did not start waiting for the upload's profile lock")
	}

	uploadDone := make(chan error, 1)
	go func() {
		_, err := database.ExecContext(ctx, `INSERT INTO profile_upload_finalization (id) VALUES (1)`)
		uploadDone <- err
	}()
	select {
	case err := <-uploadDone:
		if err != nil {
			cancelMutation()
			t.Fatalf("complete profile upload while mutation waits: %v", err)
		}
	case <-time.After(time.Second):
		cancelMutation()
		select {
		case <-mutationDone:
		case <-time.After(time.Second):
			t.Fatal("profile mutation did not release its writer after cancellation")
		}
		if profileLockHeld {
			if _, err := locker.SessionUnlockPair(context.Background(), uploadConn, class, object); err != nil {
				t.Errorf("release profile upload session lock after mutation cancellation: %v", err)
			}
			profileLockHeld = false
		}
		select {
		case err := <-uploadDone:
			if err != nil {
				t.Errorf("profile upload finalization after cancellation: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("profile upload finalization remained blocked after mutation cancellation")
		}
		t.Fatal("profile mutation held the SQLite writer while waiting for the upload lock")
	}

	released, err := locker.SessionUnlockPair(ctx, uploadConn, class, object)
	profileLockHeld = false
	if err != nil || !released {
		t.Fatalf("release profile upload session lock = %t, %v; want true", released, err)
	}
	var result mutationResult
	select {
	case result = <-mutationDone:
	case <-time.After(time.Second):
		t.Fatal("profile mutation did not begin after upload completion released its lock")
	}
	if result.err != nil {
		t.Fatalf("begin profile mutation after upload completion: %v", result.err)
	}
	if err := result.tx.Commit(ctx); err != nil {
		result.conn.Release()
		t.Fatalf("commit profile mutation: %v", err)
	}
	result.conn.Release()

	var count int
	if err := database.QueryRowContext(ctx, `SELECT count(*) FROM profile_upload_finalization`).Scan(&count); err != nil {
		t.Fatalf("read completed profile upload: %v", err)
	}
	if count != 1 {
		t.Fatalf("completed profile upload rows = %d, want 1", count)
	}
}

func TestInProcessLocksReleaseOnPinnedSQLiteConnection(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "pinned-session-locks.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	pool := &sqlitePinnedSmokePool{sqliteSmokePool: &sqliteSmokePool{db: database}}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire pinned SQLite connection: %v", err)
	}
	other, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire second pinned SQLite connection: %v", err)
	}
	locker := NewInProcessLocker()
	claim := &fileAssemblyClaim{conn: conn, locker: locker}
	if err := claim.acquire(ctx, 81); err != nil {
		t.Fatalf("take file assembly claim: %v", err)
	}
	class, object, ok := profileOwnerLockKey(27)
	if !ok {
		t.Fatal("profile owner key was unavailable")
	}
	hold := &profileOwnerHold{class: class, obj: object, locker: locker}
	if err := hold.acquire(ctx, conn); err != nil {
		t.Fatalf("take profile owner hold: %v", err)
	}
	if acquired, err := locker.TrySessionLock(ctx, other, claim.key); err != nil || acquired {
		t.Fatalf("file claim contention before release = %t, %v; want false", acquired, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	if err := locker.SessionLockPair(waitCtx, other, class, object); !errors.Is(err, context.DeadlineExceeded) {
		cancel()
		t.Fatalf("profile hold contention before release = %v; want deadline exceeded", err)
	}
	cancel()

	locks := &profileLocks{conn: conn, claim: claim, hold: hold}
	if err := locks.release(); err != nil {
		t.Fatalf("release file claim and profile hold on pinned SQLite connection: %v", err)
	}
	if acquired, err := locker.TrySessionLock(ctx, other, claim.key); err != nil || !acquired {
		t.Fatalf("file claim after release = %t, %v; want free", acquired, err)
	}
	if released, err := locker.SessionUnlock(ctx, other, claim.key); err != nil || !released {
		t.Fatalf("release verification file claim = %t, %v; want true", released, err)
	}
	if err := locker.SessionLockPair(ctx, other, class, object); err != nil {
		t.Fatalf("profile hold after release: %v", err)
	}
	if released, err := locker.SessionUnlockPair(ctx, other, class, object); err != nil || !released {
		t.Fatalf("release verification profile hold = %t, %v; want true", released, err)
	}

	discardConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire pinned connection for discard: %v", err)
	}
	discardedClaim := &fileAssemblyClaim{conn: discardConn, locker: locker}
	if err := discardedClaim.acquire(ctx, 82); err != nil {
		t.Fatalf("take claim before discard: %v", err)
	}
	discardedHold := &profileOwnerHold{class: class, obj: object, locker: locker}
	if err := discardedHold.acquire(ctx, discardConn); err != nil {
		t.Fatalf("take profile hold before discard: %v", err)
	}
	discardedClaim.discard = true
	if err := (&profileLocks{conn: discardConn, claim: discardedClaim, hold: discardedHold}).release(); err == nil {
		t.Fatal("discard without Hijack returned nil, want a surfaced cleanup error")
	}
	if acquired, err := locker.TrySessionLock(ctx, other, fileAssemblyLockKey(82)); err != nil || !acquired {
		t.Fatalf("discarded file claim = %t, %v; want free", acquired, err)
	}
	if released, err := locker.SessionUnlock(ctx, other, fileAssemblyLockKey(82)); err != nil || !released {
		t.Fatalf("release verification discarded claim = %t, %v; want true", released, err)
	}
	if err := locker.SessionLockPair(ctx, other, class, object); err != nil {
		t.Fatalf("discarded profile hold = %v; want free", err)
	}
	if released, err := locker.SessionUnlockPair(ctx, other, class, object); err != nil || !released {
		t.Fatalf("release verification discarded profile hold = %t, %v; want true", released, err)
	}

	claimUnlockFailure := errors.New("test file claim unlock failure")
	failedClaimConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire pinned connection for failed claim unlock: %v", err)
	}
	failedClaim := &fileAssemblyClaim{conn: failedClaimConn, locker: locker}
	if err := failedClaim.acquire(ctx, 83); err != nil {
		t.Fatalf("take claim before failed unlock: %v", err)
	}
	failedClaim.unlockHook = func(context.Context, DBTX, int64) (bool, error) {
		return false, claimUnlockFailure
	}
	if err := failedClaim.release(); !errors.Is(err, claimUnlockFailure) {
		t.Fatalf("fileAssemblyClaim.release() error = %v, want surfaced %v", err, claimUnlockFailure)
	}
	if acquired, err := locker.TrySessionLock(ctx, other, fileAssemblyLockKey(83)); err != nil || !acquired {
		t.Fatalf("failed-unlock file claim = %t, %v; want free after release", acquired, err)
	}
	if released, err := locker.SessionUnlock(ctx, other, fileAssemblyLockKey(83)); err != nil || !released {
		t.Fatalf("release verification failed-unlock claim = %t, %v; want true", released, err)
	}

	unlockFailure := errors.New("test profile owner unlock failure")
	failedUnlockLocker := &sqliteFailingProfileUnlockLocker{InProcessLocker: locker, err: unlockFailure}
	profileConn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire pinned connection for failed profile unlock: %v", err)
	}
	failedHold := &profileOwnerHold{class: class, obj: object, locker: failedUnlockLocker}
	if err := failedHold.acquire(ctx, profileConn); err != nil {
		t.Fatalf("take profile hold before failed unlock: %v", err)
	}
	failedLocks := &profileLocks{
		conn:  profileConn,
		claim: &fileAssemblyClaim{conn: profileConn, locker: failedUnlockLocker},
		hold:  failedHold,
	}
	if err := failedLocks.release(); !errors.Is(err, unlockFailure) {
		t.Fatalf("profileLocks.release() error = %v, want surfaced %v", err, unlockFailure)
	}
	if err := locker.SessionLockPair(ctx, other, class, object); err != nil {
		t.Fatalf("profile hold after failed unlock discard: %v", err)
	}
	if released, err := locker.SessionUnlockPair(ctx, other, class, object); err != nil || !released {
		t.Fatalf("release verification after failed profile unlock = %t, %v; want true", released, err)
	}
}

func TestProfilePhotoMutationConnReturnsErrorsAfterRelease(t *testing.T) {
	ctx := context.Background()
	database, err := sqlite.Open(filepath.Join(t.TempDir(), "released-profile-mutation-conn.db"), bytes.Repeat([]byte{0x42}, 32), sqlite.Options{})
	if err != nil {
		t.Fatalf("open encrypted SQLite database: %v", err)
	}
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close SQLite database: %v", err)
		}
	})
	pool := &sqlitePinnedSmokePool{sqliteSmokePool: &sqliteSmokePool{db: database}}
	base, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire pinned connection: %v", err)
	}
	locker := NewInProcessLocker()
	class, object, ok := profileOwnerLockKey(27)
	if !ok {
		t.Fatal("profile owner key was unavailable")
	}
	if err := locker.SessionLockPair(ctx, base, class, object); err != nil {
		t.Fatalf("take profile lock: %v", err)
	}
	conn := &profilePhotoMutationConn{PoolConn: base, locker: locker, class: class, object: object, lockHeld: true}
	conn.Release()
	conn.Release()
	if _, err := conn.Exec(ctx, "SELECT 1"); err == nil {
		t.Fatal("Exec after Release succeeded")
	}
	rows, queryErr := conn.Query(ctx, "SELECT 1")
	if rows != nil {
		rows.Close()
	}
	if queryErr == nil {
		t.Fatal("Query after Release succeeded")
	}
	if err := conn.QueryRow(ctx, "SELECT 1").Scan(new(int)); err == nil {
		t.Fatal("QueryRow after Release succeeded")
	}
	if _, err := conn.Begin(ctx); err == nil {
		t.Fatal("Begin after Release succeeded")
	}
	if _, err := conn.BeginTx(ctx, pgx.TxOptions{}); err == nil {
		t.Fatal("BeginTx after Release succeeded")
	}
	if conn.Conn() != nil || conn.Hijack() != nil {
		t.Fatal("released connection still exposes a raw session")
	}
}

// The smoke pool exposes the existing Store transaction seam while the SQLite
// backend owns query execution through its generated query adapter.
type sqliteSmokePool struct {
	mu     sync.Mutex
	db     *sqlite.DB
	active *sqlite.Tx
	begin  chan struct{}
}

func (pool *sqliteSmokePool) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("raw PostgreSQL execution is unavailable in the SQLite smoke pool")
}

func (pool *sqliteSmokePool) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("raw PostgreSQL queries are unavailable in the SQLite smoke pool")
}

func (pool *sqliteSmokePool) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func (pool *sqliteSmokePool) Begin(ctx context.Context) (Tx, error) {
	if pool.begin != nil {
		select {
		case pool.begin <- struct{}{}:
		default:
		}
	}
	tx, err := pool.db.BeginWriteTx(ctx)
	if err != nil {
		return nil, err
	}
	pool.mu.Lock()
	pool.active = tx
	pool.mu.Unlock()
	return &sqliteSmokeTx{pool: pool, tx: tx}, nil
}

func (pool *sqliteSmokePool) BeginTx(context.Context, pgx.TxOptions) (Tx, error) {
	return nil, errors.New("SQLite smoke pool does not support transaction options")
}

func (pool *sqliteSmokePool) Acquire(context.Context) (PoolConn, error) {
	return nil, errors.New("SQLite smoke pool does not expose pinned connections")
}

func (*sqliteSmokePool) Close() {}

func (pool *sqliteSmokePool) currentTx() *sqlite.Tx {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.active
}

type sqlitePinnedSmokePool struct{ *sqliteSmokePool }

func (pool *sqlitePinnedSmokePool) Acquire(context.Context) (PoolConn, error) {
	return &sqlitePinnedSmokeConn{sqliteSmokePool: pool.sqliteSmokePool}, nil
}

type sqlitePinnedSmokeConn struct{ *sqliteSmokePool }

func (*sqlitePinnedSmokeConn) Conn() *pgx.Conn   { return nil }
func (*sqlitePinnedSmokeConn) Hijack() *pgx.Conn { return nil }
func (*sqlitePinnedSmokeConn) Release()          {}

type sqliteProfileMutationOrderingLocker struct {
	*InProcessLocker

	uploadConn          DBTX
	mutationWaitStarted chan struct{}
	waitStartedOnce     sync.Once
}

type sqliteFailingProfileUnlockLocker struct {
	*InProcessLocker

	err error
}

func (locker *sqliteFailingProfileUnlockLocker) SessionUnlockPair(context.Context, DBTX, int32, int32) (bool, error) {
	return false, locker.err
}

func (locker *sqliteProfileMutationOrderingLocker) signalMutationWait() {
	locker.waitStartedOnce.Do(func() { close(locker.mutationWaitStarted) })
}

func (locker *sqliteProfileMutationOrderingLocker) SessionLockPair(ctx context.Context, conn DBTX, class, object int32) error {
	if conn != locker.uploadConn {
		locker.signalMutationWait()
	}
	return locker.InProcessLocker.SessionLockPair(ctx, conn, class, object)
}

func (locker *sqliteProfileMutationOrderingLocker) TryXactLockPair(ctx context.Context, tx Tx, class, object int32) (bool, error) {
	locker.signalMutationWait()
	return locker.InProcessLocker.TryXactLockPair(ctx, tx, class, object)
}

type sqliteSmokeTx struct {
	pool *sqliteSmokePool
	tx   *sqlite.Tx
}

func (tx *sqliteSmokeTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("raw PostgreSQL execution is unavailable in the SQLite smoke transaction")
}

func (tx *sqliteSmokeTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("raw PostgreSQL queries are unavailable in the SQLite smoke transaction")
}

func (tx *sqliteSmokeTx) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func (tx *sqliteSmokeTx) Commit(context.Context) error {
	err := tx.tx.Commit()
	tx.pool.mu.Lock()
	tx.pool.active = nil
	tx.pool.mu.Unlock()
	return err
}

func (tx *sqliteSmokeTx) CommitWithPostCommitHook(ctx context.Context, hook func()) error {
	err := tx.tx.CommitWithPostCommitHook(ctx, hook)
	tx.pool.mu.Lock()
	tx.pool.active = nil
	tx.pool.mu.Unlock()
	return err
}

func (tx *sqliteSmokeTx) OnFinish(hook func()) bool { return tx.tx.OnFinish(hook) }

func (tx *sqliteSmokeTx) Rollback(context.Context) error {
	err := tx.tx.Rollback()
	tx.pool.mu.Lock()
	tx.pool.active = nil
	tx.pool.mu.Unlock()
	return err
}

func (tx *sqliteSmokeTx) IsSQLiteWriteTransaction() bool { return tx.tx.IsSQLiteWriteTransaction() }

type sqliteSmokeDBQueries struct{ db *sqlite.DB }

func (queries sqliteSmokeDBQueries) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return queries.db.ExecContext(ctx, query, args...)
}

func (queries sqliteSmokeDBQueries) QueryContext(ctx context.Context, query string, args ...any) (*sqlite.Rows, error) {
	return queries.db.WriteQueryContext(ctx, query, args...)
}

func (queries sqliteSmokeDBQueries) WriteQueryContext(ctx context.Context, query string, args ...any) (*sqlite.Rows, error) {
	return queries.db.WriteQueryContext(ctx, query, args...)
}

func (queries sqliteSmokeDBQueries) QueryRowContext(ctx context.Context, query string, args ...any) *sqlite.Row {
	return queries.db.WriteQueryRowContext(ctx, query, args...)
}

func (queries sqliteSmokeDBQueries) WriteQueryRowContext(ctx context.Context, query string, args ...any) *sqlite.Row {
	return queries.db.WriteQueryRowContext(ctx, query, args...)
}

func (queries sqliteSmokeDBQueries) ReadQueryRowContext(ctx context.Context, query string, args ...any) *sqlite.Row {
	return queries.db.QueryRowContext(ctx, query, args...)
}

type sqliteSmokeTxQueries struct{ tx *sqlite.Tx }

func (queries sqliteSmokeTxQueries) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return queries.tx.ExecContext(ctx, query, args...)
}

func (queries sqliteSmokeTxQueries) QueryContext(ctx context.Context, query string, args ...any) (*sqlite.Rows, error) {
	return queries.tx.QueryContext(ctx, query, args...)
}

func (queries sqliteSmokeTxQueries) WriteQueryContext(ctx context.Context, query string, args ...any) (*sqlite.Rows, error) {
	return queries.tx.WriteQueryContext(ctx, query, args...)
}

func (queries sqliteSmokeTxQueries) QueryRowContext(ctx context.Context, query string, args ...any) *sqlite.Row {
	return queries.tx.QueryRowContext(ctx, query, args...)
}

func (queries sqliteSmokeTxQueries) WriteQueryRowContext(ctx context.Context, query string, args ...any) *sqlite.Row {
	return queries.tx.WriteQueryRowContext(ctx, query, args...)
}

type sqliteSmokeLocker struct{ Locker }

func (sqliteSmokeLocker) XactLock(context.Context, Tx, int64) error { return nil }
func (sqliteSmokeLocker) ReleaseSessionLocks(DBTX) error            { return nil }
func (sqliteSmokeLocker) ReleaseTransactionLocks(Tx) error          { return nil }
func (sqliteSmokeLocker) SessionLocksBeforeWrite() bool             { return false }

type sqliteSmokeNotifier struct{ Notifier }

func (sqliteSmokeNotifier) Notify(context.Context, string, string) error { return nil }

type sqliteCommitRetryNotifier struct {
	notifications chan transactionNotification
}

func (notifier *sqliteCommitRetryNotifier) Notify(_ context.Context, channel, payload string) error {
	notifier.notifications <- transactionNotification{channel: channel, payload: payload}
	return nil
}

func (*sqliteCommitRetryNotifier) NotifyTx(_ context.Context, tx NotifyingTx, channel, payload string) error {
	return tx.bufferNotification(channel, payload)
}

func (*sqliteCommitRetryNotifier) Listen(context.Context, string, []string) (NotificationTransport, error) {
	return nil, errors.New("SQLite commit retry test notifier does not listen")
}
