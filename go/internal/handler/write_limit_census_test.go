package handler

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testtree"
)

// TestWriteLimitHasOneReader: Query.RateLimitWrite of a configuration is the
// value of one scope. A key's write budget also counts the rows at its
// tenant's other scopes, and only settings.ReadWriteBudget reads those
// (requestWriteLimit for a request), so a reader that takes the field from a
// snapshot misses the tenant's limit. Outside it the field is read where the
// settings API shows the budget it has just put there (withBudget).
func TestWriteLimitHasOneReader(t *testing.T) {
	field := regexp.MustCompile(`\.Query\.RateLimitWrite\b`)
	want := map[string]int{
		"config/config.go":          1, // WithWriteLimit
		"settings/write_budget.go":  2, // ReadWriteBudget, the values below every row
		"handler/settings_scope.go": 3, // tenantRows and heldByTenantWriteBudget, of a configuration withBudget made
	}
	got := map[string]int{}
	for _, root := range []string{"..", "../../cmd"} {
		err := testtree.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for line := range strings.Lines(string(src)) {
				if code, _, _ := strings.Cut(line, "//"); field.MatchString(code) {
					got[strings.TrimPrefix(filepath.ToSlash(path), "../")] += len(field.FindAllString(code, -1))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for file, n := range got {
		if n != want[file] {
			t.Errorf("%s reads Query.RateLimitWrite %d times, want %d: a key's budget is requestWriteLimit's", file, n, want[file])
		}
	}
	for file, n := range want {
		if got[file] == 0 {
			t.Errorf("%s: %d reads expected and none found: the census looks in the wrong place", file, n)
		}
	}
}
