// Package migrations provides embedded SQL migration files.
package migrations

import (
	"embed"
	"strconv"
	"strings"
)

//go:embed *.sql
var FS embed.FS

// Latest is the highest version among the embedded files: the schema this
// binary brings a database to.
func Latest() int {
	latest := 0
	entries, err := FS.ReadDir(".")
	if err != nil {
		return 0 // an embedded directory always reads
	}
	for _, e := range entries {
		num, _, _ := strings.Cut(e.Name(), "_")
		if v, err := strconv.Atoi(num); err == nil {
			latest = max(latest, v)
		}
	}
	return latest
}
