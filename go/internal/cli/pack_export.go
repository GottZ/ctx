// ctx pack export — the ONLY place content leaves an instance. Every gate is
// fail-closed: a block the export cannot
// prove safe to share is refused with a stable code and listed, never skipped
// silently. At least one refusal ⇒ exit 2, like `ctx pack verify`; exit 1 is a
// usage or environment error.
//
// The search request carries a `sensitivity` ceiling (`public`) so the
// scope floor and the level filter run in SQL, not as a client post-filter
// Grant-only blocks (scope ∉ whoami.read_scopes) are refused
// and blocks of another tenant (bridge key) are refused, and the detector is
// the server's one G40 rule set (internal/sensitivity) re-scanned over
// content, title, tags and category — a secret in a title has no stored level
// gate 1 could trust.
//
// Writing is atomic and streaming: blocks are written one at a time into
// `<out>.tmp-<pid>` (0700, files 0644), `pack.json` is written LAST, the temp
// tree is verified with packfmt.Verify and only then renamed to `<out>`. Every
// path goes through one os.Root; orphaned `<out>.tmp-*` directories are reaped
// at start and at the end. `--dry-run` prints the block list, the refusals and
// the expected answer size per page, and writes nothing.
package cli

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/packfmt"
	"github.com/GottZ/ctx/internal/sensitivity"
	"github.com/GottZ/ctx/internal/store"
	"github.com/spf13/cobra"
)

// packExportPageSize is the store's own search cap (SearchMaxLimit=50, not
// 100): the export pages until next_after == null, 20 pages at target scale.
const packExportPageSize = store.SearchMaxLimit

const (
	// packExportIDSaltPrefix domain-separates this HMAC from any other use of
	// the pack name; the pack name is the salt.
	packExportIDSaltPrefix = "ctx-pack-id/v1:"
	// packExportIDPrefix guarantees a leading letter so the id satisfies
	// packfmt's id grammar (^[a-z0-9][a-z0-9-]{0,63}$) and file grammar
	// (blocks/NNNN-<id>.md) in one go.
	packExportIDPrefix = "b"
	// packExportIDHexLen is the truncated hex length (20 hex chars = 80 bits).
	packExportIDHexLen = 20
)

// packExportIDHash derives the pack-local block id; a package variable so a
// test can inject a colliding hash and exercise the collision abort.
var packExportIDHash = packExportBlockID

// packExportBlockID derives the pack-local id of a block from the source
// block's own id (a UUID on the wire) and the pack name:
//
//	"b" + hex(HMAC-SHA256(key = "ctx-pack-id/v1:"+packName, msg = blockID))[:20]
//
// The derivation is a pure function of (pack name, block id): it needs no
// client state, is stable across exports of the same pack from the same
// instance, and is independent of title, category and page order — so a
// retitled block keeps its id (import: `updated`, not `created`+`archived`).
// Different packs salt differently (different id for the same block). The
// truncated HMAC does not reveal the UUID: it is one-way (preimage ~2^74 for
// UUIDv7's 74 random bits over 80 output bits). Two blocks mapping to the
// same id are a collision the export refuses (assignID), never a suffix guess.
func packExportBlockID(packName, blockID string) string {
	mac := hmac.New(sha256.New, []byte(packExportIDSaltPrefix+packName))
	_, _ = mac.Write([]byte(blockID))
	return packExportIDPrefix + hex.EncodeToString(mac.Sum(nil))[:packExportIDHexLen]
}

// packExportBlock is one wire row of POST /api/search with compact:false.
type packExportBlock struct {
	ID              string         `json:"id"`
	Category        string         `json:"category"`
	Title           string         `json:"title"`
	Content         string         `json:"content"`
	Tags            []string       `json:"tags"`
	Metadata        map[string]any `json:"metadata"`
	Scope           string         `json:"scope"`
	Sensitivity     string         `json:"sensitivity"`
	TypeName        string         `json:"type"`
	Untrusted       bool           `json:"untrusted"`
	UntrustedOrigin string         `json:"untrusted_origin"`
}

