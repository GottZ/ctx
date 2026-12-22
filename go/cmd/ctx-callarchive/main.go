// Package main is ctx-callarchive, the operator's reader of the call archive
// (context_call_archive, migration 204, issue #677). It reads the table over
// the DSN of the env config, in READ ONLY transactions, and sends nothing
// anywhere but to the database.
//
//	set -a; . .env; set +a
//	CONTEXT_DB_HOST=<db-ip> ctx-callarchive show -pipeline guard-verdict -limit 20
//	CONTEXT_DB_HOST=<db-ip> ctx-callarchive show -call <call-id> -content
//	CONTEXT_DB_HOST=<db-ip> ctx-callarchive export -out <dir>/guard.ctxarc -since 2026-12-17T00:00:00Z
//
// show lists rows newest first: metadata and, per content, its length and a
// sha256 prefix, and per header its name and length, never its value.
// -content prints the decompressed contents and the header values too,
// every control character escaped (export.EscapeTerminal) and cut at
// -content-max bytes. export writes a .ctxarc file, the format the package
// comment of internal/callarchive/export describes: 0600, never over an
// existing file, never under a shared temp root or in a group- or
// other-readable directory, and never inside a git working tree unless
// -into-git-tree says so. A failed export removes its file.
//
// Rows at sensitivity 'credentials', NULL or unknown, and rows whose headers
// carry a credential (the backend key, recorded at archive.headers = all),
// are neither shown nor exported without -include-credentials; the summary
// counts them. -tenant
// keeps the rows whose every scope the tenant owns, -scope the rows whose
// every scope is listed; the summary names how many tenants the rows span.
//
// Exit codes: 0 = done · 1 = anything else (usage, perimeter, config, DB,
// I/O). The summary goes to stderr as one JSON line once the database was
// reached.
//
// Part of ctx by GottZ and Damien Moon — The memory your LLM pretends to have.
// Source: https://github.com/GottZ/ctx
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/GottZ/ctx/internal/callarchive/export"
	"github.com/GottZ/ctx/internal/config"
	"github.com/GottZ/ctx/internal/toolboot"
)

const name = "ctx-callarchive"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `usage: ctx-callarchive show   [filters] [-content] [-content-max N]
       ctx-callarchive export [filters] -out <file.ctxarc> [-into-git-tree]
filters: -pipeline a,b  -since RFC3339  -until RFC3339  -call <uuid>  -tenant <uuid>  -scope a,b  -limit N  -include-credentials`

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
	return withSession(say, func(ctx context.Context, sess *toolboot.Session) int {
		sum, err := export.Show(ctx, sess.Pool, stdout, opts, export.ShowOptions{Content: *content, ContentMax: *contentMax})
		say(string(export.MarshalSummary(sum)))
		if err != nil {
			say(name+": show:", err)
			return 1
		}
		return 0
	})
}

func runExport(args []string, stderr io.Writer, say func(...any)) int {
	fs := flag.NewFlagSet(name+" export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	filters := addFilters(fs, 0)
	out := fs.String("out", "", "target .ctxarc file (required; 0600, directory 0700, not under /tmp, an existing file is never overwritten)")
	intoGit := fs.Bool("into-git-tree", false, "allow a target inside a git working tree (refused by default)")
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
	// The perimeter first, before any connection; the file itself is made
	// only after the boot, so that a config or DB failure leaves no empty
	// O_EXCL file behind.
	if err := export.CheckTarget(*out, *intoGit); err != nil {
		say(name+": export: perimeter:", err)
		return 1
	}
	return withSession(say, func(ctx context.Context, sess *toolboot.Session) int {
		f, err := export.CreateFile(*out, *intoGit)
		if err != nil {
			say(name+": export: out:", err)
			return 1
		}
		sum, exportErr := export.Export(ctx, sess.Pool, f, opts)
		syncErr := f.Sync()
		closeErr := f.Close()
		say(string(export.MarshalSummary(sum)))
		if err := errors.Join(exportErr, syncErr, closeErr); err != nil {
			say(name+": export:", err)
			// A file without its trailer is not whole, and it holds
			// prompts: it does not stay behind.
			if rmErr := os.Remove(f.Name()); rmErr != nil {
				say(name+": export: remove the incomplete file:", rmErr)
			} else {
				say(name+": export: removed the incomplete file", f.Name())
			}
			return 1
		}
		return 0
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
