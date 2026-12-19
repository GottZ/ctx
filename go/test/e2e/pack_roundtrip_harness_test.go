//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// defaultPGImage is the locally built production image (db-image/Dockerfile);
// CTX_TEST_PG_IMAGE overrides it with any image that ships pgvector +
// TimescaleDB on PostgreSQL 18.
const defaultPGImage = "pgvector-timescaledb:pg18"

// startPostgres starts one Postgres container of its own and returns its DSN
// (database ctxtest). The container is terminated on test cleanup — nothing
// is left behind.
func startPostgres(t *testing.T, image string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	ctr, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithDatabase("ctxtest"),
		tcpostgres.WithUsername("ctxtest"),
		tcpostgres.WithPassword("ctxtest"),
		testcontainers.WithCmdArgs("-c", "timescaledb.max_background_workers=0"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(3*time.Minute),
		),
	)
	if err != nil {
		t.Fatalf("start postgres container (%s): %v", image, err)
	}
	t.Cleanup(func() {
		if err := testcontainers.TerminateContainer(ctr); err != nil {
			t.Logf("terminate postgres container: %v", err)
		}
	})
	dsn, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	// Production's init-data.sh creates timescaledb as superuser before
	// migrations run (migration 001 enables vector/pg_trgm/pgcrypto itself).
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	// Production's init-data.sh creates the extensions as superuser before
	// migrations run. `vector` must exist before ctxd boots: store.NewPool
	// registers the pgvector type on every connection, and a connection tries
	// before migration 001 would create it. timescaledb is created the same
	// way testdb does it.
	for _, stmt := range []string{
		"CREATE EXTENSION IF NOT EXISTS timescaledb",
		"CREATE EXTENSION IF NOT EXISTS vector",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			pool.Close()
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	pool.Close()
	return dsn
}

// openPool opens the assertion pool on dsn; closed on test cleanup.
func openPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// lockedBuffer is a bytes.Buffer the child's output goroutines and the test
// read concurrently.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// testInstance is one real ctxd process on its own listen address and its own
// database (a testdb template copy).
type testInstance struct {
	name     string
	addr     string
	dsn      string
	adminKey string
	cmd      *exec.Cmd
	out      *lockedBuffer
	done     chan error
}

func (in *testInstance) baseURL() string { return "http://" + in.addr }

// freeLoopbackAddr returns a loopback address whose port was free a moment
// ago — the child's LISTEN_ADDR.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// moduleRoot walks up from the test's working directory to the directory
// holding go.mod (go/) — the binaries are built from there.
func moduleRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("go.mod not found above %s", wd)
		}
		dir = parent
	}
}

// goBuild builds pkg into binDir and returns the binary path. The production
// binaries are built, not faked: the instances below are real ctxd processes
// and the CLI calls are the real ctx binary.
func goBuild(t *testing.T, goRoot, binDir, name, pkg string) string {
	t.Helper()
	out := filepath.Join(binDir, name)
	cmd := exec.Command("go", "build", "-o", out, pkg)
	cmd.Dir = goRoot
	cmd.Env = os.Environ()
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); err != nil {
		t.Fatalf("go build %s: %v\n%s", pkg, err, buf.String())
	}
	return out
}

// lockTail returns the last n bytes of s (for failure messages).
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// randomHex returns n random bytes hex-encoded (2n characters) — a fresh
// server-admin bootstrap key per instance.
func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return hex.EncodeToString(b)
}

// childEnv is the ctxd child's environment: the parent's minus everything
// that could configure ctxd or libpq on its own (CONTEXT_*, CTX_*, PG*,
// LISTEN_ADDR), plus the database of dsn, the listen address, the bootstrap
// admin key and the switches that keep background workers out of the test.
func childEnv(dsn, addr, runID, adminKey string) ([]string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	pass, _ := u.User.Password()
	sslmode := u.Query().Get("sslmode")
	if sslmode == "" {
		sslmode = "disable"
	}
	env := make([]string, 0, len(os.Environ())+16)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "CONTEXT_") || strings.HasPrefix(name, "CTX_") ||
			strings.HasPrefix(name, "PG") || name == "LISTEN_ADDR" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"CONTEXT_DB_HOST="+u.Hostname(),
		"CONTEXT_DB_PORT="+u.Port(),
		"CONTEXT_DB="+strings.TrimPrefix(u.Path, "/"),
		"CONTEXT_DB_USER="+u.User.Username(),
		"CONTEXT_DB_PASSWORD="+pass,
		"CONTEXT_DB_SSLMODE="+sslmode,
		"LISTEN_ADDR="+addr,
		"CTX_GRAPH_OVERVIEW_ENABLED=false",
		"CTX_DREAM_ENABLED=false",
		"CTX_BOOTSTRAP_ADMIN_KEY="+adminKey,
		"CTX_BOOTSTRAP_RUN_ID=pack-e2e-"+runID,
	)
	return env, nil
}

