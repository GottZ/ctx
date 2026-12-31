// Package cli — the ctx command tree: RegisterCommands wires every subcommand
// onto the cobra root, and each one reaches a ctxd through this package's HTTP
// Client; only init opts out of the shared lazy instance and builds its own.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/clientconfig"
	"github.com/GottZ/ctx/internal/store"
	"github.com/spf13/cobra"
)

// RegisterCommands adds all subcommands to the root command.
func RegisterCommands(root *cobra.Command) {
	cfg, cfgErr := clientconfig.Load()
	// Lazy client — only created if a command actually runs.
	var client *Client
	getClient := func() (*Client, error) {
		if cfgErr != nil {
			return nil, cfgErr
		}
		if client == nil {
			client = NewClient(cfg)
		}
		return client, nil
	}

	root.AddCommand(queryCmd(getClient))
	root.AddCommand(saveCmd(getClient))
	root.AddCommand(searchCmd(getClient))
	root.AddCommand(statsCmd(getClient))
	root.AddCommand(categoriesCmd(getClient))
	root.AddCommand(getCmd(getClient))
	root.AddCommand(updateCmd(getClient))
	root.AddCommand(deleteCmd(getClient))
	root.AddCommand(listMetaCmd(getClient))
	root.AddCommand(digestCmd(getClient))
	root.AddCommand(guardCmd(getClient))
	root.AddCommand(manageCmd(getClient))
	root.AddCommand(healthCmd(getClient))
	root.AddCommand(IngestCmd(getClient))
	root.AddCommand(statuslineCmd(getClient))
	root.AddCommand(dreamCmd(getClient))
	root.AddCommand(mcpCmd(getClient))
	root.AddCommand(keysCmd(getClient))
	root.AddCommand(briefCmd(getClient))
	root.AddCommand(persistCmd(getClient))
	root.AddCommand(settingsCmd(getClient))
	root.AddCommand(secretsCmd(getClient))
	root.AddCommand(typesCmd(getClient))
	root.AddCommand(backendsCmd(getClient))
	root.AddCommand(ejectCmd(getClient))
	root.AddCommand(quotaCmd(getClient))
	root.AddCommand(blocksCmd(getClient))
	root.AddCommand(blockGrantCmd(getClient))
	root.AddCommand(tenantCmd(getClient))
	root.AddCommand(modelsCmd(getClient))
	root.AddCommand(projectCmd(getClient))
	root.AddCommand(kanbanCmd(getClient))
	root.AddCommand(apiCmd(getClient))
	root.AddCommand(initCmd())
	root.AddCommand(contractCmd(getClient))
	root.AddCommand(adminCmd(getClient))
	root.AddCommand(packCmd(getClient))
}

// simpleCmd builds the shape that eleven commands shared verbatim: resolve the
// lazy client, POST one body to one endpoint, print the response as JSON.
//
// endpoint is a PARAMETER, not "manage": `ctx digest` posts to "digest".
// body is a FUNCTION over args, not a literal map: `ctx mcp delete <client_id>`
// and `ctx keys delete <id>` build their payload from args[0]. args is the
// cobra.PositionalArgs of the command (nil for the argument-less ones, which is
// the zero value cobra already used).
//
// The response goes out through PrintJSON unconditionally — these commands have
// no human rendering, on a TTY or piped. The envelope check sits right behind
// it, so all eleven carry the exit contract from one line without any of them
// losing the bytes a pipe already reads (T03-13).
func simpleCmd(
	use string,
	aliases []string,
	short, endpoint string,
	args cobra.PositionalArgs,
	body func(args []string) map[string]any,
	getClient func() (*Client, error),
) *cobra.Command {
	return &cobra.Command{
		Use:     use,
		Aliases: aliases,
		Short:   short,
		Args:    args,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}
			resp, err := c.Post(endpoint, body(args))
			if err != nil {
				return err
			}
			// Print FIRST, then let the envelope decide the exit code: a failed
			// call must keep the bytes a pipe already relied on (`| jq`), so
			// only the exit code and stderr are new.
			PrintJSON(resp)
			return checkEnvelope(resp, envelopeRequired)
		},
	}
}

// ── query ────────────────────────────────────────────────────────────.

