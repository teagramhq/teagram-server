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

func TestSQLiteGeneratedOptionalArrayValuePadsMissingTailWithNull(t *testing.T) {
	if got, err := sqliteGeneratedOptionalArrayValue([]int64{7}, 0); err != nil || got != int64(7) {
		t.Fatalf("in-range optional value = (%v, %v), want (7, nil)", got, err)
	}
	if got, err := sqliteGeneratedOptionalArrayValue([]int64{7}, 1); err != nil || got != nil {
		t.Fatalf("missing optional value = (%v, %v), want (nil, nil)", got, err)
	}
}

func TestSQLiteGeneratedValidateOptionalArrayLengthRejectsLongerTail(t *testing.T) {
	if err := sqliteGeneratedValidateOptionalArrayLength("Entities", []string{"[]", "[]", "[]"}, 2); err == nil {
		t.Fatal("optional array longer than rows was accepted")
	}
	if err := sqliteGeneratedValidateOptionalArrayLength("Entities", []string{"[]"}, 2); err != nil {
		t.Fatalf("short optional array was rejected: %v", err)
	}
}
