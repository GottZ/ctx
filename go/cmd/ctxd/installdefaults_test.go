package main

// Issue #492: bootInstallDefaults never turns a failed read into Dream on —
// the boot keeps the built-in default and the env layer it had. Issue #342: the
// same for search.leave_out_never_ranked, and what the boot says while nobody
// chose that key.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/settings"
)

// failingRow is a pgx.Row whose Scan fails like a lost connection.
type failingRow struct{}

func (failingRow) Scan(...any) error { return errors.New("conn closed") }

// failingRower answers every QueryRow with failingRow.
type failingRower struct{}

func (failingRower) QueryRow(context.Context, string, ...any) pgx.Row { return failingRow{} }

// trueRow is the row of a database installed with Dream on.
type trueRow struct{}

func (trueRow) Scan(dest ...any) error {
	*dest[0].(*bool) = true
	return nil
}

// trueRower answers every QueryRow with trueRow.
type trueRower struct{}

func (trueRower) QueryRow(context.Context, string, ...any) pgx.Row { return trueRow{} }

// TestBootInstallDefaultsKeepsTheEnvValidation (issue #495): on a database
// installed with Dream on, the boot parses the env layer a second time, and
// that layer's validation findings must reach the boot dump ("config:
// effective", its issues) exactly as the first parse's do — a WARN of the
// environment does not disappear because the installation's default applied.
func TestBootInstallDefaultsKeepsTheEnvValidation(t *testing.T) {
	applyEnv(t, map[string]string{"CTX_DREAM_BACKOFF_MODE": "banana"})
	cc, issues := loadFromEnv()
	if config.HasErrors(issues) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	warned := func(list []config.Issue) bool {
		for _, is := range list {
			if is.Field == "dream.backoff_mode" && is.Severity == config.SeverityWarn {
				return true
			}
		}
		return false
	}
	if !warned(issues) {
		t.Fatalf("fixture: the first parse has no WARN on dream.backoff_mode: %v", issues)
	}
	resetInstallDefaults(t)

	got, gotIssues := bootInstallDefaults(context.Background(), trueRower{}, cc, issues)
	if got == cc || got.Source("dream.enabled") != config.SourceInstall {
		t.Fatalf("fixture: the env layer was not parsed again (source %q)", got.Source("dream.enabled"))
	}
	if !warned(gotIssues) {
		t.Errorf("the re-parsed env layer lost its validation WARN on dream.backoff_mode: %v", gotIssues)
	}
	// What the operator reads: the boot dump's issues.
	args := config.BootDumpArgs(got, gotIssues)
	var dumped []map[string]string
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] == "issues" {
			dumped, _ = args[i+1].([]map[string]string)
		}
	}
	found := false
	for _, d := range dumped {
		if d["field"] == "dream.backoff_mode" && d["severity"] == config.SeverityWarn.String() {
			found = true
		}
	}
	if !found {
		t.Errorf("the boot dump carries no WARN on dream.backoff_mode: %v", dumped)
	}
}

func TestBootInstallDefaultsReadFailureKeepsTheBuiltInDefault(t *testing.T) {
	applyEnv(t, map[string]string{})
	cc, issues := loadFromEnv()
	if config.HasErrors(issues) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	resetInstallDefaults(t)

	got, _ := bootInstallDefaults(context.Background(), failingRower{}, cc, issues)
	if got != cc {
		t.Error("a failed read replaced the env layer")
	}
	if got.Dream.Enabled || got.Source("dream.enabled") != "default" {
		t.Errorf("after a failed read dream.enabled = %v (source %q), want false (source \"default\")",
			got.Dream.Enabled, got.Source("dream.enabled"))
	}
	if got.Search.LeaveOutNeverRanked || got.Source(leaveOutNeverRankedKey) != "default" {
		t.Errorf("after a failed read %s = %v (source %q), want false (source \"default\")",
			leaveOutNeverRankedKey, got.Search.LeaveOutNeverRanked, got.Source(leaveOutNeverRankedKey))
	}
	if again, _ := config.FromEnv(); again.Dream.Enabled || again.Search.LeaveOutNeverRanked {
		t.Error("a failed read left an installation default of true behind for later generations")
	}
}

// resetInstallDefaults puts the process's installation defaults at false for
// one test and again after it.
func resetInstallDefaults(t *testing.T) {
	t.Helper()
	reset := func() {
		config.SetDreamInstallDefault(false)
		config.SetSearchInstallDefault(false)
	}
	reset()
	t.Cleanup(reset)
}

// columnRower answers true for the query that names column and false for any
// other: a database installed with one of the two defaults on.
type columnRower struct{ column string }

func (r columnRower) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	if strings.Contains(sql, r.column) {
		return trueRow{}
	}
	return falseRow{}
}

type falseRow struct{}

func (falseRow) Scan(dest ...any) error {
	*dest[0].(*bool) = false
	return nil
}

