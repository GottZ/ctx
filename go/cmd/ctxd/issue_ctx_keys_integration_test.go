//go:build integration

// The number of an issue or a comment (metadata.local_seq) and the forge
// sync's notes (metadata.forge, forge_state, truncated, truncated_fields,
// forge_comment_id) are ctx's. TestIssueKeysAreCtxs drives the write surfaces
// that take a caller's metadata through the PRODUCTION router: such a key is
// dropped from the request and the block keeps the one it has.
// TestIssueNumberPassesOverWhatCtxNeverGave: the next number over values that
// were stored before the keys were ctx's, and over titles that are taken.
//
//	go test -tags=integration ./cmd/ctxd/ -run 'TestIssueKeys|TestIssueNumber' -count=1 -v
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/GottZ/ctx/internal/store"
)

var ikKeys = []string{"local_seq", "forge", "forge_state", "truncated", "truncated_fields", "forge_comment_id"}

// ikForged is a caller's document that names every key of ctx, and one of its
// own.
func ikForged(topic string) map[string]any {
	return map[string]any{"local_seq": 3000000000, "forge": map[string]any{"number": 7}, "forge_state": "nonsense",
		"truncated": false, "truncated_fields": []string{"title"}, "forge_comment_id": "x", "topic": topic}
}

// ikOwn is the part of a metadata document that is ctx's, as canonical JSON.
func ikOwn(md map[string]any) string {
	own := map[string]any{}
	for _, k := range ikKeys {
		if v, ok := md[k]; ok {
			own[k] = v
		}
	}
	raw, _ := json.Marshal(own)
	return string(raw)
}

func (f blockBoundsFixture) row(t *testing.T, id string) (title, content string, metadata map[string]any) {
	t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT title, content, metadata FROM context_blocks WHERE id = $1`, id).Scan(&title, &content, &metadata); err != nil {
		t.Fatalf("block %s: %v", id, err)
	}
	return title, content, metadata
}

// project is a project of the keys' home scope.
func (f blockBoundsFixture) project(t *testing.T) (url string) {
	t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO context_projects (tenant_id, scope, identity)
		VALUES ($1::uuid, 'private', 'manual:ik') RETURNING id::text`, store.DefaultTenantID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return "/api/project/" + id + "/issues"
}

// issue and comment create one over the manage verbs and return its id.
func (f blockBoundsFixture) issue(t *testing.T, k, title string) string {
	t.Helper()
	if r := f.manage(k, "issue-create", "", map[string]any{"title": title, "content": "x"}); !bbOK(r) {
		t.Fatalf("issue-create %q: %d %s %v", title, r.status, r.answer, r.lines)
	}
	id, _, _ := f.block(t, " "+title)
	return id
}

func (f blockBoundsFixture) comment(t *testing.T, k, parent, author string) string {
	t.Helper()
	if r := f.manage(k, "issue-comment-create", "", map[string]any{"parent_id": parent, "content": "x", "author": author}); !bbOK(r) {
		t.Fatalf("issue-comment-create by %q: %d %s %v", author, r.status, r.answer, r.lines)
	}
	id, _, _ := f.block(t, " "+author)
	return id
}

