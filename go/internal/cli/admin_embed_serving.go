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
// manage embed-migration-serving (issue #669): it names a registered,
// calibrated model the serving one while the store holds no vector — a new
// installation on another model than qwen3-embedding-8b — so the guard and
// every other decision on an absolute cosine take that model's values from
// the first vector on. A store with vectors is refused: its serving model
// moves with a confirm or a rollback.
func embedMigrationServingCmd(getClient func() (*Client, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "serving <model>",
		Short: "Name the serving embedding model of a store that holds no vector yet (a new installation)",
		Long: "Name a registered model with a calibration the serving one, before the store holds any vector: from then on the\n" +
			"duplicate guard and every other decision on an absolute cosine use its values, and backend and vector writes are held\n" +
			"to it. Refused while any vector or centroid is stored, while a re-embed migration is active or names another model,\n" +
			"while another model serves, for a model without a calibration (calibrate it first), and while an enabled embed row\n" +
			"embeds with another model; every enabled row that embeds with it embeds one fixed text first. The answer shows the\n" +
			"thresholds that decide while it serves. Run it again to see them: for a model that serves already nothing is probed,\n" +
			"locked or written. Refused as well while an environment variable sets query.semantic_floor or recall_check.epsilon.",
		Example: `  ctx admin embed-migration register harrier-oss-v1-0.6b --family harrier --native-dims 1024 --stored-dims 1024 ...
  ctx admin embed-migration calibrate harrier-oss-v1-0.6b --file harrier-calibration.json
  ctx admin embed-migration serving harrier-oss-v1-0.6b`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := emPost(getClient, "serving", map[string]any{"model_key": args[0]})
			if err != nil {
				return err
			}
			return renderOrJSON(resp, func(resp []byte) error {
				return renderEmbedServing(os.Stdout, resp)
			})
		},
	}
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
		Probed []string `json:"probed_backends"`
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
	switch {
	case !r.Changed:
	case len(r.Probed) > 0:
		fmt.Fprintf(&b, "probed: %s (each answered a fixed text with the register row's length)\n", sanitizeTerminal(strings.Join(r.Probed, ", ")))
	default:
		b.WriteString("probed: none — no enabled row embeds with it yet; every embed call holds its answer against the register row's length\n")
	}
	_, err := io.WriteString(out, b.String())
	return err
}
