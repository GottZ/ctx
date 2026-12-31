// ctx settings — CLI for the admin-gated /api/settings surface (F2-W7).
//
//	ctx settings              # = list; TTY: table, pipe: raw JSON
//	ctx settings get <key>    # single key + source + recent audit rows
//	ctx settings set <key> <value>   # or: echo '0.7' | ctx settings set <key>
//	ctx settings unset <key>  # drop the override, revert to env/default
//	ctx settings unset <key> --scope <scope>   # the row at another scope of the tenant
//	ctx settings get mcp.instructions --text base   # one text, raw, for diff
//
// Every subcommand parses the response envelope: success:false (422
// validation, 409 mutability, 403 non-admin, 404 unknown key) reaches stderr
// with exit code 1, because settings writes feed scripts and CI gates that
// branch on the exit code. Since T03-13 that is no longer a property of THESE
// commands — checkEnvelope (envelope.go) is the one contract every command
// shares, and the PrintJSON-and-exit-0 trap the header used to warn about is
// gone from the tree.

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

// settingRow mirrors the server's settingView wire shape.
type settingRow struct {
	Key        string `json:"key"`
	EnvVar     string `json:"env_var"`
	Type       string `json:"type"`
	Mutability string `json:"mutability"`
	Value      any    `json:"value"`
	Source     string `json:"source"`
	Default    any    `json:"default"`
	Sensitive  bool   `json:"sensitive"`
	Desc       string `json:"description"`
	// Instructions is the server's comparison of mcp.instructions with the
	// wording ctx ships (#315); nil on every other key.
	Instructions *instructionsRow `json:"instructions"`
	// TenantRows are the rows the tenant keeps on a key of which the strictest
	// row holds for the whole tenant (#597); nil on every other key.
	TenantRows []tenantRow `json:"tenant_rows"`
	// Refused names the rows that do not take effect (#750): value and source
	// are then not what the settings hold.
	Refused *struct {
		Scopes []string `json:"scopes"`
	} `json:"refused"`
}

// tenantRow mirrors the server's tenantRowView.
type tenantRow struct {
	Scope    string `json:"scope"`
	Value    any    `json:"value"`
	InEffect bool   `json:"in_effect"`
}

// tenantRowLines are the lines of `settings get` (TTY) for the tenant's rows,
// and for the scopes whose row does not take effect, which are not among them.
func tenantRowLines(s settingRow) []string {
	var out []string
	if len(s.TenantRows) > 0 {
		out = append(out, "  tenant rows (the strictest holds for the whole tenant; --scope addresses one):")
		for _, r := range s.TenantRows {
			line := fmt.Sprintf("    %s = %s", r.Scope, renderCell(r.Value))
			if r.InEffect {
				line += "  (in effect)"
			}
			out = append(out, line)
		}
	}
	if s.Refused != nil && len(s.Refused.Scopes) > 0 {
		out = append(out, "  refused:    the row at "+strings.Join(s.Refused.Scopes, ", ")+" does not take effect; value and source are not what the settings hold")
	}
	return out
}

// shippedRow mirrors config.ShippedInstructions on the wire.
type shippedRow struct {
	ID    int    `json:"id"`
	Since string `json:"since"`
	Text  string `json:"text"`
}

// instructionsRow mirrors the server's mcpInstructionsView.
type instructionsRow struct {
	State            string       `json:"state"`
	Custom           bool         `json:"custom"`
	Matches          int          `json:"matches"`
	Current          shippedRow   `json:"current"`
	Base             *shippedRow  `json:"base"`
	ChangedSinceBase bool         `json:"changed_since_base"`
	History          []shippedRow `json:"history"`
}

// instructionsText picks one text of mcp.instructions for --text: "value"
// (the configured text), "current" (the wording this release ships), "base"
// (the shipped wording a custom text was based on) or a history id. Printed
// raw, so two calls feed diff directly.
func instructionsText(s settingRow, which string) (string, error) {
	in := s.Instructions
	if in == nil {
		return "", fmt.Errorf("--text applies to mcp.instructions only")
	}
	switch which {
	case "value":
		v, _ := s.Value.(string)
		return v, nil
	case "current":
		return in.Current.Text, nil
	case "base":
		if in.Base == nil {
			return "", fmt.Errorf("no base: the configured text is not a custom text written through the settings API")
		}
		return in.Base.Text, nil
	}
	for _, h := range in.History {
		if fmt.Sprint(h.ID) == which {
			return h.Text, nil
		}
	}
	return "", fmt.Errorf("--text takes value, current, base or a shipped id (1..%d), not %q", len(in.History), which)
}

