// ctx admin embed-migration — CLI for the re-embed migration control surface
// (Evokoa-Clean-Room design/04 §7 W04-7). A thin transport over the admin-gated
// /api/manage embed-migration-* family: this file builds requests and renders
// compact output; ALL policy/mechanics live server-side (embedmigration.* +
// events.*EmbedMigration). Every subcommand parses the response envelope so a
// fail-closed refusal (403 non-admin, 409 active-migration, a model-guard pause,
// the disk pre-flight) reaches stderr with exit 1 — the settings/backends CLI
// discipline, not PrintJSON-and-exit-0.
package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

// adminCmd is the operator namespace. It carries the embed-migration surface
// (server-admin) and the embed backfill's memo release (tenant-admin capable);
// it is a parent so future operator tools (schema, corpus maintenance) attach
// without a new top-level command each.
func adminCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "admin",
		Short: "Operator tools (admin key required)",
		Long:  "Operator-level controls: the embed migration acts across the whole process (server-admin), the embed\nbackfill release within the key's tenant (tenant-admin) or every tenant (server-admin).",
	}
	cmd.AddCommand(embedMigrationCmd(getClient))
	cmd.AddCommand(embedBackfillCmd(getClient))
	return cmd
}

// embedBackfillCmd is the regular embed backfill's operator surface. Its
// release verb is tenant-admin capable: the server binds it to the blocks of
// the key's own tenant (a server-admin key reaches every tenant's).
func embedBackfillCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "embed-backfill",
		Short: "Steer the regular embed backfill (its failure memos)",
	}
	cmd.AddCommand(embedBackfillReleaseCmd(getClient))
	return cmd
}