// packExportFilters is the applied-filter echo of POST /api/search. The
// handler echoes `filters.sensitivity` only when the filter actually ran; a
// older server ignores the key and returns no echo, and Gate 1 would then
// see a page unfiltered by the scope floor.
type packExportFilters struct {
	Sensitivity string `json:"sensitivity"`
}

// packExportPage is one POST /api/search answer.
type packExportPage struct {
	Results   []packExportBlock  `json:"results"`
	NextAfter json.RawMessage    `json:"next_after"`
	Filters   *packExportFilters `json:"filters"`
}

// packExportWhoamiResp is the GET /api/whoami fields the gates need.
type packExportWhoamiResp struct {
	HomeScope  string   `json:"home_scope"`
	ReadScopes []string `json:"read_scopes"`
	TenantSlug string   `json:"tenant_slug"`
}

// packExportRefusal is one listed gate refusal.
type packExportRefusal struct {
	ID     string
	Title  string
	Code   string
	Detail string
}

func packExportCmd(getClient func() (*Client, error)) *cobra.Command {
	var (
		name        string
		scope       string
		outPath     string
		tags        string
		tagsAll     string
		category    string
		types       string
		sensitivity string
		dryRun      bool
		title       string
		description string
		license     string
		version     int
	)
	cmd := &cobra.Command{
		Use:   "export --name <slug> --scope <scope> --out <dir>",
		Short: "Export one scope as a ctx-pack/1 directory (fail-closed gates)",
		Long: "Pages /api/search until next_after is null (50 blocks per page, full blocks)\n" +
			"and writes a ctx-pack/1 directory. This is the only place content leaves an\n" +
			"instance; every gate is fail-closed and every refusal is listed with a\n" +
			"stable code:\n\n" +
			"  not_public        sensitivity is not `public` (after the scope floor)\n" +
			"  detector_hit      credentials pattern in content, title, tags or category\n" +
			"  untrusted_origin  untrusted_origin is set, or the type is `untrusted`\n" +
			"  derived_block     type insight/catalog, or metadata.provenance is set\n" +
			"  issue_domain      issue or comment block type\n" +
			"  cross_tenant      block scope belongs to another tenant than the key\n" +
			"  grant_only        block scope is not in whoami.read_scopes\n\n" +
			"--scope is required and bounds the export to ONE scope (the tenant of the\n" +
			"scope comes from /api/whoami). --sensitivity defaults to public and cannot\n" +
			"be widened: any other value is a usage error. Blocks are written one at a\n" +
			"time into <out>.tmp-<pid> (0700, files 0644); pack.json is written last and\n" +
			"the tree is renamed into place only after packfmt.Verify reports 0 findings.\n\n" +
			"Exit codes: 0 exported with no refusals · 1 usage or environment error ·\n" +
			"2 at least one block was refused (the eligible blocks are still written).",
		Example: `  ctx pack export --name infra-runbooks --scope default:main --out ./infra-runbooks
  ctx pack export --name infra-runbooks --scope default:main --out ./infra-runbooks --dry-run
  ctx pack export --name infra-runbooks --scope default:main --out ./infra-runbooks --tags proxmox,ceph`,
		Args: cobra.NoArgs,
		// A refusal list is the report; a usage block after it is noise.
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return packExportRun(cmd, packExportOptions{
				name: name, scope: scope, outPath: outPath,
				tags: splitCSV(tags), tagsAll: splitCSV(tagsAll),
				category: category, types: splitCSV(types),
				sensitivity: sensitivity, dryRun: dryRun,
				title: title, description: description, license: license, version: version,
			}, getClient)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "pack name (lowercase [a-z0-9-], max 19 chars; required)")
	cmd.Flags().StringVar(&scope, "scope", "", "the ONE tenant scope to export, e.g. <tenant-slug>:<scope> (required; a scope belongs to one tenant)")
	cmd.Flags().StringVar(&outPath, "out", "", "output directory (must not exist; written atomically; required)")
	cmd.Flags().StringVar(&tags, "tags", "", "only blocks carrying at least one of these comma-separated tags")
	cmd.Flags().StringVar(&tagsAll, "tags-all", "", "only blocks carrying all of these comma-separated tags")
	cmd.Flags().StringVar(&category, "category", "", "only blocks of this category")
	cmd.Flags().StringVar(&types, "types", "", "only blocks of these comma-separated types")
	cmd.Flags().StringVar(&sensitivity, "sensitivity", "public", "sensitivity ceiling; must be public — harder than public is not possible")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the block list, refusals and expected answer size per page; write nothing")
	cmd.Flags().StringVar(&title, "title", "", "pack title (default: --name)")
	cmd.Flags().StringVar(&description, "description", "", "pack description")
	cmd.Flags().StringVar(&license, "license", "proprietary", "pack license (SPDX id, or \"proprietary\")")
	cmd.Flags().IntVar(&version, "version", 1, "pack version (integer >= 1)")
	for _, required := range []string{"name", "scope", "out"} {
		if err := cmd.MarkFlagRequired(required); err != nil {
			panic(err) // the flag was just registered above
		}
	}
	return cmd
}

