package callarchive

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/GottZ/ctx/internal/testtree"
)

// The call-site census of the call archive (issue #680, acceptance 1). The
// recorder writes a row only for a model call whose call site put a call
// context into the context (callarchive.WithCall); a call site without one
// records nothing, silently but for a counter. This census walks every
// non-test .go file of the module and finds every reference to an entry
// point of a model wire — the chat chain (layer 1 of #680), the streams,
// the embeddings, the rerank and the /v1 backend side — and holds each
// function that makes one to an entry below:
//
//   - siteContext: the function sets the call context. Checked: every
//     ChainCall literal in it names an Archive, and a function that calls
//     a chain entry otherwise calls one of the context constructors.
//   - sitePlumbing: the function passes the context of its caller through
//     to the wire (the chain walk, the protocol dispatch, a test seam); the
//     site above it carries the context.
//   - siteExempt: a lasting exemption, with its reason.
//
// A new function that reaches a model wire, one more reference in a listed
// function, and a listed function that no longer reaches one are red until
// the table says what they are. The DoRetryOnce callers themselves (the
// wire functions) are the last table: each names its family.

type siteKind int

const (
	siteContext siteKind = iota
	sitePlumbing
	siteExempt
)

type siteEntry struct {
	n    int // references to model wire entry points in the function
	kind siteKind
	why  string // for siteContext: the pipeline the call logs under
}

// wireEntries are the entry points of the model wires, by the package that
// defines them (its directory below the module root) and by the name other
// packages reach it under (the package's own name as qualifier). A
// composite literal of a type in chainLiterals counts as a reference.
var wireEntries = map[string][]string{
	"internal/llm": {"chatWithFormat", "chatOpenAI", "chatOllama", "chatAnthropic", "Chat", "ChatJSON", "ChatChain", "ChatChainVia",
		"ChatStream", "ChatStreamBackend", "chatStreamAnthropic", "ChatRaw", "ChatRawStream"},
	"internal/dream":      {"dreamChat", "chat", "chatPlain", "chatSealed", "chatMode", "temporalReview"},
	"internal/embed":      {"Embed", "EmbedRaw", "EmbedBatch"},
	"internal/embedcache": {"EmbedChain", "EmbedBatchOn"},
	"internal/rerank":     {"Score"},
}

// chainLiterals are the types whose composite literal is a chain call.
var chainLiterals = map[string][]string{"internal/llm": {"ChainCall"}}

// contextConstructors are the functions that put a call context into ctx.
var contextConstructors = []string{"archiveCall", "WithCall", "WithSite"}

const (
	probe     = "a backend probe of an operator (a fixed connectivity prompt or fixed sample texts, no block, no tenant): it tests the backend, it carries no call of ctx worth a replay"
	metadata  = "a request for a backend row's metadata, no inference: no pipeline's model call"
	migration = "the probe of an embedding migration (an operator's check of a candidate model on sample texts before the migration runs), no block's call"
)

