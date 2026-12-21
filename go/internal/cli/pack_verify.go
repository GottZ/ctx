// ctx pack verify — the offline half of ctx-pack/1: it reads a pack directory
// and answers whether it is a consistent pack. No daemon, no key, no network:
// a reviewer can run it against a directory they were handed.
//
// Exit codes (the format is the contract, so a verifier must be scriptable):
//
//	0 = consistent      1 = usage/unreadable directory      2 = findings
package cli

import (
	"fmt"
	"os"

	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/spf13/cobra"
)

// packCmd groups the ctx-pack commands.
func packCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pack",
		Short: "ctx-pack/1: check a pack directory",
		Long: "A pack is a directory: pack.json, one Markdown file per block under\n" +
			"blocks/<id>.md, and optionally links.jsonl. It travels through git and\n" +
			"diffs as one file per changed block. `ctx pack verify` checks a directory\n" +
			"against the format without contacting a daemon.",
	}
	cmd.AddCommand(packVerifyCmd())
	return cmd
}

func packVerifyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "verify <dir>",
		Short: "Check a ctx-pack/1 directory offline (hashes, frontmatter, caps, links)",
		Long: "Reads pack.json, every block file and links.jsonl and checks them against\n" +
			"each other and against the format: the manifest hash, every file hash, the\n" +
			"strict flat frontmatter, the store's own size caps, each block's level\n" +
			"against the pack's ceiling, and that no two blocks share (category, title).\n" +
			"Entries at the top level whose name starts with a dot (.git, .gitignore)\n" +
			"are not part of the pack and are not read. Findings go to stderr, the\n" +
			"summary to stdout.\n\n" +
			"Exit codes: 0 consistent · 1 usage or unreadable directory · 2 findings.",
		Example: `  ctx pack verify ./infra-runbooks
  ctx pack verify ./infra-runbooks 2>/dev/null && echo pack is consistent`,
		Args: cobra.ExactArgs(1),
		// A verifier is read by scripts and by people comparing findings: the
		// finding list is the output, a usage block after it is noise.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := args[0]
			info, err := os.Stat(dir)
			if err != nil {
				return exitErr(1, "pack verify: %v", err)
			}
			if !info.IsDir() {
				return exitErr(1, "pack verify: %s is not a directory", dir)
			}
			rep, err := packfmt.Verify(os.DirFS(dir))
			if err != nil {
				return exitErr(1, "pack verify: %v", err)
			}
			// Names, paths and details come from the pack, which may be a
			// stranger's: nothing of it reaches the terminal unfiltered.
			errOut := cmd.ErrOrStderr()
			for _, f := range rep.Findings {
				if _, writeErr := fmt.Fprintln(errOut, "  "+packLine(f.String())); writeErr != nil {
					return exitErr(1, "pack verify: write report: %v", writeErr)
				}
			}
			summary := fmt.Sprintf("pack %s v%d: %d blocks, %d links, %d findings",
				packLine(rep.Name), rep.Version, rep.Blocks, rep.Links, len(rep.Findings))
			if !rep.OK() {
				return exitErr(2, "%s", summary)
			}
			if rep.SignatureUnchecked {
				summary += " (signature present, not checked by this version)"
			}
			if _, writeErr := fmt.Fprintln(cmd.OutOrStdout(), summary); writeErr != nil {
				return exitErr(1, "pack verify: write summary: %v", writeErr)
			}
			return nil
		},
	}
}

// packLine makes text from a pack safe to print as one line of a report: the
// terminal filter, and a line break or tab shown as a space so one finding
// cannot pose as two.
func packLine(s string) string {
	out := []rune(sanitizeTerminal(s))
	for i, r := range out {
		if r == '\n' || r == '\t' {
			out[i] = ' '
		}
	}
	return string(out)
}