// embedBackfillReleaseCmd is `ctx admin embed-backfill release` over
// `manage embed-backfill-release` (issue #236): without --confirm a dry run
// that counts, with --confirm N the release of one page bound to that count.
func embedBackfillReleaseCmd(getClient func() (*Client, error)) *cobra.Command {
	var block, class, asOf string
	var limit int
	var confirm int64 = -1
	cmd := &cobra.Command{
		Use:   "release",
		Short: "Drop backfill failure memos so the backfill takes the blocks again (dry run without --confirm)",
		Long: "Drop the regular backfill memos of one block (--block) or of one failure class (--class wire|oversize)\n" +
			"in the key's range, so the next backfill pick embeds those blocks when they fit now and parks them again after one\n" +
			"attempt when they do not — after raising embed_backfill.max_tokens, moving to an embed backend with a larger context,\n" +
			"or the end of a backend outage. Without --confirm it only counts; --confirm and --as-of take the count and the time it\n" +
			"printed and release one page (--limit, at most 1000) of the memos that were there then. A re-embed migration's own\n" +
			"memos and caller_timeout memos are never touched. A tenant-admin key releases an oversize memo again whose block\n" +
			"was parked again only after embed_backfill.release_hold (doubling with each such park); a server-admin key is not held.",
		Example: `  ctx admin embed-backfill release --class oversize
  ctx admin embed-backfill release --class oversize --confirm 42 --as-of 2026-11-24T05:00:00.123456Z
  ctx admin embed-backfill release --block 01a2...`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}
			data := map[string]any{}
			if block != "" {
				data["block_id"] = block
			}
			if class != "" {
				data["class"] = class
			}
			// A limit the caller gave travels as given, so the server answers
			// a negative one with its refusal instead of the CLI dropping it
			// and the server paging by its maximum (issue #536).
			if cmd.Flags().Changed("limit") {
				data["limit"] = limit
			}
			if confirm >= 0 {
				data["confirm_memos"] = confirm
			}
			if asOf != "" {
				data["as_of"] = asOf
			}
			resp, _, err := c.Do(http.MethodPost, "/api/manage", map[string]any{"action": "embed-backfill-release", "data": data})
			if err != nil {
				return err
			}
			var r struct {
				DryRun       bool   `json:"dry_run"`
				Counted      int64  `json:"counted"`
				Released     int64  `json:"released"`
				Remaining    int64  `json:"remaining"`
				ConfirmMemos int64  `json:"confirm_memos"`
				AsOf         string `json:"as_of"`
				Held         int64  `json:"held"`
				HeldUntil    string `json:"held_until"`
			}
			_ = json.Unmarshal(resp, &r)
			if err := checkEnvelope(resp, envelopeRequired); err != nil {
				// A refused confirm carries the fresh count to confirm instead.
				var refused struct {
					Counted *int64 `json:"counted"`
				}
				if json.Unmarshal(resp, &refused) == nil && refused.Counted != nil {
					return fmt.Errorf("%w (counted now: %d)", err, *refused.Counted)
				}
				return err
			}
			return renderOrJSON(resp, func([]byte) error {
				if r.Held > 0 {
					fmt.Printf("%d memo(s) held: released before and parked again, releasable again from %s\n", r.Held, r.HeldUntil)
				}
				if r.DryRun {
					fmt.Printf("%d memo(s) in range; release them with --confirm %d --as-of %s\n", r.Counted, r.ConfirmMemos, r.AsOf)
					return nil
				}
				fmt.Printf("released %d memo(s), %d remaining\n", r.Released, r.Remaining)
				if r.Remaining > 0 {
					fmt.Printf("next page: --confirm %d --as-of %s\n", r.ConfirmMemos, r.AsOf)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&block, "block", "", "the block whose memo to release")
	cmd.Flags().StringVar(&class, "class", "", "the failure class to release: wire or oversize")
	cmd.Flags().IntVar(&limit, "limit", 0, "page size (default and maximum 1000)")
	cmd.Flags().Int64Var(&confirm, "confirm", -1, "the count of the dry run (or the remaining count of the page before)")
	cmd.Flags().StringVar(&asOf, "as-of", "", "the as_of the dry run printed (required with --confirm)")
	return cmd
}

func embedMigrationCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "embed-migration",
		Aliases: []string{"reembed"},
		Short:   "Drive the re-embed migration statemachine",
		Long: "Control the corpus embedding-space migration: create → (running/verifying) →\n" +
			"confirm → cleanup, with pause/resume/abort/rollback/purge. Status is arithmetic\n" +
			"(no count(*) on the corpus); verify_report + block-IDs are admin-only.",
		Example: `  ctx admin embed-migration create --from qwen3-embedding-8b --to qwen3-next --backend llama-embed-next
  ctx admin embed-migration status
  ctx admin embed-migration status --exact
  ctx admin embed-migration pause
  ctx admin embed-migration confirm
  ctx admin embed-migration rollback --reason "recall regression on large stratum"
  ctx admin embed-migration rollback --id 01a283ca-0000-7000-8000-000000000000 --reason "recall regression"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runEmbedMigrationStatus(getClient, "", false, false)
		},
	}
	cmd.AddCommand(embedMigrationCreateCmd(getClient))
	cmd.AddCommand(embedMigrationStatusCmd(getClient))
	cmd.AddCommand(embedMigrationTransitionCmd(getClient, "pause", "Pause the running migration (running→paused)"))
	cmd.AddCommand(embedMigrationTransitionCmd(getClient, "resume", "Start/resume the migration (pending, paused or verifying → running)"))
	cmd.AddCommand(embedMigrationReasonCmd(getClient, "abort", "Abort the active migration (reason required)"))
	cmd.AddCommand(embedMigrationTransitionCmd(getClient, "confirm", "Confirm the verified migration — run the cutover"))
	cmd.AddCommand(embedMigrationReasonCmd(getClient, "rollback", "Roll back a done migration (reason required; needs the _old anchor)"))
	cmd.AddCommand(embedMigrationTransitionCmd(getClient, "cleanup", "Drop the _old rollback anchor of a done migration"))
	cmd.AddCommand(embedMigrationTransitionCmd(getClient, "purge", "Null leftover embedding_next data (only when no migration is active)"))
	cmd.AddCommand(embedMigrationFailuresCmd(getClient))
	cmd.AddCommand(embedMigrationRegisterCmd(getClient))
	cmd.AddCommand(embedMigrationModelsCmd(getClient))
	cmd.AddCommand(embedMigrationQueryPrefixCmd(getClient))
	cmd.AddCommand(embedMigrationCalibrateCmd(getClient))
	cmd.AddCommand(embedMigrationServingCmd(getClient))
	return cmd
}

// embedMigrationQueryPrefixCmd is `ctx admin embed-migration query-prefix
// <model>` over manage embed-migration-query-prefix: the query prefix of a
// registered model that no row serves yet (before the cutover). --builtin
// sets it back to ctx's built-in prefix; --query-prefix ” sends no prefix.
func embedMigrationQueryPrefixCmd(getClient func() (*Client, error)) *cobra.Command {
	var prefix string
	var builtin bool
	cmd := &cobra.Command{
		Use:   "query-prefix <model>",
		Short: "Change the query prefix of a registered model no row serves yet (before the cutover)",
		Long: "Change only the query side of a registered model while no backend row serves it under embed or dream-embed:\n" +
			"its stored documents do not depend on the query prefix, and the embed cache keys on the prefix text. The document\n" +
			"prefix is never changed. Give --query-prefix (empty: no prefix) or --builtin (ctx's built-in prefix).",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if builtin == cmd.Flags().Changed("query-prefix") {
				return fmt.Errorf("give exactly one of --query-prefix and --builtin")
			}
			var value any
			if !builtin {
				value = prefix
			}
			resp, err := emPost(getClient, "query-prefix", map[string]any{"model_key": args[0], "query_prefix": value})
			if err != nil {
				return err
			}
			return renderOrJSON(resp, func(resp []byte) error {
				var r struct {
					Model struct {
						ModelKey    string  `json:"model_key"`
						QueryPrefix *string `json:"query_prefix"`
					} `json:"model"`
					Warnings []string `json:"warnings"`
				}
				if err := json.Unmarshal(resp, &r); err != nil {
					PrintJSON(resp)
					return nil //nolint:nilerr // raw already printed
				}
				fmt.Printf("%s query prefix: %s\n", sanitizeTerminal(r.Model.ModelKey), quotedPrefix(r.Model.QueryPrefix))
				for _, w := range r.Warnings {
					fmt.Printf("warning: %s\n", w)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&prefix, "query-prefix", "", "the new query prefix, byte for byte (empty: no prefix)")
	cmd.Flags().BoolVar(&builtin, "builtin", false, "set the query prefix back to ctx's built-in one")
	return cmd
}

// embedMigrationRegisterCmd is `ctx admin embed-migration register <model>`
// over manage embed-migration-register: one row of the embedding model
// register (context_embed_models) with the instruction prefixes the model is
// used with (migration 200). A prefix flag that is not given leaves the
// column NULL — ctx's built-in prefix of that side; given empty, the side
// gets no prefix. The text goes out byte for byte: a newline belongs in the
// argument itself ($'…' in bash and zsh), a typed backslash-n stays two
// characters.
func embedMigrationRegisterCmd(getClient func() (*Client, error)) *cobra.Command {
	var family, quantization, notes, queryPrefix, documentPrefix string
	var nativeDims, storedDims int
	var matryoshka bool
	cmd := &cobra.Command{
		Use:   "register <model>",
		Short: "Register an embedding model with its instruction prefixes (or correct a registered model's quantization and notes)",
		Long: "Register an embedding model in context_embed_models: the model string the backends send, its dimensions and\n" +
			"the instruction prefixes ctx puts in front of a search query and of a document before they are embedded.\n" +
			"Without --query-prefix / --document-prefix that side keeps ctx's built-in prefix; an empty value sends the text\n" +
			"without a prefix. A registered model's identity is never changed: its prefixes are part of its vector space. Prefixes for\n" +
			"a model an embed row already serves are refused — its stored vectors were made with the built-in ones.\n" +
			"Named with its identity as registered (family, dimensions, --matryoshka, prefixes), a registered model gets the\n" +
			"--quantization and --notes given written instead: they describe the model, ctx reads neither.",
		Example: `  ctx admin embed-migration register harrier-oss-v1-0.6b --family harrier --native-dims 1024 --stored-dims 1024 \
      --quantization Q8_0 \
      --query-prefix $'Instruct: Given a web search query, retrieve relevant passages that answer the query\nQuery: ' \
      --document-prefix ''
  ctx admin embed-migration register qwen3-embedding-8b --family qwen3-embedding --native-dims 4096 --stored-dims 1024 \
      --matryoshka --quantization Q8_0`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data := map[string]any{
				"model_key": args[0], "family": family,
				"native_dims": nativeDims, "stored_dims": storedDims, "matryoshka": matryoshka,
			}
			if cmd.Flags().Changed("quantization") {
				data["quantization"] = quantization
			}
			if cmd.Flags().Changed("notes") {
				data["notes"] = notes
			}
			if cmd.Flags().Changed("query-prefix") {
				data["query_prefix"] = queryPrefix
			}
			if cmd.Flags().Changed("document-prefix") {
				data["document_prefix"] = documentPrefix
			}
			resp, err := emPost(getClient, "register", data)
			if err != nil {
				return err
			}
			return renderOrJSON(resp, func(resp []byte) error {
				var r struct {
					Model struct {
						ModelKey       string  `json:"model_key"`
						QueryPrefix    *string `json:"query_prefix"`
						DocumentPrefix *string `json:"document_prefix"`
						Quantization   *string `json:"quantization"`
					} `json:"model"`
					Corrected bool     `json:"corrected"`
					Warnings  []string `json:"warnings"`
				}
				if err := json.Unmarshal(resp, &r); err != nil {
					PrintJSON(resp)
					return nil //nolint:nilerr // raw already printed
				}
				verb := "registered"
				if r.Corrected {
					verb = "corrected"
				}
				fmt.Printf("%s %s\n  query prefix:    %s\n  document prefix: %s\n", verb,
					sanitizeTerminal(r.Model.ModelKey), quotedPrefix(r.Model.QueryPrefix), quotedPrefix(r.Model.DocumentPrefix))
				if r.Model.Quantization != nil {
					fmt.Printf("  quantization:    %s\n", sanitizeTerminal(*r.Model.Quantization))
				}
				for _, w := range r.Warnings {
					fmt.Printf("warning: %s\n", w)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&family, "family", "", "model family, e.g. harrier or qwen3-embedding (required)")
	cmd.Flags().IntVar(&nativeDims, "native-dims", 0, "the model's native vector length (required)")
	cmd.Flags().IntVar(&storedDims, "stored-dims", 0, "the stored vector length, at most native-dims (1024 for ctx's vector column)")
	cmd.Flags().BoolVar(&matryoshka, "matryoshka", false, "the stored length is a Matryoshka cut of the native one")
	cmd.Flags().StringVar(&quantization, "quantization", "", "serving quantization, e.g. Q8_0")
	cmd.Flags().StringVar(&notes, "notes", "", "free text for the operator")
	cmd.Flags().StringVar(&queryPrefix, "query-prefix", "", "prefix of a search query (not given: built-in; empty: none)")
	cmd.Flags().StringVar(&documentPrefix, "document-prefix", "", "prefix of a document (not given: built-in; empty: none)")
	return cmd
}

// quotedPrefix renders a register prefix: Go-quoted, so a newline shows as
// \n and an empty prefix as "", or (built-in) for NULL.
func quotedPrefix(p *string) string {
	if p == nil {
		return "(built-in)"
	}
	return fmt.Sprintf("%q", *p)
}

// embedMigrationModelsCmd is `ctx admin embed-migration models` over manage
// embed-migration-models: the register with the prefixes each model embeds
// under, the rows that name it, and the models rows name without a register
// row (they embed with the built-in prefixes).
func embedMigrationModelsCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "models",
		Short: "List the embedding model register: prefixes and the backend rows that name each model",
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := emPost(getClient, "models", nil)
			if err != nil {
				return err
			}
			return renderOrJSON(resp, func(resp []byte) error {
				return renderEmbedModels(os.Stdout, resp)
			})
		},
	}
}

// renderEmbedModels is the terminal form of embed-migration-models.
func renderEmbedModels(out io.Writer, resp []byte) error {
	var payload struct {
		Models []struct {
			ModelKey       string   `json:"model_key"`
			Family         string   `json:"family"`
			NativeDims     int      `json:"native_dims"`
			StoredDims     int      `json:"stored_dims"`
			QueryPrefix    *string  `json:"query_prefix"`
			DocumentPrefix *string  `json:"document_prefix"`
			UsedBy         []string `json:"used_by"`
		} `json:"models"`
		Unregistered []struct {
			Model  string   `json:"model"`
			UsedBy []string `json:"used_by"`
		} `json:"unregistered_in_use"`
	}
	if err := json.Unmarshal(resp, &payload); err != nil {
		_, _ = out.Write(resp)
		return err
	}
	used := func(xs []string) string {
		if len(xs) == 0 {
			return "-"
		}
		return sanitizeTerminal(strings.Join(xs, ", "))
	}
	w := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "MODEL\tFAMILY\tDIMS\tQUERY PREFIX\tDOCUMENT PREFIX\tUSED BY")
	for _, m := range payload.Models {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%d/%d\t%s\t%s\t%s\n", sanitizeTerminal(m.ModelKey), sanitizeTerminal(m.Family),
			m.StoredDims, m.NativeDims, quotedPrefix(m.QueryPrefix), quotedPrefix(m.DocumentPrefix), used(m.UsedBy))
	}
	_ = w.Flush()
	if len(payload.Unregistered) > 0 {
		_, _ = fmt.Fprintln(out, "\nNamed by backend rows without a register row (embedded with the built-in prefixes):")
		w = tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
		for _, u := range payload.Unregistered {
			_, _ = fmt.Fprintf(w, "  %s\t%s\n", sanitizeTerminal(u.Model), used(u.UsedBy))
		}
		_ = w.Flush()
	}
	return nil
}

// emPost posts an embed-migration-<action> to /api/manage and returns the parsed
// envelope error (nil on success) plus the raw body for rendering.
func emPost(getClient func() (*Client, error), action string, data map[string]any) ([]byte, error) {
	c, err := getClient()
	if err != nil {
		return nil, err
	}
	body := map[string]any{"action": "embed-migration-" + action}
	if data != nil {
		body["data"] = data
	}
	resp, _, err := c.Do(http.MethodPost, "/api/manage", body)
	if err != nil {
		return nil, err
	}
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return resp, err
	}
	return resp, nil
}

func embedMigrationCreateCmd(getClient func() (*Client, error)) *cobra.Command {
	var from, to, backend string
	var reuse, sameWeights bool
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a migration (validates models/backend + real disk pre-flight)",
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := emPost(getClient, "create", map[string]any{
				"from_model": from, "to_model": to, "to_backend": backend, "reuse_existing": reuse,
				"same_weights": sameWeights,
			})
			if err != nil {
				return err
			}
			var r struct {
				ID             string             `json:"id"`
				GatewayAliases []gatewayAliasView `json:"gateway_aliases"`
			}
			_ = json.Unmarshal(resp, &r)
			fmt.Printf("migration created: %s\n", r.ID)
			printGatewayAliases(os.Stdout, r.GatewayAliases)
			return nil
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "from_model (must be registered in context_embed_models)")
	cmd.Flags().StringVar(&to, "to", "", "to_model (must be registered)")
	cmd.Flags().StringVar(&backend, "backend", "", "to_backend name (local or lan, global-scoped, model_map embed_next→to_model)")
	cmd.Flags().BoolVar(&reuse, "reuse-existing", false, "reuse leftover embedding_next from a prior ABORTED migration (model must match)")
	cmd.Flags().BoolVar(&sameWeights, "same-weights", false, sameWeightsFlagHelp)
	return cmd
}

// sameWeightsFlagHelp is the help of create's and confirm's --same-weights.
const sameWeightsFlagHelp = "to_model is from_model's weights under a new name (other prefixes): the endpoint probe requires one model under both names instead of refusing it"

func embedMigrationStatusCmd(getClient func() (*Client, error)) *cobra.Command {
	var exact, probe bool
	var id string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the active (or --id) migration: counts + arithmetic pending",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runEmbedMigrationStatus(getClient, id, exact, probe)
		},
	}
	cmd.Flags().BoolVar(&exact, "exact", false, "additionally compute the EXACT index count (a scan — use sparingly)")
	cmd.Flags().BoolVar(&probe, "probe", false, "also run the endpoint probe on the target (three embed calls there; create and confirm run it anyway)")
	cmd.Flags().StringVar(&id, "id", "", "target a specific migration id (default: the active one)")
	return cmd
}

