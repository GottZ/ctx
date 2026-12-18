package main

import (
	"context"
	"testing"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/callarchive/record"
	"github.com/GottZ/ctx/internal/config"
)

// The bridge from the settings to the recorder (#677, review F9): the
// policy is what the archive.* settings say and follows a new generation.

func archiveConfig(t *testing.T, kv map[string]string) *config.Config {
	t.Helper()
	var ov []config.Override
	for k, v := range kv {
		ov = append(ov, config.Override{Key: k, Value: v, Source: config.SourceSettings})
	}
	t.Setenv("CONTEXT_DB_PASSWORD", "test-password")
	c, issues := config.Build(ov, nil)
	if config.HasErrors(issues) {
		t.Fatalf("build: %+v", issues)
	}
	return c
}

func TestArchivePolicyFromSettings(t *testing.T) {
	const tenant = "019f0000-0000-7000-8000-00000000a11c"
	store := config.NewStore(archiveConfig(t, map[string]string{
		"archive.record": "true", "archive.tenants": tenant + ", 019F0000-0000-7000-8000-00000000B22D",
		"archive.pipelines": "guard-verdict,Dream-Eval", "archive.max_sensitivity": "credentials",
		"archive.retention_days": "7", "archive.max_bytes": "1000", "archive.pipeline_share": "0.5",
		"archive.rows_per_minute": "9", "archive.headers": "No-Credentials",
	}))
	pol := archivePolicySource(store)
	p := pol()
	if !p.Record || !p.Tenants[tenant] || !p.Tenants["019f0000-0000-7000-8000-00000000b22d"] || len(p.Tenants) != 2 {
		t.Errorf("record %v tenants %v", p.Record, p.Tenants)
	}
	if !p.Pipelines["guard-verdict"] || !p.Pipelines["dream-eval"] || len(p.Pipelines) != 2 {
		t.Errorf("pipelines %v", p.Pipelines)
	}
	if p.MaxSensitivity != "credentials" || p.RetentionDays != 7 || p.MaxBytes != 1000 || p.PipelineShare != 0.5 || p.RowsPerMinute != 9 ||
		p.Headers != "no-credentials" {
		t.Errorf("policy %+v", p)
	}
	// One generation, one build: the call path reads the same policy.
	if q := pol(); len(q.Tenants) != 2 || !q.Tenants[tenant] {
		t.Error("second read of the same generation")
	}
	// A new generation is read at the next call.
	if err := store.Replace(archiveConfig(t, map[string]string{"archive.record": "false"})); err != nil {
		t.Fatal(err)
	}
	if p := pol(); p.Record || len(p.Tenants) != 0 || p.MaxSensitivity != "personal" || p.RetentionDays != 30 || p.Headers != "all" {
		t.Errorf("after the reload: %+v, want the defaults", p)
	}
}

// TestStartCallArchiveInstallsTheTap: the boot wiring installs the recorder
// and the switch the call sites read, both following the settings.
func TestStartCallArchiveInstallsTheTap(t *testing.T) {
	t.Cleanup(func() {
		record.Install(nil)
		callarchive.SetEnabled(nil)
	})
	store := config.NewStore(archiveConfig(t, map[string]string{"archive.record": "true"}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startCallArchive(ctx, nil, store)
	if record.Installed() == nil || !callarchive.Enabled() {
		t.Fatalf("installed %v enabled %v", record.Installed() != nil, callarchive.Enabled())
	}
	if _, ok := record.CurrentStats(); !ok {
		t.Error("the status page finds no recorder")
	}
	if err := store.Replace(archiveConfig(t, map[string]string{"archive.record": "false"})); err != nil {
		t.Fatal(err)
	}
	if callarchive.Enabled() {
		t.Error("archive.record false: the call sites still build call contexts")
	}
}