func TestIssueKeysAreCtxs(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newBlockBoundsFixture(t)
	ctx := context.Background()
	a, b, staged := f.key("ik-a", false), f.key("ik-b", false), f.key("ik-staged", true)
	projectIssues := f.project(t)

	// A local issue the forge sync knows, so that it holds every note, and a
	// comment on it.
	issueID := f.issue(t, a, "ik issue")
	if err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
		_, err := store.PullUpdateIssueBlock(ctx, tx, issueID, store.ForgeIssueContent{Number: 41, Title: "ik issue", Body: "x",
			Truncated: true, TruncatedFields: []string{"labels"}, ForgeState: "open", WorkflowStatus: "backlog"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	commentID := f.comment(t, a, issueID, "ik commenter")
	if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET metadata = metadata || '{"forge_comment_id": 9}' WHERE id = $1`, commentID); err != nil {
		t.Fatal(err)
	}

	confirmed := func(r nulSweepResult) nulSweepResult {
		m := bbHash.FindStringSubmatch(r.answer)
		if m == nil {
			return r
		}
		return f.post(staged, "/api/confirm", map[string]any{"payload_hash": m[1]})
	}
	// store item of the row, with its content or another one.
	item := func(category, id, content string, md map[string]any) map[string]any {
		title, stored, _ := f.row(t, id)
		if content == "" {
			content = stored
		}
		return map[string]any{"category": category, "title": title, "content": content, "metadata": md}
	}
	type write func(category, id string, md map[string]any) nulSweepResult
	writes := []struct {
		name string
		do   write
	}{
		{"manage issue-update", func(_, id string, md map[string]any) nulSweepResult {
			return f.manage(a, "issue-update", id, map[string]any{"metadata": md})
		}},
		{"project issue PATCH", func(_, id string, md map[string]any) nulSweepResult {
			return f.do(t, nulSweepCase{method: http.MethodPatch, url: projectIssues + "/" + id, cred: a, body: nulSweepJSON(map[string]any{"metadata": md})}, false)
		}},
		{"manage update, metadata", func(_, id string, md map[string]any) nulSweepResult {
			return f.restUpdate(a, id, map[string]any{"metadata": md})
		}},
		{"manage update, metadata_merge", func(_, id string, md map[string]any) nulSweepResult {
			return f.restUpdate(a, id, map[string]any{"metadata_merge": md})
		}},
		{"manage update, metadata_merge of nulls", func(_, id string, md map[string]any) nulSweepResult {
			nulls := map[string]any{"topic": md["topic"]}
			for _, k := range ikKeys {
				nulls[k] = nil
			}
			return f.restUpdate(a, id, map[string]any{"metadata_merge": nulls})
		}},
		{"manage update, metadata without them", func(_, id string, md map[string]any) nulSweepResult {
			return f.restUpdate(a, id, map[string]any{"metadata": map[string]any{"topic": md["topic"]}})
		}},
		{"MCP update, metadata", func(_, id string, md map[string]any) nulSweepResult {
			return f.mcpUpdate(a, id, map[string]any{"metadata": md})
		}},
		{"MCP update, metadata_merge", func(_, id string, md map[string]any) nulSweepResult {
			return f.mcpUpdate(a, id, map[string]any{"metadata_merge": md})
		}},
		{"MCP update, confirmed", func(_, id string, md map[string]any) nulSweepResult {
			return confirmed(f.mcpUpdate(staged, id, map[string]any{"metadata": md}))
		}},
		{"POST /api/store, the same content", func(cat, id string, md map[string]any) nulSweepResult {
			return f.post(a, "/api/store", item(cat, id, "", md))
		}},
		{"POST /api/store, another content", func(cat, id string, md map[string]any) nulSweepResult {
			return f.post(a, "/api/store", item(cat, id, "ik rest", md))
		}},
		{"POST /api/store/batch, store item", func(cat, id string, md map[string]any) nulSweepResult {
			return f.post(a, "/api/store/batch", bbItems(item(cat, id, "ik batch", md)))
		}},
		{"POST /api/store/batch, update item", func(_, id string, md map[string]any) nulSweepResult {
			return f.post(a, "/api/store/batch", bbItems(map[string]any{"id": id, "metadata": md}))
		}},
		{"MCP store", func(cat, id string, md map[string]any) nulSweepResult {
			return f.mcp(a, "store", item(cat, id, "ik mcp", md))
		}},
		{"MCP store, confirmed", func(cat, id string, md map[string]any) nulSweepResult {
			return confirmed(f.mcp(staged, "store", item(cat, id, "ik staged", md)))
		}},
		{"POST /api/ingest", func(cat, id string, md map[string]any) nulSweepResult {
			return f.post(a, "/api/ingest", map[string]any{"chunks": []any{item(cat, id, "ik ingest", md)}})
		}},
	}
	issues, comments := 1, 1 // the numbers given so far
	for _, row := range []struct{ category, id string }{{"issue", issueID}, {"comment", commentID}} {
		_, _, md := f.row(t, row.id)
		seeded := ikOwn(md)
		if row.category == "issue" && !strings.Contains(seeded, `"truncated":true,"truncated_fields":["labels"]`) || !strings.Contains(seeded, `"local_seq":1`) {
			t.Fatalf("the %s holds %s: the cases prove nothing", row.category, seeded)
		}
		for _, w := range writes {
			topic := row.category + " by " + w.name
			doc := ikForged(topic)
			if row.category == "issue" {
				doc["milestone"] = "" // the value it has (issue #508)
			}
			if r := w.do(row.category, row.id, doc); !bbOK(r) || strings.Contains(r.answer, `"status":"failed"`) {
				t.Errorf("%s: %d %s %v", topic, r.status, bbShort(r.answer), r.lines)
			}
			_, _, md := f.row(t, row.id)
			if got := ikOwn(md); got != seeded {
				t.Errorf("%s left ctx's keys as %s, want %s", topic, got, seeded)
			}
			if md["topic"] != topic {
				t.Errorf("%s: the caller's own key is %v", topic, md["topic"])
			}
			// What the next write of another key hangs on, put back for the
			// next surface.
			if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET metadata = $2::jsonb WHERE id = $1`, row.id, seeded); err != nil {
				t.Fatal(err)
			}
		}
	}

	// What a store would drop changes nothing: it is no write.
	if r := f.post(a, "/api/store", item("comment", commentID, "", map[string]any{"local_seq": 5, "forge_state": "x"})); !bbOK(r) || !strings.Contains(r.answer, `"action":"noop"`) {
		t.Errorf("a store of the comment as it is, with keys of ctx: %d %s, want a noop", r.status, bbShort(r.answer))
	}

	// A create: ctx gives the number, and the notes are not the caller's.
	creates := map[string]func(topic string) nulSweepResult{
		"manage issue-create": func(ti string) nulSweepResult {
			return f.manage(a, "issue-create", "", map[string]any{"title": ti, "content": "x", "metadata": ikForged(ti)})
		},
		"project issue POST": func(ti string) nulSweepResult {
			return f.post(a, projectIssues, map[string]any{"title": ti, "content": "x", "metadata": ikForged(ti)})
		},
		"MCP issue_create": func(ti string) nulSweepResult {
			return f.mcp(a, "issue_create", map[string]any{"title": ti, "content": "x", "metadata": ikForged(ti)})
		},
		"manage issue-comment-create": func(ti string) nulSweepResult {
			return f.manage(a, "issue-comment-create", "", map[string]any{"parent_id": issueID, "author": ti, "content": "x", "metadata": ikForged(ti)})
		},
		"project comment POST": func(ti string) nulSweepResult {
			return f.post(a, projectIssues+"/"+issueID+"/comments", map[string]any{"author": ti, "content": "x", "metadata": ikForged(ti)})
		},
		"MCP issue_comment": func(ti string) nulSweepResult {
			return f.mcp(a, "issue_comment", map[string]any{"issue_id": issueID, "author": ti, "content": "x", "metadata": ikForged(ti)})
		},
	}
	for name, create := range creates {
		title := "ik by " + name
		if r := create(title); !bbOK(r) {
			t.Errorf("%s: %d %s %v", name, r.status, bbShort(r.answer), r.lines)
			continue
		}
		n := &issues
		if strings.Contains(name, "comment") {
			n = &comments
		}
		*n++
		if _, _, md := f.block(t, title); ikOwn(md) != fmt.Sprintf(`{"local_seq":%d}`, *n) || md["topic"] != title {
			t.Errorf("%s stored %v, want the number %d and the caller's topic", name, md, *n)
		}
	}

	// On a block of another type the keys are its caller's.
	plain := map[string]any{"category": "comment", "title": "ik becomes a comment", "content": "before", "metadata": map[string]any{"local_seq": 1}}
	if r := f.post(a, "/api/store", plain); !bbOK(r) {
		t.Fatalf("plain block: %d %s", r.status, r.answer)
	}
	plainID, _, _ := f.block(t, "ik becomes a comment")
	if r := f.restUpdate(a, plainID, map[string]any{"metadata": map[string]any{"local_seq": 2, "forge": "f"}}); !bbOK(r) {
		t.Fatalf("plain block: %d %s", r.status, r.answer)
	}
	if _, _, md := f.block(t, "ik becomes a comment"); md["local_seq"] != 2.0 || md["forge"] != "f" {
		t.Errorf("a block of another type holds %v after an update, want what its caller sent", md)
	}
	plain["content"], plain["metadata"] = "x", ikForged("ik")
	if r := f.post(a, "/api/store", plain); !bbOK(r) {
		t.Fatalf("plain block: %d %s", r.status, r.answer)
	}
	if _, _, md := f.block(t, "ik becomes a comment"); md["local_seq"] != 3e9 || md["forge_comment_id"] != "x" {
		t.Errorf("a block of another type holds %v after a store, want what its caller sent", md)
	}
	// A comment the general store writes has no number, whatever it sends —
	// a new block, and a block of another type that becomes one.
	for _, title := range []string{"ik becomes a comment", "ik stored as a comment"} {
		it := maps.Clone(plain)
		it["title"], it["type"], it["parent_id"] = title, "comment", issueID
		if r := f.post(a, "/api/store", it); !bbOK(r) {
			t.Fatalf("%s: %d %s", title, r.status, r.answer)
		}
		if _, _, md := f.block(t, title); ikOwn(md) != "{}" || md["topic"] != "ik" {
			t.Errorf("%s: the comment holds %v, want its topic alone", title, md)
		}
	}

	// A chunk that became a comment is one for its next ingest as well.
	var src string
	if err := f.pool.QueryRow(ctx, `INSERT INTO context_sources (file_path, file_hash, scope) VALUES ('ik.md', 'ik', 'private') RETURNING id::text`).Scan(&src); err != nil {
		t.Fatal(err)
	}
	ingest := func(content string, extra ...any) nulSweepResult {
		md := ikForged("ik chunk")
		for i := 0; i+1 < len(extra); i += 2 {
			md[extra[i].(string)] = extra[i+1]
		}
		return f.post(a, "/api/ingest", map[string]any{"chunks": []any{map[string]any{"category": "comment", "title": "ik chunk", "content": content,
			"metadata": md, "source_id": src, "chunk_index": 0}}})
	}
	for step, w := range []func() nulSweepResult{
		func() nulSweepResult { return ingest("x") },
		func() nulSweepResult {
			return f.post(a, "/api/store", map[string]any{"category": "comment", "title": "ik chunk", "content": "x", "type": "comment", "parent_id": issueID})
		},
		func() nulSweepResult { return ingest("y", "forge_state", bbPad(bbMetaMax)) },
	} {
		if r := w(); !bbOK(r) || strings.Contains(r.answer, `"status":"failed"`) {
			t.Fatalf("chunk, step %d: %d %s", step, r.status, r.answer)
		}
		if _, _, md := f.block(t, "ik chunk"); (step == 0) != (md["local_seq"] == 3e9) || step > 0 && ikOwn(md) != "{}" || md["topic"] != "ik chunk" {
			t.Errorf("chunk, step %d: it holds %v", step, md)
		}
	}

	// The other key goes on counting where ctx left off.
	next := f.issue(t, b, "ik of the other key")
	if title, _, _ := f.row(t, next); title != fmt.Sprintf("#L%d ik of the other key", issues+1) {
		t.Errorf("the next issue is %q, want number %d", title, issues+1)
	}
	next = f.comment(t, b, issueID, "ik other")
	if title, _, _ := f.row(t, next); title != fmt.Sprintf("#41.cL%d ik other", comments+1) {
		t.Errorf("the next comment is %q, want number %d", title, comments+1)
	}
}