func runEmbedMigrationStatus(getClient func() (*Client, error), id string, exact, probe bool) error {
	data := map[string]any{}
	if exact {
		data["exact"] = true
	}
	if probe {
		data["probe"] = true
	}
	if len(data) == 0 {
		data = nil
	}
	c, err := getClient()
	if err != nil {
		return err
	}
	body := map[string]any{"action": "embed-migration-status"}
	if data != nil {
		body["data"] = data
	}
	if id != "" {
		body["id"] = id
	}
	resp, _, err := c.Do(http.MethodPost, "/api/manage", body)
	if err != nil {
		return err
	}
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}
	return renderOrJSON(resp, renderEmbedMigrationStatus)
}

// renderEmbedMigrationStatus is the terminal view of embed-migration-status.
func renderEmbedMigrationStatus(resp []byte) error {
	var payload struct {
		Migration *struct {
			ID                string             `json:"id"`
			Status            string             `json:"status"`
			FromModel         string             `json:"from_model"`
			ToModel           string             `json:"to_model"`
			ToBackend         string             `json:"to_backend"`
			TotalBlocks       int64              `json:"total_blocks"`
			MigratedCount     int64              `json:"migrated_count"`
			FailedCount       int64              `json:"failed_count"`
			SkippedCount      int64              `json:"skipped_count"`
			Pending           int64              `json:"pending"`
			PendingExact      *int64             `json:"pending_exact"`
			InfinityMigration int64              `json:"infinity_migration"`
			InfinityBackfill  int64              `json:"infinity_backfill"`
			HasVerifyReport   bool               `json:"has_verify_report"`
			LastError         *string            `json:"last_error"`
			GatewayAliases    []gatewayAliasView `json:"gateway_aliases"`
			// The endpoint probe of status --probe (data.probe).
			EndpointProbe *struct {
				Verdict string `json:"verdict"`
				Warning string `json:"warning"`
			} `json:"endpoint_probe"`
			// The probe of every row that can supply the migration's
			// vectors, to_backend first.
			EndpointProbes []struct {
				Target  string `json:"target_backend"`
				Verdict string `json:"verdict"`
				Warning string `json:"warning"`
			} `json:"endpoint_probes"`
			EndpointProbeError *string `json:"endpoint_probe_error"`
		} `json:"migration"`
	}
	if err := json.Unmarshal(resp, &payload); err != nil {
		PrintJSON(resp)
		return nil //nolint:nilerr // raw already printed
	}
	if payload.Migration == nil {
		fmt.Println("No active migration.")
		return nil
	}
	m := payload.Migration
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "id:\t%s\n", sanitizeTerminal(m.ID))
	_, _ = fmt.Fprintf(w, "status:\t%s\n", sanitizeTerminal(m.Status))
	_, _ = fmt.Fprintf(w, "models:\t%s → %s (backend %s)\n", sanitizeTerminal(m.FromModel), sanitizeTerminal(m.ToModel), sanitizeTerminal(m.ToBackend))
	_, _ = fmt.Fprintf(w, "total:\t%d\n", m.TotalBlocks)
	_, _ = fmt.Fprintf(w, "migrated:\t%d\n", m.MigratedCount)
	_, _ = fmt.Fprintf(w, "failed:\t%d\n", m.FailedCount)
	_, _ = fmt.Fprintf(w, "skipped:\t%d\n", m.SkippedCount)
	_, _ = fmt.Fprintf(w, "pending (arith):\t%d\n", m.Pending)
	if m.PendingExact != nil {
		_, _ = fmt.Fprintf(w, "pending (exact):\t%d\n", *m.PendingExact)
	}
	_, _ = fmt.Fprintf(w, "parked ∞ (migration):\t%d\n", m.InfinityMigration)
	_, _ = fmt.Fprintf(w, "parked ∞ (backfill):\t%d\n", m.InfinityBackfill)
	_, _ = fmt.Fprintf(w, "verify_report:\t%v\n", m.HasVerifyReport)
	if m.LastError != nil && *m.LastError != "" {
		_, _ = fmt.Fprintf(w, "last_error:\t%s\n", sanitizeTerminal(*m.LastError))
	}
	for _, p := range m.EndpointProbes {
		row := sanitizeTerminal(p.Target)
		_, _ = fmt.Fprintf(w, "endpoint_probe %s:\t%s\n", row, sanitizeTerminal(p.Verdict))
		if p.Warning != "" {
			_, _ = fmt.Fprintf(w, "endpoint_probe %s warning:\t%s\n", row, sanitizeTerminal(p.Warning))
		}
	}
	if p := m.EndpointProbe; p != nil && len(m.EndpointProbes) == 0 {
		_, _ = fmt.Fprintf(w, "endpoint_probe:\t%s\n", sanitizeTerminal(p.Verdict))
		if p.Warning != "" {
			_, _ = fmt.Fprintf(w, "endpoint_probe warning:\t%s\n", sanitizeTerminal(p.Warning))
		}
	}
	if m.EndpointProbeError != nil {
		_, _ = fmt.Fprintf(w, "endpoint_probe_error:\t%s\n", sanitizeTerminal(*m.EndpointProbeError))
	}
	_ = w.Flush()
	printGatewayAliases(os.Stdout, m.GatewayAliases)
	return nil
}