// packExportOptions carries the validated flags into the run body.
type packExportOptions struct {
	name, scope, outPath        string
	tags, tagsAll               []string
	category                    string
	types                       []string
	sensitivity                 string
	dryRun                      bool
	title, description, license string
	version                     int
}

// splitCSV turns "a,b" into [a b], dropping empty entries.
func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// scopeTenant is the tenant prefix of a scope name ("<tenant-slug>:<name>").
// A scope without a colon has no tenant prefix and returns "".
func scopeTenant(scope string) string {
	if i := strings.Index(scope, ":"); i > 0 {
		return scope[:i]
	}
	return ""
}

// packExportGate applies the seven gates in their fixed order:
// the first failing gate is the refusal. Every gate is fail-closed — an
// unknown/empty level, a missing classification or an unknown tenant is a
// refusal, never a pass. Returns ("", "") when every gate passed.
func packExportGate(b packExportBlock, keyTenant string, readScopes map[string]bool) (code, detail string) {
	// 1 — Level: only an explicit public survives.
	if b.Sensitivity != "public" {
		if b.Sensitivity == "" {
			return "not_public", "sensitivity is empty — fail-closed"
		}
		return "not_public", fmt.Sprintf("sensitivity %q is not public", b.Sensitivity)
	}
	// 2 — Detector: the server's one G40 rule set over all text fields.
	if m, hit := sensitivity.ScanBlock(b.Content, b.Title, b.Category, b.Tags); hit {
		return "detector_hit", fmt.Sprintf("%s: %s", m.Kind, m.Reason)
	}
	// 3 — Origin.
	if b.UntrustedOrigin != "" {
		return "untrusted_origin", fmt.Sprintf("untrusted_origin %q", b.UntrustedOrigin)
	}
	if b.TypeName == "untrusted" || b.Untrusted {
		return "untrusted_origin", fmt.Sprintf("type %q is untrusted", b.TypeName)
	}
	// An imported foreign block never leaves again under this
	// instance's name. Two independent anchors, like the synthesis frame:
	// the type `pack`, and the server-owned mark — the search answer's
	// `untrusted` flag alone is absent when the registry set is nil.
	if b.TypeName == "pack" {
		return "untrusted_origin", "type \"pack\" is an imported foreign block"
	}
	if _, marked := b.Metadata["pack_name"]; marked {
		return "untrusted_origin", "metadata.pack_name is set — an imported foreign block"
	}
	// 4 — Derived.
	if b.TypeName == "insight" || b.TypeName == "catalog" {
		return "derived_block", fmt.Sprintf("type %q is derived", b.TypeName)
	}
	if b.Metadata != nil {
		if _, ok := b.Metadata["provenance"]; ok {
			return "derived_block", "metadata.provenance is set"
		}
	}
	// 5 — Domain.
	if b.TypeName == "issue" || b.TypeName == "comment" {
		return "issue_domain", fmt.Sprintf("type %q is an issue/comment block", b.TypeName)
	}
	// 6 — Tenant.
	if scopeTenant(b.Scope) != keyTenant {
		return "cross_tenant", fmt.Sprintf("scope %q belongs to another tenant than the key", b.Scope)
	}
	// 7 — Access: a block reachable only through a block grant.
	if !readScopes[b.Scope] {
		return "grant_only", fmt.Sprintf("scope %q is not in whoami.read_scopes (reachable only via a block grant)", b.Scope)
	}
	return "", ""
}