// TestABlockThatBecomesAnIssueBringsNoKeys: where the registry lets a block of
// another type become an issue or a comment — by the classifier's verdict, or
// by an update that names the type —, it loses the keys its caller wrote.
func TestABlockThatBecomesAnIssueBringsNoKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newBlockBoundsFixture(t)
	ctx := context.Background()
	k, staged := f.key("bi", false), f.key("bi-staged", true)
	configure := func(typeName, config string) {
		t.Helper()
		if r := f.do(t, nulSweepCase{method: http.MethodPut, url: "/api/types/" + typeName, cred: "admin", body: `{"config":` + config + `}`}, false); r.status != http.StatusOK {
			t.Fatalf("type %s: %d %s", typeName, r.status, r.answer)
		}
	}
	configure("issue", `{"v":1,"classify":{"title_patterns":["[bi]"]}}`)
	configure("comment", `{"v":1,"parent":{"mode":"none"},"retrieval":{"policy":"excluded"}}`)

	becomes := func(typeName, title, answer string) {
		t.Helper()
		var is string
		if err := f.pool.QueryRow(ctx, `SELECT type_name FROM context_blocks WHERE title = $1`, title).Scan(&is); err != nil || is != typeName {
			t.Fatalf("%q is of type %q (%v), want %s", title, is, err, typeName)
		}
		if _, _, md := f.block(t, title); ikOwn(md) != "{}" || md["topic"] != "bi" {
			t.Errorf("%q became a block of type %s with %v, want its topic alone", title, typeName, md)
		}
		if strings.Contains(answer, "local_seq") {
			t.Errorf("the answer names the keys %q lost: %s", title, bbShort(answer))
		}
	}
	r := f.post(k, "/api/store", map[string]any{"category": "learnings", "title": "[bi] classified", "content": "x", "metadata": ikForged("bi")})
	becomes("issue", "[bi] classified", r.answer)
	for title, data := range map[string]map[string]any{
		"bi type":              {"type": "comment"},
		"bi type and metadata": {"type": "comment", "metadata": ikForged("bi")},
		"bi type and a merge":  {"type": "comment", "metadata_merge": ikForged("bi")},
	} {
		if r := f.post(k, "/api/store", map[string]any{"category": "learnings", "title": title, "content": "x", "metadata": ikForged("bi")}); !bbOK(r) {
			t.Fatalf("%s: %d %s", title, r.status, r.answer)
		}
		id, _, _ := f.block(t, title)
		r := f.restUpdate(k, id, data)
		if !bbOK(r) {
			t.Fatalf("%s: %d %s", title, r.status, r.answer)
		}
		becomes("comment", title, r.answer)
	}
	if title, _, _ := f.row(t, f.issue(t, k, "bi next")); title != "#L1 bi next" {
		t.Errorf("the next issue is %q, want number 1", title)
	}

	// The verdict comes again with every write of the block: an issue already,
	// it keeps the keys ctx gave it since, in the row and in the answer.
	id, _, _ := f.block(t, "[bi] classified")
	if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET metadata = '{"local_seq": 7, "truncated": true}' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if r := f.restUpdate(k, id, map[string]any{"metadata_merge": map[string]any{"topic": "again"}}); !bbOK(r) || !strings.Contains(r.answer, `"local_seq":7`) {
		t.Errorf("an update of a classified issue: %d %s, want its number in the answer", r.status, bbShort(r.answer))
	}
	if _, _, md := f.row(t, id); ikOwn(md) != `{"local_seq":7,"truncated":true}` || md["topic"] != "again" {
		t.Errorf("a classified issue holds %v after an update, want its keys and the topic", md)
	}

	// A block without metadata takes the audit entry of a downgrade beside its
	// new type.
	id = f.seed("bi downgrade")
	if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET metadata = NULL, sensitivity = 'credentials' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if r := f.restUpdate(k, id, map[string]any{"type": "comment", "sensitivity": "public", "confirm_sensitivity_downgrade": true}); !bbOK(r) {
		t.Fatalf("downgrade: %d %s", r.status, r.answer)
	}
	if _, _, md := f.row(t, id); md["sensitivity_audit"] == nil {
		t.Errorf("the downgrade left %v, want its audit entry", md)
	}

	// What only a dropped key takes over the bound is no refusal, at the
	// stage of an update that names the type as at the write.
	long := map[string]any{"topic": "bi", "forge_state": bbPad(bbMetaMax)}
	for _, key := range []string{k, staged} {
		if r := f.mcpUpdate(key, f.seed("bi long "+key), map[string]any{"type": "comment", "metadata": long}); r.isError && !bbHash.MatchString(r.answer) { // a card is no refusal
			t.Errorf("%s: an update whose dropped key is over the bound: %s", key, bbShort(r.answer))
		}
	}
}

