package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

// embedMigrationServingCmd is `ctx admin embed-migration serving <model>` over
// manage embed-migration-serving (issues #669 and #702): it names a
// registered, calibrated model the serving one while the store holds no
// vector — a new installation on another model than qwen3-embedding-8b — or
// while every stored vector carries the model's label, so the guard and
// every other decision on an absolute cosine take that model's values. A
// store with a vector of another model or without a label is refused: its
// serving model moves with a confirm or a rollback. Vectors that tenants' own
// embed rows wrote under another model stay with --confirm-tenant-embed-rows
// (issue #706).
func embedMigrationServingCmd(getClient func() (*Client, error)) *cobra.Command {
	var tenantRows bool
	cmd := &cobra.Command{
		Use:   "serving <model>",
		Short: "Name the serving embedding model of a store whose vectors are all of it, or that holds none yet (a new installation)",
		Long: "Name a registered model with a calibration the serving one, before the store holds any vector or while every stored\n" +
			"vector carries the model's label: from then on the duplicate guard and every other decision on an absolute cosine use\n" +
			"its values, and backend and vector writes are held to it. Refused while a vector of another model or without a label is\n" +
			"stored (one that an enabled embed row of the block's own tenant wrote stays with --confirm-tenant-embed-rows), while\n" +
			"embedding_next or embedding_old holds one, while a re-embed migration is active or names another model, while another\n" +
			"model serves, for a model without a calibration (calibrate it first), while an enabled embed row embeds with another\n" +
			"model, while an environment variable sets query.semantic_floor or recall_check.epsilon on this ctxd or on another one\n" +
			"connected to the database, and beside a ctxd of an older release. Every enabled row that embeds with the model embeds\n" +
			"one fixed text first. The check reads every block that holds a vector while block writes wait. The centroids of the\n" +
			"cluster arm are deleted; the next overview rebuild of each tenant builds them again. The answer shows the thresholds\n" +
			"that decide while the model serves, and what the guard decided before with the values then in effect (kept as it is).\n" +
			"Run it again to see the thresholds: for a model that serves already nothing is probed, locked or written.",
		Example: `  ctx admin embed-migration register harrier-oss-v1-0.6b --family harrier --native-dims 1024 --stored-dims 1024 ...
  ctx admin embed-migration calibrate harrier-oss-v1-0.6b --file harrier-calibration.json
  ctx admin embed-migration serving harrier-oss-v1-0.6b`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data := map[string]any{"model_key": args[0]}
			if tenantRows {
				data["confirm_tenant_embed_rows"] = true
			}
			resp, err := emPost(getClient, "serving", data)
			if err != nil {
				return err
			}
			return renderOrJSON(resp, func(resp []byte) error {
				return renderEmbedServing(os.Stdout, resp)
			})
		},
	}
	cmd.Flags().BoolVar(&tenantRows, "confirm-tenant-embed-rows", false,
		"vectors of another model that tenants' own embed rows wrote may stay; the guard leaves those blocks unchecked")
	return cmd
}

