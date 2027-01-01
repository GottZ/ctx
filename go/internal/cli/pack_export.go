// ctx pack export — one scope of an instance as a pack directory. The server
// decides what goes in (POST /api/pack/export); this command asks, hands the
// answer to packexport.Receive, which writes, verifies and renames, and
// reports.
//
// Exit codes:
//
//	0 = the pack was written and nothing selected was refused
//	1 = usage, the server, the directory, or no block to write
//	2 = the pack was written and at least one block or link was refused
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"

	"github.com/GottZ/ctx/internal/packexport"
	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/spf13/cobra"
)

// packExportFlags are the flags of ctx pack export.
type packExportFlags struct {
	name, scope, out            string
	sensitivity                 string
	tags, tagsAll, types        []string
	category                    string
	includeDerived              bool
	includeIssues               bool
	linksOutward, dryRun        bool
	title, description, license string
	version                     int
}

func packExportCmd(getClient func() (*Client, error)) *cobra.Command {
	var f packExportFlags
	cmd := &cobra.Command{
		Use:   "export --name <name> --scope <scope> --out <dir>",
		Short: "Write the blocks of one scope as a ctx-pack/1 directory",
		Long: "Asks the server for the live blocks of one scope, narrowed by the filters,\n" +
			"and writes them as a pack: one file per block, links.jsonl, pack.json last.\n" +
			"The directory is checked like `ctx pack verify` checks it and appears at\n" +
			"--out only then. It takes a key that reads the scope and is an admin of the\n" +
			"tenant that owns it.\n\n" +
			"A block above the ceiling stays out. The ceiling is the settings key\n" +
			"pack.export_ceiling (public unless an operator set another) or, for this\n" +
			"export, --sensitivity, up to credentials. Out stay as well, whatever the\n" +
			"ceiling: blocks of an untrusted type or origin, insights, catalogs and\n" +
			"blocks with a provenance (--include-derived admits them), issues and\n" +
			"comments (--include-issues). Those are counted in the summary. A block\n" +
			"the credentials detector finds a secret in, under a ceiling below\n" +
			"credentials, is refused and named on stderr.\n\n" +
			"A link travels when both its ends are blocks of the pack; --links-outward\n" +
			"also takes the links, and names the parents, whose other block is outside\n" +
			"the pack, live, readable with this key and at or below the ceiling.\n\n" +
			"Exit codes: 0 written · 1 usage, server or directory error, or no block ·\n" +
			"2 written, and at least one selected block or link was refused.",
		Example: `  ctx pack export --name infra-runbooks --scope default:main --out ./infra-runbooks
  ctx pack export --name infra-runbooks --scope default:main --out ./infra-runbooks --dry-run
  ctx pack export --name team-notes --scope default:main --out ./team-notes --sensitivity internal --tags proxmox,ceph`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return packExportRun(cmd, f, getClient)
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.name, "name", "", "pack name: lowercase [a-z0-9-], at most 19 characters (required)")
	fl.StringVar(&f.scope, "scope", "", "the one scope the pack is taken from (required); the key must be an admin of the tenant that owns it")
	fl.StringVar(&f.out, "out", "", "directory to write; it must not exist (required unless --dry-run)")
	fl.StringVar(&f.sensitivity, "sensitivity", "", "ceiling of this export: public, internal, personal or credentials (default: the settings key pack.export_ceiling)")
	fl.StringSliceVar(&f.tags, "tags", nil, "only blocks with at least one of these tags")
	fl.StringSliceVar(&f.tagsAll, "tags-all", nil, "only blocks with all of these tags")
	fl.StringVar(&f.category, "category", "", "only blocks of this category")
	fl.StringSliceVar(&f.types, "types", nil, "only blocks of these types")
	fl.BoolVar(&f.includeDerived, "include-derived", false, "admit insights, catalogs and blocks with a provenance")
	fl.BoolVar(&f.includeIssues, "include-issues", false, "admit issues and comments")
	fl.BoolVar(&f.linksOutward, "links-outward", false, "also take links and parents whose other block is outside the pack")
	fl.BoolVar(&f.dryRun, "dry-run", false, "list what the pack would hold and write nothing")
	fl.StringVar(&f.title, "title", "", "pack title (default: the name)")
	fl.StringVar(&f.description, "description", "", "pack description")
	fl.StringVar(&f.license, "license", "proprietary", "license, by convention an SPDX id")
	fl.IntVar(&f.version, "version", 1, "version of this export of the pack")
	return cmd
}

