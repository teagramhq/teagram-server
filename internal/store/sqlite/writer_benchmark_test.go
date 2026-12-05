//nolint:testpackage // benchmark uses the internal toggle for a pre-group writer baseline.
package sqlite

import (
	"context"
	"io/fs"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func BenchmarkSQLiteWritesPerSecond(b *testing.B) {
	for _, test := range []struct {
		name           string
		useWriterGroup bool
	}{
		{name: "group_commit_on", useWriterGroup: true},
		{name: "group_commit_off"},
	} {
		b.Run(test.name, func(b *testing.B) {
			migrations, err := fs.Sub(embeddedMigrations, "migrations_sqlite")
			if err != nil {
				b.Fatalf("locate embedded migrations: %v", err)
			}
			database, err := openWithMigrationsAndWriterGroup(context.Background(), filepath.Join(b.TempDir(), "benchmark.db"), testKey(), Options{}, migrations, test.useWriterGroup)
			if err != nil {
				b.Fatalf("open SQLite database: %v", err)
			}
			b.Cleanup(func() {
				if err := database.Close(); err != nil {
					b.Errorf("close SQLite database: %v", err)
				}
			})
			if _, err := database.ExecContext(context.Background(), `CREATE TABLE benchmark_writes (id INTEGER PRIMARY KEY)`); err != nil {
				b.Fatalf("create benchmark table: %v", err)
			}

			var nextID atomic.Int64
			var firstErr error
			var errorOnce sync.Once
			b.SetParallelism(4)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(parallel *testing.PB) {
				for parallel.Next() {
					id := nextID.Add(1)
					if _, err := database.ExecContext(context.Background(), `INSERT INTO benchmark_writes (id) VALUES (?)`, id); err != nil {
						errorOnce.Do(func() { firstErr = err })
						return
					}
				}
			})
			b.StopTimer()
			if firstErr != nil {
				b.Fatalf("insert benchmark row: %v", firstErr)
			}
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "writes/s")
		})
	}
}
