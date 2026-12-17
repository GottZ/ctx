// ctx pack remove — the removal half of the pack lifecycle:
// POST /api/pack/remove.
//
// Removal archives every LIVE block of the named pack_uuid in the named scope
// in one transaction and prints how many it archived. A client block without
// the pack mark, a block of another pack_uuid in the same scope and every block
// of another scope are untouched. `--purge` is the explicit retention flag: it
// deletes only rows that were ALREADY archived before the call (then archives
// the live ones), so purging live blocks deletes nothing live. `--dry-run`
// prints what would be archived / purged and writes nothing.
//
// Exit codes: 0 removed (or dry run answered) · 1 refused or failed.
package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// packRemoveResponse is the remove answer the CLI reads.
type packRemoveResponse struct {
	Success      bool   `json:"success"`
	DryRun       bool   `json:"dry_run"`
	Scope        string `json:"scope"`
	PackUUID     string `json:"pack_uuid"`
	Purge        bool   `json:"purge"`
	WouldArchive int    `json:"would_archive"`
	WouldPurge   int    `json:"would_purge"`
	Archived     int    `json:"archived"`
	Purged       int    `json:"purged"`
}

func packRemoveCmd(getClient func() (*Client, error)) *cobra.Command {
	var (
		packUUID string
		scope    string
		purge    bool
		dryRun   bool
	)
	cmd := &cobra.Command{
		Use:   "remove --pack-uuid <uuid> --scope <scope>",
		Short: "Archive every block of a pack in its scope (optionally purge archived rows)",
		Long: "Archives every live block carrying the named pack_uuid in the named scope,\n" +
			"in one transaction. Blocks without the pack mark, blocks of other packs in\n" +
			"the same scope and every other scope are never touched; the scope and the\n" +
			"pack identity stay, so a later import of the same version reactivates the\n" +
			"archived rows.\n\n" +
			"--purge deletes only rows that were ALREADY archived before the call (a\n" +
			"purge on live blocks archives them and deletes nothing live; a second purge\n" +
			"deletes them). --dry-run prints what would be archived / purged and writes\n" +
			"nothing.\n\n" +
			"Exit codes: 0 removed (or dry run answered) · 1 refused or failed.",
		Example: `  ctx pack remove --pack-uuid 11111111-1111-4111-8111-111111111111 --scope default:pack-infra-runbooks
  ctx pack remove --pack-uuid 11111111-1111-4111-8111-111111111111 --scope default:pack-infra-runbooks --dry-run
  ctx pack remove --pack-uuid 11111111-1111-4111-8111-111111111111 --scope default:pack-infra-runbooks --purge`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return packRemoveRun(cmd, packUUID, scope, purge, dryRun, getClient)
		},
	}
	cmd.Flags().StringVar(&packUUID, "pack-uuid", "", "pack_uuid of the pack to remove (required)")
	cmd.Flags().StringVar(&scope, "scope", "", "tenant-owned scope the pack lives in, \"<tenant-slug>:pack-<name>\" (required; must be writable to this key)")
	cmd.Flags().BoolVar(&purge, "purge", false, "really delete already-archived rows of this pack_uuid in this scope (never live blocks in the same call)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print would_archive / would_purge — writes nothing")
	if err := cmd.MarkFlagRequired("pack-uuid"); err != nil {
		panic(err)
	}
	if err := cmd.MarkFlagRequired("scope"); err != nil {
		panic(err)
	}
	return cmd
}

// packRemoveRun posts the removal request and prints the count. A server
// success:false (or any unexpected body) is mapped through checkEnvelope, so
// the command exits 1 with the server's reason instead of a silent 0.
func packRemoveRun(cmd *cobra.Command, packUUID, scope string, purge, dryRun bool,
	getClient func() (*Client, error),
) error {
	out := cmd.OutOrStdout()
	body := map[string]any{
		"pack_uuid": packUUID,
		"scope":     scope,
		"purge":     purge,
		"dry_run":   dryRun,
	}
	c, err := getClient()
	if err != nil {
		return exitErr(1, "pack remove: %v", err)
	}
	resp, err := c.Post("pack/remove", body)
	if err != nil {
		return exitErr(1, "pack remove: %v", err)
	}
	var res packRemoveResponse
	if err := json.Unmarshal(resp, &res); err != nil || res.PackUUID == "" {
		return packAccessErr(checkEnvelope(resp, envelopeRequired))
	}
	if err := packAccessErr(checkEnvelope(resp, envelopeRequired)); err != nil {
		return err
	}
	if res.DryRun {
		if err := printPackRemoveDryRun(out, res); err != nil {
			return exitErr(1, "pack remove: write summary: %v", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(out, "pack %s in scope %s: %d blocks archived, %d purged\n",
		res.PackUUID, res.Scope, res.Archived, res.Purged); err != nil {
		return exitErr(1, "pack remove: write summary: %v", err)
	}
	return nil
}

func printPackRemoveDryRun(out io.Writer, res packRemoveResponse) error {
	if res.Purge {
		_, err := fmt.Fprintf(out, "dry-run: pack %s in scope %s would archive %d blocks and purge %d already-archived blocks — nothing written\n",
			res.PackUUID, res.Scope, res.WouldArchive, res.WouldPurge)
		return err
	}
	_, err := fmt.Fprintf(out, "dry-run: pack %s in scope %s would archive %d blocks — nothing written\n",
		res.PackUUID, res.Scope, res.WouldArchive)
	return err
}

// packAccessErr maps the route gate's terse 403 ("admin key required") to the
// operator hint: the pack routes need a server-admin or tenant-admin key
// Any other envelope error stays verbatim, as the CLI contract says.
func packAccessErr(err error) error {
	if err != nil && err.Error() == "admin key required" {
		return exitErr(1, "needs an admin or tenant-admin key (the server answered: admin key required)")
	}
	return err
}