// instructionsCell is the table cell of mcp.instructions: its state, not the
// text — a prose value of up to 2,048 characters (with line breaks) would set
// the width of the whole VALUE column. `settings get` shows the text. While
// mcp.instructions_enabled is off the cell says so first: the text it names
// is the one that would be sent, not one that is.
func instructionsCell(s settingRow) string {
	in := s.Instructions
	var text string
	switch {
	case !in.Custom:
		text = fmt.Sprintf("shipped #%d", in.Current.ID)
	case in.Base != nil && in.ChangedSinceBase:
		text = fmt.Sprintf("own text, based on #%d; ctx ships #%d", in.Base.ID, in.Current.ID)
	default:
		v, _ := s.Value.(string)
		text = fmt.Sprintf("own text, %d characters", len([]rune(v)))
	}
	if in.State == instructionsOff {
		return "(off, sends nothing; " + text + ")"
	}
	return "(" + text + ")"
}

// instructionsOff is the state the settings API reports while
// mcp.instructions_enabled is false (config.MCPInstructionsOff on the server).
const instructionsOff = "off"

// printInstructions renders the comparison block of `settings get` (TTY).
func printInstructions(in *instructionsRow) {
	fmt.Printf("  sending:    %s\n", in.State)
	fmt.Printf("  shipped:    #%d (since %s)\n", in.Current.ID, in.Current.Since)
	switch {
	case !in.Custom:
		fmt.Printf("  text:       the shipped wording (configured text equals #%d; follows every update)\n", in.Matches)
	case in.Base == nil:
		fmt.Printf("  text:       custom; the shipped wording it was based on is unknown (not written through the settings API)\n")
	default:
		fmt.Printf("  text:       custom, based on shipped #%d (since %s)\n", in.Base.ID, in.Base.Since)
	}
	if in.ChangedSinceBase {
		fmt.Printf("  note:       ctx has changed its shipped wording since your text was written (#%d -> #%d);\n", in.Base.ID, in.Current.ID)
		fmt.Printf("              compare with --text base / --text current / --text value, then edit yours or unset it\n")
	}
	ids := make([]string, 0, len(in.History))
	for _, h := range in.History {
		ids = append(ids, fmt.Sprintf("#%d %s", h.ID, h.Since))
	}
	fmt.Printf("  history:    %s (--text <id> prints one)\n", strings.Join(ids, ", "))
}

// settingAuditRow mirrors store.SettingAudit on the wire.
type settingAuditRow struct {
	Action     string          `json:"action"`
	OldValue   json.RawMessage `json:"old_value"`
	NewValue   json.RawMessage `json:"new_value"`
	ActorLabel *string         `json:"actor_label"`
	Via        string          `json:"via"`
	CreatedAt  string          `json:"created_at"`
}

// toJSONValue wraps a CLI argument as the PUT body value: literal JSON
// scalars (numbers, true/false, quoted strings) pass through, everything
// else becomes a JSON string. The server normalizes to the registry type
// either way — this only decides how the raw text is transported.
func toJSONValue(raw string) json.RawMessage {
	t := strings.TrimSpace(raw)
	if json.Valid([]byte(t)) {
		var probe any
		if err := json.Unmarshal([]byte(t), &probe); err == nil {
			switch probe.(type) {
			case float64, bool, string:
				return json.RawMessage(t)
			}
		}
	}
	quoted, _ := json.Marshal(raw)
	return quoted
}

func settingsCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "settings",
		Aliases: []string{"cfg"},
		Short:   "Runtime settings overrides (admin key required)",
		Long: "List and edit the context_settings runtime override layer.\n" +
			"All subcommands need an ADMIN key (reads included) — non-admin keys get 403.",
		Example: `  ctx settings                       # table (TTY) or JSON (pipe)
  ctx settings get rerank.blend_weight
  ctx settings set rerank.blend_weight 0.7
  echo '0.7' | ctx settings set rerank.blend_weight
  ctx settings unset rerank.blend_weight
  ctx settings unset query.rate_limit_write --scope acme:side   # tenant owner or server admin`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSettingsList(getClient)
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List every settings key with value, source and mutability",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSettingsList(getClient)
		},
	})
	// rowQuery is the ?scope= of a call with --scope, and the confirm of an
	// unset (the one of a set goes in its body). The flag is sent when it was
	// given: an empty one (an unset variable in a script) is the server's to
	// refuse and not the caller's own row.
	rowQuery := func(cmd *cobra.Command, confirmRemoval bool) string {
		q := url.Values{}
		if f := cmd.Flags().Lookup("scope"); f.Changed {
			q.Set("scope", f.Value.String())
		}
		if confirmRemoval {
			q.Set("confirm_sensitivity_downgrade", "true")
		}
		if len(q) == 0 {
			return ""
		}
		return "?" + q.Encode()
	}
	addScope := func(cmd *cobra.Command) {
		cmd.Flags().String("scope", "",
			"The row at this scope of the tenant instead of the key's own level (tenant owner or server admin; "+
				"query.rate_limit_write, pool.scope_sensitivity_floor, pool.llm_audit_min_sensitivity, archive.opt_out)")
	}
	var text string
	getCmd := &cobra.Command{
		Use:   "get <key>",
		Short: "Show one key with source and recent audit entries",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSettingsGet(getClient, args[0], rowQuery(cmd, false), text)
		},
	}
	getCmd.Flags().StringVar(&text, "text", "",
		"mcp.instructions only: print one text raw — value, current, base or a shipped id")
	addScope(getCmd)
	cmd.AddCommand(getCmd)
	var confirmDowngrade bool
	setCmd := &cobra.Command{
		Use:   "set <key> [value]",
		Short: "Set a runtime override (value as argument or via stdin)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			value := ""
			if len(args) == 2 {
				value = args[1]
			} else if stdin, ok := ReadStdin(); ok {
				value = stdin
			}
			if value == "" {
				return fmt.Errorf("usage: ctx settings set <key> <value>  (or pipe the value via stdin)")
			}
			return runSettingsSet(getClient, args[0], rowQuery(cmd, false), value, confirmDowngrade)
		},
	}
	setCmd.Flags().BoolVar(&confirmDowngrade, "confirm-sensitivity-downgrade", false,
		"Confirm LOWERING a guarded sensitivity (pool.scope_sensitivity_floor for any scope, pool.llm_audit_min_sensitivity, pool.default_*_sensitivity)")
	addScope(setCmd)
	cmd.AddCommand(setCmd)
	var confirmRemoval bool
	unsetCmd := &cobra.Command{
		Use:   "unset <key>",
		Short: "Remove the override — the key reverts to env/default",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSettingsUnset(getClient, args[0], rowQuery(cmd, confirmRemoval))
		},
	}
	unsetCmd.Flags().BoolVar(&confirmRemoval, "confirm-sensitivity-downgrade", false,
		"Confirm removing a row that LOWERS a guarded sensitivity (pool.scope_sensitivity_floor, pool.llm_audit_min_sensitivity, pool.default_*_sensitivity)")
	addScope(unsetCmd)
	cmd.AddCommand(unsetCmd)
	return cmd
}

func runSettingsList(getClient func() (*Client, error)) error {
	c, err := getClient()
	if err != nil {
		return err
	}
	resp, _, err := c.Do(http.MethodGet, "/api/settings", nil)
	if err != nil {
		return err
	}
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}
	return renderOrJSON(resp, func(resp []byte) error {
		var payload struct {
			Settings []settingRow `json:"settings"`
		}
		if err := json.Unmarshal(resp, &payload); err != nil {
			PrintJSON(resp)
			return err
		}
		printSettingsTable(payload.Settings)
		return nil
	})
}

// printSettingsTable renders the TTY view: overrides first matters less than
// scanability, so the rows keep registry order (stable, grouped by prefix).
func printSettingsTable(rows []settingRow) {
	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "KEY\tVALUE\tSOURCE\tMUTABILITY")
	for _, r := range rows {
		cell := renderCell(r.Value)
		if r.Instructions != nil {
			cell = instructionsCell(r)
		}
		_, _ = fmt.Fprintf(w, "%s\t%v\t%s\t%s\n", r.Key, cell, r.Source, r.Mutability)
	}
	_ = w.Flush()
}

// renderCell flattens one value for the table; slices join with commas, a map
// (a scope floor) is its JSON.
func renderCell(v any) string {
	if list, ok := v.([]any); ok {
		parts := make([]string, 0, len(list))
		for _, item := range list {
			parts = append(parts, fmt.Sprintf("%v", item))
		}
		return strings.Join(parts, ",")
	}
	if m, ok := v.(map[string]any); ok {
		if b, err := json.Marshal(m); err == nil {
			return string(b)
		}
	}
	return fmt.Sprintf("%v", v)
}

