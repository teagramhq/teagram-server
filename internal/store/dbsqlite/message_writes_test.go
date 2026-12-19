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

func TestSQLiteGeneratedValidatesTextAndEntities(t *testing.T) {
	for _, value := range []string{string([]byte{0xff}), "bad\x00text"} {
		if err := sqliteGeneratedValidateTextValues("Texts", []string{value}); err == nil {
			t.Fatalf("invalid text %q was accepted", value)
		}
		if err := sqliteGeneratedValidateEntities([]string{value}); err == nil {
			t.Fatalf("invalid entity text %q was accepted", value)
		}
	}
	for _, value := range []string{"{", "not JSON"} {
		if err := sqliteGeneratedValidateEntities([]string{value}); err == nil {
			t.Fatalf("malformed entities %q were accepted", value)
		}
	}
	for _, value := range []string{"{\"x\":\"\\u0000\"}", "{\"x\":\"\\uD800\"}", "{\"x\":\"\\uDC00\"}"} {
		if err := sqliteGeneratedValidateEntities([]string{value}); err == nil {
			t.Fatalf("PostgreSQL JSONB-invalid entities %q were accepted", value)
		}
	}
	for _, value := range []string{"{\"x\":1e1000000}", "{\"x\":1e-1000000}", "{\"x\":1e131072}", "{\"x\":1e-16384}", "{\"x\":0e1073741824}"} {
		if err := sqliteGeneratedValidateEntities([]string{value}); err == nil {
			t.Fatalf("PostgreSQL JSONB-out-of-range numeric %q was accepted", value)
		}
	}
	if err := sqliteGeneratedValidateEntities([]string{"", "{\"bold\":true}", "{\"x\":\"\\\\u0000\"}", "{\"x\":\"\\uD83D\\uDE00\"}", "{\"x\":1e131071}", "{\"x\":1e-16383}", "{\"x\":0e1000000}"}); err != nil {
		t.Fatalf("valid and empty entities were rejected: %v", err)
	}
}
