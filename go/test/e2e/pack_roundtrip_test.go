//go:build e2e

// TestPackRoundTripE2E is the acceptance proof of ctx-packs: the seven-step
// round trip between TWO
// real ctxd processes, each against its own database, driven through the
// built ctx binary and the HTTP API.
//
// Two real ctxd processes: the test builds go/cmd/ctxd and go/cmd/ctx, boots
// two ctxd processes (one per testcontainer Postgres database — two separate
// containers, so neither instance can see the other's rows) with their own
// bootstrap-admin keys and listen addresses, and talks to them over HTTP and
// through the ctx CLI binary — no in-process router, no handler shortcuts.
// Each ctxd boots on an empty database and runs the migration chain itself,
// exactly like a fresh deployment.
//
// The ONLY stub is the local OpenAI-compatible httptest.Server used from
// step 4 (chat completions + embeddings): it records every prompt and answers
// a fixed string. Every other call reaches the real daemon and the real
// Postgres (pgvector-timescaledb:pg18).
//
// Steps (each runs in order; a failure fails the test — nothing is skipped or
// softened):
//  1. A: 6 public blocks in one scope, 3 with refusal reasons (secret in
//     title only, untrusted_origin, type issue); `ctx pack export` → 3 files,
//     3 refusals, exit 2.
//  2. `ctx pack verify` → 0 findings, exit 0.
//  3. B: create scope "<tenant-slug>:pack-<name>" through the admin API, import
//     with --sensitivity internal → 3 created, type pack, mark complete,
//     finish complete.
//  4. B: /api/search finds the blocks; /api/query sends them to the LLM with
//     trust="untrusted" and the UntrustedSourceRule in the system prompt.
//  5. v2 on A (1 content change, 1 retitle with identical content, 1 removed,
//     1 new, version 2) imported on B → 1 created, 2 updated (the retitled
//     block keeps its row and pack_id), 1 archived.
//  6. B: a client block in the pack scope; `ctx pack remove` → every marked
//     block archived, the client block untouched.
//  7. Red probes on B: tampered hash → 422; import into a scope outside the
//     convention → 422 mixed_scope; re-type of a marked block → 403 and the
//     type stays pack; client metadata with pack_name → dropped.
//
// Run:
//
//	CTX_TEST_PG_IMAGE=pgvector-timescaledb:pg18 go test -tags=e2e -count=1 -timeout 15m ./test/e2e/
package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/llm"
)

const e2ePackName = "field-handbook"

// blockFileRe extracts the pack-local block id from a manifest file name.
var blockFileRe = regexp.MustCompile(`^blocks/[0-9]{4}-([a-z0-9][a-z0-9-]{0,63})\.md$`)