// TestBootInstallDefaultsAreTwoKeys: each column of context_install decides its
// own key and leaves the other at the built-in default. An installation of a
// release between migrations 192 and 218 is the case of the first line.
func TestBootInstallDefaultsAreTwoKeys(t *testing.T) {
	for _, c := range []struct {
		column                string
		wantDream, wantSearch string // the source of each key
	}{
		{"dream_default", config.SourceInstall, "default"},
		{"leave_out_never_ranked_default", "default", config.SourceInstall},
	} {
		t.Run(c.column, func(t *testing.T) {
			applyEnv(t, map[string]string{})
			cc, issues := loadFromEnv()
			resetInstallDefaults(t)
			got, _ := bootInstallDefaults(context.Background(), columnRower{c.column}, cc, issues)
			if got.Source("dream.enabled") != c.wantDream || got.Dream.Enabled != (c.wantDream == config.SourceInstall) {
				t.Errorf("dream.enabled = %v (source %q), want source %q", got.Dream.Enabled, got.Source("dream.enabled"), c.wantDream)
			}
			if got.Source(leaveOutNeverRankedKey) != c.wantSearch || got.Search.LeaveOutNeverRanked != (c.wantSearch == config.SourceInstall) {
				t.Errorf("%s = %v (source %q), want source %q", leaveOutNeverRankedKey, got.Search.LeaveOutNeverRanked, got.Source(leaveOutNeverRankedKey), c.wantSearch)
			}
		})
	}
}

// TestLogSearchDefaultUnchosen: one line while the key is off and nobody chose
// that, none once somebody did, on or off, and none while a choice may be in
// settings rows this boot does not use. The line names what the operator needs:
// the key, both commands and the condition.
func TestLogSearchDefaultUnchosen(t *testing.T) {
	row := func(value string) []config.Override {
		return []config.Override{{Key: leaveOutNeverRankedKey, Value: value}}
	}
	for _, c := range []struct {
		name    string
		install bool
		env     map[string]string
		rows    []config.Override
		want    int
	}{
		{"upgraded, nobody chose", false, nil, nil, 1},
		{"upgraded, a row on another key", false, nil, []config.Override{{Key: "rerank.blend_weight", Value: "0.4"}}, 1},
		{"upgraded, off by a row", false, nil, row("false"), 0},
		{"upgraded, on by a row", false, nil, row("true"), 0},
		{"upgraded, off by the environment", false, map[string]string{"CTX_SEARCH_LEAVE_OUT_NEVER_RANKED": "false"}, nil, 0},
		{"upgraded, on by the environment", false, map[string]string{"CTX_SEARCH_LEAVE_OUT_NEVER_RANKED": "true"}, nil, 0},
		{"upgraded, the rows switched off", false, map[string]string{settings.EnvDisable: "1"}, nil, 0},
		{"upgraded, a row that was refused", false, nil, []config.Override{{Key: leaveOutNeverRankedKey, Refused: true}}, 0},
		{"new", true, nil, nil, 0},
		{"new, off by a row", true, nil, row("false"), 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{settings.EnvDisable: ""}
			for k, v := range c.env {
				env[k] = v
			}
			applyEnv(t, env)
			resetInstallDefaults(t)
			config.SetSearchInstallDefault(c.install)
			cfg, issues := config.Build(c.rows, nil)
			if config.HasErrors(issues) {
				t.Fatalf("Build: %v", issues)
			}
			buf := captureBootLog(t)
			logSearchDefaultUnchosen(cfg)
			out := buf.String()
			if got := strings.Count(out, "level=INFO"); got != c.want || strings.Count(out, "\n") != c.want {
				t.Fatalf("%d lines, want %d:\n%s", got, c.want, out)
			}
			if c.want == 0 {
				return
			}
			for _, need := range []string{
				"ctx settings set search.leave_out_never_ranked true",
				"ctx settings set search.leave_out_never_ranked false",
				"ctx_checkpoint 0.16.0 or later",
			} {
				if !strings.Contains(out, need) {
					t.Errorf("the line does not name %q:\n%s", need, out)
				}
			}
		})
	}
}

// TestLogSearchDefaultUnchosenAfterAFailedRead: a start that could not read the
// settings rows does not say that nobody chose: a row may hold the choice.
func TestLogSearchDefaultUnchosenAfterAFailedRead(t *testing.T) {
	applyEnv(t, map[string]string{settings.EnvDisable: ""})
	resetInstallDefaults(t)
	env, issues := loadFromEnv()
	// Port 1 of the loopback: every connection is refused at once.
	pool, err := pgxpool.New(context.Background(), "postgres://ctx@127.0.0.1:1/ctx")
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	buf := captureBootLog(t)
	cfg, _ := settings.Bootstrap(context.Background(), pool, env, issues)
	if !settings.SettingsUnread(cfg) || cfg.Source(leaveOutNeverRankedKey) != "default" {
		t.Fatalf("fixture: the start read its settings (source %q):\n%s", cfg.Source(leaveOutNeverRankedKey), buf.String())
	}
	buf.Reset()
	logSearchDefaultUnchosen(cfg)
	if buf.Len() != 0 {
		t.Errorf("a start without its settings rows says that nobody chose:\n%s", buf.String())
	}
}