// callSites is the table: "<file>:<function>" (a method as Type.Name) → entry.
var callSites = map[string]siteEntry{
	// The chat chain, non-streamed (#677, #680 layer 1): the call sites, each
	// with the pipeline it logs under. cluster-label gets its Archive from
	// labelOne through the Chat seam, distill-insights from distillOneCall.
	"internal/dream/decide_eval.go:decideOnePair":                   {1, siteContext, "dream-eval"},
	"internal/dream/decide_recurrence.go:confirmRecurrenceDecide":   {1, siteContext, "dream-recurrence"},
	"internal/dream/guard_verdict.go:askVerdict":                    {1, siteContext, "guard-verdict"},
	"internal/dream/evaluate.go:evalAttempt":                        {1, siteContext, "dream-eval"},
	"internal/dream/recurrence.go:confirmRecurrence":                {1, siteContext, "dream-recurrence"},
	"internal/dream/keywords.go:GenerateKeywords":                   {1, siteContext, "dream-keywords"},
	"internal/dream/validate_temporal.go:ValidateTemporal":          {1, siteContext, "dream-temporal"},
	"internal/dream/synthesize_report.go:generateDailyReportWindow": {1, siteContext, "dream-daily-synthesis"},
	"internal/llm/translate.go:TranslateQuery":                      {1, siteContext, "query-translate"},
	"internal/llm/temporal.go:NormalizeTemporal":                    {1, siteContext, "query-temporal"},
	"internal/llm/temporal_purpose.go:TemporalJudge.judgePurpose":   {1, siteContext, "query-temporal-purpose"},
	"internal/llm/temporal_topic.go:TemporalJudge.judgeTopic":       {1, siteContext, "query-temporal-topic"},
	"internal/llm/classify.go:ClassifyBlockBool":                    {1, siteContext, "sensitivity-audit"},
	"internal/llm/synthesize.go:Synthesize":                         {1, siteContext, "query-synthesize"},
	"internal/rrf/rerank.go:Rerank":                                 {1, siteContext, "query-rerank-judge"},
	"internal/topiclabel/topiclabel.go:ChainCall":                   {1, siteContext, "cluster-label"},
	"internal/events/distill_extract.go:Scheduler.distillCall":      {1, siteContext, "distill-insights"},
	// The streams (#680 layer 2): the web chat's runs, one call each, on the
	// tee over the SSE bytes its reader read.
	"internal/chat/engine.go:Engine.runStream": {1, siteContext, "web-chat"},

	// The chat chain: plumbing between the sites and the wire.
	"internal/llm/chain.go:ChainCall.Do":                        {1, sitePlumbing, "builds the call context from its literal's Archive (archiveCall) and walks the chain"},
	"internal/llm/chain.go:ChainCall.chatFunc":                  {1, sitePlumbing, "the walk's wire call"},
	"internal/llm/chain.go:ChatChain":                           {2, sitePlumbing, "the chain walk over chatWithFormat"},
	"internal/llm/client.go:Chat":                               {1, sitePlumbing, "the protocol dispatch"},
	"internal/llm/client.go:ChatJSON":                           {1, sitePlumbing, "the protocol dispatch"},
	"internal/llm/client.go:chatWithFormat":                     {3, sitePlumbing, "the protocol dispatch to the three non-streamed chat wires"},
	"internal/dream/dream.go:dreamChat":                         {2, sitePlumbing, "dream's wire call behind the chatJSON test seam"},
	"internal/dream/router.go:Router.chat":                      {1, sitePlumbing, "dream's chain walk"},
	"internal/dream/router.go:Router.chatPlain":                 {1, sitePlumbing, "dream's chain walk"},
	"internal/dream/router.go:Router.chatMode":                  {2, sitePlumbing, "dream's chain walk"},
	"internal/dream/router.go:Router.chatSealed":                {2, sitePlumbing, "dream's chain walk, errors sealed"},
	"internal/dream/validate_temporal.go:Router.temporalReview": {1, sitePlumbing, "the temporal review's timeout seam"},

	// The streams' plumbing (#680 layer 2).
	"internal/llm/stream.go:ChatStreamBackend": {2, sitePlumbing, "the stream's protocol dispatch to the openai and the anthropic stream wire"},

	// Embeddings and the cross-encoder rerank (#680 layer 3): the call
	// sites set the call context (callarchive.WithSite); the walks below set
	// each wire attempt's.
	"internal/handler/query.go:QueryHandler.HandleQuery":             {1, siteContext, "query-embed"},
	"internal/handler/query.go:QueryHandler.backfillPending":         {1, siteContext, "embed-backfill"},
	"internal/events/backfill_batch.go:Scheduler.backfillList":       {1, siteContext, "embed-backfill"},
	"internal/events/backfill_batch.go:Scheduler.backfillSingle":     {1, siteContext, "embed-backfill"},
	"internal/dream/dream.go:searchByKeywords":                       {1, siteContext, "dream-keyword-embed"},
	"internal/events/embed_migrate_batch.go:Scheduler.migrateList":   {1, siteContext, "embed-migrate"},
	"internal/events/embed_migrate_batch.go:Scheduler.migrateSingle": {1, siteContext, "embed-migrate"},
	"internal/events/embed_migrate_rows.go:Scheduler.embedOn":        {1, siteContext, "embed-migrate"},
	"internal/rrf/rerank.go:rerankCrossEncoder":                      {1, siteContext, "query-rerank"},

	// The embeddings' plumbing (#680 layer 3).
	"internal/embed/batch.go:EmbedBatch":           {1, sitePlumbing, "a batch of one text is Embed"},
	"internal/embedcache/embedcache.go:EmbedChain": {1, sitePlumbing, "the embed chain walk: each wire attempt carries its caller's call context and its own attempt context (archiveAttempt)"},
	"internal/embedcache/batch.go:EmbedBatchOn":    {1, sitePlumbing, "the list on one row: its wire attempt carries its caller's call context and its own attempt context (archiveAttempt)"},

	// The /v1 backend side (#680 layer 4): each wire call of a request puts
	// the request's call context (built at its first wire call, oai's
	// archiveCall) onto its own context, for a consumer that records its
	// requests; a stream's bytes go through the tee of layer 2. The
	// translation of a recording is that recording's consumer's call.
	"internal/oai/chat.go:chatCall.attempt":                       {1, siteContext, "gateway-chat"},
	"internal/oai/chat_stream.go:chatCall.streamAttempt":          {1, siteContext, "gateway-chat"},
	"internal/oai/embeddings.go:embedCall.wireBlock":              {1, siteContext, "gateway-embeddings"},
	"internal/oai/rerank.go:rerankCall.wireBlock":                 {1, siteContext, "gateway-rerank"},
	"internal/llm/recording_translate.go:TranslateRecordingBlock": {1, siteContext, "recording-translate"},

	// Lasting exemptions.
	"internal/handler/backends_manage.go:chatProbe":                                 {1, siteExempt, probe},
	"internal/handler/backends_probe_models.go:loadChat":                            {1, siteExempt, probe},
	"internal/handler/backends_embed_equiv.go:embedEquivProbe":                      {1, siteExempt, probe},
	"internal/handler/embed_migration_probe.go:ManageHandler.admittedDocumentEmbed": {1, siteExempt, migration},
	"internal/handler/embed_migration_probe.go:ManageHandler.admittedRawEmbed":      {1, siteExempt, migration},
}

// wireCallers are the callers of httpx.DoRetryOnce — the wire functions —
// each with its family: each carries the context of its sites above.
var wireCallers = map[string]string{
	"internal/llm/client.go:chatOllama":                    "chain (non-streamed chat, the sites above)",
	"internal/llm/client.go:chatOpenAI":                    "chain (non-streamed chat, the sites above)",
	"internal/llm/anthropic.go:chatAnthropic":              "chain (non-streamed chat, the sites above)",
	"internal/llm/stream.go:ChatStream":                    "stream (the web chat, its site above)",
	"internal/llm/anthropic_stream.go:chatStreamAnthropic": "stream (the web chat, its site above)",
	"internal/embed/embed.go:embedOllama":                  "embed (the embed sites above, through EmbedChain and EmbedBatchOn)",
	"internal/embed/embed.go:embedOpenAI":                  "embed (the embed sites above, through EmbedChain and EmbedBatchOn)",
	"internal/rerank/rerank.go:Score":                      "rerank (the cross-encoder, its site above)",
	"internal/llm/passthrough.go:ChatRaw":                  "gateway (the /v1 chat site above)",
	"internal/llm/passthrough.go:ChatRawStream":            "gateway (the /v1 chat stream site above)",
}

