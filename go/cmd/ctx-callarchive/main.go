// Package main is ctx-callarchive, the operator's reader of the call archive
// (context_call_archive, migration 204, issue #677) and of the files it is
// exported to (issue #698). It reads the table over the DSN of the env
// config, in READ ONLY transactions, and the files of the days that left it,
// and sends nothing anywhere but to the database.
//
//	set -a; . .env; set +a
//	CONTEXT_DB_HOST=<db-ip> ctx-callarchive show -pipeline guard-verdict -limit 20
//	CONTEXT_DB_HOST=<db-ip> ctx-callarchive show -call <call-id> -content
//	CONTEXT_DB_HOST=<db-ip> ctx-callarchive export -out <dir>/guard.ctxarc -since 2026-12-17T00:00:00Z
//
// and without a database, on a file alone:
//
//	ctx-callarchive verify <dir>/guard.ctxarc
//	ctx-callarchive index  <dir>/guard.ctxarc -out <dir>/guard.ctxidx
//	ctx-callarchive show   -file <dir>/guard.ctxarc -pipeline guard-verdict
//
// show lists rows, of the table newest first and of a file in its order:
// metadata and, per content, its length and a sha256 prefix, and per header
// its name and length, never its value. -content prints the decompressed
// contents and the header values too, every control character escaped
// (export.EscapeTerminal) and cut at -content-max bytes.
//
// export writes a .ctxarc file (docs/ctxarc-format.md): 0600, never over an
// existing file, never under a shared temp root or in a group- or
// other-readable directory, and never inside a git working tree unless
// -into-git-tree says so. A failed export removes its file.
//
// verify reads a .ctxarc file whole and checks everything it says about
// itself (arcfile.Read); its answer is one JSON line on stdout and the exit
// code. index makes the index of a file out of the file alone: which tenants,
// scopes, callers and blocks its rows name, on stdout or into a .ctxidx file
// with the rules of an export. Both take a file of version 1 as well.
//
// Rows at sensitivity 'credentials', NULL or unknown, and rows whose headers
// carry a credential (the backend key, recorded at archive.headers = all),
// are neither shown nor exported without -include-credentials; the summary
// counts them. -tenant
// keeps the rows whose every scope the tenant owns, -scope the rows whose
// every scope is listed; the summary names how many tenants the rows span.
//
// A day of the archive can be in a file alone (cold, `manage
// call-archive-offload` with drop). show and export read it from there, in
// -cold-dir or CTX_ARCHIVE_COLD_DIR, as if it stood in the table, without the
// rows an erasure order names. A day whose file is not there or damaged ends
// them; with -partial they go on without it and say so.
//
// adopt is for a database that was restored from a dump, and the one command that
// writes to it: it enters the files of a directory in the catalog that the dump does
// not know (cold.Adopt). Without -apply it says what it would do, and how many rows of
// each file the erasure orders of the database take. It removes no file.
//
//	ctx-callarchive adopt -cold-dir <dir>
//	ctx-callarchive adopt -cold-dir <dir> -apply -store <id> -deletions-repeated
//
// Exit codes: 0 = done · 2 = done, and days are missing (-partial), or files stay
// out (adopt) · 1 =
// anything else (usage, perimeter, config, DB, I/O, a file that is damaged or
// none). The summary of show and export goes
// to stderr as one JSON line once the database or the file was reached.
//
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/callarchive/arcfile"
	"github.com/GottZ/ctx/internal/callarchive/cold"
	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/toolboot"
)

const name = "ctx-callarchive"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `usage: ctx-callarchive show   [filters] [-content] [-content-max N] [cold days | -file <file.ctxarc>] [-memory-mib N]
       ctx-callarchive export [filters] -out <file.ctxarc> [cold days] [-into-git-tree] [-window-mib N] [-frame-mib N] [-memory-mib N]
       ctx-callarchive verify [-memory-mib N] <file.ctxarc>
       ctx-callarchive index  [-memory-mib N] [-out <file.ctxidx> [-into-git-tree]] <file.ctxarc>
       ctx-callarchive adopt  [-cold-dir <dir>] [-apply] [-store <id>] [-deletions-repeated] [-memory-mib N]
filters: -pipeline a,b  -since RFC3339  -until RFC3339  -call <uuid>  -tenant <uuid>  -scope a,b  -limit N  -include-credentials
cold days: -cold-dir <dir>  -partial`