// packExportUsage checks what can be checked before the server is asked, so
// that a long export does not end on a flag.
func packExportUsage(f *packExportFlags) error {
	if f.title == "" {
		f.title = f.name
	}
	switch {
	case !packfmt.ValidName(f.name):
		return exitErr(1, "pack export: --name %q: want lowercase [a-z0-9-], at most %d characters, no hyphen at either end", f.name, packfmt.MaxNameLen)
	case f.scope == "":
		return exitErr(1, "pack export: --scope is required: a pack is taken from one scope")
	case f.out == "" && !f.dryRun:
		return exitErr(1, "pack export: --out is required (or --dry-run)")
	case f.version < 1 || f.version > packfmt.MaxVersion:
		return exitErr(1, "pack export: --version %d: want 1 to %d", f.version, packfmt.MaxVersion)
	// The verifier wants text in both; without this check a whole export
	// would be received before it says so.
	case strings.TrimSpace(f.title) == "":
		return exitErr(1, "pack export: --title is blank")
	case strings.TrimSpace(f.license) == "":
		return exitErr(1, "pack export: --license is empty")
	}
	for flag, text := range map[string]string{"--title": f.title, "--description": f.description, "--license": f.license} {
		if !packfmt.OneLine(text) {
			return exitErr(1, "pack export: %s holds a line break, a control character or a bidi character; pack.json takes one line of text", flag)
		}
	}
	return nil
}

func packExportRun(cmd *cobra.Command, f packExportFlags, getClient func() (*Client, error)) error {
	if err := packExportUsage(&f); err != nil {
		return err
	}
	client, err := getClient()
	if err != nil {
		return err
	}
	body := map[string]any{
		"name": f.name, "scope": f.scope, "tags": f.tags, "tags_all": f.tagsAll, "category": f.category,
		"types": f.types, "include_derived": f.includeDerived, "include_issues": f.includeIssues,
		"links_outward": f.linksOutward, "dry_run": f.dryRun,
	}
	if f.sensitivity != "" {
		body["sensitivity"] = f.sensitivity
	}
	// An interrupt ends the answer, and with it the receiver, which removes
	// what it has written so far.
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The first signal is the command's to act on. From then on the signals
	// are the system's again, so that a second one ends a command that does
	// not come to its end.
	go func() {
		<-ctx.Done()
		stop()
	}()
	answer, err := client.Stream(ctx, "/api/pack/export", body)
	if err != nil {
		return exitErr(1, "pack export: %s", packLine(err.Error()))
	}
	defer func() { _ = answer.Close() }()

	out := cmd.OutOrStdout()
	res, err := packExportReceive(ctx, answer, f, out, cmd.ErrOrStderr())
	summary := packExportSummary(f, res)
	if errors.Is(err, packexport.ErrNoBlocks) {
		return exitErr(1, "pack export: no block to write. %s", summary)
	}
	if err != nil {
		return exitErr(1, "pack export: %s", packLine(err.Error()))
	}
	if res.Refused > 0 {
		return exitErr(2, "%s", summary)
	}
	if _, err := fmt.Fprintln(out, summary); err != nil {
		return exitErr(1, "pack export: write summary: %v", err)
	}
	return nil
}

// packExportReceive turns the answer of an export into the pack the flags
// name, or under --dry-run into its listing on out. The refusals go to errOut
// as they arrive. A ctx that ended, also after the last line of the answer
// was read, leaves no pack.
func packExportReceive(ctx context.Context, answer io.Reader, f packExportFlags, out, errOut io.Writer) (packexport.Result, error) {
	pack := packexport.Pack{
		Out: f.out, Name: f.name, Version: f.version, Title: f.title, Description: f.description,
		License: f.license, DryRun: f.dryRun, Alive: ctx.Err,
		// Titles and details are text of the store: nothing of them reaches
		// the terminal unfiltered.
		OnRefused: func(r packexport.Refusal) {
			_, _ = fmt.Fprintln(errOut, "  "+packLine(fmt.Sprintf("%s: %s: %s (%s)", r.ID, r.Code, r.Detail, r.Title)))
		},
	}
	if f.dryRun {
		pack.OnBlock = func(b packexport.Block) {
			_, _ = fmt.Fprintln(out, packLine(fmt.Sprintf("%s  %-11s  %8d  %s / %s", b.ID, b.Sensitivity, b.Bytes, b.Category, b.Title)))
		}
	}
	return packexport.Receive(answer, pack)
}

// packExportSummary is the one line that says what the export held.
func packExportSummary(f packExportFlags, res packexport.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "pack %s v%d: %d blocks, %d links, %d bytes of content, ceiling %s", f.name, f.version,
		res.End.Blocks, res.End.Links, res.Bytes, packLine(res.Head.Ceiling))
	switch {
	case f.dryRun:
		b.WriteString(", nothing written (dry run)")
	case res.Written:
		b.WriteString(", written to " + packLine(f.out))
	}
	codes := make([]string, 0, len(res.End.LeftOut))
	for code := range res.End.LeftOut {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for i, code := range codes {
		if i == 0 {
			b.WriteString("; left out:")
		}
		fmt.Fprintf(&b, " %d %s", res.End.LeftOut[code], packLine(code))
	}
	return b.String()
}