// TestStagedIssueUpdateCountsCtxsKeys: a document at the metadata's bound is
// over it with the keys of ctx an issue keeps, and the stage says so as the
// write does.
func TestStagedIssueUpdateCountsCtxsKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := newBlockBoundsFixture(t)
	issue := f.pulledIssue(43)
	doc := map[string]any{"milestone": "v1", "a": ""}
	doc["a"] = bbPad(bbMetaMax - f.size(t, doc))
	merge := map[string]any{"a": doc["a"], "labels": nil, "assignees": nil}
	for _, k := range ikKeys {
		merge[k] = nil // the document above, as a merge
	}
	for what, k := range map[string]string{"the write": f.key("sk-direct", false), "the stage": f.key("sk-staged", true)} {
		for field, md := range map[string]any{"metadata": doc, "metadata_merge": merge} {
			if r := f.mcpUpdate(k, issue.ID, map[string]any{field: md}); bbNotRefused(r, "writes.block_metadata_max_bytes") != "" {
				t.Errorf("%s of %s: %s — %d %s", what, field, bbNotRefused(r, "writes.block_metadata_max_bytes"), r.status, bbShort(r.answer))
			}
		}
	}
	// What only a dropped key takes over the bound is no refusal.
	title, _, _ := f.row(t, issue.ID)
	long := map[string]any{"milestone": "v1", "topic": "t", "forge_state": bbPad(bbMetaMax)}
	if r := f.post(f.key("sk-long", false), "/api/store", map[string]any{"category": "issue", "title": title, "content": "another", "metadata": long}); !bbOK(r) {
		t.Errorf("a store whose dropped key is over the bound: %d %s", r.status, bbShort(r.answer))
	}
	comment := map[string]any{"category": "comment", "title": "sk new comment", "content": "x", "type": "comment", "parent_id": issue.ID, "metadata": long}
	if r := f.post(f.key("sk-comment", false), "/api/store", comment); !bbOK(r) {
		t.Errorf("a new comment whose dropped key is over the bound: %d %s", r.status, bbShort(r.answer))
	}
	doc["a"] = "x"
	if r := f.mcpUpdate(f.key("sk-small", true), issue.ID, map[string]any{"metadata": doc}); !bbHash.MatchString(r.answer) {
		t.Errorf("a small document has no card: %s", bbShort(r.answer))
	}
}

