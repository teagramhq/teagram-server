package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/store"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

// The receipt snapshots include every column, so accidental changes to saved
// results, identity or local_no_change rows are visible as well as state changes.
func erasureFlushReceiptSnapshot(t *testing.T, ctx context.Context, q store.Querier, f messageDeleteReceiptFixture) []byte {
	t.Helper()
	row, err := q.MessageDeleteReceiptByOwnerIdentity(ctx, messageDeleteIdentity(f))
	if err != nil {
		t.Fatalf("read receipt snapshot: %v", err)
	}
	encoded, err := json.Marshal(map[string]any{
		"owner_id": row.OwnerID, "auth_key_id": row.AuthKeyID,
		"session_id": row.SessionID, "msg_id": row.MsgID,
		"method": row.Method, "id_space": row.IDSpace,
		"revoke": row.Revoke, "target_ids": row.TargetIds,
		"pts": row.Pts, "pts_count": row.PtsCount,
		"receipt_key": row.ReceiptKey, "state": row.State,
		"operation_key": row.OperationKey, "epoch": row.Epoch,
		"stream_id": row.StreamID, "position": row.Position,
		"confirmed_at": row.ConfirmedAt, "local_completed_at": row.LocalCompletedAt,
		"retain_until": row.RetainUntil,
	})
	if err != nil {
		t.Fatalf("encode receipt snapshot: %v", err)
	}
	return encoded
}

func erasureFlushReceiptFixture(t *testing.T, owner int64, s erasureFlushStream) messageDeleteReceiptFixture {
	t.Helper()
	f := messageDeletePendingFixture(t, owner)
	position := int64(1)
	f.operationKey, f.epoch, f.streamID, f.position = s.keys[0], &s.epoch, s.stream, &position
	return f
}

func TestErasureFlushConfirmsOnlyMatchingPendingReceipt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	storeDB := open(t)
	conn := store.StoreDBTXForTest(storeDB)
	if err := store.ExecStoreSQLForTest(ctx, storeDB, `UPDATE server_administration SET election_closed = true WHERE singleton_id = 1`); err != nil {
		t.Fatalf("close server administrator election: %v", err)
	}
	q := store.QueriesForTest(storeDB)
	outbox := erasureFlushOutbox(t, ctx, q, 1, 1)
	owner := messageDeleteReceiptOwner(t, ctx, conn, "+15551861001")
	f := erasureFlushReceiptFixture(t, owner, outbox)
	if err := messageDeleteReceiptRawInsert(ctx, conn, f); err != nil {
		t.Fatal(err)
	}
	untouched := make([]messageDeleteReceiptFixture, 0, 5)
	for i, field := range []string{"key", "epoch", "stream", "position", "local_no_change"} {
		other := erasureFlushReceiptFixture(t, owner, outbox)
		other.msgID += int64(4 * (i + 1))
		switch field {
		case "key":
			key := erasureLedgerOpKey(t)
			other.operationKey = key[:]
		case "epoch":
			epoch := int64(2)
			other.epoch = &epoch
		case "stream":
			stream := erasureLedgerStream(t)
			other.streamID = stream[:]
		case "position":
			position := int64(2)
			other.position = &position
		case "local_no_change":
			anchor := time.Now().UTC().Add(-time.Hour)
			other = messageDeleteNoChangeRetentionFixture(t, owner, int64(4*(i+1)), anchor, anchor.Add(messageDeleteReceiptRetentionFloor))
		}
		if err := messageDeleteReceiptRawInsert(ctx, conn, other); err != nil {
			t.Fatal(err)
		}
		untouched = append(untouched, other)
	}
	before := make([][]byte, len(untouched))
	for i, other := range untouched {
		before[i] = erasureFlushReceiptSnapshot(t, ctx, q, other)
	}
	generation := erasureFlushMustGrant(t, ctx, q, outbox, erasureFlushHolder(t), 1)
	// Use a transaction clock established before confirmation, rather than a
	// statement clock, and verify that both persisted timestamps use that anchor.
	tx, err := store.BeginForTest(ctx, storeDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil && !errors.Is(err, pgx.ErrTxClosed) && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("roll back erasure receipt transaction: %v", err)
		}
	}()
	var beforeConfirmation time.Time
	if store.StoreIsSQLiteForTest(storeDB) {
		var ok bool
		beforeConfirmation, ok = store.SQLiteTransactionStartedAtForTest(tx)
		if !ok {
			t.Fatal("read SQLite transaction start clock")
		}
	} else if err := tx.QueryRow(ctx, `SELECT transaction_timestamp()`).Scan(&beforeConfirmation); err != nil {
		t.Fatal(err)
	}
	// Leave the transaction open long enough to distinguish its stable clock
	// from a wall-clock sample taken by the receipt update statement.
	time.Sleep(100 * time.Millisecond)
	qtx := store.QueriesForTxForTest(storeDB, tx)
	erasureFlushWantConfirm(t, ctx, qtx, outbox, 1, generation, erasureFlushMatchingProof(outbox, 1, 1), 1)
	row, err := qtx.MessageDeleteReceiptByOwnerIdentity(ctx, db.MessageDeleteReceiptByOwnerIdentityParams{
		OwnerID: f.ownerID, AuthKeyID: f.authKeyID, SessionID: f.sessionID, MsgID: f.msgID,
	})
	if err != nil {
		t.Fatal(err)
	}
	var afterConfirmation time.Time
	if !store.StoreIsSQLiteForTest(storeDB) {
		if err := tx.QueryRow(ctx, `SELECT transaction_timestamp()`).Scan(&afterConfirmation); err != nil {
			t.Fatal(err)
		}
		if !afterConfirmation.Equal(beforeConfirmation) {
			t.Fatalf("PostgreSQL transaction clock changed during confirmation: %s -> %s", beforeConfirmation, afterConfirmation)
		}
	}
	if row.State != "confirmed" || !row.ConfirmedAt.Valid ||
		!row.ConfirmedAt.Time.Equal(beforeConfirmation) ||
		!row.RetainUntil.Valid || !row.RetainUntil.Time.Equal(beforeConfirmation.Add(97*24*time.Hour)) {
		t.Fatalf("confirmation did not exactly anchor receipt retention: %+v, transaction clock %v, after clock %v", row, beforeConfirmation, afterConfirmation)
	}
	for i, other := range untouched {
		if after := erasureFlushReceiptSnapshot(t, ctx, qtx, other); !bytes.Equal(after, before[i]) {
			t.Fatalf("unrelated receipt changed: before %s, after %s", before[i], after)
		}
	}
	// Rollback must restore both sides of the coupling together.
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := erasureFlushConfirmations(t, ctx, q, outbox); len(got) != 0 {
		t.Fatalf("confirmation survived rollback: %+v", got)
	}
	var state string
	if err := conn.QueryRow(ctx, `SELECT state FROM message_delete_receipts WHERE receipt_key=$1`, f.receiptKey).Scan(&state); err != nil || state != "pending" {
		t.Fatalf("receipt survived rollback: state %s, err %v", state, err)
	}
}