func TestPackRoundTripE2E(t *testing.T) {
	goRoot := moduleRoot(t)
	binDir := t.TempDir()
	ctxdBin := goBuild(t, goRoot, binDir, "ctxd", "./cmd/ctxd")
	ctxBin := goBuild(t, goRoot, binDir, "ctx", "./cmd/ctx")

	// Two Postgres containers (one database each), one instance per container.
	pgImage := defaultPGImage
	if v := os.Getenv("CTX_TEST_PG_IMAGE"); v != "" {
		pgImage = v
	}
	dsnA := startPostgres(t, pgImage)
	dsnB := startPostgres(t, pgImage)
	poolA := openPool(t, dsnA)
	poolB := openPool(t, dsnB)

	adminKeyA := randomHex(t, 32)
	adminKeyB := randomHex(t, 32)
	instA := startInstance(t, ctxdBin, dsnA, adminKeyA, "a")
	instB := startInstance(t, ctxdBin, dsnB, adminKeyB, "b")

	// ------------------------------------------------------------------ step 1
	scopeA := instA.createScope(t, adminKeyA, "handbook")
	keyA := instA.mintKey(t, adminKeyA, "e2e-export-a", scopeA)
	t.Logf("step 1: instance A scope %s, export key minted", scopeA)

	type fixture struct {
		category string
		title    string
		content  string
		tags     []string
	}
	clean := []fixture{
		{
			"infrastructure", "Rotate offsite backup tapes",
			"Rotate the offsite backup tapes every Friday and log the transfer in the storage ledger.",
			[]string{"backup", "offsite"},
		},
		{
			"infrastructure", "Restore database from snapshot",
			"Restore the database from the weekly snapshot and verify row counts before reopening traffic.",
			[]string{"backup", "restore"},
		},
		{
			"infrastructure", "Rehearse incident paging",
			"Run the quarterly incident paging rehearsal and record the time to acknowledge in the ops log.",
			[]string{"incident", "drill"},
		},
	}
	cleanIDs := make([]string, 0, len(clean))
	for _, f := range clean {
		b := instA.storeBlock(t, keyA, map[string]any{
			"category":    f.category,
			"title":       f.title,
			"content":     f.content,
			"tags":        f.tags,
			"scope":       scopeA,
			"sensitivity": "public",
			"type":        "knowledge",
		})
		id, _ := b["id"].(string)
		if id == "" {
			t.Fatalf("step 1: stored clean block %q has no id: %v", f.title, b)
		}
		cleanIDs = append(cleanIDs, id)
	}

	// Refusal 1 — a secret in the TITLE only (content clean, persisted public):
	// only the export detector gate can catch it. The token is assembled at
	// runtime so no credential-shaped literal sits in the source tree.
	secretToken := "ghp_" + strings.Repeat("a1B2", 9) // 36 alphanumerics after ghp_
	secretBlock := instA.storeBlock(t, keyA, map[string]any{
		"category":    "infrastructure",
		"title":       "Rotate leaked " + secretToken + " now",
		"content":     "Revoke the exposed token in the secret store before rotating it.",
		"scope":       scopeA,
		"sensitivity": "public",
		"type":        "knowledge",
	})
	if secretBlock["id"] == "" {
		t.Fatalf("step 1: secret-title block has no id")
	}

	// Refusal 2 — untrusted_origin: store under an untrusted type, then re-type
	// to knowledge; the re-type records the origin so the export gate refuses.
	untrustedBlock := instA.storeBlock(t, keyA, map[string]any{
		"category":    "learnings",
		"title":       "Agent session digest from backup host",
		"content":     "Nightly agent session digest exported from the backup host.",
		"scope":       scopeA,
		"sensitivity": "public",
		"type":        "session-digest",
	})
	untrustedID, _ := untrustedBlock["id"].(string)
	if untrustedID == "" {
		t.Fatalf("step 1: session-digest block has no id")
	}
	st, body := instA.manage(t, keyA, map[string]any{
		"action": "update",
		"id":     untrustedID,
		"data":   map[string]any{"type": "knowledge"},
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("step 1: re-type session-digest → knowledge: HTTP %d %v", st, body)
	}

	// Refusal 3 — type issue: issue-create writes an issue block that
	// defaults to a stricter level; reclassify it to public so level is not
	// the refusal reason (the issue_domain gate is).
	st, body = instA.manage(t, keyA, map[string]any{
		"action": "issue-create",
		"data": map[string]any{
			"scope":   scopeA,
			"title":   "Retire legacy jump host",
			"content": "Retire the legacy jump host and revoke its access keys.",
		},
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("step 1: issue-create: HTTP %d %v", st, body)
	}
	issueMap, _ := body["issue"].(map[string]any)
	issueID, _ := issueMap["id"].(string)
	if issueID == "" {
		t.Fatalf("step 1: issue-create returned no issue id: %v", body)
	}
	st, body = instA.manage(t, keyA, map[string]any{
		"action": "update",
		"id":     issueID,
		"data": map[string]any{
			"sensitivity":                   "public",
			"confirm_sensitivity_downgrade": true,
		},
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("step 1: reclassify issue block to public: HTTP %d %v", st, body)
	}

	allA := loadBlocks(t, poolA, scopeA)
	if len(allA) != 6 {
		t.Fatalf("step 1: scope %s has %d blocks, want 6", scopeA, len(allA))
	}
	for _, b := range allA {
		if b.Sensitivity != "public" || b.Archived {
			t.Fatalf("step 1: block %q is %s archived=%v, want live public", b.Title, b.Sensitivity, b.Archived)
		}
	}

	packV1 := filepath.Join(t.TempDir(), "field-handbook-v1")
	res := runCLI(t, ctxBin, instA.baseURL(), keyA,
		"pack", "export", "--name", e2ePackName, "--scope", scopeA, "--out", packV1)
	if res.code != 2 {
		t.Fatalf("step 1: pack export exit = %d, want 2\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	wantSummary := "pack " + e2ePackName + " v1: 3 blocks, 3 refused, 0 out-of-scope"
	if !strings.Contains(res.stdout, wantSummary) {
		t.Fatalf("step 1: export summary missing %q:\n%s", wantSummary, res.stdout)
	}
	var refusedLines []string
	for _, line := range strings.Split(res.stderr, "\n") {
		if strings.Contains(line, "refused:") {
			refusedLines = append(refusedLines, strings.TrimSpace(line))
		}
	}
	if len(refusedLines) != 3 {
		t.Fatalf("step 1: %d refusal lines, want 3:\n%s", len(refusedLines), res.stderr)
	}
	for _, code := range []string{"(detector_hit)", "(untrusted_origin)", "(issue_domain)"} {
		found := false
		for _, line := range refusedLines {
			if strings.Contains(line, code) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("step 1: refusal %s missing in:\n%s", code, res.stderr)
		}
	}
	man1 := readManifest(t, packV1)
	if len(man1.Blocks) != 3 {
		t.Fatalf("step 1: manifest lists %d blocks, want 3", len(man1.Blocks))
	}
	blockFiles, err := filepath.Glob(filepath.Join(packV1, "blocks", "*.md"))
	if err != nil || len(blockFiles) != 3 {
		t.Fatalf("step 1: blocks/ has %d files, want 3 (err %v)", len(blockFiles), err)
	}
	t.Logf("step 1 PASS: exit 2, 3 files, 3 refusals: %s", strings.Join(refusedLines, " | "))

	// ------------------------------------------------------------------ step 2
	res = runCLI(t, ctxBin, instA.baseURL(), keyA, "pack", "verify", packV1)
	if res.code != 0 {
		t.Fatalf("step 2: pack verify exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if want := "pack " + e2ePackName + " v1: 3 blocks, 0 findings"; !strings.Contains(res.stdout, want) {
		t.Fatalf("step 2: verify output missing %q:\n%s", want, res.stdout)
	}
	if strings.TrimSpace(res.stderr) != "" {
		t.Fatalf("step 2: verify wrote findings to stderr:\n%s", res.stderr)
	}
	t.Logf("step 2 PASS: %s", strings.TrimSpace(res.stdout))

	// ------------------------------------------------------------------ step 3
	whoB := instB.whoami(t, adminKeyB)
	slugB, _ := whoB["tenant_slug"].(string)
	if slugB == "" {
		t.Fatalf("step 3: admin whoami has no tenant_slug: %v", whoB)
	}
	packScopeName := "pack-" + e2ePackName // 14+5 = 19 chars, fits the scope name rule
	packScope := instB.createScope(t, adminKeyB, packScopeName)
	wantScope := slugB + ":pack-" + e2ePackName
	if packScope != wantScope {
		t.Fatalf("step 3: created scope %q, want %q", packScope, wantScope)
	}
	keyB := instB.mintKey(t, adminKeyB, "e2e-import-b", packScope)

	res = runCLI(t, ctxBin, instB.baseURL(), keyB,
		"pack", "import", packV1, "--scope", packScope, "--sensitivity", "internal")
	if res.code != 0 {
		t.Fatalf("step 3: pack import exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	for _, want := range []string{
		"begin: pack " + e2ePackName + " v1, 3 blocks, 1 windows of 100",
		"window 1/1: 3 blocks — 3 created, 0 updated, 0 unchanged",
		"finish: complete — 3 of 3 blocks, 1 of 1 windows",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Fatalf("step 3: import output missing %q:\nstdout:\n%s\nstderr:\n%s", want, res.stdout, res.stderr)
		}
	}
	imp1 := loadImport(t, poolB, packScope, e2ePackName, 1)
	if imp1.State != "complete" || imp1.WindowsDone != imp1.WindowsTotal || imp1.BlocksExpected != 3 {
		t.Fatalf("step 3: pack_imports row not complete: %+v", imp1)
	}
	if imp1.Sensitivity != "internal" || imp1.ManifestSHA256 != man1.ManifestSHA256 {
		t.Fatalf("step 3: pack_imports binding: sensitivity=%q manifest=%s, want internal/%s",
			imp1.Sensitivity, imp1.ManifestSHA256, man1.ManifestSHA256)
	}
	manifestSHA := map[string]string{} // pack_id -> block sha, from the manifest file names
	for _, e := range man1.Blocks {
		m := blockFileRe.FindStringSubmatch(e.File)
		if m == nil {
			t.Fatalf("step 3: manifest file %q does not match blocks/NNNN-<id>.md", e.File)
		}
		manifestSHA[m[1]] = e.SHA256
	}
	blocksB := loadBlocks(t, poolB, packScope)
	if len(blocksB) != 3 {
		t.Fatalf("step 3: scope %s has %d blocks, want 3", packScope, len(blocksB))
	}
	v1RowID := map[string]string{}  // title -> imported row id on B
	v1PackID := map[string]string{} // title -> pack_id mark on B
	for _, b := range blocksB {
		if b.Archived {
			t.Fatalf("step 3: block %q is archived after first import", b.Title)
		}
		if b.TypeName != "pack" {
			t.Fatalf("step 3: block %q has type %q, want pack", b.Title, b.TypeName)
		}
		if b.Sensitivity != "internal" {
			t.Fatalf("step 3: block %q has sensitivity %q, want internal", b.Title, b.Sensitivity)
		}
		meta := b.Metadata
		packID, _ := meta["pack_id"].(string)
		wantSHA, ok := manifestSHA[packID]
		if !ok {
			t.Fatalf("step 3: block %q has pack_id %q not in manifest ids %v", b.Title, packID, manifestSHA)
		}
		checks := map[string]string{
			"pack_name":            e2ePackName,
			"pack_uuid":            imp1.UUID,
			"pack_id":              packID,
			"pack_sha256":          wantSHA,
			"pack_manifest_sha256": man1.ManifestSHA256,
		}
		for k, want := range checks {
			if got, _ := meta[k].(string); got != want {
				t.Fatalf("step 3: block %q mark %s = %q, want %q", b.Title, k, got, want)
			}
		}
		if got, _ := meta["pack_version"].(float64); int(got) != 1 {
			t.Fatalf("step 3: block %q mark pack_version = %v, want 1", b.Title, meta["pack_version"])
		}
		v1RowID[b.Title] = b.ID
		v1PackID[b.Title] = packID
	}
	t.Logf("step 3 PASS: scope %s, pack_uuid %s, 3 created, 3× type pack + full mark, finish complete",
		packScope, imp1.UUID)

	// ------------------------------------------------------------------ step 4
	stub := newLLMStub(t)
	instB.seedStubBackends(t, adminKeyB, stub.server.URL)

	for _, f := range clean {
		st, raw := instB.do(t, keyB, http.MethodPost, "/api/search", map[string]any{
			"query":       f.title,
			"limit":       20,
			"sensitivity": "internal",
		})
		body := decodeMap(t, raw)
		if st != http.StatusOK || body["success"] != true {
			t.Fatalf("step 4: search %q: HTTP %d %s", f.title, st, raw)
		}
		results, _ := body["results"].([]any)
		found := false
		for _, item := range results {
			m, _ := item.(map[string]any)
			if title, _ := m["title"].(string); title == f.title {
				if m["type"] != "pack" {
					t.Fatalf("step 4: search hit %q type = %v, want pack", f.title, m["type"])
				}
				if m["untrusted"] != true {
					t.Fatalf("step 4: search hit %q untrusted = %v, want true", f.title, m["untrusted"])
				}
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("step 4: search %q did not find the imported block (results: %s)", f.title, raw)
		}
	}
	t.Logf("step 4a PASS: /api/search found all 3 imported blocks, each untrusted=true, type pack")

	st, raw := instB.do(t, keyB, http.MethodPost, "/api/query", map[string]any{
		"query":       "How do I rotate offsite backup tapes and restore the database?",
		"sensitivity": "internal",
	})
	qbody := decodeMap(t, raw)
	if st != http.StatusOK || qbody["success"] != true {
		t.Fatalf("step 4: /api/query: HTTP %d %s\nctxd B log:\n%s", st, raw, tail(instB.out.String(), 6000))
	}
	answer, _ := qbody["answer"].(string)
	if !strings.Contains(answer, "STUB-SYNTHESIS") {
		t.Fatalf("step 4: answer = %q, want the stub's fixed answer", answer)
	}
	sources, _ := qbody["sources"].([]any)
	untrustedSources := 0
	for _, s := range sources {
		m, _ := s.(map[string]any)
		if m["untrusted"] == true {
			untrustedSources++
		}
	}
	if untrustedSources == 0 {
		t.Fatalf("step 4: /api/query returned no untrusted source: %s", raw)
	}

	// Prompt assertion: the prompt the daemon actually sent to the stub.
	var synth *stubPrompt
	for i := range stub.snapshot() {
		p := stub.snapshot()[i]
		if strings.Contains(p.User, "<sources>") && strings.Contains(p.User, "Rotate the offsite backup tapes every Friday") {
			pp := p
			synth = &pp
			break
		}
	}
	if synth == nil {
		t.Fatalf("step 4: no synthesis prompt with the imported block reached the stub; recorded prompts: %+v", stub.snapshot())
	}
	if !strings.Contains(synth.System, llm.UntrustedSourceRule) {
		t.Fatalf("step 4: system prompt lacks UntrustedSourceRule:\n%s", synth.System)
	}
	sourceTagRe := regexp.MustCompile(`<source [^>]*title="Rotate offsite backup tapes"[^>]*trust="untrusted"[^>]*>`)
	if !sourceTagRe.MatchString(synth.User) {
		t.Fatalf("step 4: untrusted source tag missing in prompt:\n%s", synth.User)
	}
	if !strings.Contains(synth.User, "<untrusted_block") {
		t.Fatalf("step 4: source content is not wrapped in <untrusted_block>:\n%s", synth.User)
	}
	t.Logf("step 4b PASS: query sources=%d untrusted=%d, prompt has trust=\"untrusted\" + UntrustedSourceRule, wrapped in <untrusted_block>",
		len(sources), untrustedSources)

	// ------------------------------------------------------------------ step 5
	// v2 on A: change block 1's content, retitle block 3 (content identical),
	// remove block 2 (archive), add a new block. The retitled block must come
	// back as `updated` on B under the same row (pack_id is derived from
	// the source block UUID, not from title/category), never created+archived.
	st, body = instA.manage(t, keyA, map[string]any{
		"action": "update",
		"id":     cleanIDs[0],
		"data": map[string]any{
			"content": "Rotate the offsite backup tapes every Friday, log the transfer in the storage ledger, and confirm the sealed offsite courier receipt.",
		},
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("step 5: change block on A: HTTP %d %v", st, body)
	}
	const renamedTitle = "Rehearse incident paging quarterly"
	st, body = instA.manage(t, keyA, map[string]any{
		"action": "update",
		"id":     cleanIDs[2],
		"data":   map[string]any{"title": renamedTitle},
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("step 5: retitle block on A: HTTP %d %v", st, body)
	}
	st, body = instA.manage(t, keyA, map[string]any{
		"action": "delete",
		"id":     cleanIDs[1],
	})
	if st != http.StatusOK || body["success"] != true {
		t.Fatalf("step 5: archive block on A: HTTP %d %v", st, body)
	}
	newBlock := instA.storeBlock(t, keyA, map[string]any{
		"category":    "infrastructure",
		"title":       "Verify offsite tape checksums",
		"content":     "Verify the checksums of the weekly offsite backup tapes before shipping them.",
		"tags":        []string{"backup", "verify"},
		"scope":       scopeA,
		"sensitivity": "public",
		"type":        "knowledge",
	})
	if newBlock["id"] == "" {
		t.Fatalf("step 5: new block on A has no id")
	}
	liveA := 0
	for _, b := range loadBlocks(t, poolA, scopeA) {
		if !b.Archived {
			liveA++
		}
	}
	if liveA != 6 {
		t.Fatalf("step 5: scope A has %d live blocks after change/archive/new, want 6", liveA)
	}

	packV2 := filepath.Join(t.TempDir(), "field-handbook-v2")
	res = runCLI(t, ctxBin, instA.baseURL(), keyA,
		"pack", "export", "--name", e2ePackName, "--version", "2", "--scope", scopeA, "--out", packV2)
	if res.code != 2 {
		t.Fatalf("step 5: v2 export exit = %d, want 2\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if want := "pack " + e2ePackName + " v2: 3 blocks, 3 refused, 0 out-of-scope"; !strings.Contains(res.stdout, want) {
		t.Fatalf("step 5: v2 export summary missing %q:\n%s", want, res.stdout)
	}
	man2 := readManifest(t, packV2)
	if man2.Version != 2 || len(man2.Blocks) != 3 {
		t.Fatalf("step 5: v2 manifest version=%d blocks=%d, want 2/3", man2.Version, len(man2.Blocks))
	}
	if man2.ManifestSHA256 == man1.ManifestSHA256 {
		t.Fatalf("step 5: v2 manifest hash equals v1 — export did not version")
	}

	res = runCLI(t, ctxBin, instB.baseURL(), keyB,
		"pack", "import", packV2, "--scope", packScope, "--sensitivity", "internal")
	if res.code != 0 {
		t.Fatalf("step 5: v2 import exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	for _, want := range []string{
		"begin: pack " + e2ePackName + " v2, 3 blocks, 1 windows of 100",
		"window 1/1: 3 blocks — 1 created, 2 updated, 0 unchanged",
		"finish: complete — 3 of 3 blocks, 1 of 1 windows, 1 archived",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Fatalf("step 5: v2 import output missing %q:\nstdout:\n%s\nstderr:\n%s", want, res.stdout, res.stderr)
		}
	}
	imp2 := loadImport(t, poolB, packScope, e2ePackName, 2)
	if imp2.State != "complete" || imp2.UUID != imp1.UUID {
		t.Fatalf("step 5: v2 import state=%q uuid=%s, want complete and same identity %s", imp2.State, imp2.UUID, imp1.UUID)
	}

	blocksB = loadBlocks(t, poolB, packScope)
	liveMarked, archivedMarked := 0, 0
	var changedRow, renamedRow, archivedRow, newRow *blockRow
	for i := range blocksB {
		b := &blocksB[i]
		if _, marked := b.Metadata["pack_name"]; !marked {
			continue
		}
		if b.Archived {
			archivedMarked++
			archivedRow = b
			continue
		}
		liveMarked++
		switch b.Title {
		case "Rotate offsite backup tapes":
			changedRow = b
		case renamedTitle:
			renamedRow = b
		case "Verify offsite tape checksums":
			newRow = b
		}
	}
	if archivedMarked != 1 || liveMarked != 3 {
		t.Fatalf("step 5: marked blocks archived=%d live=%d, want 1/3", archivedMarked, liveMarked)
	}
	if archivedRow == nil || archivedRow.Title != "Restore database from snapshot" {
		t.Fatalf("step 5: archived block = %+v, want the removed 'Restore database from snapshot'", archivedRow)
	}
	if changedRow == nil || renamedRow == nil || newRow == nil {
		t.Fatalf("step 5: missing rows: changed=%v renamed=%v new=%v", changedRow, renamedRow, newRow)
	}
	if !strings.Contains(changedRow.Content, "sealed offsite courier receipt") {
		t.Fatalf("step 5: updated block content was not replaced: %q", changedRow.Content)
	}
	if got, _ := changedRow.Metadata["pack_version"].(float64); int(got) != 2 {
		t.Fatalf("step 5: updated block pack_version = %v, want 2", changedRow.Metadata["pack_version"])
	}
	if got, _ := changedRow.Metadata["pack_manifest_sha256"].(string); got != man2.ManifestSHA256 {
		t.Fatalf("step 5: updated block pack_manifest_sha256 = %q, want v2 %q", got, man2.ManifestSHA256)
	}
	// The retitled block: same source block on A, identical content, only the
	// title changed. It must be the SAME row and the SAME pack_id on B,
	// reported as updated — not a new row plus an archived old one.
	if !strings.Contains(renamedRow.Content, "quarterly incident paging rehearsal") {
		t.Fatalf("step 5: retitled block content drifted: %q", renamedRow.Content)
	}
	if got, _ := renamedRow.Metadata["pack_version"].(float64); int(got) != 2 {
		t.Fatalf("step 5: retitled block pack_version = %v, want 2 (updated, not unchanged/created)", renamedRow.Metadata["pack_version"])
	}
	if wantID := v1RowID["Rehearse incident paging"]; renamedRow.ID != wantID {
		t.Fatalf("step 5: retitled block row id = %q, want the v1 row id %q (updated, not created+archived)", renamedRow.ID, wantID)
	}
	if wantPackID := v1PackID["Rehearse incident paging"]; renamedRow.Metadata["pack_id"] != wantPackID {
		t.Fatalf("step 5: retitled block pack_id = %v, want the v1 pack_id %q (title must not change the id)", renamedRow.Metadata["pack_id"], wantPackID)
	}
	if got, _ := newRow.Metadata["pack_version"].(float64); int(got) != 2 {
		t.Fatalf("step 5: created block pack_version = %v, want 2", newRow.Metadata["pack_version"])
	}
	t.Logf("step 5 PASS: v2 → created=%d updated=%d unchanged=%d archived=%d (retitled row kept id %s, pack_id %v), identity kept %s",
		1, 2, 0, 1, renamedRow.ID, renamedRow.Metadata["pack_id"], imp2.UUID)

	// ------------------------------------------------------------------ step 6
	clientBlock := instB.storeBlock(t, keyB, map[string]any{
		"category":    "notes",
		"title":       "Local operator note about backup tapes",
		"content":     "This note is written by a client into the pack scope and must survive pack removal.",
		"tags":        []string{"local"},
		"scope":       packScope,
		"sensitivity": "internal",
		"type":        "knowledge",
	})
	clientID, _ := clientBlock["id"].(string)
	if clientID == "" {
		t.Fatalf("step 6: client block has no id")
	}
	res = runCLI(t, ctxBin, instB.baseURL(), keyB,
		"pack", "remove", "--pack-uuid", imp1.UUID, "--scope", packScope)
	if res.code != 0 {
		t.Fatalf("step 6: pack remove exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if want := "pack " + imp1.UUID + " in scope " + packScope + ": 3 blocks archived, 0 purged"; !strings.Contains(res.stdout, want) {
		t.Fatalf("step 6: remove output missing %q:\n%s", want, res.stdout)
	}
	afterRemove := loadBlocks(t, poolB, packScope)
	markedLive, markedArchived, clientLive, clientArchived := 0, 0, false, false
	for _, b := range afterRemove {
		if b.ID == clientID {
			clientLive = !b.Archived
			clientArchived = b.Archived
			continue
		}
		if _, marked := b.Metadata["pack_name"]; marked {
			if b.Archived {
				markedArchived++
			} else {
				markedLive++
			}
		}
	}
	if markedLive != 0 || markedArchived != 4 {
		t.Fatalf("step 6: marked live=%d archived=%d, want 0/4 (3 v2 + the earlier v2-archived one)", markedLive, markedArchived)
	}
	if !clientLive || clientArchived {
		t.Fatalf("step 6: client block %s archived=%v live=%v, want untouched live", clientID, clientArchived, clientLive)
	}
	t.Logf("step 6 PASS: remove archived 3 live marked blocks (%d marked archived total incl. v2 removal), client block %s untouched",
		markedArchived, clientID)

	// ------------------------------------------------------------------ step 7
	// 7a — tampered hash: flip one manifest entry hash; begin must answer 422
	// pack_invalid before touching any row.
	rawManifest, err := os.ReadFile(filepath.Join(packV2, "pack.json"))
	if err != nil {
		t.Fatalf("step 7a: read pack.json: %v", err)
	}
	var tampered map[string]any
	if err := json.Unmarshal(rawManifest, &tampered); err != nil {
		t.Fatalf("step 7a: decode pack.json: %v", err)
	}
	entries, _ := tampered["blocks"].([]any)
	if len(entries) == 0 {
		t.Fatalf("step 7a: manifest has no blocks")
	}
	first, _ := entries[0].(map[string]any)
	first["sha256"] = strings.Repeat("0", 64)
	tampered["scope"] = packScope
	tampered["sensitivity"] = "internal"
	st, raw = instB.do(t, keyB, http.MethodPost, "/api/pack/import/begin", tampered)
	tbody := decodeMap(t, raw)
	if st != http.StatusUnprocessableEntity || tbody["code"] != "pack_invalid" {
		t.Fatalf("step 7a: tampered manifest begin: HTTP %d body %s, want 422 pack_invalid", st, raw)
	}
	t.Logf("step 7a PASS: tampered hash → HTTP %d code=%v (%v)", st, tbody["code"], tbody["error"])

	// 7b — scope outside the convention: a valid manifest imported into an
	// ordinary tenant scope (default:notes) with a key that may write it must
	// answer 422 mixed_scope.
	notesScope := instB.createScope(t, adminKeyB, "notes")
	keyNotes := instB.mintKey(t, adminKeyB, "e2e-notes-b", notesScope)
	rawManifest, err = os.ReadFile(filepath.Join(packV2, "pack.json"))
	if err != nil {
		t.Fatalf("step 7b: read pack.json: %v", err)
	}
	var validBody map[string]any
	if err := json.Unmarshal(rawManifest, &validBody); err != nil {
		t.Fatalf("step 7b: decode pack.json: %v", err)
	}
	validBody["scope"] = notesScope
	validBody["sensitivity"] = "internal"
	st, raw = instB.do(t, keyNotes, http.MethodPost, "/api/pack/import/begin", validBody)
	mbody := decodeMap(t, raw)
	if st != http.StatusUnprocessableEntity || mbody["code"] != "mixed_scope" {
		t.Fatalf("step 7b: import into %s: HTTP %d body %s, want 422 mixed_scope", notesScope, st, raw)
	}
	if blocks := loadBlocks(t, poolB, notesScope); len(blocks) != 0 {
		t.Fatalf("step 7b: mixed_scope import wrote %d blocks into %s", len(blocks), notesScope)
	}
	t.Logf("step 7b PASS: scope %s → HTTP %d code=%v", notesScope, st, mbody["code"])

	// 7c — re-type a marked block: reactivate the same v2 version first (the
	// removal archived every marked row; the same version reactivates them),
	// then attempt a manage update naming type knowledge: 403 pack_protected
	// and the stored type stays pack.
	res = runCLI(t, ctxBin, instB.baseURL(), keyB,
		"pack", "import", packV2, "--scope", packScope, "--sensitivity", "internal")
	if res.code != 0 {
		t.Fatalf("step 7c: reactivation import exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
	}
	if want := "window 1/1: 3 blocks — 0 created, 0 updated, 0 unchanged, 3 reactivated"; !strings.Contains(res.stdout, want) {
		t.Fatalf("step 7c: reactivation output missing %q:\nstdout:\n%s\nstderr:\n%s", want, res.stdout, res.stderr)
	}
	reactivated := loadBlocks(t, poolB, packScope)
	var markedID string
	for _, b := range reactivated {
		if !b.Archived && b.ID != clientID {
			if _, marked := b.Metadata["pack_name"]; marked {
				markedID = b.ID
				break
			}
		}
	}
	if markedID == "" {
		t.Fatalf("step 7c: no live marked block after reactivation")
	}
	st, body = instB.manage(t, keyB, map[string]any{
		"action": "update",
		"id":     markedID,
		"data":   map[string]any{"type": "knowledge"},
	})
	if st != http.StatusForbidden || body["code"] != "pack_protected" {
		t.Fatalf("step 7c: re-type marked block: HTTP %d body %v, want 403 pack_protected", st, body)
	}
	var gotType string
	if err := poolB.QueryRow(context.Background(),
		`SELECT COALESCE(type_name, '') FROM context_blocks WHERE id = $1::uuid`, markedID).Scan(&gotType); err != nil {
		t.Fatalf("step 7c: load type_name: %v", err)
	}
	if gotType != "pack" {
		t.Fatalf("step 7c: type_name = %q after refused re-type, want pack", gotType)
	}
	t.Logf("step 7c PASS: reactivated 3; re-type marked block %s → HTTP %d code=%v, type stays %q",
		markedID, st, body["code"], gotType)

	// 7d — client metadata carrying pack_name: the client write succeeds but
	// the pack_* keys are stripped from the stored metadata (and the block is
	// not of type pack).
	forged := instB.storeBlock(t, keyB, map[string]any{
		"category":    "notes",
		"title":       "Forged pack mark attempt",
		"content":     "A client write that tries to carry pack mark keys in its own metadata.",
		"scope":       packScope,
		"sensitivity": "internal",
		"type":        "knowledge",
		"metadata": map[string]any{
			"pack_name": "forged-pack",
			"pack_uuid": "11111111-1111-4111-8111-111111111111",
			"pack_id":   "forged-id",
			"note":      "kept",
		},
	})
	forgedID, _ := forged["id"].(string)
	if forgedID == "" {
		t.Fatalf("step 7d: forged block has no id")
	}
	respMeta, _ := forged["metadata"].(map[string]any)
	if _, leaked := respMeta["pack_name"]; leaked {
		t.Fatalf("step 7d: response metadata still carries pack_name: %v", respMeta)
	}
	var storedMetaRaw []byte
	var storedType string
	if err := poolB.QueryRow(context.Background(),
		`SELECT COALESCE(metadata, '{}'::jsonb), COALESCE(type_name, '') FROM context_blocks WHERE id = $1::uuid`,
		forgedID).Scan(&storedMetaRaw, &storedType); err != nil {
		t.Fatalf("step 7d: load forged block: %v", err)
	}
	var storedMeta map[string]any
	if err := json.Unmarshal(storedMetaRaw, &storedMeta); err != nil {
		t.Fatalf("step 7d: decode stored metadata: %v", err)
	}
	for _, k := range []string{"pack_name", "pack_uuid", "pack_id"} {
		if _, present := storedMeta[k]; present {
			t.Fatalf("step 7d: stored metadata carries %s after client write: %v", k, storedMeta)
		}
	}
	if storedMeta["note"] != "kept" {
		t.Fatalf("step 7d: unrelated metadata note was dropped: %v", storedMeta)
	}
	if storedType == "pack" {
		t.Fatalf("step 7d: forged block was given type pack: %q", storedType)
	}
	t.Logf("step 7d PASS: client metadata pack_name/pack_uuid/pack_id dropped, note kept, type=%q", storedType)

	// The red probes must not have opened or consumed the v2 import identity.
	lastV2 := loadImport(t, poolB, packScope, e2ePackName, 2)
	if lastV2.UUID != imp1.UUID || lastV2.State != "complete" {
		t.Fatalf("step 7: v2 import row changed by red probes: %+v", lastV2)
	}
	t.Logf("pack round-trip PASS: all 7 steps completed (pack_uuid %s, scope %s)", imp1.UUID, packScope)
}