// embedMigrationTransitionCmd builds a reason-less action command (pause/resume/
// confirm/cleanup/purge). Confirm renders the cutover numbers.
func embedMigrationTransitionCmd(getClient func() (*Client, error), action, short string) *cobra.Command {
	var id string
	var sameWeights, gatewayConsumers, tenantRows bool
	cmd := &cobra.Command{
		Use:   action,
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}
			body := map[string]any{"action": "embed-migration-" + action}
			if id != "" {
				body["id"] = id
			}
			data := map[string]any{}
			if sameWeights {
				data["same_weights"] = true
			}
			if gatewayConsumers {
				data["confirm_gateway_consumers"] = true
			}
			if tenantRows {
				data["confirm_tenant_embed_rows"] = true
			}
			if len(data) > 0 {
				body["data"] = data
			}
			resp, _, err := c.Do(http.MethodPost, "/api/manage", body)
			if err != nil {
				return err
			}
			if err := checkEnvelope(resp, envelopeRequired); err != nil {
				return err
			}
			if action == "confirm" {
				return renderConfirm(resp)
			}
			return renderOrJSON(resp, func(resp []byte) error {
				fmt.Printf("%s: ok\n", action)
				return nil
			})
		},
	}
	if action != "purge" {
		cmd.Flags().StringVar(&id, "id", "", idFlagHelp(action))
	}
	if action == "confirm" {
		cmd.Flags().BoolVar(&sameWeights, "same-weights", false, sameWeightsFlagHelp)
		cmd.Flags().BoolVar(&gatewayConsumers, "confirm-gateway-consumers", false,
			"the consumers of the model API's embedding aliases on a moved role know their alias serves the new space after the cutover")
		cmd.Flags().BoolVar(&tenantRows, "confirm-tenant-embed-rows", false,
			"the enabled tenant embed rows on another model may keep embedding their tenant's queries and blocks with it after the cutover")
	}
	return cmd
}

