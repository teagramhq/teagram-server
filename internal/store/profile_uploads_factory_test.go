//nolint:testpackage // This test intercepts the store's private query factory to verify its transaction binding.
package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store/db"
)

type profileUploadQueryTargets struct {
	receipts           []DBTX
	receiptConnections []*pgx.Conn
	partModes          []string
	files              []DBTX
	fileConnections    []*pgx.Conn
	sqlite             bool
}

type profileUploadQueryRecorder struct {
	Querier

	dbtx    DBTX
	targets *profileUploadQueryTargets
}

func (q *profileUploadQueryRecorder) ProfileUploadReceipt(ctx context.Context, arg db.ProfileUploadReceiptParams) (db.ProfileUploadReceipt, error) {
	q.targets.receipts = append(q.targets.receipts, q.dbtx)
	if conn, ok := q.dbtx.(PoolConn); ok {
		q.targets.receiptConnections = append(q.targets.receiptConnections, conn.Conn())
	}
	return q.Querier.ProfileUploadReceipt(ctx, arg)
}

func (q *profileUploadQueryRecorder) UploadPartRefs(ctx context.Context, arg db.UploadPartRefsParams) ([]db.UploadPartRefsRow, error) {
	tx, ok := q.dbtx.(Tx)
	if !ok {
		return nil, fmt.Errorf("UploadPartRefs query target has type %T, want Tx", q.dbtx)
	}
	if q.targets.sqlite {
		q.targets.partModes = append(q.targets.partModes, "sqlite")
		return q.Querier.UploadPartRefs(ctx, arg)
	}
	var isolation, readOnly string
	if err := tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&isolation); err != nil {
		return nil, err
	}
	if err := tx.QueryRow(ctx, "SHOW transaction_read_only").Scan(&readOnly); err != nil {
		return nil, err
	}
	q.targets.partModes = append(q.targets.partModes, isolation+"/"+readOnly)
	return q.Querier.UploadPartRefs(ctx, arg)
}

func (q *profileUploadQueryRecorder) SQLiteFileIDCeiling(ctx context.Context) (int64, error) {
	reader, ok := q.Querier.(interface {
		SQLiteFileIDCeiling(context.Context) (int64, error)
	})
	if !ok {
		return 0, fmt.Errorf("query target %T cannot read SQLite file ID ceiling", q.Querier)
	}
	return reader.SQLiteFileIDCeiling(ctx)
}

func (q *profileUploadQueryRecorder) ProfileFileForOwner(ctx context.Context, arg db.ProfileFileForOwnerParams) (db.ProfileFileForOwnerRow, error) {
	q.targets.files = append(q.targets.files, q.dbtx)
	if conn, ok := q.dbtx.(PoolConn); ok {
		q.targets.fileConnections = append(q.targets.fileConnections, conn.Conn())
	}
	return q.Querier.ProfileFileForOwner(ctx, arg)
}

func TestProfileUploadReadsUseStoreQuerierFactory(t *testing.T) {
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

	owner, err := s.CreateUser(ctx, fmt.Sprintf("+1555%010d", time.Now().UnixNano()%10_000_000_000))
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if err := s.SaveUploadPart(ctx, owner.ID, 887, 0, []byte("part"), 1<<20); err != nil {
		t.Fatalf("save upload part: %v", err)
	}

	targets := &profileUploadQueryTargets{sqlite: s.isSQLite()}
	baseFactory := s.queryForDBTX
	s.queryForDBTX = func(dbtx DBTX) Querier {
		var base Querier = db.New(dbtx)
		if baseFactory != nil {
			base = baseFactory(dbtx)
		}
		return &profileUploadQueryRecorder{Querier: base, dbtx: dbtx, targets: targets}
	}

	assemblyFailure := errors.New("test assembly failure")
	request := ProfileUploadRequest{
		OwnerID: owner.ID, ClientFileID: 887, Parts: 1,
		MimeType: "image/jpeg", FileName: "profile.jpg",
		MaxFileBytes: 1 << 20, MaxUserBytes: 1 << 20, GalleryCap: 1,
		Assemble: func(ProfileAssembly) (PhotoDimensions, error) {
			return PhotoDimensions{}, assemblyFailure
		},
	}
	if _, err := s.ProfileUpload(ctx, request); !errors.Is(err, assemblyFailure) {
		t.Fatalf("first profile upload error = %v, want assembly failure", err)
	}
	request.Assemble = func(assembly ProfileAssembly) (PhotoDimensions, error) {
		if _, err := blobs.Put(ctx, blob.Key(assembly.File.ID), bytes.NewReader([]byte("part"))); err != nil {
			return PhotoDimensions{}, err
		}
		return PhotoDimensions{Width: 10, Height: 10}, nil
	}
	if _, err := s.ProfileUpload(ctx, request); err != nil {
		t.Fatalf("retry profile upload: %v", err)
	}

	if len(targets.receipts) < 2 {
		t.Fatalf("profile receipt query targets = %d, want both attempts", len(targets.receipts))
	}
	if len(targets.files) != 1 {
		t.Fatalf("profile file query targets = %d, want one", len(targets.files))
	}
	if targets.sqlite {
		if !slices.Contains(targets.partModes, "sqlite") {
			t.Fatalf("parts query transaction modes = %v, want SQLite transaction", targets.partModes)
		}
		for i, target := range targets.receipts {
			if target == nil {
				t.Fatalf("receipt query target %d is nil", i)
			}
		}
		if targets.files[0] == nil {
			t.Fatal("file query target is nil")
		}
		return
	}
	for i, target := range targets.receipts {
		if _, ok := target.(PoolConn); !ok {
			t.Fatalf("receipt query target %d has type %T, want pinned PoolConn", i, target)
		}
	}
	if !slices.Contains(targets.partModes, "repeatable read/on") {
		t.Fatalf("parts query transaction modes = %v, want read-only repeatable read", targets.partModes)
	}
	if _, ok := targets.files[0].(PoolConn); !ok {
		t.Fatalf("file query target has type %T, want pinned PoolConn", targets.files[0])
	}
	if len(targets.receiptConnections) < 2 || len(targets.fileConnections) != 1 {
		t.Fatalf("captured pinned connections: receipts=%d files=%d, want at least two and one", len(targets.receiptConnections), len(targets.fileConnections))
	}
	if targets.receiptConnections[1] != targets.fileConnections[0] {
		t.Fatal("receipt and file reads did not use the same pinned connection")
	}
}
