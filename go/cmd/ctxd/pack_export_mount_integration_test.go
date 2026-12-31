//go:build integration

// Mount probe of POST /api/pack/export: the production router serves it
// behind its middleware, and `ctx pack export` against that server leaves a
// directory `ctx pack verify` calls consistent. A member key gets 403, no key
// 401.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/GottZ/ctx/internal/backends"
	"github.com/GottZ/ctx/internal/blocktype"
	"github.com/GottZ/ctx/internal/cli"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/dispatch"
	"github.com/GottZ/ctx/internal/events"
	"github.com/GottZ/ctx/internal/packexport"
	"github.com/GottZ/ctx/internal/store"
	"github.com/GottZ/ctx/internal/testdb"
)

func TestPackExportMount_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pool := testdb.SetupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	applyEnv(t, map[string]string{})
	cc, issues := loadFromEnv()
	if config.HasErrors(issues) {
		t.Fatalf("env fixture invalid: %v", issues)
	}
	cfgStore := config.NewStore(cc)
	backendPool := backends.NewPool(pool, nil)
	scheduler := events.NewScheduler(pool, cfgStore, backendPool, events.StartupConfig{})
	projectHub := events.NewProjectHub(ctx, pool, cfgStore)
	d := dispatch.New(nil, dispatch.DefaultSettings())
	t.Cleanup(d.Close)
	scheduler.SetDispatcher(d)

	const adminKey = "aa1120261231000000000000000000000a0d17a0d17a0d17a0d17a0d17a0d17a"
	if created, _, err := store.BootstrapAdminKey(ctx, pool, adminKey, "pack-export-mount-admin"); err != nil || !created {
		t.Fatalf("bootstrap admin key: created=%v err=%v", created, err)
	}
	router := NewRouter(ctx, pool, cfgStore, scheduler, backendPool, blocktype.NewRegistry(), projectHub, d)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	post := func(path, key string, body any) (int, []byte) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.Bytes()
	}
	status, raw := post("/api/manage", adminKey, map[string]any{
		"action": "api-key-create", "data": map[string]any{"label": "pack-export-member", "home_scope": "private"},
	})
	var minted struct {
		APIKey string `json:"api_key"`
	}
	if _ = json.Unmarshal(raw, &minted); status != http.StatusOK || minted.APIKey == "" {
		t.Fatalf("api-key-create: status %d: %s", status, raw)
	}

	// One block at each of two levels, through the store's own write path.
	for title, level := range map[string]backends.Sensitivity{"open": backends.SensPublic, "closed": backends.SensInternal} {
		if _, err := store.UpsertBlock(ctx, pool, "mount", title, "text of "+title+"\n", []string{"t"}, nil, "private", true,
			store.SensitivityWrite{Value: level, Manual: true}, ""); err != nil {
			t.Fatal(err)
		}
	}

	body := map[string]any{"name": "mount", "scope": "private"}
	if status, raw := post("/api/pack/export", "", body); status != http.StatusUnauthorized {
		t.Errorf("no key: status %d: %s", status, raw)
	}
	if status, raw := post("/api/pack/export", minted.APIKey, body); status != http.StatusForbidden || bytes.Contains(raw, []byte("text of")) {
		t.Errorf("a member key: status %d: %s", status, raw)
	}
	status, raw = post("/api/pack/export", adminKey, body)
	if status != http.StatusOK {
		t.Fatalf("the admin key: status %d: %s", status, raw)
	}
	res, err := packexport.Receive(bytes.NewReader(raw), packexport.Pack{DryRun: true})
	if err != nil || res.End.Blocks != 1 || res.Head.Ceiling != "public" || res.End.LeftOut[packexport.CodeAboveCeiling] != 1 {
		t.Fatalf("the answer: %+v (%v)\n%s", res, err, raw)
	}

	// The command line against the same server.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CTX_BASE_URL", srv.URL)
	t.Setenv("CTX_KEY", adminKey)
	run := func(args ...string) (string, error) {
		t.Helper()
		root := &cobra.Command{Use: "ctx", SilenceUsage: true, SilenceErrors: true}
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		cli.RegisterCommands(root)
		root.SetArgs(args)
		err := root.Execute()
		return out.String(), err
	}
	dir := filepath.Join(t.TempDir(), "mount")
	out, err := run("pack", "export", "--name", "mount", "--scope", "private", "--out", dir, "--sensitivity", "internal")
	if err != nil || !strings.HasPrefix(out, "pack mount v1: 2 blocks, 0 links, ") || !strings.Contains(out, "ceiling internal") {
		t.Fatalf("ctx pack export: %q (%v)", out, err)
	}
	out, err = run("pack", "verify", dir)
	if err != nil || out != "pack mount v1: 2 blocks, 0 links, 0 findings\n" {
		t.Fatalf("ctx pack verify: %q (%v)", out, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "blocks")); len(entries) != 2 {
		t.Errorf("blocks: %v", entries)
	}
}