// gatewayAliasView is one entry of gateway_aliases (create, status, confirm).
type gatewayAliasView struct {
	Scope     string `json:"scope"`
	Alias     string `json:"alias"`
	Role      string `json:"role"`
	Enabled   bool   `json:"enabled"`
	Calls30d  int64  `json:"calls_30d"`
	Consumers []struct {
		Label      string `json:"label"`
		Calls30d   int64  `json:"calls_30d"`
		LastCallAt string `json:"last_call_at"`
	} `json:"consumers"`
}

// printGatewayAliases renders gateway_aliases as lines: alias, scope, role,
// and each consumer's calls of the last 30 days.
func printGatewayAliases(out io.Writer, aliases []gatewayAliasView) {
	for _, a := range aliases {
		state := "enabled"
		if !a.Enabled {
			state = "disabled"
		}
		var cs []string
		for _, c := range a.Consumers {
			cs = append(cs, fmt.Sprintf("%s %d (last call in the hour of %s)", c.Label, c.Calls30d, c.LastCallAt))
		}
		used := "no calls in 30 days"
		if len(cs) > 0 {
			used = strings.Join(cs, ", ")
		}
		_, _ = fmt.Fprintln(out, sanitizeTerminal(fmt.Sprintf("gateway alias %s (%s, role %s, %s): %s", a.Alias, a.Scope, a.Role, state, used)))
	}
}