// renderEmbedServing shows the answer of embed-migration-serving: the model,
// the guard thresholds of its calibration, the type and settings rows whose
// own cosine counts or does not count while it serves, and the rows probed.
func renderEmbedServing(out io.Writer, resp []byte) error {
	type thresholds struct {
		Duplicate *float64 `json:"threshold_duplicate"`
		Review    *float64 `json:"threshold_review"`
	}
	var r struct {
		Model       string `json:"model"`
		Changed     bool   `json:"changed"`
		Calibration *struct {
			Guard *struct {
				thresholds
				Types map[string]thresholds `json:"types"`
			} `json:"guard"`
			Source string `json:"source"`
		} `json:"calibration"`
		Unreadable string `json:"calibration_unreadable"`
		Types      []struct {
			Scope string `json:"scope"`
			Name  string `json:"name"`
			thresholds
			WrittenUnder string `json:"written_under"`
			Applies      bool   `json:"applies"`
		} `json:"type_thresholds"`
		Settings []struct {
			Key          string `json:"key"`
			Scope        string `json:"scope"`
			WrittenUnder string `json:"written_under"`
			Applies      bool   `json:"applies"`
		} `json:"cosine_settings"`
		Probed  []string `json:"probed_backends"`
		Vectors int64    `json:"stored_vectors"`
		Tenants []struct {
			Scope   string `json:"scope"`
			Model   string `json:"model"`
			Vectors int64  `json:"vectors"`
		} `json:"tenant_vectors"`
		NextSteps []string `json:"next_steps"`
		Kept    struct {
			ArchivedDups int64 `json:"archived_dups"`
			Flagged      int64 `json:"flagged"`
		} `json:"guard_decisions_kept"`
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		PrintJSON(resp)
		return err
	}
	num := func(v *float64) string {
		if v == nil {
			return "(model default)"
		}
		return fmt.Sprintf("%g", *v)
	}
	under := func(m string) string {
		if m == "" {
			return "written while no model was named"
		}
		return "written under " + sanitizeTerminal(m)
	}
	var b strings.Builder
	verb := "named now"
	if !r.Changed {
		verb = "served already, nothing written"
	}
	fmt.Fprintf(&b, "serving model: %s (%s)\n", sanitizeTerminal(r.Model), verb)
	if c := r.Calibration; c != nil && c.Guard != nil {
		fmt.Fprintf(&b, "guard thresholds while it serves (its calibration): duplicate %s, review %s\n", num(c.Guard.Duplicate), num(c.Guard.Review))
		names := make([]string, 0, len(c.Guard.Types))
		for n := range c.Guard.Types {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			t := c.Guard.Types[n]
			fmt.Fprintf(&b, "  %s: duplicate %s, review %s\n", sanitizeTerminal(n), num(t.Duplicate), num(t.Review))
		}
		if c.Source != "" {
			fmt.Fprintf(&b, "  source: %s\n", sanitizeTerminal(c.Source))
		}
	} else {
		b.WriteString("no calibration that reads: the guard decides nothing while it serves; write one (ctx admin embed-migration calibrate)\n")
		if r.Unreadable != "" {
			fmt.Fprintf(&b, "  %s\n", sanitizeTerminal(r.Unreadable))
		}
	}
	for _, applies := range []bool{true, false} {
		head := "type rows whose own thresholds count while it serves:"
		if !applies {
			head = "type rows whose own thresholds do not count while it serves (the calibration's values apply to them):"
		}
		first := true
		for _, t := range r.Types {
			if t.Applies != applies {
				continue
			}
			if first {
				b.WriteString(head + "\n")
				first = false
			}
			fmt.Fprintf(&b, "  %s/%s: duplicate %s, review %s (%s)\n", sanitizeTerminal(t.Scope), sanitizeTerminal(t.Name),
				num(t.Duplicate), num(t.Review), under(t.WrittenUnder))
		}
	}
	first := true
	for _, s := range r.Settings {
		if s.Applies {
			continue
		}
		if first {
			b.WriteString("cosine-scale settings that do not count while it serves (the key falls back to the next scope's row written under it, else to its environment value or default; write it again with ctx settings set):\n")
			first = false
		}
		fmt.Fprintf(&b, "  %s@%s (%s)\n", sanitizeTerminal(s.Key), sanitizeTerminal(s.Scope), under(s.WrittenUnder))
	}
	if r.Changed {
		renderServingKept(&b, r.Vectors, r.Kept.ArchivedDups, r.Kept.Flagged)
	}
	for _, t := range r.Tenants {
		fmt.Fprintf(&b, "stored vectors of %s in %s: %d, written by the tenant's own row; the guard leaves their blocks unchecked (ctx guard stats, pending_other_model)\n",
			sanitizeTerminal(t.Model), sanitizeTerminal(t.Scope), t.Vectors)
	}
	switch {
	case !r.Changed:
	case len(r.Probed) > 0:
		fmt.Fprintf(&b, "probed: %s (each answered a fixed text with the register row's length)\n", sanitizeTerminal(strings.Join(r.Probed, ", ")))
	default:
		b.WriteString("probed: none — no enabled row embeds with it yet; every embed call holds its answer against the register row's length\n")
	}
	for _, step := range r.NextSteps {
		fmt.Fprintf(&b, "next: %s\n", sanitizeTerminal(step))
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// renderServingKept shows what a naming that wrote found and kept (issue
// #702): the vectors of the model in the serving column, and what the guard
// decided before with the values then in effect.
func renderServingKept(b *strings.Builder, vectors, archivedDups, flagged int64) {
	if vectors > 0 {
		fmt.Fprintf(b, "stored vectors: %d of the model (the naming moves none of them)\n", vectors)
	}
	if archivedDups > 0 || flagged > 0 {
		fmt.Fprintf(b, "decided by the guard before the naming, with the values then in effect, and kept as decided: %d archived as duplicates, "+
			"%d flagged for review (ctx guard list) — the naming decides none of them again\n", archivedDups, flagged)
	}
}