func queryCmd(getClient func() (*Client, error)) *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:     "query [question]",
		Aliases: []string{"q"},
		Short:   "Hybrid search + LLM synthesis",
		Long:    "Query the context store with hybrid semantic + fulltext search and LLM synthesis.",
		Example: `  ctx q What embedding model is used
  ctx query welche modelle werden verwendet
  echo "question" | ctx query
  ctx q --json What models are configured`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}

			query := strings.Join(args, " ")
			if query == "" {
				if stdin, ok := ReadStdin(); ok {
					query = stdin
				}
			}
			if query == "" {
				return fmt.Errorf("usage: ctx query <question>")
			}

			body := map[string]any{
				"query": query,
				"limit": 5,
			}
			resp, err := c.Post("query", body)
			if err != nil {
				return err
			}
			// Both branches read the envelope, but they print differently: --json
			// keeps emitting the raw answer (that was its contract, and a script
			// reading stdout must not lose it) and only gains the exit code; the
			// human branch has never rendered a failed answer and still does not.
			envErr := checkEnvelope(resp, envelopeRequired)

			if jsonOutput {
				PrintJSON(resp)
				return envErr
			}

			// The raw-body fallback stays IN FRONT of the envelope error: a
			// response that is not JSON at all has always been dumped to stdout
			// with the decoder's complaint, and that is still the more useful
			// answer than a truncated echo on stderr.
			var result queryResult
			if err := json.Unmarshal(resp, &result); err != nil {
				PrintJSON(resp) // Fallback to raw JSON on parse error.
				return err
			}
			if envErr != nil {
				return envErr
			}

			// Formatted output: answer + sources.
			fmt.Println(result.Answer)
			if len(result.Sources) > 0 {
				fmt.Printf("\n  Sources (%s):\n", result.Confidence)
				for i, s := range result.Sources {
					fmt.Printf("  [%d] %s (%s, %dd ago) id:%s\n", i+1, s.Title, s.Category, s.AgeDays, s.ID)
					// issue #280: the server's untrusted_origin record, on a line of its own.
					if note := store.UntrustedOriginNote(s.UntrustedOrigin); note != "" {
						fmt.Printf("      %s\n", note)
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output raw JSON instead of formatted text")
	return cmd
}

// queryResult is the RENDERING half of the query response; the {success,error}
// frame is read by checkEnvelope off the raw bytes, so it is not repeated here.
type queryResult struct {
	Answer     string `json:"answer"`
	Confidence string `json:"confidence"`
	Sources    []struct {
		ID       string  `json:"id"`
		Title    string  `json:"title"`
		Category string  `json:"category"`
		Score    float64 `json:"score"`
		AgeDays  int     `json:"age_days"`
		// UntrustedOrigin is the source's untrusted_origin record (issue #280).
		UntrustedOrigin string `json:"untrusted_origin"`
	} `json:"sources"`
}

// ── save ─────────────────────────────────────────────────────────────.

func saveCmd(getClient func() (*Client, error)) *cobra.Command {
	var (
		shared      bool
		tags        []string
		sensitivity string
	)

	cmd := &cobra.Command{
		Use:     "save [--shared] [--tag TAG]... [--sensitivity LEVEL] <category> <title> [content...]",
		Aliases: []string{"s"},
		Short:   "Upsert block (--shared = the default tenant's shared scope)",
		Long:    "Save a knowledge block to the context store. Upserts by category+title.\nContent can be inline args, piped via stdin, or separated with '-'.\n--sensitivity classifies for trust gating (credentials|personal|internal|public);\nomitted = settings default pool.default_block_sensitivity (fail-closed).",
		Example: `  ctx save infrastructure "My Title" Content goes here
  ctx save decisions "My Decision" - Also works with dash
  cat file.md | ctx save docs "My Doc"
  ctx save --shared reference "Shared Block" Shared across the default tenant
  ctx save --sensitivity internal learnings "Public-safe note" No secrets here
  ctx save --tag /compose/n8n agent-briefing "Briefing" Project context`,
		DisableFlagParsing: false,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}

			if len(args) < 2 {
				return fmt.Errorf("usage: ctx save [--shared] <category> <title> [content...]")
			}

			category := args[0]
			rest := args[1:]

			var title, content string

			// Find optional "-" or "--" separator in args (backward compat)
			sepIdx := -1
			for i, a := range rest {
				if a == "-" || a == "--" {
					sepIdx = i
					break
				}
			}

			if sepIdx >= 0 {
				// Explicit separator: title before, content after
				title = strings.Join(rest[:sepIdx], " ")
				content = strings.Join(rest[sepIdx+1:], " ")
			} else if len(rest) >= 2 {
				// No separator: first arg is title, rest is content
				title = rest[0]
				content = strings.Join(rest[1:], " ")
			} else {
				// Single arg: title only, content from stdin
				title = rest[0]
				if stdin, ok := ReadStdin(); ok {
					content = stdin
				}
			}

			if category == "" || title == "" || content == "" {
				return fmt.Errorf("usage: ctx save [--shared] <category> <title> [content...]")
			}

			if tags == nil {
				tags = []string{}
			}
			body := map[string]any{
				"category": category,
				"title":    title,
				"content":  content,
				"tags":     tags,
				"metadata": map[string]string{"source": "claude-session"},
			}
			if shared {
				body["scope"] = "shared"
			}
			if sensitivity != "" {
				body["sensitivity"] = sensitivity
			}

			resp, err := c.Post("store", body)
			if err != nil {
				return err
			}
			PrintJSON(resp)
			return checkEnvelope(resp, envelopeRequired)
		},
	}
	cmd.Flags().BoolVar(&shared, "shared", false, "Set scope to shared (the default tenant's shared layer, not cross-tenant)")
	cmd.Flags().StringArrayVar(&tags, "tag", nil, "Add tag (repeatable)")
	cmd.Flags().StringVar(&sensitivity, "sensitivity", "", "Trust-gating level: credentials|personal|internal|public (default: settings key)")
	return cmd
}

// ── search ───────────────────────────────────────────────────────────.

func searchCmd(getClient func() (*Client, error)) *cobra.Command {
	var lines bool
	cmd := &cobra.Command{
		Use:     "search [category] [query:text] [title:text] [tags:a,b] [tags_all:a,b] [types:a,b] [root_session:id] [cluster:handle] [limit:N] [compact:false]",
		Aliases: []string{"browse", "b"},
		Short:   "Compact search (no LLM)",
		Long: "Search the context store with compact results. Key-value args for filtering.\n\n" +
			"cluster:<handle> restricts the result to ONE topic of the cluster map — the\n" +
			"stable handle the graph surfaces emit (`topic` on /api/graph/overview and on\n" +
			"the ego annotation), never an internal id. The facet is server-gated\n" +
			"(cluster.facet_enabled); while it is off the argument is ignored, so the\n" +
			"answer is an ordinary unfiltered search.\n\n" +
			"title:<text> answers only the blocks with exactly this title, of whatever\n" +
			"type; several when more than one category or scope holds it, newest first.\n\n" +
			"tags:<a,b> keeps the blocks that carry at least one of these tags,\n" +
			"tags_all:<a,b> the blocks that carry all of them; both given, both apply.\n\n" +
			"types:<a,b> restricts the result to these block types. With the server's\n" +
			"search.leave_out_never_ranked on, a search with query: and without types:\n" +
			"leaves out the types query never ranks (checkpoint, system-meta, the\n" +
			"derived layers); name them here to search them by text. A note on stderr\n" +
			"then says which types were not searched.\n\n" +
			"root_session:<id> with types:checkpoint keeps the checkpoint blocks of one\n" +
			"saved conversation: with query: the passages that match, without it all of\n" +
			"them, newest first. The id is root_session_id in the metadata of its head.",
		Example: `  ctx search learnings query:prompt
  ctx search decisions query:guard tags:security limit:5
  ctx search tags_all:acme,invoice
  ctx search decisions "title:Guard thresholds are per type"
  ctx search "query:compaction checkpoint head" types:checkpoint
  ctx search "query:rate limit" types:checkpoint root_session:20261201_101500_ab12cd
  ctx search cluster:019c9629-0000-7000-9000-00000000a001
  ctx search learnings query:prompt --lines | cut -f1`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}

			body := map[string]any{
				"limit":   10,
				"compact": true,
			}

			for _, arg := range args {
				switch {
				case strings.HasPrefix(arg, "query:"):
					body["query"] = strings.TrimPrefix(arg, "query:")
				case strings.HasPrefix(arg, "title:"):
					// #343: the exact title, POST /api/search's title.
					// An empty one is no filter to the server, and a script
					// whose variable was empty would get the newest block.
					title := strings.TrimPrefix(arg, "title:")
					if title == "" {
						return errors.New("title: needs the exact title of a block")
					}
					body["title"] = title
				case strings.HasPrefix(arg, "root_session:"):
					// #343: POST /api/search's root_session; an empty one is no
					// filter to the server, as an empty title.
					root := strings.TrimPrefix(arg, "root_session:")
					if root == "" {
						return errors.New("root_session: needs the root session id of a saved conversation")
					}
					body["root_session"] = root
				case strings.HasPrefix(arg, "tags:"):
					body["tags"] = strings.Split(strings.TrimPrefix(arg, "tags:"), ",")
				case strings.HasPrefix(arg, "tags_all:"):
					// #219: containment, POST /api/search's tags_all.
					body["tags_all"] = strings.Split(strings.TrimPrefix(arg, "tags_all:"), ",")
				case strings.HasPrefix(arg, "types:"):
					body["types"] = strings.Split(strings.TrimPrefix(arg, "types:"), ",")
				case strings.HasPrefix(arg, "cluster:"):
					// C6 topic facet. Parsed unconditionally — the CLI cannot know
					// the server's cluster.facet_enabled state, and probing for it
					// would be a round trip per search. The server decides: gate off
					// ⇒ field ignored, malformed handle ⇒ 400 with a plain reason.
					body["cluster"] = strings.TrimPrefix(arg, "cluster:")
				case strings.HasPrefix(arg, "limit:"):
					if n, err := strconv.Atoi(strings.TrimPrefix(arg, "limit:")); err == nil {
						body["limit"] = n
					}
				case strings.HasPrefix(arg, "compact:"):
					body["compact"] = strings.TrimPrefix(arg, "compact:") != "false"
				default:
					// Positional = category
					body["category"] = arg
				}
			}

			resp, err := c.Post("search", body)
			if err != nil {
				return err
			}
			if err := checkFiltersApplied(body, resp); err != nil {
				return err
			}
			if lines {
				err = printSearchLines(resp)
			} else {
				PrintJSON(resp)
				err = checkEnvelope(resp, envelopeRequired)
			}
			if err == nil {
				noteTypesLeftOut(resp, lines)
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&lines, "lines", false, "print one hit per line: id, category, title (tab-separated)")
	return cmd
}