// run carries the whole CLI behind its own flag sets, so that the exit code
// contract is testable without a database: every check that needs none
// runs before the boot.
func run(args []string, stdout, stderr io.Writer) int {
	say := func(a ...any) { _, _ = fmt.Fprintln(stderr, a...) }
	if len(args) == 0 {
		say(usage)
		return 1
	}
	switch args[0] {
	case "show":
		return runShow(args[1:], stdout, stderr, say)
	case "export":
		return runExport(args[1:], stderr, say)
	case "verify":
		return runVerify(args[1:], stdout, stderr, say)
	case "index":
		return runIndex(args[1:], stdout, stderr, say)
	case "adopt":
		return runAdopt(args[1:], stdout, stderr, say)
	default:
		say(name+": unknown command", fmt.Sprintf("%q", args[0]))
		say(usage)
		return 1
	}
}

// filterFlags are the flags both commands share.
type filterFlags struct {
	pipelines, since, until, call, tenant, scopes *string
	limit                                         *int
	includeCredentials                            *bool
	coldDir                                       *string
	partial                                       *bool
}

func addFilters(fs *flag.FlagSet, defaultLimit int) filterFlags {
	return filterFlags{
		pipelines:          fs.String("pipeline", "", "CSV filter on pipeline (empty: all)"),
		since:              fs.String("since", "", "created_at >= (RFC3339; empty: no lower edge)"),
		until:              fs.String("until", "", "created_at < (RFC3339; empty or later: the database's now() at the start)"),
		call:               fs.String("call", "", "call_id (uuid; empty: all)"),
		tenant:             fs.String("tenant", "", "tenant id (uuid): only rows whose every scope the tenant owns (empty: all tenants)"),
		scopes:             fs.String("scope", "", "CSV of scopes: only rows whose every scope is one of them (empty: all)"),
		limit:              fs.Int("limit", defaultLimit, "rows to show or export (0: all)"),
		includeCredentials: fs.Bool("include-credentials", false, "also rows at sensitivity 'credentials', NULL or unknown, and rows whose headers carry a credential (left out and counted by default)"),
		coldDir:            fs.String("cold-dir", "", "directory with the files of the days that are in no table any more (empty: archive.cold_dir, CTX_ARCHIVE_COLD_DIR); a copy of it will do"),
		partial:            fs.Bool("partial", false, "go on without the days whose file cannot be read: the summary and an exported file name them, and the exit code is 2"),
	}
}

func (f filterFlags) options() (export.Options, error) {
	var opts export.Options
	var err error
	if *f.since != "" {
		if opts.Since, err = time.Parse(time.RFC3339Nano, *f.since); err != nil {
			return opts, fmt.Errorf("-since: %w", err)
		}
	}
	if *f.until != "" {
		if opts.Until, err = time.Parse(time.RFC3339Nano, *f.until); err != nil {
			return opts, fmt.Errorf("-until: %w", err)
		}
	}
	if *f.call != "" {
		if _, err := uuid.Parse(*f.call); err != nil {
			return opts, fmt.Errorf("-call: %w", err)
		}
		opts.CallID = *f.call
	}
	if *f.tenant != "" {
		if _, err := uuid.Parse(*f.tenant); err != nil {
			return opts, fmt.Errorf("-tenant: %w", err)
		}
		opts.TenantID = *f.tenant
	}
	if opts.Scopes, err = csvFilter("-scope", *f.scopes); err != nil {
		return opts, err
	}
	if *f.limit < 0 {
		return opts, errors.New("-limit: must not be negative")
	}
	opts.Limit = *f.limit
	if opts.Pipelines, err = csvFilter("-pipeline", *f.pipelines); err != nil {
		return opts, err
	}
	opts.IncludeCredentials = *f.includeCredentials
	opts.ColdDir, opts.Partial = *f.coldDir, *f.partial
	return opts, nil
}

