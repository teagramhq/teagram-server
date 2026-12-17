package dbsqlite

import "testing"

func TestSQLiteGeneratedArrayValueValidatesIndex(t *testing.T) {
	if got, err := sqliteGeneratedArrayValue([]string{"present"}, 0); err != nil || got != "present" {
		t.Fatalf("in-range value = (%v, %v), want (present, nil)", got, err)
	}
	if got, err := sqliteGeneratedArrayValue([]string{"present"}, 1); err == nil || got != nil {
		t.Fatalf("out-of-range value = (%v, %v), want (nil, error)", got, err)
	}
}
