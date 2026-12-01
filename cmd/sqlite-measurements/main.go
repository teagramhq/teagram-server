package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/teagramhq/teagram-server/internal/store/sqlite"
)

func main() {
	if len(os.Args) < 2 {
		panic("expected mode: cold, idle, or workload")
	}
	switch os.Args[1] {
	case "cold":
		coldOpen()
	case "idle":
		idleRSS()
	case "workload":
		workload()
	default:
		panic("unknown mode: " + os.Args[1])
	}
}

func open(path string) (*sqlite.DB, error) {
	return sqlite.Open(path, bytesOfLength(32, 0x5a), sqlite.Options{})
}

func bytesOfLength(length int, value byte) []byte {
	result := make([]byte, length)
	for i := range result {
		result[i] = value
	}
	return result
}

func coldOpen() {
	dir, err := os.MkdirTemp("", "sqlite-cold-")
	if err != nil {
		panic(err)
	}
	defer removeDirectory(dir)
	start := time.Now()
	db, err := open(filepath.Join(dir, "store.db"))
	if err != nil {
		panic(err)
	}
	elapsed := time.Since(start)
	if err := db.Close(); err != nil {
		panic(err)
	}
	fmt.Printf("cold_open_ms=%d\n", elapsed.Milliseconds())
}

func idleRSS() {
	dir, err := os.MkdirTemp("", "sqlite-idle-")
	if err != nil {
		panic(err)
	}
	defer removeDirectory(dir)
	db, err := open(filepath.Join(dir, "store.db"))
	if err != nil {
		panic(err)
	}
	defer closeDB(db)
	for range 4 {
		result, err := db.QueryContext(context.Background(), `SELECT 1 UNION ALL SELECT 2`)
		if err != nil {
			panic(err)
		}
		defer closeRows([]*sqlite.Rows{result})
		if !result.Next() {
			panic(result.Err())
		}
	}
	runtime.GC()
	fmt.Printf("idle_rss_mib=%.1f\n", residentMiB())
}

func workload() {
	dir, err := os.MkdirTemp("", "sqlite-workload-")
	if err != nil {
		panic(err)
	}
	defer removeDirectory(dir)
	start := time.Now()
	db, err := open(filepath.Join(dir, "store.db"))
	if err != nil {
		panic(err)
	}
	defer closeDB(db)
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE workload (id INTEGER PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		panic(err)
	}
	if _, err := db.ExecContext(context.Background(), `WITH RECURSIVE seq(id) AS (VALUES(1) UNION ALL SELECT id + 1 FROM seq WHERE id < 10000) INSERT INTO workload(id, value) SELECT id, 'row-' || printf('%05d', id) FROM seq`); err != nil {
		panic(err)
	}
	rows, err := db.QueryContext(context.Background(), `SELECT id, value FROM workload ORDER BY id`)
	if err != nil {
		panic(err)
	}
	count := scanWorkloadRows(rows)
	elapsed := time.Since(start)
	fmt.Printf("workload_ms=%d rows=%d rss_mib=%.1f\n", elapsed.Milliseconds(), count, residentMiB())
}

func scanWorkloadRows(rows *sqlite.Rows) int {
	rowsOpen := true
	defer func() {
		if rowsOpen {
			closeRows([]*sqlite.Rows{rows})
		}
	}()
	count := 0
	for rows.Next() {
		var id int
		var value string
		if err := rows.Scan(&id, &value); err != nil {
			panic(err)
		}
		want := fmt.Sprintf("row-%05d", id)
		if id != count+1 || value != want {
			panic(fmt.Sprintf("row %d: id=%d value=%q, want %q", count, id, value, want))
		}
		count++
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	rowsOpen = false
	if err := rows.Close(); err != nil {
		panic(err)
	}
	if count != 10_000 {
		panic(fmt.Sprintf("read %d rows, want 10000", count))
	}
	return count
}

func residentMiB() float64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		panic(err)
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		panic("invalid /proc/self/statm")
	}
	residentPages, err := strconv.Atoi(fields[1])
	if err != nil {
		panic(err)
	}
	rssKiB := residentPages * os.Getpagesize() / 1024
	return float64(rssKiB) / 1024
}

func closeDB(db *sqlite.DB) {
	if err := db.Close(); err != nil {
		panic(err)
	}
}

func closeRows(rows []*sqlite.Rows) {
	for _, result := range rows {
		if err := result.Close(); err != nil {
			panic(err)
		}
	}
}

func removeDirectory(path string) {
	if err := os.RemoveAll(path); err != nil {
		panic(err)
	}
}