func renderConfirm(resp []byte) error {
	return renderOrJSON(resp, renderConfirmTable)
}

// renderConfirmTable is the terminal view of embed-migration-confirm; model and
// backend names pass sanitizeTerminal.
func renderConfirmTable(resp []byte) error {
	var r struct {
		ID                   string             `json:"id"`
		FromModel            string             `json:"from_model"`
		ToModel              string             `json:"to_model"`
		VisibilityLoss       int64              `json:"visibility_loss"`
		PostWatermarkPending int64              `json:"post_watermark_pending"`
		SweepCleared         int64              `json:"sweep_cleared"`
		MemosCopied          int64              `json:"memos_copied"`
		FlippedBackends      []string           `json:"flipped_backends"`
		GatewayAliases       []gatewayAliasView `json:"gateway_aliases"`
		TenantEmbedRows      []string           `json:"tenant_embed_rows"`
		Warnings             []string           `json:"warnings"`
		CentroidsCleared     int64              `json:"centroids_cleared"`
		NextSteps            []string           `json:"next_steps"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		PrintJSON(resp)
		return nil //nolint:nilerr // raw response already printed above
	}
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "cutover done:\t%s (%s → %s)\n", sanitizeTerminal(r.ID), sanitizeTerminal(r.FromModel), sanitizeTerminal(r.ToModel))
	_, _ = fmt.Fprintf(w, "visibility_loss:\t%d\n", r.VisibilityLoss)
	_, _ = fmt.Fprintf(w, "post_watermark_pending:\t%d\n", r.PostWatermarkPending)
	_, _ = fmt.Fprintf(w, "sweep_cleared:\t%d\n", r.SweepCleared)
	_, _ = fmt.Fprintf(w, "memos_copied:\t%d\n", r.MemosCopied)
	_, _ = fmt.Fprintf(w, "centroids_cleared:\t%d\n", r.CentroidsCleared)
	_, _ = fmt.Fprintf(w, "flipped_backends:\t%s\n", sanitizeTerminal("["+strings.Join(r.FlippedBackends, " ")+"]"))
	if len(r.TenantEmbedRows) > 0 {
		_, _ = fmt.Fprintf(w, "tenant_embed_rows:\t%s\n", sanitizeTerminal(strings.Join(r.TenantEmbedRows, ", ")))
	}
	_ = w.Flush()
	printGatewayAliases(os.Stdout, r.GatewayAliases)
	for _, warning := range r.Warnings {
		_, _ = fmt.Fprintf(os.Stdout, "warning: %s\n", sanitizeTerminal(warning))
	}
	for _, step := range r.NextSteps {
		_, _ = fmt.Fprintf(os.Stdout, "next: %s\n", sanitizeTerminal(step))
	}
	return nil
}

// renderAbort is the terminal view of embed-migration-abort: what the abort of
// the store's first migration cleared (issue #653), per model, what it did
// not get to, and its warnings.
func renderAbort(resp []byte) error {
	var r struct {
		UncheckedCleared int64            `json:"unchecked_cleared"`
		ClearedModels    map[string]int64 `json:"unchecked_cleared_models"`
		UncheckedLeft    int64            `json:"unchecked_left"`
		Warnings         []string         `json:"warnings"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		PrintJSON(resp)
		return nil //nolint:nilerr // raw response already printed above
	}
	fmt.Println("abort: ok")
	if r.UncheckedCleared > 0 {
		fmt.Printf("unchecked_cleared: %d (vectors of another model than from_model; the backfill embeds their blocks again)\n", r.UncheckedCleared)
		for _, model := range slices.Sorted(maps.Keys(r.ClearedModels)) {
			fmt.Printf("  %s: %d\n", sanitizeTerminal(model), r.ClearedModels[model])
		}
	}
	if r.UncheckedLeft > 0 {
		fmt.Printf("unchecked_left: %d\n", r.UncheckedLeft)
	}
	for _, warning := range r.Warnings {
		fmt.Printf("warning: %s\n", sanitizeTerminal(warning))
	}
	return nil
}