// checkFiltersApplied refuses the answer of a server that does not know the
// `title` or the `root_session` filter (#343). Such a server drops the key and
// answers what the other filters keep: a script would take the first block of
// that for the one it named, and a passage of another conversation for one of
// its own. A server that applied the filter echoes it in filters.
func checkFiltersApplied(body map[string]any, resp []byte) error {
	var answer struct {
		Success bool           `json:"success"`
		Filters map[string]any `json:"filters"`
	}
	_ = json.Unmarshal(resp, &answer) // a body that is no answer stays success false
	if !answer.Success {
		return nil // a failure the caller reports as it always did
	}
	for _, name := range []string{"title", "root_session"} {
		if _, sent := body[name]; !sent {
			continue
		}
		if applied, _ := answer.Filters[name].(string); applied == "" {
			return fmt.Errorf("the server did not apply %s: (it is older than this ctx); its answer is not filtered by it", name)
		}
	}
	return nil
}

// printSearchLines is the --lines answer of `ctx search` (#408): one hit per
// line, id, category and title tab-separated, after the precedent of `ctx guard
// list --ids-only`. A failed search prints nothing on stdout, so `| cut -f1`
// never reads an error body as ids; no hit, no line. A hit's V-11 framing
// goes to stderr, one line per note, led by the hit's id (framingNotes).
func printSearchLines(resp []byte) error {
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}
	var answer struct {
		Results []struct {
			ID              string `json:"id"`
			Category        string `json:"category"`
			Title           string `json:"title"`
			Untrusted       bool   `json:"untrusted"`
			UntrustedOrigin string `json:"untrusted_origin"`
		} `json:"results"`
	}
	if err := json.Unmarshal(resp, &answer); err != nil {
		return fmt.Errorf("unexpected answer: %s", truncateForError(resp))
	}
	tty := StdoutIsTTY()
	for _, r := range answer.Results {
		fmt.Println(lineCell(r.ID, tty) + "\t" + lineCell(r.Category, tty) + "\t" + lineCell(r.Title, tty))
		for _, note := range framingNotes(r.Untrusted, r.UntrustedOrigin) {
			Errorf("%s %s", r.ID, note)
		}
	}
	return nil
}

// noteTypesLeftOut says on stderr which types a text search did not look at
// (filters.types_left_out, #342) and how to search them, below the answer.
//
// stdout stays the answer alone. Where stdout and stderr are one stream (`2>&1`)
// the note would land in what a reader parses, so it stays away there: from the
// JSON always, which names the types itself, and from hits of --lines in a pipe
// (`| cut -f1`). It does stand below the hits in a file, since that is how an
// agent's shell hands both streams to its model, and the lines name the types
// nowhere else. Without a hit --lines always said it (v5.103.85).
func noteTypesLeftOut(resp []byte, lines bool) {
	var answer struct {
		Results []json.RawMessage `json:"results"`
		Filters struct {
			TypesLeftOut []string `json:"types_left_out"`
		} `json:"filters"`
	}
	if err := json.Unmarshal(resp, &answer); err != nil || len(answer.Filters.TypesLeftOut) == 0 {
		return
	}
	lead := ""
	if len(answer.Results) == 0 {
		lead = "no hit; "
	}
	if shared, pipe := stderrIsStdout(); shared && (!lines || (pipe && lead == "")) {
		return
	}
	Errorf("%snot searched: the types %s (name one with types:<a,b>)", lead, strings.Join(answer.Filters.TypesLeftOut, ", "))
}

// ── stats ────────────────────────────────────────────────────────────.

func statsCmd(getClient func() (*Client, error)) *cobra.Command {
	return simpleCmd("stats", []string{"st"}, "DB statistics", "manage", nil,
		func([]string) map[string]any { return map[string]any{"action": "stats"} }, getClient)
}

// ── categories ───────────────────────────────────────────────────────.

func categoriesCmd(getClient func() (*Client, error)) *cobra.Command {
	return simpleCmd("categories", []string{"cats"}, "List categories", "manage", nil,
		func([]string) map[string]any { return map[string]any{"action": "list-categories"} }, getClient)
}

// ── get ──────────────────────────────────────────────────────────────.

func getCmd(getClient func() (*Client, error)) *cobra.Command {
	var (
		includeArchived bool
		fields          []string
		window          getWindow
		cmd             *cobra.Command
	)
	body := func(args []string) map[string]any {
		body := map[string]any{
			"action": "get",
			"id":     args[0],
		}
		// #201: absent unless asked, so a plain `ctx get` posts the bytes it
		// always posted.
		if includeArchived {
			body["include_archived"] = true
		}
		// #408: the parts of a block (#407's fields and content window), each
		// absent unless asked, for the same reason.
		if len(fields) > 0 {
			body["fields"] = fields
		}
		if cmd.Flags().Changed("offset") {
			body["content_offset"] = window.offset
		}
		if cmd.Flags().Changed("limit") {
			body["content_limit"] = window.limit
		}
		return body
	}
	cmd = simpleCmd("get <block-id>", []string{"g"}, "Fetch a block, or some of its fields", "manage", cobra.ExactArgs(1), body, getClient)
	whole := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if !c.Flags().Changed("field") {
			return whole(c, args)
		}
		// An empty --field is what --field "$name" hands over when $name is
		// empty: refused, never read as "the whole block".
		names := make([]string, 0, len(fields))
		for _, f := range fields {
			if f = strings.TrimSpace(f); f != "" {
				names = append(names, f)
			}
		}
		if len(names) == 0 {
			return fmt.Errorf("--field is empty — name a field of the block, e.g. --field content")
		}
		fields = names
		cl, err := getClient()
		if err != nil {
			return err
		}
		resp, err := cl.Post("manage", body(args))
		if err != nil {
			return err
		}
		return printGetFields(resp, fields, window)
	}
	cmd.Flags().BoolVar(&includeArchived, "include-archived", false,
		"also read an archived block (full block id only, your own scopes; the answer carries archived: true)")
	cmd.Flags().StringSliceVar(&fields, "field", nil,
		"print only this field of the block (repeatable or comma-separated): one prints its value raw, several a JSON object")
	cmd.Flags().IntVar(&window.offset, "offset", 0, "first character of the content to read (counted from 0)")
	cmd.Flags().IntVar(&window.limit, "limit", 0, "read at most this many characters of the content")
	return cmd
}