// TestEveryDoRetryOnceCallerHasItsFamily: every function that calls
// httpx.DoRetryOnce is listed with its family, and every listed one still
// calls it.
func TestEveryDoRetryOnceCallerHasItsFamily(t *testing.T) {
	found := scanRetryCallers(t, censusModuleRoot(t))
	var bad []string
	for key := range found {
		if _, ok := wireCallers[key]; !ok {
			bad = append(bad, key+": calls httpx.DoRetryOnce, not in the census — name its family")
		}
	}
	for key := range wireCallers {
		if found[key] == 0 {
			bad = append(bad, key+": listed, but calls httpx.DoRetryOnce no more — a stale line")
		}
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		t.Errorf("DoRetryOnce caller census:\n\t%s", strings.Join(bad, "\n\t"))
	}
	if len(found) < 10 {
		t.Errorf("only %d callers found — the census lost its anchor", len(found))
	}
}

// outboundCalls are the functions that build an outbound HTTP request or
// send one on a client without httpx.DoRetryOnce (#751 point 4): the tap
// that copies a model call for the archive lives in DoRetryOnce, so a
// model wire that sends some other way records nothing, and neither census
// above sees it — it references no wire entry of its own and calls no
// DoRetryOnce. Each such function is listed with why it is no model call
// (or why its call is recorded through DoRetryOnce all the same); the
// callers of DoRetryOnce (wireCallers) need no line here.
var outboundCalls = map[string]string{
	// The tap's own path under DoRetryOnce.
	"internal/httpx/tap.go:doTapped":                    "the tap itself: DoRetryOnce's attempt, sent after Tap.Begin copied it",
	"internal/httpx/sent.go:sentLogTransport.RoundTrip": "the tap itself: the transport under doTapped that marks the start of each request an admitted attempt writes",

	// Probes of a backend row: model lists, health, engine capabilities,
	// OpenRouter catalogs — metadata of the row, no inference of a pipeline.
	"internal/backends/capability.go:capRequest":          metadata + " (the capability probe's model list and the window discovery's /api/show)",
	"internal/backends/orwindow.go:EndpointCache.fetch":   metadata + " (OpenRouter's endpoint list of a model: the providers' context windows)",
	"internal/handler/backends_manage.go:probeBackendURL": metadata + " (backend-test: a GET of the row's model list)",
	"internal/handler/backends_manage.go:openRouterGET":   metadata + " (backend-test: OpenRouter's key and model details)",
	"internal/handler/health.go:pingHost":                 metadata + " (/health: a GET of the row's health endpoint)",
	"internal/handler/foreign_load.go:fetchForeignLoad":   "a GET of a ctx peer's /metrics (the foreign load probe): no model call",

	// Requests served in-process: a handler called with a built request,
	// nothing leaves the process (its own model calls carry their contexts).
	"internal/handler/chat.go:chatQueryRunner.RunQuery": "the web chat's ctx_query tool: /api/query served in-process (ServeHTTP on a recorder), its model calls are the query pipeline's own",
	"internal/handler/mcp.go:mcpQueryHandler":           "the MCP query tool: /api/query served in-process (ServeHTTP on a recorder), its model calls are the query pipeline's own",

	// Sign-in, forges, image proxy: no model.
	"internal/handler/auth_sso.go:SSOHandler.exchangeCode":    "the OAuth code exchange at an identity provider",
	"internal/oidc/cache.go:Cache.fetch":                      "OIDC discovery and keys of an identity provider",
	"internal/oidc/provider_github.go:githubProvider.getJSON": "GitHub's user API at sign-in",
	"internal/forge/github.go:githubClient.do":                "the GitHub API of a project's forge",
	"internal/forge/github.go:githubClient.doWrite":           "the GitHub API of a project's forge",
	"internal/forge/github.go:githubClient.send":              "the GitHub API of a project's forge (the origin-bound redirect rule)",
	"internal/camo/fetch.go:Fetcher.Fetch":                    "the image proxy's fetch of a remote image",

	// The command line client and ctxd's own health check: requests to a
	// ctxd, whose model calls are recorded there.
	"cmd/ctxd/healthmode.go:runHealthCheck":               "the container health check against the loopback /health",
	"internal/cli/client.go:Client.Do":                    "the CLI's request to ctxd",
	"internal/cli/client.go:Client.Get":                   "the CLI's request to ctxd",
	"internal/cli/client.go:Client.Post":                  "the CLI's request to ctxd",
	"internal/cli/client.go:Client.send":                  "the CLI's request to ctxd (the key's transport)",
	"internal/cli/client.go:Client.Stream":                "the CLI's request to ctxd (a pack export, read line by line)",
	"internal/cli/ingest.go:postIngest":                   "the CLI's ingest request to ctxd",
	"internal/cli/init.go:stepServer":                     "ctx init: ctxd's /health",
	"internal/cli/init.go:stepDream":                      "ctx init: ctxd's /health",
	"internal/cli/init.go:stepVersion":                    "ctx init: GitHub's latest release",
	"internal/cli/mcp_serve.go:mcpKeyTransport.RoundTrip": "the local MCP server's transport to ctxd",
	"internal/clientkey/transport.go:Transport.RoundTrip": "the client key's signing transport of the CLI and the bench tools",

	// The bench tools (cmd/ctx-goldbench, cmd/ctx-goldset, cmd/ctx-armsweep):
	// separate binaries, not ctxd. Their model calls go to an endpoint the
	// operator names for a measurement; no pipeline of ctxd makes them.
	"internal/goldbench/client.go:Client.ChatWithUsage": "ctx-goldbench, a bench binary: a measurement's chat call against the endpoint its operator names",
	"internal/goldbench/client.go:Client.send":          "ctx-goldbench, a bench binary: the origin-bound send of its chat call",
	"internal/goldset/generate.go:ChatClient.Ask":       "ctx-goldset, a bench binary: a gold set's judge call against the endpoint its operator names",
	"internal/armsweep/client.go:Client.do":             "ctx-armsweep, a bench binary: its requests to a ctxd",
}

