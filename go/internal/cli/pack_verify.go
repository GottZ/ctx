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
	"strings"

	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/spf13/cobra"
)

// packCmd groups the ctx-pack commands.
func packCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pack",
		Short: "ctx-pack/1: export a scope as a pack directory, check a pack directory",
		Long: "A pack is a directory: pack.json, one Markdown file per block under\n" +
			"blocks/<id>.md, and optionally links.jsonl. It travels through git and\n" +
			"diffs as one file per changed block. `ctx pack export` writes the blocks\n" +
			"of one scope as such a directory; `ctx pack verify` checks a directory\n" +
			"against the format without contacting a daemon.",
	}
	cmd.AddCommand(packVerifyCmd())
	cmd.AddCommand(packExportCmd(getClient))
	return cmd
}

func packVerifyCmd() *cobra.Command {
	var maxFileBytes int64
	cmd := &cobra.Command{
		Use:   "verify <dir>",
		Short: "Check a ctx-pack/1 directory offline (hashes, frontmatter, links)",
		Long: "Reads pack.json, every block file and links.jsonl and checks them against\n" +
			"each other and against the format: the manifest hash, every file hash, the\n" +
			"strict flat frontmatter and its fields, and each block's level against the\n" +
			"pack's ceiling.\n" +
			"Entries at the top level whose name starts with a dot (.git, .gitignore)\n" +
			"are not part of the pack and are not read. Findings go to stderr, the\n" +
			"summary to stdout.\n\n" +
			"The format has no cap on the number of blocks or links. pack.json and\n" +
			"links.jsonl are read as streams; --max-file-bytes bounds how much of any\n" +
			"one file this run reads, for a pack from a stranger.\n\n" +
			"Exit codes: 0 consistent · 1 usage or unreadable directory · 2 findings.",
		Example: `  ctx pack verify ./infra-runbooks
  ctx pack verify ./infra-runbooks 2>/dev/null && echo pack is consistent
  ctx pack verify --max-file-bytes 10485760 ./from-a-stranger`,
		Args: cobra.ExactArgs(1),
		// A verifier is read by scripts and by people comparing findings: the
		// finding list is the output, a usage block after it is noise.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if maxFileBytes < 0 {
				return exitErr(1, "pack verify: --max-file-bytes is %d, want 0 (no bound) or more", maxFileBytes)
			}
			dir := args[0]
			info, err := os.Stat(dir)
			if err != nil {
				return exitErr(1, "pack verify: %s", packLine(err.Error()))
			}
			if !info.IsDir() {
				return exitErr(1, "pack verify: %s is not a directory", packLine(dir))
			}
			// Through an os.Root: no path the pack names, and no link placed
			// in it while the check runs, leads a read out of the directory.
			root, err := os.OpenRoot(dir)
			if err != nil {
				return exitErr(1, "pack verify: %s", packLine(err.Error()))
			}
			rep, err := packfmt.Verify(root.FS(), packfmt.Limits{FileBytes: maxFileBytes})
			if closeErr := root.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return exitErr(1, "pack verify: %s", packLine(err.Error()))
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
			if rep.SignatureUnchecked {
				summary += " (signature present, not checked by this version)"
			}
			if !rep.OK() {
				return exitErr(2, "%s", summary)
			}
			if _, writeErr := fmt.Fprintln(cmd.OutOrStdout(), summary); writeErr != nil {
				return exitErr(1, "pack verify: write summary: %v", writeErr)
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&maxFileBytes, "max-file-bytes", 0,
		"read at most this many bytes of any one file of the pack (0 = no bound)")
	return cmd
}

// packLine makes text from a pack safe to print as one line of a report: the
// terminal filter, a line break or tab shown as a space so one finding cannot
// pose as two, and no bidi override or isolate (U+202A–U+202E, U+2066–U+2069),
// which would reorder what the reader sees of the line.
func packLine(s string) string {
	var b strings.Builder
	for _, r := range sanitizeTerminal(s) {
		switch {
		case r == '\n' || r == '\t':
			b.WriteByte(' ')
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
