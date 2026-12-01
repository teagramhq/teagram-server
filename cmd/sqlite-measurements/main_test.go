package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func TestWorkloadRowsCloseOnMismatch(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "store.db"), bytesOfLength(32, 0x5a), sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(context.Background(), `SELECT 2, 'row-00002'`)
	if err != nil {
		t.Fatalf("query mismatched workload row: %v", err)
	}

	panicked := false
	func() {
		defer func() { panicked = recover() != nil }()
		scanWorkloadRows(rows)
	}()
	if !panicked {
		if err := rows.Close(); err != nil {
			t.Errorf("close workload rows after an unexpected successful scan: %v", err)
		}
		t.Fatal("scanWorkloadRows did not report the mismatched row")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close() after workload mismatch: %v", err)
		}
	case <-time.After(2 * time.Second):
		if err := rows.Close(); err != nil {
			t.Errorf("close mismatched workload rows: %v", err)
		}
		select {
		case err := <-closeDone:
			if err != nil {
				t.Errorf("Close() after releasing mismatched cursor: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("Close() remained blocked after releasing mismatched cursor")
		}
		t.Fatal("Close() blocked because the workload cursor was not closed on mismatch")
	}
}