// startInstance boots the real ctxd binary against dsn and returns once
// /health answers. The process is stopped via SIGTERM on test cleanup.
func startInstance(t *testing.T, ctxdBin, dsn, adminKey, name string) *testInstance {
	t.Helper()
	addr := freeLoopbackAddr(t)
	env, err := childEnv(dsn, addr, name, adminKey)
	if err != nil {
		t.Fatalf("child env: %v", err)
	}
	cmd := exec.Command(ctxdBin) //nolint:gosec // binary built by this test
	cmd.Env = env
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting ctxd %s: %v", name, err)
	}
	in := &testInstance{
		name: name, addr: addr, dsn: dsn, adminKey: adminKey,
		cmd: cmd, out: out, done: make(chan error, 1),
	}
	go func() { in.done <- cmd.Wait() }()
	t.Cleanup(in.stop)

	deadline := time.Now().Add(4 * time.Minute)
	client := &http.Client{Timeout: 5 * time.Second}
	for time.Now().Before(deadline) {
		select {
		case err := <-in.done:
			in.done <- err
			t.Fatalf("ctxd %s exited before serving (%v), output:\n%s", name, err, out.String())
		default:
		}
		resp, err := client.Get(in.baseURL() + "/health")
		if err == nil {
			var body struct {
				Status   string            `json:"status"`
				Services map[string]string `json:"services"`
			}
			decErr := json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if decErr == nil && body.Status != "" {
				t.Logf("ctxd %s serving on %s (/health %s)", name, addr, body.Status)
				return in
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("ctxd %s did not serve /health within 4 minutes, output:\n%s", name, out.String())
	return nil
}

// stop sends SIGTERM and waits (60 s) before killing the process.
func (in *testInstance) stop() {
	select {
	case <-in.done:
		return
	default:
	}
	_ = in.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-in.done:
	case <-time.After(60 * time.Second):
		_ = in.cmd.Process.Kill()
		<-in.done
	}
}

// do sends one API request with the key as X-Context-Key and returns the
// status and raw body.
func (in *testInstance) do(t *testing.T, key, method, path string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal %s %s: %v", method, path, err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, in.baseURL()+path, rdr)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Context-Key", key)
	resp, err := (&http.Client{Timeout: 120 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s (%s): %v", method, path, in.name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw
}

func decodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, raw)
	}
	return m
}

func (in *testInstance) whoami(t *testing.T, key string) map[string]any {
	t.Helper()
	st, raw := in.do(t, key, http.MethodGet, "/api/whoami", nil)
	m := decodeMap(t, raw)
	if st != http.StatusOK || m["success"] != true {
		t.Fatalf("whoami: HTTP %d %s", st, raw)
	}
	return m
}

func (in *testInstance) manage(t *testing.T, key string, payload map[string]any) (int, map[string]any) {
	t.Helper()
	st, raw := in.do(t, key, http.MethodPost, "/api/manage", payload)
	return st, decodeMap(t, raw)
}