// ── delete ───────────────────────────────────────────────────────────.

func deleteCmd(getClient func() (*Client, error)) *cobra.Command {
	return simpleCmd("delete <block-id>", []string{"del"}, "Delete block", "manage", cobra.ExactArgs(1),
		func(args []string) map[string]any {
			return map[string]any{
				"action": "delete",
				"id":     args[0],
			}
		}, getClient)
}

// ── list-meta ────────────────────────────────────────────────────────.

func listMetaCmd(getClient func() (*Client, error)) *cobra.Command {
	var after string
	cmd := simpleCmd("list-meta", []string{"lm"}, "All blocks (no content)", "manage", nil,
		func([]string) map[string]any {
			body := map[string]any{"action": "list-meta"}
			// #212: absent unless asked, so a plain `ctx list-meta` posts the
			// bytes it always posted. PreRunE has checked the form.
			if after != "" {
				body["after"] = json.RawMessage(after)
			}
			return body
		}, getClient)
	cmd.Flags().StringVar(&after, "after", "",
		"continue a cut listing: the next_after object of the previous answer (it carries truncated: true)")
	cmd.PreRunE = func(*cobra.Command, []string) error {
		if v := strings.TrimSpace(after); after != "" && (!strings.HasPrefix(v, "{") || !json.Valid([]byte(v))) {
			return fmt.Errorf("--after must be the next_after JSON object of a previous list-meta answer")
		}
		return nil
	}
	return cmd
}

// ── digest ───────────────────────────────────────────────────────────.

// digestCallBudget is the client budget of `ctx digest` (issue #505), the
// default of its --timeout option (issue #519). The digest ends with its
// client (issue #490), so the main client's 120 s would cut a digest that
// runs longer and leave the topic map unwritten. Since the topic map is
// capped (#518), a digest's time grows with the blocks of the read window at
// about 3–5 µs per block (measured through POST /api/digest on a test
// database, no model call: 0.19 s at 10,000 blocks, 0.67 s at 100,000, 5.3 s
// at 1 M, 11 s at 3 M; up to 9 µs per block under heavy host load) —
// extrapolated 30–90 s at 10 M. 5 minutes is three times the slowest of
// those and still ends a digest that hangs (on a lock, say) six times sooner
// than the 30 minutes the uncapped map needed. A larger read window takes
// --timeout. Unlike purge, whose run goes on on the server whatever the
// client does, the digest ends with the call. A variable for tests.
var digestCallBudget = 5 * time.Minute

func digestCmd(getClient func() (*Client, error)) *cobra.Command {
	var timeout time.Duration
	get := func() (*Client, error) {
		c, err := getClient()
		if err != nil {
			return nil, err
		}
		return c.withTimeout(timeout), nil
	}
	cmd := simpleCmd("digest", []string{"d"}, "Rebuild topic map", "digest", nil,
		func([]string) map[string]any { return map[string]any{"trigger": "manual"} }, get)
	cmd.Flags().DurationVar(&timeout, "timeout", digestCallBudget,
		"how long the call waits for the digest's answer, e.g. 90s or 10m (0 waits without end); the digest ends with the call")
	cmd.PreRunE = func(*cobra.Command, []string) error {
		if timeout < 0 {
			return fmt.Errorf("--timeout must be 0 (no limit) or positive, got %v", timeout)
		}
		return nil
	}
	// A call the timeout cut before the answer began ended the digest with it
	// (the server's run ends with its client): say so, and which option sets
	// the wait (the review of #530, issue #519). The server answers once the
	// run has ended, so a cut while the answer was read came after the run.
	run := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		err := run(c, args)
		var ne net.Error
		switch {
		case err == nil || !errors.As(err, &ne) || !ne.Timeout():
			return err
		case errors.Is(err, errReadResponse):
			return fmt.Errorf("the digest's run had ended when its answer began, but the answer did not arrive within --timeout %v: %w", timeout, err)
		}
		return fmt.Errorf("the digest did not answer within --timeout %v and ended with the call, so this run wrote no topic map "+
			"(a longer --timeout, or 0 to wait without end): %w", timeout, err)
	}
	return cmd
}

// ── guard ────────────────────────────────────────────────────────────.

func guardCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "guard [list|stats|resolve]",
		Aliases: []string{"gd"},
		Short:   "Write Guard",
		Long:    "Manage the Write Guard: list flagged blocks, show stats, or resolve flags.",
	}

	cmd.AddCommand(guardListCmd(getClient))
	cmd.AddCommand(guardStatsCmd(getClient))
	cmd.AddCommand(guardResolveCmd(getClient))

	// Default to list if no subcommand given
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return guardListRun(getClient)
	}

	return cmd
}

type guardListOpts struct {
	status   string
	category string
	types    []string
	limit    int
	idsOnly  bool
}

func guardListCmd(getClient func() (*Client, error)) *cobra.Command {
	opts := &guardListOpts{}
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List flagged blocks",
		Long:    "List flagged blocks. Composable with resolve:\n  ctx guard list --status needs_review --type checkpoint --ids-only | xargs ctx guard resolve keep",
		RunE: func(cmd *cobra.Command, args []string) error {
			return guardListRunOpts(getClient, opts)
		},
	}
	cmd.Flags().StringVar(&opts.status, "status", "", "filter by guard status (e.g. needs_review)")
	cmd.Flags().StringVar(&opts.category, "category", "", "filter by category")
	cmd.Flags().StringSliceVar(&opts.types, "type", nil, "filter by block type (repeatable)")
	cmd.Flags().IntVar(&opts.limit, "limit", 0, "max results (server clamps to 200)")
	cmd.Flags().BoolVar(&opts.idsOnly, "ids-only", false, "print block ids only, one per line")
	return cmd
}

func guardListRun(getClient func() (*Client, error)) error {
	return guardListRunOpts(getClient, &guardListOpts{})
}