// TestEveryOutboundRequestIsAWireOrNamed: every function that builds an
// outbound HTTP request (http.NewRequest, http.NewRequestWithContext, an
// http.Request literal, http.Get/Post/Head/PostForm) or sends one on a
// client (a Do, Get, Post, Head or PostForm on a value named *client* or
// on http.DefaultClient) calls httpx.DoRetryOnce (wireCallers) or is in
// outboundCalls with its reason; every line of outboundCalls is still such a
// function. A new model wire that sends without DoRetryOnce is red here.
func TestEveryOutboundRequestIsAWireOrNamed(t *testing.T) {
	root := censusModuleRoot(t)
	found := scanOutbound(t, root)
	retry := scanRetryCallers(t, root)
	var bad []string
	for _, key := range slices.Sorted(mapKeys(found)) {
		_, listed := outboundCalls[key]
		_, wire := wireCallers[key]
		switch {
		case wire && retry[key] > 0 && listed:
			bad = append(bad, key+": a DoRetryOnce caller (wireCallers) needs no line in outboundCalls")
		case wire && retry[key] > 0:
		case !listed:
			bad = append(bad, key+": builds or sends an outbound HTTP request without httpx.DoRetryOnce, not in the census — send a model call through DoRetryOnce (the archive's tap), or name why it is none")
		}
	}
	for key := range outboundCalls {
		if found[key] == 0 {
			bad = append(bad, key+": listed, but builds and sends no outbound request any more — a stale line")
		}
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		t.Errorf("outbound request census:\n\t%s", strings.Join(bad, "\n\t"))
	}
	if len(found) < 20 {
		t.Errorf("only %d functions with an outbound request found — the census lost its anchor", len(found))
	}
}

// outboundBuilders are the net/http functions that build a request (or
// build and send one on the default client).
var outboundBuilders = []string{"NewRequest", "NewRequestWithContext", "Get", "Post", "Head", "PostForm"}

// clientSends are the http.Client methods that send a request.
var clientSends = []string{"Do", "Get", "Post", "Head", "PostForm"}

// requestArg: one of args is an identifier named *req* (any case) — a
// request handed to a Do.
func requestArg(args []ast.Expr) bool {
	for _, a := range args {
		if id, ok := a.(*ast.Ident); ok && strings.Contains(strings.ToLower(id.Name), "req") {
			return true
		}
	}
	return false
}