// createScope is the runbook step that registers "<tenant-slug>:<name>" for
// the key's tenant via the admin API and returns the full scope name.
func (in *testInstance) createScope(t *testing.T, adminKey, name string) string {
	t.Helper()
	st, body := in.manage(t, adminKey, map[string]any{
		"action": "scope-create",
		"data":   map[string]any{"name": name},
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("scope-create %q: HTTP %d %v", name, st, body)
	}
	scope, _ := body["scope"].(string)
	if scope == "" {
		t.Fatalf("scope-create %q: no scope in %v", name, body)
	}
	return scope
}

// mintKey creates an API key bound to homeScope through the admin API and
// returns its plaintext (shown once). api-key-create always mints a member
// (AM3); the pack routes require an admin or tenant-admin key, so the
// key is promoted to tenant_role=admin in a second call (the bootstrap
// server-admin may delegate the role).
func (in *testInstance) mintKey(t *testing.T, adminKey, label, homeScope string) string {
	t.Helper()
	st, body := in.manage(t, adminKey, map[string]any{
		"action": "api-key-create",
		"data":   map[string]any{"label": label, "home_scope": homeScope},
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("api-key-create %s (%s): HTTP %d %v", label, homeScope, st, body)
	}
	key, _ := body["api_key"].(string)
	if key == "" {
		t.Fatalf("api-key-create %s: no api_key in %v", label, body)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("api-key-create %s: no id in %v", label, body)
	}
	st, body = in.manage(t, adminKey, map[string]any{
		"action": "api-key-update",
		"data":   map[string]any{"id": id, "tenant_role": "admin"},
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("api-key-update %s -> admin: HTTP %d %v", label, st, body)
	}
	return key
}

// storeBlock POSTs /api/store and returns the stored block map.
func (in *testInstance) storeBlock(t *testing.T, key string, payload map[string]any) map[string]any {
	t.Helper()
	st, raw := in.do(t, key, http.MethodPost, "/api/store", payload)
	body := decodeMap(t, raw)
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("POST /api/store %v: HTTP %d %s", payload["title"], st, raw)
	}
	block, ok := body["block"].(map[string]any)
	if !ok {
		t.Fatalf("POST /api/store: no block in %s", raw)
	}
	return block
}

// cliResult is one finished ctx CLI run.
type cliResult struct {
	code   int
	stdout string
	stderr string
}

// runCLI runs the built ctx binary with CTX_BASE_URL/CTX_KEY set and an
// isolated XDG dir so the operator's own config cannot leak in.
func runCLI(t *testing.T, bin, baseURL, key string, args ...string) cliResult {
	t.Helper()
	cmd := exec.Command(bin, args...) //nolint:gosec // binary built by this test
	cmd.Env = append(os.Environ(),
		"CTX_BASE_URL="+baseURL,
		"CTX_KEY="+key,
		"XDG_CONFIG_HOME="+t.TempDir(),
		"XDG_CACHE_HOME="+t.TempDir(),
	)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	res := cliResult{stdout: out.String(), stderr: errOut.String()}
	if err == nil {
		return res
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.code = ee.ExitCode()
		return res
	}
	t.Fatalf("ctx %s: %v\nstdout: %s\nstderr: %s", strings.Join(args, " "), err, res.stdout, res.stderr)
	return res
}

// blockRow is one row of context_blocks as the assertions read it.
type blockRow struct {
	ID              string
	Title           string
	Content         string
	Scope           string
	Sensitivity     string
	TypeName        string
	Archived        bool
	Metadata        map[string]any
	UntrustedOrigin string
}

// loadBlocks returns every block of scope (live AND archived, the assertions
// filter), ordered by title.
func loadBlocks(t *testing.T, pool *pgxpool.Pool, scope string) []blockRow {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT id::text, title, content, scope, sensitivity::text, COALESCE(type_name, ''),
		        is_archived, COALESCE(metadata, '{}'::jsonb), COALESCE(untrusted_origin, '')
		   FROM context_blocks WHERE scope = $1 ORDER BY title`, scope)
	if err != nil {
		t.Fatalf("load blocks of %s: %v", scope, err)
	}
	defer rows.Close()
	var out []blockRow
	for rows.Next() {
		var b blockRow
		var meta []byte
		if err := rows.Scan(&b.ID, &b.Title, &b.Content, &b.Scope, &b.Sensitivity,
			&b.TypeName, &b.Archived, &meta, &b.UntrustedOrigin); err != nil {
			t.Fatalf("scan block: %v", err)
		}
		if err := json.Unmarshal(meta, &b.Metadata); err != nil {
			t.Fatalf("decode metadata: %v", err)
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate blocks: %v", err)
	}
	return out
}

type importRow struct {
	UUID           string
	Scope          string
	PackName       string
	Version        int
	ManifestSHA256 string
	WindowsTotal   int
	WindowsDone    int
	BlocksExpected int
	State          string
	Sensitivity    string
}

// loadImport reads the pack_imports row for (scope, packName, version).
func loadImport(t *testing.T, pool *pgxpool.Pool, scope, packName string, version int) importRow {
	t.Helper()
	var r importRow
	err := pool.QueryRow(context.Background(),
		`SELECT pack_uuid::text, scope, pack_name, pack_version, manifest_sha256,
		        windows_total, windows_done, blocks_expected, state, sensitivity
		   FROM pack_imports WHERE scope=$1 AND pack_name=$2 AND pack_version=$3
		   ORDER BY created_at DESC LIMIT 1`, scope, packName, version).
		Scan(&r.UUID, &r.Scope, &r.PackName, &r.Version, &r.ManifestSHA256,
			&r.WindowsTotal, &r.WindowsDone, &r.BlocksExpected, &r.State, &r.Sensitivity)
	if err != nil {
		t.Fatalf("load pack_imports (%s, %s, v%d): %v", scope, packName, version, err)
	}
	return r
}

// verifyManifest is the shape of pack.json the test reads (only the fields
// the assertions compare).
type verifyManifest struct {
	Format         string `json:"format"`
	Name           string `json:"name"`
	Version        int    `json:"version"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Blocks         []struct {
		File   string `json:"file"`
		SHA256 string `json:"sha256"`
		ID     string `json:"id,omitempty"`
	} `json:"blocks"`
}

func readManifest(t *testing.T, dir string) verifyManifest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "pack.json"))
	if err != nil {
		t.Fatalf("read pack.json: %v", err)
	}
	var m verifyManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode pack.json: %v", err)
	}
	return m
}