func guardListRunOpts(getClient func() (*Client, error), opts *guardListOpts) error {
	c, err := getClient()
	if err != nil {
		return err
	}
	payload := map[string]any{"action": "guard-list"}
	if opts.status != "" {
		payload["status"] = opts.status
	}
	if opts.category != "" {
		payload["category"] = opts.category
	}
	if len(opts.types) > 0 {
		payload["types"] = opts.types
	}
	if opts.limit > 0 {
		payload["limit"] = opts.limit
	}
	resp, err := c.Post("manage", payload)
	if err != nil {
		return err
	}

	// Parse and format like the bash version
	var data map[string]any
	if err := json.Unmarshal(resp, &data); err != nil {
		PrintRaw(resp)
		return nil //nolint:nilerr // raw response already printed above
	}

	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}

	blocks, _ := data["blocks"].([]any)
	if len(blocks) == 0 {
		if !opts.idsOnly {
			fmt.Println("No flagged blocks.")
		}
		return nil
	}

	if opts.idsOnly {
		for _, raw := range blocks {
			if b, ok := raw.(map[string]any); ok {
				fmt.Printf("%v\n", b["id"])
			}
		}
		return nil
	}

	for _, raw := range blocks {
		b, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fmt.Printf("[%v] %v\n", b["guard_status"], b["title"])
		fmt.Printf("  id: %v  category: %v  type: %v\n", b["id"], b["category"], b["type_name"])
		if sim, ok := b["similarity"]; ok && sim != nil {
			matched := b["matched_title"]
			if matched == nil {
				matched = b["matched_id"]
			}
			if matched == nil {
				matched = "?"
			}
			fmt.Printf("  Similarity: %v  matched: %v\n", sim, matched)
		}
		fmt.Println()
	}

	count := data["count"]
	if count == nil {
		count = len(blocks)
	}
	fmt.Printf("%v flagged block(s).\n", count)
	return nil
}

func guardStatsCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:     "stats",
		Aliases: []string{"st"},
		Short:   "Guard status overview",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}
			resp, err := c.Post("manage", map[string]any{"action": "guard-stats"})
			if err != nil {
				return err
			}

			var d map[string]any
			if err := json.Unmarshal(resp, &d); err != nil {
				PrintRaw(resp)
				return nil //nolint:nilerr // raw response already printed above
			}

			if err := checkEnvelope(resp, envelopeRequired); err != nil {
				return err
			}

			fmtVal := func(key string) any {
				if v, ok := d[key]; ok && v != nil {
					return v
				}
				return "?"
			}

			fmt.Println("Write Guard Stats:")
			fmt.Printf("  Total blocks:     %v\n", fmtVal("total_blocks"))
			fmt.Printf("  Active:           %v\n", fmtVal("active"))
			fmt.Printf("  Clean:            %v\n", fmtVal("clean"))
			fmt.Printf("  Needs review:     %v\n", fmtVal("needs_review"))
			fmt.Printf("  Near duplicate:   %v\n", fmtVal("near_duplicate"))
			fmt.Printf("  Unchecked:        %v\n", fmtVal("unchecked"))
			fmt.Printf("  Archived (dup):   %v\n", fmtVal("archived_dups"))
			fmt.Printf("    by the verdict: %v\n", fmtVal("verdict_archived"))
			fmt.Printf("  Verdict exhausted: %v\n", fmtVal("verdict_exhausted"))
			fmt.Printf("  Verdict waiting:  %v\n", fmtVal("verdict_waiting"))
			fmt.Printf("  Write log:        %v\n", fmtVal("write_log_entries"))
			fmt.Printf("  Pending:          %v\n", fmtVal("pending_count"))
			if dv, ok := d["deferred_verdicts"].(map[string]any); ok {
				fmt.Printf("  Deferred:         %v since start, %v in the last run\n", dv["since_start"], dv["last_run"])
			}

			if gs, ok := d["dirty_since"]; ok && gs != nil {
				fmt.Printf("  Dirty since:      %v\n", gs)
			}
			if gl, ok := d["last_guard_at"]; ok && gl != nil {
				fmt.Printf("  Last guard run:   %v\n", gl)
			}
			if vl, ok := d["verdict_last_pass_at"]; ok && vl != nil {
				fmt.Printf("  Last verdict pass: %v\n", vl)
			}
			if vs, ok := d["verdict_skipped_passes"].(float64); ok && vs > 0 {
				fmt.Printf("  Verdict passes skipped: %v in a row (interactive demand)\n", vs)
			}
			return nil
		},
	}
}

// splitGuardResolveArgs separates the resolution keyword from the block ids.
// Exactly one argument must be 'archive', 'keep' or 'retry'; its position is free, so
// both the documented form (resolve <id> keep) and the xargs-friendly form
// (resolve keep <id...>) work.
func splitGuardResolveArgs(args []string) (resolution string, ids []string, err error) {
	for _, a := range args {
		if a == "archive" || a == "keep" || a == "retry" {
			if resolution != "" {
				return "", nil, fmt.Errorf("resolution given twice (%q and %q)", resolution, a)
			}
			resolution = a
			continue
		}
		ids = append(ids, a)
	}
	if resolution == "" {
		return "", nil, fmt.Errorf("resolution must be 'archive', 'keep' or 'retry'")
	}
	if len(ids) == 0 {
		return "", nil, fmt.Errorf("at least one block id required")
	}
	return resolution, ids, nil
}

func guardResolveCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:     "resolve <block-id...> <archive|keep|retry>",
		Aliases: []string{"r"},
		Short:   "Resolve flagged blocks (one or many)",
		Long:    "Resolve flagged blocks. The resolution keyword may come first or last, so this composes with list --ids-only:\n  ctx guard list --status needs_review --type checkpoint --ids-only | xargs ctx guard resolve keep\nretry hands blocks that wait for the LLM verdict back to it with a fresh count:\n  ctx guard list --status verdict_exhausted --ids-only | xargs ctx guard resolve retry",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolution, ids, err := splitGuardResolveArgs(args)
			if err != nil {
				return err
			}

			c, err := getClient()
			if err != nil {
				return err
			}

			// Single id keeps the original wire shape; many ids use the batch.
			payload := map[string]any{"action": "guard-resolve"}
			if len(ids) == 1 {
				payload["id"] = ids[0]
				payload["data"] = map[string]any{"resolution": resolution}
			} else {
				payload["data"] = map[string]any{"resolution": resolution, "ids": ids}
			}

			resp, err := c.Post("manage", payload)
			if err != nil {
				return err
			}

			var d map[string]any
			if err := json.Unmarshal(resp, &d); err != nil {
				PrintRaw(resp)
				return nil //nolint:nilerr // raw response already printed above
			}

			if err := checkEnvelope(resp, envelopeRequired); err != nil {
				return err
			}

			if resolved, ok := d["resolved"].(map[string]any); ok && resolved != nil {
				// Single-id response.
				id := fmt.Sprintf("%v", resolved["id"])
				if len(id) > 12 {
					id = id[:12] + "..."
				}
				fmt.Printf("%v: %v (%s)\n", resolved["guard_status"], resolved["title"], id)
				return nil
			}

			// Batch response.
			fmt.Printf("Resolved %v block(s) as %v", d["resolved_count"], resolution)
			if sc, ok := d["skipped_count"].(float64); ok && sc > 0 {
				fmt.Printf(", skipped %v", int(sc))
			}
			fmt.Println(".")
			if skipped, ok := d["skipped"].([]any); ok {
				for _, raw := range skipped {
					if s, ok := raw.(map[string]any); ok {
						fmt.Printf("  skipped %v: %v\n", s["id"], s["reason"])
					}
				}
			}
			return nil
		},
	}
}