func TestErasureFlushRefusedAndRepeatedConfirmationLeaveReceiptsUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	storeDB := open(t)
	conn := store.StoreDBTXForTest(storeDB)
	if err := store.ExecStoreSQLForTest(ctx, storeDB, `UPDATE server_administration SET election_closed = true WHERE singleton_id = 1`); err != nil {
		t.Fatalf("close server administrator election: %v", err)
	}
	q := store.QueriesForTest(storeDB)
	outbox := erasureFlushOutbox(t, ctx, q, 1, 1)
	owner := messageDeleteReceiptOwner(t, ctx, conn, "+15551861002")
	f := erasureFlushReceiptFixture(t, owner, outbox)
	if err := messageDeleteReceiptRawInsert(ctx, conn, f); err != nil {
		t.Fatal(err)
	}
	generation := erasureFlushMustGrant(t, ctx, q, outbox, erasureFlushHolder(t), 1)
	proof := erasureFlushMatchingProof(outbox, 1, 1)
	before := erasureFlushReceiptSnapshot(t, ctx, q, f)
	erasureFlushWantConfirm(t, ctx, q, outbox, 1, generation+1, proof, 0)
	if after := erasureFlushReceiptSnapshot(t, ctx, q, f); !bytes.Equal(before, after) {
		t.Fatalf("refusal changed receipt: %s -> %s", before, after)
	}
	erasureFlushWantConfirm(t, ctx, q, outbox, 1, generation, proof, 1)
	before = erasureFlushReceiptSnapshot(t, ctx, q, f)
	// A late pending reference must not be updated by an already-confirmed
	// insert. This catches coupling based on stored evidence instead of RETURNING.
	late := erasureFlushReceiptFixture(t, owner, outbox)
	late.msgID += 4
	if err := messageDeleteReceiptRawInsert(ctx, conn, late); err != nil {
		t.Fatal(err)
	}
	lateBefore := erasureFlushReceiptSnapshot(t, ctx, q, late)
	erasureFlushWantConfirm(t, ctx, q, outbox, 1, generation, proof, 0)
	if after := erasureFlushReceiptSnapshot(t, ctx, q, f); !bytes.Equal(before, after) {
		t.Fatalf("repeat changed confirmed receipt: %s -> %s", before, after)
	}
	if after := erasureFlushReceiptSnapshot(t, ctx, q, late); !bytes.Equal(lateBefore, after) {
		t.Fatalf("repeat changed pending receipt: %s -> %s", lateBefore, after)
	}
}