// packExportWriter owns the parent os.Root, the temp tree and the manifest
// entries of one export. Every filesystem access goes through the Root, so nothing
// outside the output parent can be touched.
type packExportWriter struct {
	root    *os.Root
	base    string // output directory name relative to root
	tmpBase string // <base>.tmp-<pid>
	created bool
	done    bool
	name    string                                // pack name — the id salt
	idHash  func(packName, blockID string) string // injectable for the collision test
	usedIDs map[string]string                     // derived id -> source block id
	entries []packfmt.ManifestEntry
}

// newPackExportWriter opens the output's parent directory as an os.Root,
// refuses an existing <out>, and reaps orphaned <out>.tmp-* directories from
// earlier crashed exports. The temp tree itself is created lazily on the first
// exported block.
func newPackExportWriter(outPath, packName string) (*packExportWriter, error) {
	abs, err := filepath.Abs(outPath)
	if err != nil {
		return nil, fmt.Errorf("resolve --out %q: %w", outPath, err)
	}
	abs = filepath.Clean(abs)
	base, parent := filepath.Base(abs), filepath.Dir(abs)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return nil, fmt.Errorf("--out %q is not a directory name", outPath)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, fmt.Errorf("open output parent %q: %w", parent, err)
	}
	w := &packExportWriter{
		root:    root,
		base:    base,
		tmpBase: fmt.Sprintf("%s.tmp-%d", base, os.Getpid()),
		name:    packName,
		idHash:  packExportIDHash,
		usedIDs: map[string]string{},
	}
	if _, statErr := root.Lstat(base); statErr == nil {
		_ = root.Close()
		return nil, fmt.Errorf("%s already exists — refusing to overwrite", outPath)
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		_ = root.Close()
		return nil, fmt.Errorf("stat %s: %w", outPath, statErr)
	}
	if err := w.reap(); err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("reap orphaned %s.tmp-*: %w", base, err)
	}
	return w, nil
}