// ── manage ───────────────────────────────────────────────────────────.

// purgeCallBudget is the client budget of `ctx manage purge`: none (issue
// #277). A confirmed purge runs to its end on the server whatever the client
// does, at the 1M-block scale for minutes, and its answer is the one place its
// deleted counts reach the caller; a client-side cap would only cut the answer
// of a run that goes on. The call ends when the server answers or the
// connection breaks, or with Ctrl-C.
const purgeCallBudget time.Duration = 0

func manageCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:     "manage <action> [id] [data-json]",
		Aliases: []string{"m"},
		Short:   "Raw manage endpoint (short form of `ctx api POST /api/manage`)",
		Long: "Direct access to the context-manage endpoint with arbitrary action/id/data.\n" +
			"This is the short spelling of `ctx api POST /api/manage '{\"action\":…}'` and\n" +
			"runs the same code path: same request, same output, same exit contract —\n" +
			"a success:false envelope prints the JSON and exits 1 with the reason.\n" +
			"`purge` waits for the server's answer without the 120 s client timeout:\n" +
			"a confirmed purge runs to its end on the server either way. Behind a\n" +
			"reverse proxy with a read timeout, add \"keepalive\":true to its data.",
		Example: `  ctx manage update <id> '{"tags":["a","b"]}'
  ctx manage stats
  ctx manage purge '' '{"scope":"acme:import","tags":["import-run-7"]}'                     # dry run: counts only
  ctx manage purge '' '{"scope":"acme:import","tags":["import-run-7"],"confirm_blocks":1234}' # deletes for good
  ctx manage purge '' '{"scope":"acme:import","confirm_blocks":1234,"keepalive":true}'       # behind a proxy
  ctx api POST /api/manage '{"action":"stats"}'   # the long form`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body := map[string]any{
				"action": args[0],
			}

			if len(args) >= 2 {
				body["id"] = args[1]
			}

			if len(args) >= 3 {
				// Parse data as JSON
				var data any
				if err := json.Unmarshal([]byte(args[2]), &data); err != nil {
					// If not valid JSON, use as string
					body["data"] = args[2]
				} else {
					body["data"] = data
				}
			}

			// The same call `ctx api POST /api/manage` makes — Post(endpoint) and
			// Do(method, "/api/"+endpoint) build the identical URL, headers and
			// body, so the two spellings are one request on the wire (E03-10 B).
			// Only the client budget of a purge, of an embed-migration-abort,
			// which may clear vectors for minutes, and of a forge-stamp-reset,
			// which writes every mapping of a project, differs (purgeCallBudget).
			get := getClient
			if args[0] == "purge" || args[0] == "embed-migration-abort" || args[0] == "forge-stamp-reset" {
				get = func() (*Client, error) {
					c, err := getClient()
					if err != nil {
						return nil, err
					}
					return c.withTimeout(purgeCallBudget), nil
				}
			}
			return runRawRequest(get, http.MethodPost, "/api/manage", body)
		},
	}
}

// ── health ───────────────────────────────────────────────────────────.

func healthCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "health",
		Short: "Healthcheck (DB + Ollama connectivity)",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}

			baseURL := strings.TrimSuffix(c.BaseURL, "/")
			resp, err := c.Get(baseURL + "/health")
			if err != nil {
				return err
			}
			PrintJSON(resp)
			return nil
		},
	}
}

func dreamCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "dream [stats|review]",
		Aliases: []string{"dr"},
		Short:   "Dream Mode — cross-reference engine",
		Long:    "View Dream Mode statistics or review links for quality assessment.",
	}

	cmd.AddCommand(dreamStatsCmd(getClient))
	cmd.AddCommand(dreamReviewCmd(getClient))
	cmd.AddCommand(dreamResolveCmd(getClient))
	cmd.AddCommand(dreamEnableCmd(getClient))
	cmd.AddCommand(dreamDisableCmd(getClient))
	cmd.AddCommand(dreamThrottleCmd(getClient))

	// Default to stats if no subcommand given.
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return dreamStatsRun(getClient)
	}

	return cmd
}

func dreamStatsCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:     "stats",
		Aliases: []string{"st"},
		Short:   "Show Dream Mode statistics",
		RunE: func(cmd *cobra.Command, args []string) error {
			return dreamStatsRun(getClient)
		},
	}
}

func dreamStatsRun(getClient func() (*Client, error)) error {
	c, err := getClient()
	if err != nil {
		return err
	}
	statsRaw, err := c.Post("manage", map[string]any{"action": "dream-stats"})
	if err != nil {
		return err
	}
	var merged map[string]any
	if err := json.Unmarshal(statsRaw, &merged); err != nil {
		PrintJSON(statsRaw)
		return err
	}
	modeRaw, err := c.Post("manage", map[string]any{"action": "dream-mode"})
	if err == nil {
		var modeMap map[string]any
		if err := json.Unmarshal(modeRaw, &modeMap); err == nil {
			merged["dream_mode"] = modeMap["mode"]
			merged["dream_interval"] = modeMap["interval"]
		}
	}
	// Human-readable summary on an interactive terminal; machine-readable JSON
	// when piped/redirected so scripts and `| jq` keep working unchanged.
	//
	// The envelope of the STATS call decides the exit code, and it decides it
	// last: both branches print what they always printed (a failed answer used
	// to render as a zero-filled summary and exit 0), and the second, optional
	// mode call still goes out, so neither stdout nor the wire moves.
	if StdoutIsTTY() {
		fmt.Print(renderDreamStatsHuman(merged))
		return checkEnvelope(statsRaw, envelopeRequired)
	}
	out, _ := json.MarshalIndent(merged, "", "  ")
	fmt.Println(string(out))
	return checkEnvelope(statsRaw, envelopeRequired)
}

func dreamReviewCmd(getClient func() (*Client, error)) *cobra.Command {
	return simpleCmd("review", []string{"rv"}, "Review Dream links (low confidence, supersedes, recent)", "manage", nil,
		func([]string) map[string]any { return map[string]any{"action": "dream-review"} }, getClient)
}

