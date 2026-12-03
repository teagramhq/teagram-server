package sqlport

import (
	"fmt"
	"sort"
	"strings"
)

// CheckPendingGrowth fails when candidate adds a query name absent from base.
func CheckPendingGrowth(basePath, candidatePath string) error {
	base, hasBase, err := readPending(basePath)
	if err != nil {
		return err
	}
	if !hasBase {
		return fmt.Errorf("SQLite PENDING baseline %s does not exist", basePath)
	}
	candidate, hasCandidate, err := readPending(candidatePath)
	if err != nil {
		return err
	}
	if !hasCandidate {
		return fmt.Errorf("generated SQLite PENDING list %s does not exist", candidatePath)
	}
	var added []string
	for name := range candidate {
		if _, exists := base[name]; !exists {
			added = append(added, name)
		}
	}
	if len(added) == 0 {
		return nil
	}
	sort.Strings(added)
	return fmt.Errorf("SQLite PENDING grew from base with new queries: %s", strings.Join(added, ", "))
}