func TestIssueNumberPassesOverWhatCtxNeverGave(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	f := blockBoundsFixture{updateBudgetFixture{nulSweepRouter(t, map[string]string{"CTX_RATE_LIMIT_WRITE": "0"}), t}}
	ctx := context.Background()
	k := f.key("in", false)
	first := f.issue(t, k, "in first")
	spoiled := f.issue(t, k, "in spoiled")
	f.comment(t, k, first, "in c1")
	spoiledComment := f.comment(t, k, first, "in c2")

	// The spoiled blocks were the last ones, so their number is the next.
	n := 1
	for _, seq := range []string{"3000000000", "2147483648", "2147483647", "9223372036854775807", "1e300", "2.5", "-4", "0", `"7"`, `"x"`, "null", "[]", "{}"} {
		if _, err := f.pool.Exec(ctx, `UPDATE context_blocks SET metadata = jsonb_set(metadata, '{local_seq}', $2::jsonb) WHERE id = ANY($1::uuid[])`,
			[]string{spoiled, spoiledComment}, seq); err != nil {
			t.Fatal(err)
		}
		n++
		title, author := "in issue after "+seq, "in comment after "+seq
		id := f.issue(t, k, title)
		if got, _, _ := f.row(t, id); got != fmt.Sprintf("#L%d %s", n, title) {
			t.Errorf("with a number %s in the scope the next issue is %q, want number %d", seq, got, n)
		}
		id = f.comment(t, k, first, author)
		if got, _, _ := f.row(t, id); got != fmt.Sprintf("#L1.cL%d %s", n, author) {
			t.Errorf("with a number %s in the thread the next comment is %q, want number %d", seq, got, n)
		}
	}

	// The next numbers' titles are taken, by blocks that are no issues.
	for i := 1; i <= 3; i++ {
		for category, title := range map[string]string{"issue": fmt.Sprintf("#L%d in taken", n+i), "comment": fmt.Sprintf("#L1.cL%d in taker", n+i)} {
			if r := f.post(k, "/api/store", map[string]any{"category": category, "title": title, "content": "x"}); !bbOK(r) {
				t.Fatalf("occupy %q: %d %s", title, r.status, r.answer)
			}
		}
	}
	if r := f.manage(k, "issue-create", "", map[string]any{"title": "in taken", "content": "y"}); !bbOK(r) || !strings.Contains(r.answer, fmt.Sprintf("#L%d in taken", n+4)) {
		t.Errorf("an issue whose next titles are taken: %d %s, want number %d", r.status, bbShort(r.answer), n+4)
	}
	if r := f.manage(k, "issue-comment-create", "", map[string]any{"parent_id": first, "author": "in taker", "content": "y"}); !bbOK(r) || !strings.Contains(r.answer, fmt.Sprintf("#L1.cL%d in taker", n+4)) {
		t.Errorf("a comment whose next titles are taken: %d %s, want number %d", r.status, bbShort(r.answer), n+4)
	}
}