func dreamResolveCmd(getClient func() (*Client, error)) *cobra.Command {
	var rationale string
	cmd := &cobra.Command{
		Use:     "resolve <source-id> <target-id> <relationship> <confirm|delete>",
		Aliases: []string{"r"},
		Short:   "Confirm (pin) or delete one dream link",
		Long: "Resolve one dream link from `ctx dream review`: confirm pins it so it survives the dream replace sweep " +
			"(optionally recording a durable --rationale); delete removes it and reverts a supersedes snapshot-marking. " +
			"The link is addressed as seen in the review output (source_id, target_id, relationship).",
		Args: cobra.ExactArgs(4),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolution := args[3]
			if resolution != "confirm" && resolution != "delete" {
				return fmt.Errorf("resolution must be 'confirm' or 'delete'")
			}

			c, err := getClient()
			if err != nil {
				return err
			}

			data := map[string]any{
				"source_id":    args[0],
				"target_id":    args[1],
				"relationship": args[2],
				"resolution":   resolution,
			}
			if rationale != "" {
				data["rationale"] = rationale
			}
			resp, err := c.Post("manage", map[string]any{
				"action": "dream-link-resolve",
				"data":   data,
			})
			if err != nil {
				return err
			}

			var d map[string]any
			if err := json.Unmarshal(resp, &d); err != nil {
				PrintRaw(resp)
				return nil //nolint:nilerr // raw response already printed above
			}

			if err := checkEnvelope(resp, envelopeRequired); err != nil {
				return err
			}

			resolved, _ := d["resolved"].(map[string]any)
			rel := args[2]
			if r, ok := resolved["relationship"].(string); ok && r != "" {
				rel = r
			}
			switch resolution {
			case "confirm":
				fmt.Printf("pinned: %s -[%s]-> %s\n", args[0], rel, args[1])
				if rat, ok := resolved["rationale"].(string); ok && rat != "" {
					fmt.Printf("  rationale: %s\n", rat)
				}
			case "delete":
				fmt.Printf("deleted: %s -[%s]-> %s\n", args[0], rel, args[1])
				if reverted, ok := resolved["supersedes_reverted"].(bool); ok && reverted {
					fmt.Printf("  supersedes reverted: %s back to lifecycle_state=knowledge\n", args[1])
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&rationale, "rationale", "", "Durable justification stored on the link")
	return cmd
}

func dreamEnableCmd(getClient func() (*Client, error)) *cobra.Command {
	return simpleCmd("enable", []string{"on"}, "Enable Dream Mode (full throttle)", "manage", nil,
		func([]string) map[string]any {
			return map[string]any{
				"action": "dream-mode",
				"data":   map[string]any{"mode": "on"},
			}
		}, getClient)
}

func dreamDisableCmd(getClient func() (*Client, error)) *cobra.Command {
	return simpleCmd("disable", []string{"off"}, "Disable Dream Mode (maintenance/dev)", "manage", nil,
		func([]string) map[string]any {
			return map[string]any{
				"action": "dream-mode",
				"data":   map[string]any{"mode": "off"},
			}
		}, getClient)
}

func dreamThrottleCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:     "throttle [duration]",
		Aliases: []string{"tr"},
		Short:   "Throttled mode — GPU cooldown between LLM calls (default 20s)",
		Long:    "Sets Dream to throttled mode with optional interval. Examples: ctx dream throttle, ctx dream throttle 60s",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data := map[string]any{"mode": "throttled"}
			if len(args) == 1 {
				d, err := parseDuration(args[0])
				if err != nil {
					return err
				}
				data["interval"] = int(d.Seconds())
			}
			c, err := getClient()
			if err != nil {
				return err
			}
			resp, err := c.Post("manage", map[string]any{
				"action": "dream-mode",
				"data":   data,
			})
			if err != nil {
				return err
			}
			PrintJSON(resp)
			return checkEnvelope(resp, envelopeRequired)
		},
	}
}

// ── mcp ──────────────────────────────────────────────────────────────.

func mcpCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Manage MCP OAuth clients, or serve the MCP tools over stdio",
		Long:  "Create, list, and delete OAuth client registrations for MCP remote access; `ctx mcp serve` runs the CLI as a local MCP server over stdio.",
	}

	cmd.AddCommand(mcpAddCmd(getClient))
	cmd.AddCommand(mcpListCmd(getClient))
	cmd.AddCommand(mcpDeleteCmd(getClient))
	cmd.AddCommand(mcpServeCmd(getClient))

	// Default to list.
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return mcpListRun(getClient)
	}

	return cmd
}

func mcpAddCmd(getClient func() (*Client, error)) *cobra.Command {
	var redirectURIs []string
	cmd := &cobra.Command{
		Use:   "add <label>",
		Short: "Register a new MCP OAuth client",
		Example: `  ctx mcp add "Claude AI"
  ctx mcp add "Claude Code Desktop"
  ctx mcp add "My Client" --redirect-uri https://example.com/cb --redirect-uri http://127.0.0.1:7777/cb`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			label := strings.Join(args, " ")
			c, err := getClient()
			if err != nil {
				return err
			}
			data := map[string]any{"label": label}
			if len(redirectURIs) > 0 {
				data["redirect_uris"] = redirectURIs
			}
			resp, err := c.Post("manage", map[string]any{
				"action": "mcp-client-create",
				"data":   data,
			})
			if err != nil {
				return err
			}
			var result struct {
				ClientID     string   `json:"client_id"`
				ClientSecret string   `json:"client_secret"`
				Label        string   `json:"label"`
				RedirectURIs []string `json:"redirect_uris"`
			}
			if err := json.Unmarshal(resp, &result); err != nil {
				PrintJSON(resp)
				return err
			}
			if err := checkEnvelope(resp, envelopeRequired); err != nil {
				return err
			}

			fmt.Printf("MCP Client registered: %s\n\n", result.Label)
			fmt.Printf("  client_id:     %s\n", result.ClientID)
			fmt.Printf("  client_secret: %s\n", result.ClientSecret)
			if len(result.RedirectURIs) > 0 {
				fmt.Printf("  redirect_uris: %s\n", strings.Join(result.RedirectURIs, ", "))
			}
			fmt.Printf("\n  Save the secret now — it cannot be retrieved later.\n")
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&redirectURIs, "redirect-uri", nil,
		"exact redirect URI to allowlist (repeatable; https, or http on loopback)")
	return cmd
}

func mcpListCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List registered MCP OAuth clients",
		RunE: func(cmd *cobra.Command, args []string) error {
			return mcpListRun(getClient)
		},
	}
}