func runSettingsGet(getClient func() (*Client, error), key, query, text string) error {
	c, err := getClient()
	if err != nil {
		return err
	}
	resp, _, err := c.Do(http.MethodGet, "/api/settings/"+key+query, nil)
	if err != nil {
		return err
	}
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}
	if text != "" {
		var payload struct {
			Setting settingRow `json:"setting"`
		}
		if err := json.Unmarshal(resp, &payload); err != nil {
			return err
		}
		out, err := instructionsText(payload.Setting, text)
		if err != nil {
			return err
		}
		fmt.Println(out)
		return nil
	}
	return renderOrJSON(resp, func(resp []byte) error {
		var payload struct {
			Setting settingRow        `json:"setting"`
			Audit   []settingAuditRow `json:"audit"`
		}
		if err := json.Unmarshal(resp, &payload); err != nil {
			PrintJSON(resp)
			return err
		}
		s := payload.Setting
		fmt.Printf("%s\n", s.Key)
		if s.Desc != "" {
			fmt.Printf("  %s\n", s.Desc)
		}
		fmt.Printf("  value:      %v\n", renderCell(s.Value))
		fmt.Printf("  source:     %s\n", s.Source)
		fmt.Printf("  default:    %v\n", renderCell(s.Default))
		fmt.Printf("  type:       %s\n", s.Type)
		fmt.Printf("  mutability: %s\n", s.Mutability)
		if s.EnvVar != "" {
			fmt.Printf("  env var:    %s\n", s.EnvVar)
		}
		if s.Sensitive {
			fmt.Printf("  sensitive:  true (values masked everywhere)\n")
		}
		if s.Instructions != nil {
			printInstructions(s.Instructions)
		}
		for _, line := range tenantRowLines(s) {
			fmt.Println(line)
		}
		if len(payload.Audit) > 0 {
			fmt.Println("  audit:")
			for _, a := range payload.Audit {
				actor := "(sql)"
				if a.ActorLabel != nil {
					actor = *a.ActorLabel
				}
				detail := ""
				if a.Action == "set" {
					detail = fmt.Sprintf(" %s → %s", compactRaw(a.OldValue), compactRaw(a.NewValue))
				}
				fmt.Printf("    %s  %s%s  by %s (%s)\n", a.CreatedAt, a.Action, detail, actor, a.Via)
			}
		}
		return nil
	})
}

// compactRaw renders an audit JSONB value; NULL (create/unset side) as "∅".
func compactRaw(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return "∅"
	}
	return string(raw)
}

func runSettingsSet(getClient func() (*Client, error), key, query, value string, confirmDowngrade bool) error {
	c, err := getClient()
	if err != nil {
		return err
	}
	body := map[string]any{"value": toJSONValue(value)}
	if confirmDowngrade {
		body["confirm_sensitivity_downgrade"] = true
	}
	resp, _, err := c.Do(http.MethodPut, "/api/settings/"+key+query, body)
	if err != nil {
		return err
	}
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}
	return renderOrJSON(resp, func(resp []byte) error {
		var payload struct {
			Key      string `json:"key"`
			Value    any    `json:"value"`
			Source   string `json:"source"`
			Previous struct {
				Value  any    `json:"value"`
				Source string `json:"source"`
			} `json:"previous"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(resp, &payload); err != nil {
			PrintJSON(resp)
			return err
		}
		fmt.Printf("%s = %v (%s; was %v from %s)\n",
			payload.Key, renderCell(payload.Value), payload.Source,
			renderCell(payload.Previous.Value), payload.Previous.Source)
		for _, warn := range payload.Warnings {
			Errorf("warning: %s", warn)
		}
		return nil
	})
}

func runSettingsUnset(getClient func() (*Client, error), key, query string) error {
	c, err := getClient()
	if err != nil {
		return err
	}
	resp, _, err := c.Do(http.MethodDelete, "/api/settings/"+key+query, nil)
	if err != nil {
		return err
	}
	if err := checkEnvelope(resp, envelopeRequired); err != nil {
		return err
	}
	return renderOrJSON(resp, func(resp []byte) error {
		var payload struct {
			Key      string   `json:"key"`
			Value    any      `json:"value"`
			Source   string   `json:"source"`
			Warnings []string `json:"warnings"`
		}
		if err := json.Unmarshal(resp, &payload); err != nil {
			PrintJSON(resp)
			return err
		}
		fmt.Printf("%s reverted to %v (%s)\n", payload.Key, renderCell(payload.Value), payload.Source)
		for _, warn := range payload.Warnings {
			Errorf("warning: %s", warn)
		}
		return nil
	})
}