// scanOutbound returns, per "<file>:<function>", the outbound HTTP requests
// it builds or sends on a client (TestEveryOutboundRequestIsAWireOrNamed),
// by whatever name the file imports net/http.
func scanOutbound(t *testing.T, root string) map[string]int {
	t.Helper()
	fset := token.NewFileSet()
	found := map[string]int{}
	err := testtree.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "node_modules", "web", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		httpName := ""
		for _, im := range f.Imports {
			if p, err := strconv.Unquote(im.Path.Value); err == nil && p == "net/http" {
				httpName = "http"
				if im.Name != nil {
					httpName = im.Name.Name
				}
			}
		}
		if httpName == "" || httpName == "_" {
			return nil
		}
		isHTTP := func(e ast.Expr) bool {
			id, ok := e.(*ast.Ident)
			return ok && id.Name == httpName
		}
		// clientValue: an expression that names a client — an identifier
		// or a field whose name ends in "client" (any case), or
		// http.DefaultClient.
		clientValue := func(e ast.Expr) bool {
			switch v := e.(type) {
			case *ast.Ident:
				return strings.HasSuffix(strings.ToLower(v.Name), "client")
			case *ast.SelectorExpr:
				return strings.HasSuffix(strings.ToLower(v.Sel.Name), "client") || (isHTTP(v.X) && v.Sel.Name == "DefaultClient")
			case *ast.CallExpr:
				// httpx.PooledClient().Do(…) and the like.
				if sel, ok := v.Fun.(*ast.SelectorExpr); ok {
					return strings.HasSuffix(strings.ToLower(sel.Sel.Name), "client")
				}
			}
			return false
		}
		for _, b := range fileBodies(f) {
			key := rel + ":" + b.name
			ast.Inspect(b.node, func(n ast.Node) bool {
				switch v := n.(type) {
				case *ast.CallExpr:
					sel, ok := v.Fun.(*ast.SelectorExpr)
					if !ok {
						break
					}
					switch {
					case isHTTP(sel.X) && slices.Contains(outboundBuilders, sel.Sel.Name):
						found[key]++
					case slices.Contains(clientSends, sel.Sel.Name) && clientValue(sel.X):
						found[key]++
					case sel.Sel.Name == "RoundTrip" || (sel.Sel.Name == "Do" && requestArg(v.Args)):
						// A transport's send, and a Do of a request on a
						// client the census cannot name (a copy, a pool's
						// pick): the request is an argument named *req*.
						found[key]++
					}
				case *ast.CompositeLit:
					if sel, ok := v.Type.(*ast.SelectorExpr); ok && isHTTP(sel.X) && sel.Sel.Name == "Request" {
						found[key]++
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// scanRetryCallers returns, per "<file>:<function>", the references to
// httpx.DoRetryOnce under root, by whatever name the file imports httpx.
func scanRetryCallers(t *testing.T, root string) map[string]int {
	t.Helper()
	fset := token.NewFileSet()
	found := map[string]int{}
	err := testtree.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "node_modules", "web", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		named, dot := fileImports(f)
		dotHTTPX := slices.Contains(dot, "internal/httpx")
		for _, b := range fileBodies(f) {
			// A selector's name is no unqualified reference.
			notRef := map[*ast.Ident]bool{}
			ast.Inspect(b.node, func(n ast.Node) bool {
				switch v := n.(type) {
				case *ast.SelectorExpr:
					notRef[v.Sel] = true
					if x, ok := v.X.(*ast.Ident); ok && v.Sel.Name == "DoRetryOnce" && named[x.Name] == "internal/httpx" {
						found[rel+":"+b.name]++
					}
				case *ast.Ident:
					if dotHTTPX && !notRef[v] && v.Name == "DoRetryOnce" {
						found[rel+":"+b.name]++
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// censusBody is a function of a file the census reads: a declaration's
// body, or the value of a package-level variable (a test seam such as
// handler's chatProbe, or a function literal).
type censusBody struct {
	name string
	node ast.Node
}

// fileBodies are the file's functions: its declarations and the values of
// its package-level variables.
func fileBodies(f *ast.File) []censusBody {
	var bodies []censusBody
	for _, decl := range f.Decls {
		switch dd := decl.(type) {
		case *ast.FuncDecl:
			if dd.Body != nil {
				bodies = append(bodies, censusBody{funcName(dd), dd.Body})
			}
		case *ast.GenDecl:
			for _, spec := range dd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, v := range vs.Values {
					if i < len(vs.Names) {
						bodies = append(bodies, censusBody{vs.Names[i].Name, v})
					}
				}
			}
		}
	}
	return bodies
}

// elementType is the element type of a slice, array or map literal's type
// (a pointer element unwrapped), nil for any other.
func elementType(e ast.Expr) ast.Expr {
	var elt ast.Expr
	switch v := e.(type) {
	case *ast.ArrayType:
		elt = v.Elt
	case *ast.MapType:
		elt = v.Value
	default:
		return nil
	}
	if p, ok := elt.(*ast.StarExpr); ok {
		elt = p.X
	}
	return elt
}

// censusModule is the module's path; the census reads the imports of the
// module's own packages.
const censusModule = "github.com/GottZ/ctx/"

// fileImports maps the names a file refers to the module's packages by (the
// import's name, else the package's own, its directory's last element) to
// the package's directory, and lists the directories it imports with ".": an
// import under another name or a dot import does not hide a reference from
// the census.
func fileImports(f *ast.File) (named map[string]string, dot []string) {
	named = map[string]string{}
	for _, im := range f.Imports {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil || !strings.HasPrefix(p, censusModule) {
			continue
		}
		dir := strings.TrimPrefix(p, censusModule)
		name := path.Base(dir)
		if im.Name != nil {
			switch im.Name.Name {
			case "_":
				continue
			case ".":
				dot = append(dot, dir)
				continue
			default:
				name = im.Name.Name
			}
		}
		named[name] = dir
	}
	return named, dot
}

func TestEveryModelCallSiteCarriesACallContext(t *testing.T) {
	root := censusModuleRoot(t)
	found, constructors, literals, flows := scanSites(t, root)
	var bad []string
	for _, key := range slices.Sorted(mapKeys(found)) {
		n := found[key]
		e, ok := callSites[key]
		if !ok {
			bad = append(bad, fmt.Sprintf("%s: %d reference(s) to a model wire, not in the census — set a call context (llm.ChainCall.Archive, archiveCall) or list it with its reason", key, n))
			continue
		}
		if e.n != n {
			bad = append(bad, fmt.Sprintf("%s: %d reference(s) to a model wire, the census lists %d", key, n, e.n))
		}
		if e.kind == siteContext {
			for _, lit := range literals[key] {
				if !lit {
					bad = append(bad, key+": a ChainCall literal without Archive")
				}
			}
			if len(literals[key]) < n && constructors[key] == 0 {
				bad = append(bad, key+": listed as setting the call context, but calls no context constructor")
			}
		}
	}
	for key := range callSites {
		if _, ok := found[key]; !ok {
			bad = append(bad, key+": listed, but reaches no model wire any more — a stale line")
		}
	}
	// A call context that is built and then not handed to the wire (#751
	// point 4): bound to _, never used, or used for something else than the
	// function's wire calls. The recorder then sees no call context, and the
	// table above stays green.
	for _, key := range slices.Sorted(mapKeys(flows)) {
		for _, p := range flows[key] {
			bad = append(bad, key+": "+p)
		}
	}
	if len(flows) < 10 {
		bad = append(bad, fmt.Sprintf("the context flow was followed in only %d functions — the census lost its anchor", len(flows)))
	}
	if len(bad) > 0 {
		t.Errorf("model call-site census:\n\t%s", strings.Join(bad, "\n\t"))
	}
}

func mapKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// scanSites returns, per "<file>:<function>", the references to model wire
// entry points, the calls of context constructors, per ChainCall literal
// whether it names an Archive, and for a function that calls a context
// constructor and makes a wire call, each constructor whose context reaches
// none of its wire calls (contextFlows).
func scanSites(t *testing.T, root string) (found, constructors map[string]int, literals map[string][]bool, flows map[string][]string) {
	t.Helper()
	found, constructors, literals, flows = map[string]int{}, map[string]int{}, map[string][]bool{}, map[string][]string{}
	entries := map[string]map[string]bool{} // package directory → entry names
	for dir, names := range wireEntries {
		entries[dir] = map[string]bool{}
		for _, n := range names {
			entries[dir][n] = true
		}
	}
	fset := token.NewFileSet()
	err := testtree.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "testdata", "node_modules", "web", "vendor":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		dir := filepath.ToSlash(filepath.Dir(rel))
		own := map[string]bool{}
		for _, n := range wireEntries[dir] {
			own[n] = true
		}
		ownLit := map[string]bool{}
		for _, n := range chainLiterals[dir] {
			ownLit[n] = true
		}
		// The file's names of the module's packages, and what a dot import
		// brings in unqualified.
		named, dot := fileImports(f)
		dotRef := map[string]bool{}
		for _, d := range dot {
			if d == dir {
				continue
			}
			for _, n := range wireEntries[d] {
				dotRef[n] = true
			}
			for _, n := range chainLiterals[d] {
				ownLit[n] = true
			}
		}
		// wireCall: a call expression's function is a model wire entry point,
		// as the references below count them.
		wireCall := func(c *ast.CallExpr) bool {
			switch fn := c.Fun.(type) {
			case *ast.SelectorExpr:
				if x, ok := fn.X.(*ast.Ident); ok && entries[named[x.Name]][fn.Sel.Name] && named[x.Name] != dir {
					return true
				}
				return own[fn.Sel.Name] && dir == "internal/dream"
			case *ast.Ident:
				return (own[fn.Name] && (dir != "internal/dream" || fn.Name == "dreamChat")) || dotRef[fn.Name]
			}
			return false
		}
		// constructorCall: a call of a context constructor.
		constructorCall := func(c *ast.CallExpr) (string, bool) {
			switch fn := c.Fun.(type) {
			case *ast.SelectorExpr:
				if x, ok := fn.X.(*ast.Ident); ok && named[x.Name] == "internal/callarchive" && slices.Contains(contextConstructors, fn.Sel.Name) {
					return fn.Sel.Name, true
				}
			case *ast.Ident:
				if slices.Contains(contextConstructors, fn.Name) {
					return fn.Name, true
				}
			}
			return "", false
		}
		for _, b := range fileBodies(f) {
			key := rel + ":" + b.name
			if p, checked := contextFlows(b.node, wireCall, constructorCall); checked {
				flows[key] = p
			}
			// Identifiers that are a selector's name or a literal's key are
			// no reference to a package-level entry point.
			notRef := map[*ast.Ident]bool{}
			// Literals whose type an enclosing slice, array or map literal
			// of ChainCall elides ([]llm.ChainCall{{…}}).
			elided := map[*ast.CompositeLit]bool{}
			ast.Inspect(b.node, func(n ast.Node) bool {
				switch v := n.(type) {
				case *ast.KeyValueExpr:
					if id, ok := v.Key.(*ast.Ident); ok {
						notRef[id] = true
					}
				case *ast.CompositeLit:
					if elt := elementType(v.Type); elt != nil && isChainLiteral(elt, ownLit, named) {
						for _, e := range v.Elts {
							if kv, ok := e.(*ast.KeyValueExpr); ok {
								e = kv.Value
							}
							if u, ok := e.(*ast.UnaryExpr); ok {
								e = u.X
							}
							if lit, ok := e.(*ast.CompositeLit); ok && lit.Type == nil {
								elided[lit] = true
							}
						}
					}
					if isChainLiteral(v.Type, ownLit, named) || elided[v] {
						found[key]++
						literals[key] = append(literals[key], hasKey(v, "Archive"))
					}
				case *ast.SelectorExpr:
					notRef[v.Sel] = true
					if x, ok := v.X.(*ast.Ident); ok && entries[named[x.Name]][v.Sel.Name] && named[x.Name] != dir {
						found[key]++
						return false
					}
					// A method of the package's own (dream's Router.chat):
					// r.chat, r.chatPlain, …
					if own[v.Sel.Name] && dir == "internal/dream" {
						found[key]++
						return false
					}
					if slices.Contains(contextConstructors, v.Sel.Name) {
						if x, ok := v.X.(*ast.Ident); ok && named[x.Name] == "internal/callarchive" {
							constructors[key]++
						}
					}
				case *ast.CallExpr:
					if id, ok := v.Fun.(*ast.Ident); ok && slices.Contains(contextConstructors, id.Name) {
						constructors[key]++
					}
				case *ast.Ident:
					if notRef[v] {
						break
					}
					if own[v.Name] && dir != "internal/dream" {
						found[key]++
					} else if own[v.Name] && dir == "internal/dream" && v.Name == "dreamChat" {
						found[key]++
					} else if dotRef[v.Name] {
						found[key]++
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found, constructors, literals, flows
}

// contextFlows follows, in one function, the context each context
// constructor call returns to the function's wire calls, by name: the
// variable its first result is bound to, and every variable assigned from
// an expression that names one of those (a lease's context carrying it,
// callarchive.Onto, an attempt context on top). A constructor whose result
// is bound to _, not bound at all, or whose names reach no argument of a
// wire call of the function is reported. A function that calls no
// constructor, or makes no wire call (a constructor of its own, such as a
// package's archiveCall, that returns the context to its site), reports
// nothing. Names, not objects: a shadowed name counts as the same
// variable, which errs toward a flow.
func contextFlows(body ast.Node, wireCall func(*ast.CallExpr) bool, constructorCall func(*ast.CallExpr) (string, bool)) (problems []string, checked bool) {
	type ctorUse struct {
		name  string
		bound string // the variable of its first result, "" for none, "_" for the blank
		fed   bool   // the call itself is (inside) an argument of a wire call
	}
	var ctors []*ctorUse
	byCall := map[*ast.CallExpr]*ctorUse{}
	var wires []*ast.CallExpr
	type assign struct{ lhs, rhs []ast.Expr }
	var assigns []assign
	ast.Inspect(body, func(n ast.Node) bool {
		switch v := n.(type) {
		case *ast.CallExpr:
			if name, ok := constructorCall(v); ok {
				u := &ctorUse{name: name}
				ctors = append(ctors, u)
				byCall[v] = u
			}
			if wireCall(v) {
				wires = append(wires, v)
			}
		case *ast.AssignStmt:
			assigns = append(assigns, assign{v.Lhs, v.Rhs})
		case *ast.ValueSpec:
			lhs := make([]ast.Expr, len(v.Names))
			for i, id := range v.Names {
				lhs[i] = id
			}
			assigns = append(assigns, assign{lhs, v.Values})
		}
		return true
	})
	if len(ctors) == 0 || len(wires) == 0 {
		return nil, false
	}
	for _, a := range assigns {
		if len(a.rhs) != 1 || len(a.lhs) == 0 {
			continue
		}
		if c, ok := a.rhs[0].(*ast.CallExpr); ok && byCall[c] != nil {
			if id, ok := a.lhs[0].(*ast.Ident); ok {
				byCall[c].bound = id.Name
			}
		}
	}
	names := func(e ast.Node) map[string]bool {
		out := map[string]bool{}
		ast.Inspect(e, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				out[id.Name] = true
			}
			return true
		})
		return out
	}
	for _, w := range wires {
		for _, arg := range w.Args {
			ast.Inspect(arg, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok && byCall[c] != nil {
					byCall[c].fed = true
				}
				return true
			})
		}
	}
	var out []string
	for _, u := range ctors {
		switch {
		case u.fed:
			continue
		case u.bound == "_":
			out = append(out, "the call context of "+u.name+" is bound to _ — the wire call runs without it")
			continue
		case u.bound == "":
			out = append(out, "the call context of "+u.name+" is not bound to a variable — it reaches no wire call")
			continue
		}
		tainted := map[string]bool{u.bound: true}
		for changed := true; changed; {
			changed = false
			for _, a := range assigns {
				hit := false
				for _, r := range a.rhs {
					for n := range names(r) {
						hit = hit || tainted[n]
					}
				}
				if !hit {
					continue
				}
				for _, l := range a.lhs {
					if id, ok := l.(*ast.Ident); ok && id.Name != "_" && !tainted[id.Name] {
						tainted[id.Name] = true
						changed = true
					}
				}
			}
		}
		reached := false
		for _, w := range wires {
			for _, arg := range w.Args {
				for n := range names(arg) {
					reached = reached || tainted[n]
				}
			}
		}
		if !reached {
			out = append(out, fmt.Sprintf("the call context of %s (%s) reaches none of the function's %d wire call(s)", u.name, u.bound, len(wires)))
		}
	}
	return out, true
}

// isChainLiteral reports whether a composite literal's type is a chain
// call: own holds the names the file uses unqualified (its package's own and
// a dot import's), named the file's names of the module's packages.
func isChainLiteral(e ast.Expr, own map[string]bool, named map[string]string) bool {
	switch v := e.(type) {
	case *ast.Ident:
		return own[v.Name]
	case *ast.SelectorExpr:
		x, ok := v.X.(*ast.Ident)
		if !ok {
			return false
		}
		return slices.Contains(chainLiterals[named[x.Name]], v.Sel.Name)
	}
	return false
}

// hasKey reports whether lit sets key to something other than nil.
func hasKey(lit *ast.CompositeLit, key string) bool {
	for _, el := range lit.Elts {
		if kv, ok := el.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == key {
				v, isIdent := kv.Value.(*ast.Ident)
				return !isIdent || v.Name != "nil"
			}
		}
	}
	return false
}

func funcName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name + "." + fd.Name.Name
	}
	return fd.Name.Name
}

func censusModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

// TestEveryRecordedPipelineIsInTheDefaultList: archive.pipelines records,
// by default, exactly the pipelines whose call sites set a call context — a
// new one is recorded without an operator's hand, and the list names no
// pipeline that records nothing. Read from the setting's default in
// internal/config (the struct tag), which this leaf package cannot import.
func TestEveryRecordedPipelineIsInTheDefaultList(t *testing.T) {
	root := censusModuleRoot(t)
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, "internal", "config", "config.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var def string
	ast.Inspect(f, func(n ast.Node) bool {
		field, ok := n.(*ast.Field)
		if !ok || field.Tag == nil || !strings.Contains(field.Tag.Value, `key:"archive.pipelines"`) {
			return true
		}
		_, rest, _ := strings.Cut(field.Tag.Value, `default:"`)
		def, _, _ = strings.Cut(rest, `"`)
		return false
	})
	if def == "" {
		t.Fatal("archive.pipelines has no default in internal/config/config.go")
	}
	listed := map[string]bool{}
	for _, p := range strings.Split(def, ",") {
		listed[strings.TrimSpace(p)] = true
	}
	recorded := map[string]bool{}
	for key, e := range callSites {
		if e.kind != siteContext {
			continue
		}
		recorded[e.why] = true
		if !listed[e.why] {
			t.Errorf("%s records %s, which the default of archive.pipelines does not list", key, e.why)
		}
	}
	for p := range listed {
		if !recorded[p] {
			t.Errorf("archive.pipelines lists %s by default, but no call site of it sets a call context", p)
		}
	}
}

// TestCensusReadsEveryImportName (#716 round 2, P8; the reviewer's H-3): a
// file that imports a wire's package under another name, or with a dot,
// still has its references counted, and so does a ChainCall literal and a
// DoRetryOnce call reached that way; so does a ChainCall literal whose type
// a slice literal elides and a DoRetryOnce call in a package-level function
// value.
func TestCensusReadsEveryImportName(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "zz")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"alias.go": `package zz

import (
	ollm "github.com/GottZ/ctx/internal/llm"
	h "github.com/GottZ/ctx/internal/httpx"
)

func Aliased() {
	_ = ollm.ChatChain
	_ = ollm.ChainCall{}
	_, _ = h.DoRetryOnce(nil, nil, nil, "")
}
`,
		"dot.go": `package zz

import (
	. "github.com/GottZ/ctx/internal/httpx"
	. "github.com/GottZ/ctx/internal/llm"
)

func Dotted() {
	_ = ChatChain
	_ = ChainCall{Archive: nil}
	_, _ = DoRetryOnce(nil, nil, nil, "")
}
`,
		"plain.go": `package zz

import "github.com/GottZ/ctx/internal/llm"

func Plain() { _ = llm.ChatChain }
`,
		// A slice literal that elides its elements' ChainCall type, and a
		// package-level function value that calls DoRetryOnce (the
		// independent review of round 2).
		"elided.go": `package zz

import (
	"github.com/GottZ/ctx/internal/httpx"
	"github.com/GottZ/ctx/internal/llm"
)

func Elided() {
	calls := []llm.ChainCall{{System: "s"}, {System: "t", Archive: nil}}
	_ = calls
	_ = []*llm.ChainCall{{System: "u"}}
}

var post = func() { _, _ = httpx.DoRetryOnce(nil, nil, nil, "") }
`,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	found, _, literals, _ := scanSites(t, root)
	want := map[string]int{"internal/zz/alias.go:Aliased": 2, "internal/zz/dot.go:Dotted": 2, "internal/zz/plain.go:Plain": 1}
	for key, n := range want {
		if found[key] != n {
			t.Errorf("%s: %d reference(s) found, want %d (all found: %v)", key, found[key], n, found)
		}
	}
	for _, key := range []string{"internal/zz/alias.go:Aliased", "internal/zz/dot.go:Dotted"} {
		if len(literals[key]) != 1 || literals[key][0] {
			t.Errorf("%s: ChainCall literals %v, want one without Archive", key, literals[key])
		}
	}
	if found["internal/zz/elided.go:Elided"] != 3 || !slices.Equal(literals["internal/zz/elided.go:Elided"], []bool{false, false, false}) {
		t.Errorf("elided ChainCall literals: %d found, literals %v, want 3 without Archive", found["internal/zz/elided.go:Elided"], literals["internal/zz/elided.go:Elided"])
	}
	retry := scanRetryCallers(t, root)
	for _, key := range []string{"internal/zz/alias.go:Aliased", "internal/zz/dot.go:Dotted", "internal/zz/elided.go:post"} {
		if retry[key] != 1 {
			t.Errorf("%s: %d DoRetryOnce call(s) found, want 1 (all found: %v)", key, retry[key], retry)
		}
	}
}

// TestCensusSeesADroppedContextAndASendWithoutTheTap (#751 point 4): the
// census reports a call context a function builds and does not hand to its
// wire call — bound to _, bound and unused, not bound at all — and accepts
// one that reaches it directly, through a variable, through a context
// derived from it, or inline; and it finds a function that builds an
// outbound request or sends one on a client without DoRetryOnce.
func TestCensusSeesADroppedContextAndASendWithoutTheTap(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "internal", "zz")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"flows.go": `package zz

import (
	"context"
	"net/http"

	"github.com/GottZ/ctx/internal/callarchive"
	"github.com/GottZ/ctx/internal/embedcache"
)

func Blank(ctx context.Context) {
	_, id := callarchive.WithSite(ctx, "embed-backfill", callarchive.Site{})
	_, _ = embedcache.EmbedChain(ctx, id)
}

func Unused(ctx context.Context) {
	callCtx, id := callarchive.WithSite(ctx, "embed-backfill", callarchive.Site{})
	_ = callCtx
	_, _ = embedcache.EmbedChain(ctx, id)
}

func Unbound(ctx context.Context) {
	callarchive.WithCall(ctx, nil)
	_, _ = embedcache.EmbedChain(ctx)
}

func Direct(ctx context.Context) {
	callCtx, id := callarchive.WithSite(ctx, "embed-backfill", callarchive.Site{})
	_, _ = embedcache.EmbedChain(callCtx, id)
}

func Derived(ctx, runCtx context.Context) {
	ctx, id := callarchive.WithSite(ctx, "embed-backfill", callarchive.Site{})
	wire, _ := callarchive.Onto(runCtx, ctx)
	_, _ = embedcache.EmbedBatchOn(wire, id)
}

func Inline(ctx context.Context) {
	_, _ = embedcache.EmbedChain(callarchive.WithCall(ctx, nil))
}

func Send(ctx context.Context, hc *http.Client) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://model/v1/embeddings", nil)
	_, _ = hc.Do(req)
}

func SendOn(c *http.Client, r *http.Request) {
	_, _ = c.Transport.RoundTrip(r)
}

func Plain() { _, _ = http.Get("http://model/health") }

func ClientCall(client *http.Client) { _, _ = client.Get("http://model/health") }
`,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, _, _, flows := scanSites(t, root)
	for _, fn := range []string{"Blank", "Unused", "Unbound"} {
		if len(flows["internal/zz/flows.go:"+fn]) != 1 {
			t.Errorf("%s: %v, want one dropped call context reported", fn, flows["internal/zz/flows.go:"+fn])
		}
	}
	for _, fn := range []string{"Direct", "Derived", "Inline"} {
		if p, ok := flows["internal/zz/flows.go:"+fn]; !ok || len(p) != 0 {
			t.Errorf("%s: followed %v, reports %v — want it followed and nothing reported", fn, ok, p)
		}
	}
	out := scanOutbound(t, root)
	want := map[string]int{"Send": 2, "SendOn": 1, "Plain": 1, "ClientCall": 1, "Direct": 0}
	for fn, n := range want {
		if out["internal/zz/flows.go:"+fn] != n {
			t.Errorf("%s: %d outbound request(s) found, want %d (all found: %v)", fn, out["internal/zz/flows.go:"+fn], n, out)
		}
	}
}