// csvFilter are the entries of a CSV filter flag. A value that names none
// (",") is an error: an empty list is no filter, and the command would read
// every row where the flag asked for some (#698 point 14).
func csvFilter(flagName, csv string) ([]string, error) {
	var out []string
	for v := range strings.SplitSeq(csv, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	if csv != "" && len(out) == 0 {
		return nil, fmt.Errorf("%s: %q names no entry", flagName, csv)
	}
	return out, nil
}

func runShow(args []string, stdout, stderr io.Writer, say func(...any)) int {
	fs := flag.NewFlagSet(name+" show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filters := addFilters(fs, 50)
	content := fs.Bool("content", false, "print the decompressed contents and the header values, every control character escaped as \\xNN")
	contentMax := fs.Int("content-max", 4096, "bytes of each content -content prints")
	file := fs.String("file", "", "read this .ctxarc file in place of the database")
	memory := memoryFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() > 0 {
		say(name+": show: unexpected arguments:", strings.Join(fs.Args(), " "))
		return 1
	}
	opts, err := filters.options()
	if err != nil {
		say(name+": show:", err)
		return 1
	}
	if *contentMax <= 0 {
		say(name + ": show: -content-max: must be positive")
		return 1
	}
	fileGiven := false
	fs.Visit(func(f *flag.Flag) { fileGiven = fileGiven || f.Name == "file" })
	if fileGiven && *file == "" {
		// An empty variable of a script must not turn into the database.
		say(name + ": show: -file: names no file")
		return 1
	}
	view := export.ShowOptions{Content: *content, ContentMax: *contentMax}
	if *file != "" {
		if opts.ColdDir != "" || opts.Partial {
			say(name + ": show: -file reads one file: it takes neither -cold-dir nor -partial")
			return 1
		}
		say(name + ": show: a file is shown as it is: which of its rows were deleted since it was written, the database alone knows (erasure orders), and show without -file leaves those out")
		return withFile("show", *file, *memory, say, func(f *os.File, ro arcfile.ReaderOptions) error {
			sum, err := export.ShowFile(f, stdout, opts, view, ro)
			say(string(export.MarshalSummary(sum)))
			return err
		})
	}
	if opts.Memory, err = mebibytes("-memory-mib", *memory); err != nil {
		say(name+": show:", err)
		return 1
	}
	return withSession(say, func(ctx context.Context, sess *toolboot.Session) int {
		opts.ColdDir = cmp.Or(opts.ColdDir, sess.Cfg.Archive.ColdDir)
		sum, err := export.Show(ctx, sess.Pool, stdout, opts, view)
		say(string(export.MarshalSummary(sum)))
		if err != nil {
			sayError("show", err, say)
			return 1
		}
		return whole("show", sum, say)
	})
}

func runExport(args []string, stderr io.Writer, say func(...any)) int {
	fs := flag.NewFlagSet(name+" export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filters := addFilters(fs, 0)
	out := fs.String("out", "", "target .ctxarc file (required; 0600, directory 0700, not under /tmp, an existing file is never overwritten)")
	intoGit := fs.Bool("into-git-tree", false, "allow a target inside a git working tree (refused by default)")
	window := fs.Int("window-mib", arcfile.MaxWindow>>20, "zstd window in MiB, a power of two up to the default: a smaller one packs in less memory (some 620 MiB at 128, 140 at 8) and worse")
	frame := fs.Int64("frame-mib", arcfile.DefaultFrameBytes>>20, "MiB of text after which a new frame begins: a damaged bit costs at most one frame, each new one a little compression")
	memory := memoryFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() > 0 {
		say(name+": export: unexpected arguments:", strings.Join(fs.Args(), " "))
		return 1
	}
	if *out == "" {
		say(name + ": export: -out is required")
		return 1
	}
	opts, err := filters.options()
	if err != nil {
		say(name+": export:", err)
		return 1
	}
	if *window <= 0 || *window > arcfile.MaxWindow>>20 || *window&(*window-1) != 0 {
		say(fmt.Sprintf("%s: export: -window-mib: must be a power of two up to %d", name, arcfile.MaxWindow>>20))
		return 1
	}
	opts.File.WindowBytes = *window << 20
	var frameErr, memoryErr error
	opts.File.FrameBytes, frameErr = mebibytes("-frame-mib", *frame)
	opts.Memory, memoryErr = mebibytes("-memory-mib", *memory)
	opts.File.Memory = opts.Memory
	if err := errors.Join(frameErr, memoryErr); err != nil {
		say(name+": export:", err)
		return 1
	}
	// The perimeter first, before any connection; the file itself is made
	// only after the boot, so that a config or DB failure leaves no empty
	// O_EXCL file behind.
	if err := export.CheckTarget(*out, export.Suffix, *intoGit); err != nil {
		say(name+": export: perimeter:", err)
		return 1
	}
	return withSession(say, func(ctx context.Context, sess *toolboot.Session) int {
		f, err := export.CreateFile(*out, export.Suffix, *intoGit)
		if err != nil {
			say(name+": export: out:", err)
			return 1
		}
		opts.ColdDir = cmp.Or(opts.ColdDir, sess.Cfg.Archive.ColdDir)
		sum, exportErr := export.Export(ctx, sess.Pool, f, opts)
		syncErr := f.Sync()
		closeErr := f.Close()
		say(string(export.MarshalSummary(sum)))
		if err := errors.Join(exportErr, syncErr, closeErr); err != nil {
			sayError("export", err, say)
			// A file without its trailer is not whole, and it holds
			// prompts: it does not stay behind.
			discard("export", f, say)
			return 1
		}
		return whole("export", sum, say)
	})
}

// whole is the exit code of a command that ran to its end.
func whole(cmd string, sum export.Summary, say func(...any)) int {
	for _, d := range sum.Missing {
		say(fmt.Sprintf("%s: %s: %s is missing: %d rows in %s: %s", name, cmd, d.Day, d.Rows, d.File, export.EscapeTerminal([]byte(d.Reason))))
	}
	if len(sum.Missing) > 0 {
		return 2
	}
	return 0
}

// sayError says what ended a command that reads the database. What an error
// quotes can come from a cold file and is escaped.
func sayError(cmd string, err error, say func(...any)) {
	for line := range strings.Lines(err.Error()) {
		say(name+": "+cmd+":", export.EscapeTerminal([]byte(strings.TrimSuffix(line, "\n"))))
	}
	sayLimit(cmd, err, say)
}

// discard removes a file that is not whole.
func discard(cmd string, f *os.File, say func(...any)) {
	if err := os.Remove(f.Name()); err != nil {
		say(name+": "+cmd+": remove the incomplete file:", err)
		return
	}
	say(name+": "+cmd+": removed the incomplete file", f.Name())
}

func memoryFlag(fs *flag.FlagSet) *int64 {
	return fs.Int64("memory-mib", arcfile.DefaultMemory>>20, "MiB the longest line of a file may take, and as much again what is kept about its rows (a file of more than some ten million rows and blocks needs more)")
}

// mebibytes is n MiB in bytes.
func mebibytes(flagName string, n int64) (int64, error) {
	if n <= 0 || n > math.MaxInt64>>20 {
		return 0, fmt.Errorf("%s: %d is no size", flagName, n)
	}
	return n << 20, nil
}

// withFile runs fn over the .ctxarc file at path. What an error quotes comes
// from the file and is escaped.
func withFile(cmd, path string, memoryMiB int64, say func(...any), fn func(*os.File, arcfile.ReaderOptions) error) int {
	memory, err := mebibytes("-memory-mib", memoryMiB)
	if err != nil {
		say(name+": "+cmd+":", err)
		return 1
	}
	f, err := os.Open(path) //nolint:gosec // G703: the operator names the file to read
	if err != nil {
		say(name+": "+cmd+":", err)
		return 1
	}
	defer func() { _ = f.Close() }()
	if err := fn(f, arcfile.ReaderOptions{Memory: memory}); err != nil {
		say(name+": "+cmd+":", path+":", export.EscapeTerminal([]byte(err.Error())))
		sayLimit(cmd, err, say)
		return 1
	}
	return 0
}

// sayLimit names the switch behind an error of the memory limit.
func sayLimit(cmd string, err error, say func(...any)) {
	if errors.Is(err, arcfile.ErrMemory) {
		say(name + ": " + cmd + ": -memory-mib raises the limit")
	}
}

// fileArg parses args for a command that takes one file and flags on either
// side of it.
func fileArg(fs *flag.FlagSet, args []string) (string, error) {
	if err := fs.Parse(args); err != nil {
		return "", err
	}
	if fs.NArg() == 0 {
		return "", errors.New("which file?")
	}
	path := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return "", err
	}
	if fs.NArg() > 0 {
		return "", fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	return path, nil
}

func runVerify(args []string, stdout, stderr io.Writer, say func(...any)) int {
	fs := flag.NewFlagSet(name+" verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	memory := memoryFlag(fs)
	path, err := fileArg(fs, args)
	if err != nil {
		say(name+": verify:", err)
		return 1
	}
	return withFile("verify", path, *memory, say, func(f *os.File, ro arcfile.ReaderOptions) error {
		idx, err := arcfile.Read(f, ro, nil)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(struct {
			Whole    bool         `json:"whole"`
			Rows     int64        `json:"rows"`
			FirstRow *time.Time   `json:"first_row"`
			LastRow  *time.Time   `json:"last_row"`
			Frames   int          `json:"frames"`
			File     arcfile.File `json:"file"`
		}{true, idx.Rows, idx.FirstRow, idx.LastRow, len(idx.Frames), idx.File})
	})
}

func runIndex(args []string, stdout, stderr io.Writer, say func(...any)) int {
	fs := flag.NewFlagSet(name+" index", flag.ContinueOnError)
	fs.SetOutput(stderr)
	memory := memoryFlag(fs)
	out := fs.String("out", "", "target .ctxidx file (0600, directory 0700, not under /tmp, an existing file is never overwritten; empty: JSON on stdout)")
	intoGit := fs.Bool("into-git-tree", false, "allow a target inside a git working tree (refused by default)")
	path, err := fileArg(fs, args)
	if err != nil {
		say(name+": index:", err)
		return 1
	}
	if *out != "" {
		if err := export.CheckTarget(*out, export.IndexSuffix, *intoGit); err != nil {
			say(name+": index: perimeter:", err)
			return 1
		}
	}
	return withFile("index", path, *memory, say, func(f *os.File, ro arcfile.ReaderOptions) error {
		idx, err := arcfile.Read(f, ro, nil)
		if err != nil {
			return err
		}
		if *out == "" {
			return idx.WriteJSON(&export.JSONEscaper{W: stdout})
		}
		target, err := export.CreateFile(*out, export.IndexSuffix, *intoGit)
		if err != nil {
			return err
		}
		if err := errors.Join(idx.WriteFile(target), target.Sync(), target.Close()); err != nil {
			discard("index", target, say)
			return err
		}
		return nil
	})
}

// withSession boots config and pool in the order of the boot contract
// (internal/toolboot, G14) and runs fn with them. Issues reach stderr only
// when they end the run.
func withSession(say func(...any), fn func(context.Context, *toolboot.Session) int) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	sess, ok := toolboot.Open(ctx, func(issues []config.Issue, aborting bool) {
		if !aborting {
			return
		}
		for _, is := range issues {
			say(name+": config:", is.Field+":", is.Msg)
		}
	}, func(err error) { say(name+": db:", err) })
	if !ok {
		return 1
	}
	defer sess.Stop()
	return fn(ctx, sess)
}

// runAdopt enters files of the archive in the catalog of a restored database. It is a
// command of this program and no action of the server, because it belongs between the
// restore and the server's start: from then on the archive's janitor drops days.
func runAdopt(args []string, stdout, stderr io.Writer, say func(...any)) int {
	fs := flag.NewFlagSet(name+" adopt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("cold-dir", "", "directory of the archive's files (default: CTX_ARCHIVE_COLD_DIR)")
	var q cold.AdoptRequest
	fs.BoolVar(&q.Apply, "apply", false, "enter the files in the catalog; without it only say what would be entered, and why the rest would not")
	fs.StringVar(&q.Store, "store", "", "the id in the directory's marker: take the directory over from the database it names. That one must not use it any more")
	fs.BoolVar(&q.DeletionsRepeated, "deletions-repeated", false, "your word that every deletion of archive rows (purge, clear, tenant delete) that was run after the dump was taken has been run again on this database, each with as_of, the time it ran at then, or that there was none. "+
		"A purge that is run again does not reach blocks that came after the dump, and a tenant or scope that came after it cannot be deleted here again: for those run manage call-archive-clear with the name of the scope and as_of first (rows_of_unknown_blocks of the answer counts the rows in question)")
	memory := memoryFlag(fs)
	if err := fs.Parse(args); err != nil {
		return 1
	}
	if fs.NArg() > 0 {
		say(name+": adopt: unexpected arguments:", strings.Join(fs.Args(), " "))
		return 1
	}
	bytes, err := mebibytes("-memory-mib", *memory)
	if err == nil && q.Store != "" {
		err = uuid.Validate(q.Store)
	}
	if err != nil {
		say(name+": adopt:", err)
		return 1
	}
	return withSession(say, func(ctx context.Context, sess *toolboot.Session) int {
		at := cmp.Or(*dir, sess.Cfg.Archive.ColdDir)
		if at == "" {
			say(name + ": adopt: no directory of the archive's files is given (CTX_ARCHIVE_COLD_DIR, or -cold-dir)")
			return 1
		}
		res, err := cold.Adopt(ctx, cold.Options{Pool: sess.Pool, Dir: at, Memory: bytes}, q)
		if err != nil {
			say(name+": adopt:", err)
			return 1
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res); err != nil {
			say(name+": adopt:", err)
			return 1
		}
		for _, f := range res.Files {
			if f.State == "" {
				return 2
			}
		}
		return 0
	})
}