// embedMigrationReasonCmd builds a reason-carrying action (abort/rollback) — the
// mandatory reason is a --reason flag surfaced to the server (empty → the
// mechanics refuse verbatim).
func embedMigrationReasonCmd(getClient func() (*Client, error), action, short string) *cobra.Command {
	var reason, id string
	cmd := &cobra.Command{
		Use:   action,
		Short: short,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := getClient()
			if err != nil {
				return err
			}
			body := map[string]any{
				"action": "embed-migration-" + action,
				"data":   map[string]any{"reason": reason},
			}
			if id != "" {
				body["id"] = id
			}
			if action == "abort" {
				// The abort of a store's first migration may clear vectors
				// for minutes, and runs to its end without its client.
				c = c.withTimeout(purgeCallBudget)
			}
			resp, _, err := c.Do(http.MethodPost, "/api/manage", body)
			if err != nil {
				return err
			}
			if err := checkEnvelope(resp, envelopeRequired); err != nil {
				return err
			}
			if action == "rollback" {
				return renderConfirm(resp) // same shape family (from/to/sweep/flipped)
			}
			return renderOrJSON(resp, renderAbort)
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "operator reason (mandatory)")
	cmd.Flags().StringVar(&id, "id", "", idFlagHelp(action))
	return cmd
}

