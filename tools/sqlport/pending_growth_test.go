//nolint:testpackage // Tests assert the pending-list comparison's parsing and error details.
package sqlport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckPendingGrowthRejectsNewPendingQuery(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base-PENDING")
	candidate := filepath.Join(dir, "candidate-PENDING")
	if err := os.WriteFile(base, []byte("# baseline\nExistingQuery\tLATERAL\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("# generated\nExistingQuery\tLATERAL\nNewUnsupportedQuery\tSQL function date_part\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := CheckPendingGrowth(base, candidate)
	if err == nil || !strings.Contains(err.Error(), "NewUnsupportedQuery") {
		t.Fatalf("pending-growth error = %v, want new query name", err)
	}
}

func TestCheckPendingGrowthAllowsUnchangedBaseline(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base-PENDING")
	candidate := filepath.Join(dir, "candidate-PENDING")
	contents := "# generated\nExistingQuery\tLATERAL\n"
	if err := os.WriteFile(base, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckPendingGrowth(base, candidate); err != nil {
		t.Fatalf("check unchanged pending baseline: %v", err)
	}
}