func mcpListRun(getClient func() (*Client, error)) error {
	c, err := getClient()
	if err != nil {
		return err
	}
	resp, err := c.Post("manage", map[string]any{"action": "mcp-client-list"})
	if err != nil {
		return err
	}
	// The ONE place where this wave changes stdout as well as the exit code, and
	// deliberately: a failure printed "No MCP clients registered." and exited 0,
	// so an empty list and a rejected request were the same output. That line
	// was a false statement, not a machine contract worth preserving — the check
	// runs before the renderer, and the reason goes to stderr instead.
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}
	var result struct {
		Clients []struct {
			ClientID  string `json:"client_id"`
			Label     string `json:"label"`
			Active    bool   `json:"active"`
			CreatedAt string `json:"created_at"`
		} `json:"clients"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		PrintJSON(resp)
		return err
	}
	if len(result.Clients) == 0 {
		fmt.Println("No MCP clients registered. Use: ctx mcp add <label>")
		return nil
	}
	for _, cl := range result.Clients {
		status := "active"
		if !cl.Active {
			status = "revoked"
		}
		fmt.Printf("  %s  %s  [%s]  %s\n", cl.ClientID, cl.Label, status, cl.CreatedAt[:10])
	}
	return nil
}

func mcpDeleteCmd(getClient func() (*Client, error)) *cobra.Command {
	return simpleCmd("delete <client_id>", nil, "Revoke an MCP OAuth client", "manage", cobra.ExactArgs(1),
		func(args []string) map[string]any {
			return map[string]any{
				"action": "mcp-client-delete",
				"data":   map[string]any{"client_id": args[0]},
			}
		}, getClient)
}

// parseDuration parses a duration string. Bare integers are treated as seconds.
func parseDuration(s string) (time.Duration, error) {
	if n, err := strconv.Atoi(s); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q: use e.g. 20, 30s, 1m", s)
	}
	return d, nil
}

// ── keys ─────────────────────────────────────────────────────────────.
//
// `ctx keys create <label> --home <scope>` provisions a new API key.
// home_scope is required (v2.0.0 breaking change) — no default fallback.

func keysCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "keys",
		Short: "Manage API keys (create, list, delete)",
		Long:  "Provision and revoke X-Context-Key API keys. home_scope is required at creation time (v2.0.0).",
	}
	cmd.AddCommand(keysCreateCmd(getClient))
	cmd.AddCommand(keysListCmd(getClient))
	cmd.AddCommand(keysDeleteCmd(getClient))

	// Default to list.
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return keysListRun(getClient)
	}
	return cmd
}

func keysCreateCmd(getClient func() (*Client, error)) *cobra.Command {
	var (
		homeScope        string
		allowedScopes    []string
		writeScopes      []string
		requireNarrowing bool
	)
	cmd := &cobra.Command{
		Use:   "create <label>",
		Short: "Provision a new API key (home_scope is required)",
		Example: `  ctx keys create bench-crag --home crag
  ctx keys create work-key --home work --allowed shared,work
  ctx keys create writer --home private --allowed shared,work --write work
  ctx keys create group-key --home members --allowed knowledge --require-narrowing
  ctx keys create temp --home private --allowed shared`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			label := strings.Join(args, " ")
			if homeScope == "" {
				return fmt.Errorf("--home is required (e.g. --home crag)")
			}
			c, err := getClient()
			if err != nil {
				return err
			}
			data := map[string]any{
				"label":      label,
				"home_scope": homeScope,
			}
			if len(allowedScopes) > 0 {
				data["allowed_scopes"] = allowedScopes
			}
			// write_scopes (078, E4b): scopes the key may WRITE to beyond home_scope.
			// Server rejects any not ⊆ allowed_scopes ∪ {home_scope}.
			if len(writeScopes) > 0 {
				data["write_scopes"] = writeScopes
			}
			// scope_narrowing (198): the key answers only requests that name
			// their scopes (X-Context-Read-Scopes), whoami excepted.
			if requireNarrowing {
				data["scope_narrowing"] = "required"
			}
			resp, err := c.Post("manage", map[string]any{
				"action": "api-key-create",
				"data":   data,
			})
			if err != nil {
				return err
			}
			var result struct {
				ID             string   `json:"id"`
				Label          string   `json:"label"`
				HomeScope      string   `json:"home_scope"`
				AllowedScopes  []string `json:"allowed_scopes"`
				WriteScopes    []string `json:"write_scopes"`
				ScopeNarrowing string   `json:"scope_narrowing"`
				ApiKey         string   `json:"api_key"`
			}
			if err := json.Unmarshal(resp, &result); err != nil {
				PrintJSON(resp)
				return err
			}
			if err := checkEnvelope(resp, envelopeRequired); err != nil {
				return err
			}
			fmt.Printf("API Key created: %s\n\n", result.Label)
			fmt.Printf("  id:             %s\n", result.ID)
			fmt.Printf("  home_scope:     %s\n", result.HomeScope)
			fmt.Printf("  allowed_scopes: %v\n", result.AllowedScopes)
			fmt.Printf("  write_scopes:   %v\n", result.WriteScopes)
			if result.ScopeNarrowing != "" {
				fmt.Printf("  scope_narrowing: %s\n", result.ScopeNarrowing)
			}
			fmt.Printf("  api_key:        %s\n", result.ApiKey)
			fmt.Printf("\n  Save the key now — it cannot be retrieved later.\n")
			return nil
		},
	}
	cmd.Flags().StringVar(&homeScope, "home", "", "home_scope for the new key (REQUIRED, e.g. 'private', 'work', 'crag')")
	cmd.Flags().StringSliceVar(&allowedScopes, "allowed", nil, "additional allowed read scopes (comma-separated, default: shared)")
	cmd.Flags().StringSliceVar(&writeScopes, "write", nil, "additional write scopes (comma-separated; must be ⊆ home + allowed) [078]")
	cmd.Flags().BoolVar(&requireNarrowing, "require-narrowing", false, "the key answers only requests that name their scopes (X-Context-Read-Scopes); whoami excepted [198]")
	return cmd
}

func keysListCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List provisioned API keys",
		RunE: func(cmd *cobra.Command, args []string) error {
			return keysListRun(getClient)
		},
	}
}

func keysListRun(getClient func() (*Client, error)) error {
	c, err := getClient()
	if err != nil {
		return err
	}
	resp, err := c.Post("manage", map[string]any{"action": "api-key-list"})
	if err != nil {
		return err
	}
	// Same trap and the same deliberate stdout change as mcpListRun: a 403 used
	// to read as "No API keys provisioned." and exit 0.
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}
	var result struct {
		Keys []struct {
			ID             string   `json:"id"`
			Label          string   `json:"label"`
			HomeScope      string   `json:"home_scope"`
			AllowedScopes  []string `json:"allowed_scopes"`
			WriteScopes    []string `json:"write_scopes"`
			ScopeNarrowing string   `json:"scope_narrowing"`
			Active         bool     `json:"active"`
			CreatedAt      string   `json:"created_at"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		PrintJSON(resp)
		return err
	}
	if len(result.Keys) == 0 {
		fmt.Println("No API keys provisioned. Use: ctx keys create <label> --home <scope>")
		return nil
	}
	for _, k := range result.Keys {
		status := "active"
		if !k.Active {
			status = "revoked"
		}
		created := k.CreatedAt
		if len(created) >= 10 {
			created = created[:10]
		}
		write := ""
		if len(k.WriteScopes) > 0 {
			write = fmt.Sprintf("  write=%v", k.WriteScopes)
		}
		if k.ScopeNarrowing == "required" {
			write += "  narrowing=required"
		}
		fmt.Printf("  %s  %s  home=%s%s  [%s]  %s\n", k.ID, k.Label, k.HomeScope, write, status, created)
	}
	return nil
}

func keysDeleteCmd(getClient func() (*Client, error)) *cobra.Command {
	return simpleCmd("delete <id>", nil, "Revoke an API key (soft delete; sets active=false)", "manage", cobra.ExactArgs(1),
		func(args []string) map[string]any {
			return map[string]any{
				"action": "api-key-delete",
				"data":   map[string]any{"id": args[0]},
			}
		}, getClient)
}
