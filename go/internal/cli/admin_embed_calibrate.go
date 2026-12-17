package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

// maxCalibrationFileBytes bounds the calibration file: a few hundred bytes
// for a model with a handful of per-type entries.
const maxCalibrationFileBytes = 1 << 20

// embedMigrationCalibrateCmd is `ctx admin embed-migration calibrate <model>`
// over manage embed-migration-calibrate (migration 202): with --file it
// writes the cosine values measured for a registered model — the duplicate
// guard's thresholds, the model's default and per type — and without it shows
// the stored ones and whether the model serves. Every decision ctx takes on an
// absolute cosine reads the serving model's values, and a confirm onto a model
// without them is refused.
func embedMigrationCalibrateCmd(getClient func() (*Client, error)) *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "calibrate <model>",
		Short: "Write (--file) or show the cosine values measured for a registered embedding model",
		Long: "The duplicate guard's thresholds are cosines of one model's space. A model's calibration holds them:\n" +
			"{\"guard\": {\"threshold_duplicate\": d, \"threshold_review\": r, \"types\": {\"<type>\": {...}}}, \"source\": \"...\"},\n" +
			"thresholds in (0, 1], review at most duplicate; a type entry may give one of the two. The serving model's values\n" +
			"decide from the guard's next batch on; a confirm onto a model without them is refused. --file - reads stdin.\n" +
			"Unknown keys are refused (a misspelt one would drop its value without a word).",
		Example: `  ctx admin embed-migration calibrate harrier-oss-v1-0.6b --file harrier-calibration.json
  ctx admin embed-migration calibrate harrier-oss-v1-0.6b`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data := map[string]any{"model_key": args[0]}
			if cmd.Flags().Changed("file") {
				raw, err := readCalibrationFile(file)
				if err != nil {
					return err
				}
				data["calibration"] = raw
			}
			resp, err := emPost(getClient, "calibrate", data)
			if err != nil {
				return err
			}
			return renderOrJSON(resp, func(resp []byte) error {
				return renderEmbedCalibration(os.Stdout, resp)
			})
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "the calibration as a JSON object (- reads stdin); without it the stored one is shown")
	return cmd
}

// readCalibrationFile reads the calibration and checks that it is one JSON
// object before anything is sent; the server validates the values.
func readCalibrationFile(path string) (json.RawMessage, error) {
	var r io.Reader = os.Stdin
	if path != "-" {
		f, err := os.Open(path) //nolint:gosec // the operator names the file
		if err != nil {
			return nil, fmt.Errorf("calibration file: %w", err)
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxCalibrationFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("calibration file: %w", err)
	}
	if len(raw) > maxCalibrationFileBytes {
		return nil, fmt.Errorf("calibration file: larger than %d bytes", maxCalibrationFileBytes)
	}
	raw = bytes.TrimSpace(raw)
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("calibration file: not a JSON object: %w", err)
	}
	if obj == nil { // the literal null: decodes into no map, writes nothing
		return nil, fmt.Errorf("calibration file: not a JSON object: null")
	}
	return raw, nil
}

// renderEmbedCalibration shows a model's calibration on a terminal.
func renderEmbedCalibration(out io.Writer, resp []byte) error {
	type thresholds struct {
		Duplicate *float64 `json:"threshold_duplicate"`
		Review    *float64 `json:"threshold_review"`
	}
	var r struct {
		Written bool `json:"written"`
		Model   struct {
			ModelKey    string `json:"model_key"`
			Serving     *bool  `json:"serving"`
			Calibration *struct {
				Guard *struct {
					thresholds
					Types map[string]thresholds `json:"types"`
				} `json:"guard"`
				Source string `json:"source"`
			} `json:"calibration"`
		} `json:"model"`
		Warnings []string `json:"warnings"`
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
	var b strings.Builder
	b.WriteString(sanitizeTerminal(r.Model.ModelKey))
	if r.Model.Serving != nil && *r.Model.Serving {
		b.WriteString(" (serving)")
	}
	if r.Written {
		b.WriteString(" — calibration written")
	}
	b.WriteString("\n")
	// The server's warnings (a type name no row registers) — issue #651,
	// point 16: the answer carried them, the terminal dropped them.
	defer func() {
		for _, w := range r.Warnings {
			_, _ = fmt.Fprintf(out, "warning: %s\n", sanitizeTerminal(w))
		}
	}()
	c := r.Model.Calibration
	if c == nil || c.Guard == nil {
		b.WriteString("  no calibration: a confirm onto this model is refused; as the serving model it decides nothing\n")
		_, err := io.WriteString(out, b.String())
		return err
	}
	fmt.Fprintf(&b, "  guard: duplicate %s, review %s\n", num(c.Guard.Duplicate), num(c.Guard.Review))
	names := make([]string, 0, len(c.Guard.Types))
	for n := range c.Guard.Types {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t := c.Guard.Types[n]
		fmt.Fprintf(&b, "    %s: duplicate %s, review %s\n", sanitizeTerminal(n), num(t.Duplicate), num(t.Review))
	}
	if c.Source != "" {
		fmt.Fprintf(&b, "  source: %s\n", sanitizeTerminal(c.Source))
	}
	_, err := io.WriteString(out, b.String())
	return err
}