// reap removes every <out>.tmp-* entry under the parent root (start and end of
// an export). Entries are matched by name only; nothing outside the parent
// root is reachable through the os.Root.
func (w *packExportWriter) reap() error {
	dir, err := w.root.Open(".")
	if err != nil {
		return err
	}
	names, readErr := dir.Readdirnames(-1)
	closeErr := dir.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	prefix := w.base + ".tmp-"
	for _, name := range names {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if err := w.root.RemoveAll(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// closeAndReap is the defer: a failed export removes its own temp tree, and
// the end-of-run reap cleans up any other orphan. A renamed pack (done) is
// left untouched.
func (w *packExportWriter) closeAndReap() {
	if w == nil {
		return
	}
	if w.created && !w.done {
		_ = w.root.RemoveAll(w.tmpBase)
	}
	_ = w.reap()
	_ = w.root.Close()
}

// ensureTemp creates <out>.tmp-<pid> (0700) and its blocks/ child (0755) on the
// first block — the temp tree exists in exactly the interval a half pack could.
func (w *packExportWriter) ensureTemp() error {
	if w.created {
		return nil
	}
	if err := w.root.Mkdir(w.tmpBase, 0o700); err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	if err := w.root.Mkdir(w.tmpBase+"/blocks", 0o755); err != nil {
		return fmt.Errorf("create blocks dir: %w", err)
	}
	if err := w.root.Chmod(w.tmpBase, 0o700); err != nil {
		return fmt.Errorf("chmod temp dir: %w", err)
	}
	w.created = true
	return nil
}

// assignID derives the pack-local id from the source block id and the pack
// name (packExportBlockID) and refuses a collision: two source blocks
// mapping to the same id abort the export instead of guessing a suffix. No
// metadata.pack_id continuation is read — clients cannot set it and imported
// blocks never leave again; a retitled block keeps its id because the id
// depends only on (pack name, source block id).
func (w *packExportWriter) assignID(b packExportBlock) (string, error) {
	if strings.TrimSpace(b.ID) == "" {
		return "", fmt.Errorf("block %q has no source id — cannot derive a pack id", b.Title)
	}
	id := w.idHash(w.name, b.ID)
	if prev, taken := w.usedIDs[id]; taken {
		return "", fmt.Errorf("pack id collision: source blocks %q and %q both map to %q in pack %q — refusing to guess a suffix", prev, b.ID, id, w.name)
	}
	w.usedIDs[id] = b.ID
	return id, nil
}

// writeBlock renders one block file and streams it into the temp tree
// (0644, explicit chmod so umask cannot change the mode the format promises),
// then records its SHA-256 over the written bytes in the manifest list. The
// block content is released when the loop moves on — the page is the only
// memory bound.
func (w *packExportWriter) writeBlock(b packExportBlock) error {
	if err := w.ensureTemp(); err != nil {
		return err
	}
	id, err := w.assignID(b)
	if err != nil {
		return err
	}
	pos := len(w.entries) + 1
	file := fmt.Sprintf("blocks/%04d-%s.md", pos, id)
	data := packExportRenderBlock(b, id)
	path := w.tmpBase + "/" + file
	if err := w.root.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if err := w.root.Chmod(path, 0o644); err != nil {
		return fmt.Errorf("%s: chmod: %w", file, err)
	}
	sum := sha256.Sum256(data)
	w.entries = append(w.entries, packfmt.ManifestEntry{File: file, SHA256: hex.EncodeToString(sum[:])})
	if len(w.entries) > packfmt.MaxBlocks {
		return fmt.Errorf("more than %d blocks — split the export (size cap)", packfmt.MaxBlocks)
	}
	return nil
}

// finish writes pack.json LAST, verifies the temp tree with the one packfmt
// verifier (0 findings required), sets the final directory modes (0755) and
// renames <out>.tmp-<pid> to <out>. Nothing is visible at <out> before this
// succeeds.
func (w *packExportWriter) finish(opt packExportOptions) error {
	if len(w.entries) == 0 {
		return fmt.Errorf("no blocks to write")
	}
	manHash, err := packfmt.ManifestHash(w.entries)
	if err != nil {
		return fmt.Errorf("manifest hash: %w", err)
	}
	man := packfmt.Manifest{
		Format:         packfmt.FormatV1,
		Name:           opt.name,
		Version:        opt.version,
		Title:          opt.title,
		Description:    opt.description,
		License:        opt.license,
		GeneratedBy:    "ctx " + Version,
		GeneratedAt:    time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		ManifestSHA256: manHash,
		Blocks:         w.entries,
	}
	raw, err := json.MarshalIndent(man, "", "  ")
	if err != nil {
		return fmt.Errorf("encode pack.json: %w", err)
	}
	raw = append(raw, '\n')
	packPath := w.tmpBase + "/pack.json"
	if err := w.root.WriteFile(packPath, raw, 0o644); err != nil {
		return fmt.Errorf("write pack.json: %w", err)
	}
	if err := w.root.Chmod(packPath, 0o644); err != nil {
		return fmt.Errorf("pack.json: chmod: %w", err)
	}
	sub, err := w.root.OpenRoot(w.tmpBase)
	if err != nil {
		return fmt.Errorf("open temp pack: %w", err)
	}
	rep, verifyErr := packfmt.Verify(sub.FS())
	closeErr := sub.Close()
	if verifyErr != nil {
		return fmt.Errorf("verify written pack: %w", verifyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close temp pack: %w", closeErr)
	}
	if !rep.OK() {
		var parts []string
		for _, f := range rep.Findings {
			parts = append(parts, f.String())
		}
		return fmt.Errorf("written pack does not verify (%d findings): %s", len(rep.Findings), strings.Join(parts, "; "))
	}
	if err := w.root.Chmod(w.tmpBase+"/blocks", 0o755); err != nil {
		return fmt.Errorf("chmod blocks dir: %w", err)
	}
	if err := w.root.Chmod(w.tmpBase, 0o755); err != nil {
		return fmt.Errorf("chmod pack dir: %w", err)
	}
	if err := w.root.Rename(w.tmpBase, w.base); err != nil {
		return fmt.Errorf("rename into %s: %w", w.base, err)
	}
	w.done = true
	return nil
}

// packExportRenderBlock emits the block file: strict flat YAML-ish frontmatter
// (every text value strconv.Quote'd so quotes, commas and YAML anchors cannot
// alter the grammar) followed by the content byte-exact.
func packExportRenderBlock(b packExportBlock, id string) []byte {
	var sb strings.Builder
	sb.WriteString("---\n")
	sb.WriteString("id: ")
	sb.WriteString(id)
	sb.WriteString("\ncategory: ")
	sb.WriteString(strconv.Quote(b.Category))
	sb.WriteString("\ntitle: ")
	sb.WriteString(strconv.Quote(b.Title))
	sb.WriteString("\ntags: [")
	for i, t := range b.Tags {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(strconv.Quote(t))
	}
	sb.WriteString("]\n")
	if b.TypeName != "" {
		sb.WriteString("type: ")
		sb.WriteString(strconv.Quote(b.TypeName))
		sb.WriteString("\n")
	}
	sb.WriteString("---\n")
	sb.WriteString(b.Content)
	return []byte(sb.String())
}

// packExportRun validates the usage, fetches whoami, pages the search and
// drives the streaming writer. Usage errors are checked BEFORE any request
// (sensitivity, name, scope, out, version).
func packExportRun(cmd *cobra.Command, opt packExportOptions, getClient func() (*Client, error)) error {
	outW, errW := cmd.OutOrStdout(), cmd.ErrOrStderr()
	if err := packExportValidateOptions(&opt); err != nil {
		return err
	}

	c, err := getClient()
	if err != nil {
		return exitErr(1, "pack export: %v", err)
	}
	keyTenant, readScopes, err := packExportResolveContext(c)
	if err != nil {
		return err
	}
	body := packExportSearchBody(opt)

	var w *packExportWriter
	if !opt.dryRun {
		w, err = newPackExportWriter(opt.outPath, opt.name)
		if err != nil {
			return exitErr(1, "pack export: %v", err)
		}
		defer w.closeAndReap()
	}
	s := &packExportState{
		opt:        opt,
		outW:       outW,
		errW:       errW,
		w:          w,
		keyTenant:  keyTenant,
		readScopes: readScopes,
	}
	var prevCur string
	for page := 1; ; page++ {
		if page > 1 {
			body["after"] = json.RawMessage(prevCur)
		}
		resp, postErr := c.Post("search", body)
		if postErr != nil {
			return exitErr(1, "pack export: search page %d: %v", page, postErr)
		}
		if envErr := checkEnvelope(resp, envelopeRequired); envErr != nil {
			return exitErr(1, "pack export: search page %d: %v", page, envErr)
		}
		var pg packExportPage
		if decErr := json.Unmarshal(resp, &pg); decErr != nil {
			return exitErr(1, "pack export: search page %d: unparseable response: %v", page, decErr)
		}
		if err := packExportRequireCeiling(pg, page); err != nil {
			return err
		}
		if err := s.reportPage(page, len(pg.Results), len(resp)); err != nil {
			return err
		}
		if err := s.consumePage(pg); err != nil {
			return err
		}
		next := strings.TrimSpace(string(pg.NextAfter))
		if next == "" || next == "null" {
			break
		}
		if next == prevCur {
			return exitErr(1, "pack export: search cursor did not advance on page %d", page)
		}
		prevCur = next
	}
	return s.finish()
}

// packExportValidateOptions applies the CLI's usage rules and defaults.
func packExportValidateOptions(opt *packExportOptions) error {
	if opt.sensitivity != "public" {
		return exitErr(1, "pack export: --sensitivity %q is not allowed — only public can be exported (a value above public is a usage error, never a widening)", opt.sensitivity)
	}
	if !packfmt.IsValidName(opt.name) {
		return exitErr(1, "pack export: --name %q is invalid (lowercase [a-z0-9-], max %d chars, no leading/trailing hyphen)", opt.name, packfmt.MaxNameLen)
	}
	if strings.TrimSpace(opt.scope) == "" {
		return exitErr(1, "pack export: --scope is required")
	}
	if strings.TrimSpace(opt.outPath) == "" {
		return exitErr(1, "pack export: --out is required")
	}
	if opt.version < 1 {
		return exitErr(1, "pack export: --version must be >= 1, got %d", opt.version)
	}
	if opt.title == "" {
		opt.title = opt.name
	}
	return nil
}

// packExportResolveContext reads whoami and derives the key tenant and the
// readable-scope set used by Gate 1.
func packExportResolveContext(c *Client) (string, map[string]bool, error) {
	who, err := packExportWhoami(c)
	if err != nil {
		return "", nil, exitErr(1, "pack export: whoami: %v", err)
	}
	keyTenant := who.TenantSlug
	if keyTenant == "" {
		keyTenant = scopeTenant(who.HomeScope)
	}
	readScopes := make(map[string]bool, len(who.ReadScopes))
	for _, s := range who.ReadScopes {
		readScopes[s] = true
	}
	return keyTenant, readScopes, nil
}

// packExportSearchBody builds the first POST /api/search body. The sensitivity
// ceiling is always `public`; the response's applied-filter echo is checked on
// every page (packExportRequireCeiling).
func packExportSearchBody(opt packExportOptions) map[string]any {
	body := map[string]any{
		"compact":     false,
		"limit":       packExportPageSize,
		"category":    nil,
		"sensitivity": "public", // the sensitivity ceiling: SQL decides the page (level + scope floor), not the CLI
	}
	if opt.category != "" {
		body["category"] = opt.category
	}
	if len(opt.tags) > 0 {
		body["tags"] = opt.tags
	}
	if len(opt.tagsAll) > 0 {
		body["tags_all"] = opt.tagsAll
	}
	if len(opt.types) > 0 {
		body["types"] = opt.types
	}
	return body
}

// packExportRequireCeiling requires the server to confirm that the
// public sensitivity ceiling (level filter AND scope floor) was applied. A
// server that ignores the search key answers without `filters.sensitivity`;
// continuing would write blocks Gate 1 cannot prove were filtered in SQL.
func packExportRequireCeiling(pg packExportPage, page int) error {
	if pg.Filters == nil {
		return exitErr(1, "pack export: search page %d has no filters.sensitivity echo — cannot confirm the server applied the public sensitivity ceiling and scope floor; aborting before writing a pack", page)
	}
	if pg.Filters.Sensitivity != "public" {
		return exitErr(1, "pack export: search page %d echoes filters.sensitivity=%q, want \"public\" — the server did not apply the public sensitivity ceiling; aborting before writing a pack", page, pg.Filters.Sensitivity)
	}
	return nil
}

// packExportState carries the per-run counters and the streaming writer.
type packExportState struct {
	opt        packExportOptions
	outW       io.Writer
	errW       io.Writer
	w          *packExportWriter
	keyTenant  string
	readScopes map[string]bool
	refusals   []packExportRefusal
	exported   int
	skipped    int
}

func (s *packExportState) reportPage(page, blocks, respLen int) error {
	var err error
	if s.opt.dryRun {
		_, err = fmt.Fprintf(s.outW, "dry-run page %d: %d blocks, expected answer %d bytes\n", page, blocks, respLen)
	} else {
		_, err = fmt.Fprintf(s.outW, "page %d: %d blocks\n", page, blocks)
	}
	if err != nil {
		return exitErr(1, "pack export: write summary: %v", err)
	}
	return nil
}

func (s *packExportState) consumePage(pg packExportPage) error {
	for _, b := range pg.Results {
		if code, detail := packExportGate(b, s.keyTenant, s.readScopes); code != "" {
			s.refusals = append(s.refusals, packExportRefusal{ID: b.ID, Title: b.Title, Code: code, Detail: detail})
			if _, werr := fmt.Fprintf(s.errW, "  refused: %s (%s): %s\n", packExportBlockLabel(b), code, detail); werr != nil {
				return exitErr(1, "pack export: write report: %v", werr)
			}
			continue
		}
		// Same tenant, every gate passed — but this export is bound to ONE
		// scope (two scopes would collide on the import upsert
		// key). Blocks of another readable scope are not part of this pack.
		if b.Scope != s.opt.scope {
			s.skipped++
			continue
		}
		if s.opt.dryRun {
			blockID := "(unnamed)"
			if b.ID != "" {
				blockID = packExportIDHash(s.opt.name, b.ID)
			}
			if _, werr := fmt.Fprintf(s.outW, "block: %s — %s / %s\n",
				blockID, b.Category, b.Title); werr != nil {
				return exitErr(1, "pack export: write summary: %v", werr)
			}
			s.exported++
			continue
		}
		if writeErr := s.w.writeBlock(b); writeErr != nil {
			return exitErr(1, "pack export: write block %s: %v", packExportBlockLabel(b), writeErr)
		}
		s.exported++
	}
	return nil
}

func (s *packExportState) finish() error {
	if s.opt.dryRun {
		if _, werr := fmt.Fprintf(s.outW, "dry-run: would export %d blocks, %d refused, %d out of scope — nothing written\n",
			s.exported, len(s.refusals), s.skipped); werr != nil {
			return exitErr(1, "pack export: write summary: %v", werr)
		}
		if len(s.refusals) > 0 {
			return exitErr(2, "pack export: %d block(s) refused", len(s.refusals))
		}
		return nil
	}

	if s.exported == 0 {
		if len(s.refusals) > 0 {
			return exitErr(2, "pack export: %d block(s) refused, 0 exportable", len(s.refusals))
		}
		return exitErr(1, "pack export: no blocks matched --scope %q", s.opt.scope)
	}
	if finErr := s.w.finish(s.opt); finErr != nil {
		return exitErr(1, "pack export: %v", finErr)
	}
	if _, werr := fmt.Fprintf(s.outW, "pack %s v%d: %d blocks, %d refused, %d out-of-scope → %s\n",
		s.opt.name, s.opt.version, s.exported, len(s.refusals), s.skipped, s.opt.outPath); werr != nil {
		return exitErr(1, "pack export: write summary: %v", werr)
	}
	if len(s.refusals) > 0 {
		return exitErr(2, "pack export: %d block(s) refused", len(s.refusals))
	}
	return nil
}

// packExportWhoami reads GET /api/whoami (the key's tenant, home scope and
// read scopes — the two access gates' mechanism).
func packExportWhoami(c *Client) (packExportWhoamiResp, error) {
	resp, _, err := c.Do(http.MethodGet, "/api/whoami", nil)
	if err != nil {
		return packExportWhoamiResp{}, err
	}
	if envErr := checkEnvelope(resp, envelopeRequired); envErr != nil {
		return packExportWhoamiResp{}, envErr
	}
	var who packExportWhoamiResp
	if err := json.Unmarshal(resp, &who); err != nil {
		return packExportWhoamiResp{}, fmt.Errorf("unparseable response: %w", err)
	}
	return who, nil
}

// packExportBlockLabel names a block in a refusal line: its id, else its title.
func packExportBlockLabel(b packExportBlock) string {
	if b.ID != "" {
		return b.ID
	}
	if b.Title != "" {
		return b.Title
	}
	return "(unnamed)"
}
