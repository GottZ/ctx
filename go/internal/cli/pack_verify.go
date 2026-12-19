// ctx pack verify — the offline half of ctx-pack/1: it reads a pack directory
// and answers whether export and import would agree about it. No daemon, no
// key, no network: this is the one command in the pack family that a reviewer
// can run against a directory they were handed.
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

// packCmd groups the ctx-pack commands. verify is offline; export and import
// (later waves) reach a daemon through the shared client.
func packCmd(getClient func() (*Client, error)) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pack",
		Short: "ctx-pack/1: verify, export and import packs",
		Long: "A pack is a directory — pack.json plus blocks/NNNN-<id>.md — that travels\n" +
			"through git and renders as a website. This command family owns the format;\n" +
			"`ctx pack verify` checks a directory against it without contacting a daemon,\n" +
			"`ctx pack export` writes one scope out through fail-closed gates, and\n" +
			"`ctx pack import` drives the server's window protocol.",
	}
	cmd.AddCommand(packVerifyCmd())
	cmd.AddCommand(packExportCmd(getClient))
	cmd.AddCommand(packImportCmd(getClient))
	cmd.AddCommand(packRemoveCmd(getClient))
	return cmd
}

func packVerifyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "verify <dir>",
		Short: "Check a ctx-pack/1 directory offline (hashes, frontmatter, caps)",
		Long: "Reads pack.json and every block file and checks them against each other and\n" +
			"against the format: file hashes, the manifest root hash, the strict flat\n" +
			"frontmatter, the store's own size caps, and that no two blocks share\n" +
			"(category, title) — the import writes one scope, so such a pair would\n" +
			"silently overwrite one of them. Findings go to stderr, the summary to stdout.\n\n" +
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
			errOut := cmd.ErrOrStderr()
			for _, f := range rep.Findings {
				if _, writeErr := fmt.Fprintln(errOut, "  "+f.String()); writeErr != nil {
					return exitErr(1, "pack verify: write report: %v", writeErr)
				}
			}
			if rep.OK() {
				if _, writeErr := fmt.Fprintf(cmd.OutOrStdout(), "pack %s v%d: %d blocks, 0 findings\n", rep.Name, rep.Version, rep.Blocks); writeErr != nil {
					return exitErr(1, "pack verify: write summary: %v", writeErr)
				}
				return nil
			}
			return exitErr(2, "pack %s v%d: %d blocks, %d findings", rep.Name, rep.Version, rep.Blocks, len(rep.Findings))
		},
	}
}
