package config

import (
	"os"
	"regexp"
	"testing"
)

// testDatabaseImageRE finds a tag of the integration tests' database image.
var testDatabaseImageRE = regexp.MustCompile(`timescale/timescaledb-ha:([A-Za-z0-9_.-]+)`)

// TestTestDatabaseImageIsPinnedEverywhere keeps the database image of the
// integration tests one pinned version in every place that starts or pulls
// it. A floating tag (:pg18) gives a run whatever was published last: on
// 2026-12-16 a PR got pgvector 1.0.0 while root, with a cached image, still
// ran on 0.8.7. The files lie outside this package; run it with -count=1
// after touching them.
func TestTestDatabaseImageIsPinnedEverywhere(t *testing.T) {
	const root = "../../../"
	pinned := regexp.MustCompile(`^pg\d+\.\d+-ts\d+\.\d+\.\d+-r\d+\.\d+$`)
	want := ""
	for _, file := range []string{
		"go/internal/testdb/setup.go",
		".github/workflows/ci.yml",
		".github/workflows/hermes-ctx-checkpoint.yml",
		"go/internal/handler/write_outcome_fatal_integration_test.go",
		"go/internal/schemacontract/generate_test.go",
		"go/web/e2e/live/docker-compose.e2e.yml",
		"integrations/hermes/plugin/ctx_checkpoint/tests/run_real_ctxd.sh",
	} {
		raw, err := os.ReadFile(root + file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		tags := testDatabaseImageRE.FindAllStringSubmatch(string(raw), -1)
		if len(tags) == 0 {
			t.Errorf("%s names no test database image — it moved? this gate must follow it", file)
		}
		for _, m := range tags {
			if !pinned.MatchString(m[1]) {
				t.Errorf("%s: %s floats — pin PostgreSQL, TimescaleDB and the release", file, m[0])
			}
			if want == "" {
				want = m[1]
			}
			if m[1] != want {
				t.Errorf("%s: tag %s, internal/testdb starts %s — one image everywhere", file, m[1], want)
			}
		}
	}
}