// stubPrompt is one chat request the stub recorded — the exact prompt text
// ctxd sent to the model.
type stubPrompt struct {
	Role           string `json:"role"`
	System         string `json:"system"`
	User           string `json:"user"`
	ResponseFormat string `json:"response_format"`
}

// llmStub is the ONLY mock of the e2e run: a local OpenAI-compatible server
// (chat completions + embeddings) that records every prompt and answers
// fixed. Declared as a stub in the test report.
type llmStub struct {
	server  *httptest.Server
	mu      sync.Mutex
	prompts []stubPrompt
	chatN   int
}

func newLLMStub(t *testing.T) *llmStub {
	t.Helper()
	s := &llmStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", s.handleChat)
	mux.HandleFunc("/v1/embeddings", s.handleEmbeddings)
	s.server = httptest.NewServer(mux)
	t.Cleanup(s.server.Close)
	return s
}

func (s *llmStub) snapshot() []stubPrompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]stubPrompt, len(s.prompts))
	copy(out, s.prompts)
	return out
}

const stubAnswer = "STUB-SYNTHESIS: consult the cited untrusted sources."

func (s *llmStub) handleChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		ResponseFormat *struct {
			Type string `json:"type"`
		} `json:"response_format"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	rec := stubPrompt{ResponseFormat: "text"}
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			rec.System = m.Content
		case "user":
			rec.User = m.Content
		}
	}
	if req.ResponseFormat != nil {
		rec.ResponseFormat = req.ResponseFormat.Type
	}
	answer := stubAnswer
	if rec.ResponseFormat == "json_object" {
		answer = `{}` // structured helper calls (classify/translate/temporal) need valid JSON
	}
	s.mu.Lock()
	s.chatN++
	role := "chat"
	if len(req.Messages) > 0 && strings.Contains(rec.System, "untrusted") {
		role = "synthesis"
	}
	rec.Role = role
	s.prompts = append(s.prompts, rec)
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl-stub",
		"object":  "chat.completion",
		"created": 1,
		"model":   req.Model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": answer},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

// handleEmbeddings answers the fixed vector(1024) space the store expects.
func (s *llmStub) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var texts []string
	if err := json.Unmarshal(req.Input, &texts); err != nil {
		var one string
		if err := json.Unmarshal(req.Input, &one); err != nil {
			http.Error(w, "bad input", http.StatusBadRequest)
			return
		}
		texts = []string{one}
	}
	vec := make([]float64, 1024)
	vec[0] = 1
	data := make([]map[string]any, 0, len(texts))
	for i := range texts {
		data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": vec})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"model":  req.Model,
		"data":   data,
		"usage":  map[string]any{"prompt_tokens": len(texts) * 4, "total_tokens": len(texts) * 4},
	})
}

// seedStubBackends creates the chat and embed backends on the instance,
// pointing at the stub (full-trust, scope _global, server-admin only).
func (in *testInstance) seedStubBackends(t *testing.T, adminKey, stubURL string) {
	t.Helper()
	specs := []map[string]any{
		{
			"name":                    "e2e-stub-chat",
			"base_url":                stubURL,
			"protocol":                "openai",
			"provider_class":          "generic",
			"trust":                   "full-trust",
			"confirm_trust_elevation": true,
			"scope":                   "_global",
			"roles":                   []string{"synthesis", "chat", "translate", "digest"},
			"model_map":               map[string]any{"default": "stub-chat"},
			"num_ctx":                 32768, // the promptguard budget gate needs a declared window
			"enabled":                 true,
		},
		{
			"name":                    "e2e-stub-embed",
			"base_url":                stubURL,
			"protocol":                "openai",
			"provider_class":          "generic",
			"trust":                   "full-trust",
			"confirm_trust_elevation": true,
			"scope":                   "_global",
			"roles":                   []string{"embed"},
			"model_map":               map[string]any{"default": "stub-embed"},
			"enabled":                 true,
		},
	}
	for _, spec := range specs {
		st, body := in.manage(t, adminKey, map[string]any{"action": "backend-create", "data": spec})
		if st != http.StatusOK || body["success"] != true {
			t.Fatalf("backend-create %v: HTTP %d %v", spec["name"], st, body)
		}
	}
}