// idFlagHelp is the help of an action's --id: rollback and cleanup act on a
// confirmed migration and take the newest confirmed one when no migration is
// active (issue #666, point 2); the confirm's and the rollback's answer print
// the id.
func idFlagHelp(action string) string {
	if action == "rollback" || action == "cleanup" {
		return "target migration id (default: the active one, else the newest confirmed one — the confirm printed its id)"
	}
	return "target migration id (default: the active one)"
}

func embedMigrationFailuresCmd(getClient func() (*Client, error)) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "failures",
		Short: "List context_embed_failures memos (admin-only; last_error is normalized)",
		RunE: func(cmd *cobra.Command, args []string) error {
			data := map[string]any{}
			if limit > 0 {
				data["limit"] = limit
			}
			if len(data) == 0 {
				data = nil
			}
			resp, err := emPost(getClient, "failures", data)
			if err != nil {
				return err
			}
			return renderOrJSON(resp, func(resp []byte) error {
				var payload struct {
					Failures []struct {
						BlockID       string `json:"block_id"`
						Attempts      int    `json:"attempts"`
						LastClass     string `json:"last_class"`
						NextAttemptAt string `json:"next_attempt_at"`
						LastError     string `json:"last_error"`
					} `json:"failures"`
				}
				if err := json.Unmarshal(resp, &payload); err != nil {
					PrintJSON(resp)
					return nil //nolint:nilerr // raw already printed
				}
				if len(payload.Failures) == 0 {
					fmt.Println("No embed failures.")
					return nil
				}
				w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(w, "BLOCK\tATTEMPTS\tCLASS\tNEXT_ATTEMPT\tLAST_ERROR")
				for _, f := range payload.Failures {
					_, _ = fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\n", f.BlockID, f.Attempts, f.LastClass, f.NextAttemptAt, f.LastError)
				}
				_ = w.Flush()
				return nil
			})
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "max rows (default 50, max 500)")
	return cmd
}
